// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"net/http"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/dsx-ai-factory/nvke/test/e2e/internal/authtoken"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/controller"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/kube"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/nvke"
)

// Permissive mode answers 200 to everything, so the counter is the only evidence
// it produces.
//
// The spec puts the deployment into permissive mode itself and puts it back
// afterwards, so it runs in the same lane as the enforcing specs rather than
// needing a cluster of its own. Ordered, because that flip is container-wide
// setup rather than per-spec.
var _ = Describe("NVKE API authentication in permissive mode", Ordered, Label("authn-permissive"), func() {
	var (
		restConfig *rest.Config
		clientset  kubernetes.Interface
		metrics    *kube.ServiceForwarder
		audience   string
	)

	BeforeAll(func(ctx SpecContext) {
		restConfig, clientset = authnCluster()

		var (
			found bool
			mode  string
		)
		audience, found, mode = authnDeployment(ctx, clientset)
		if !found {
			authnAbsentf(
				"authentication is OFF: neither apiAuth in %s/%s nor ConfigMap %s/%s turns it on, so there is no audience to mint against and nothing to count",
				controller.Namespace(), authtoken.ControllerConfigMapName, controller.Namespace(), authtoken.ConfigMapName,
			)
		}
		if mode == enforcementDisabled {
			authnAbsentf(
				"authentication is OFF: apiAuth.enabled in %s/%s is false, so there is no middleware to put into permissive mode",
				controller.Namespace(), nvke.ControllerConfigMap,
			)
		}

		runtimeClient, err := kube.RuntimeClient(restConfig)
		Expect(err).NotTo(HaveOccurred(), "build a controller-runtime client")

		rolloutCtx, rolloutCancel := context.WithTimeout(ctx, permissiveRolloutTimeout)
		defer rolloutCancel()
		previous, written, err := nvke.SetPermissiveMode(rolloutCtx, runtimeClient, true)
		// Registered before the error check: a restart that fails after the
		// ConfigMap write still leaves the deployment permissive.
		if written {
			DeferCleanup(func(ctx SpecContext) {
				restoreCtx, restoreCancel := context.WithTimeout(ctx, permissiveRolloutTimeout)
				defer restoreCancel()

				_, _, restoreErr := nvke.SetControllerSettings(restoreCtx, runtimeClient, previous)
				Expect(restoreErr).NotTo(HaveOccurred(), "restore %v", previous)

				// Checked, not assumed. The enforcing specs skip themselves while the
				// deployment is permissive, so a restore that quietly failed would turn
				// the rest of the authn pass green without running any of it.
				mode, modeErr := detectEnforcement(restoreCtx, clientset, nvke.APIAuthSection)
				Expect(modeErr).NotTo(HaveOccurred(), "re-read the enforcement mode after restoring it")
				Expect(mode).NotTo(Equal(enforcementPermissive),
					"the deployment was left permissive; every enforcing spec after this one would skip")
				if previous[nvke.AuthzPermissiveKey] == false {
					authzMode, authzErr := detectEnforcement(restoreCtx, clientset, nvke.APIAuthzSection)
					Expect(authzErr).NotTo(HaveOccurred(), "re-read the authorization mode after restoring it")
					Expect(authzMode).To(Equal(enforcementEnforcing),
						"the deployment was left with permissive authorization; every enforcing authz spec after this one would skip")
				}
			})
		}
		Expect(err).NotTo(HaveOccurred(), "put Deployment %s/%s into permissive mode",
			controller.Namespace(), controller.Deployment())

		metrics = controllerMetricsForwarder(ctx, restConfig)
	})

	It("serves the three rejection cases and counts them as would_reject", func(ctx SpecContext) {
		before, err := authWouldRejectCount(ctx, metrics)
		Expect(err).NotTo(HaveOccurred(), "read %s{%s}", authMetricName, wouldRejectLabel)

		// The same cases authn_test.go asserts 401, 401 and 403 for.
		wrongAudience, err := authtoken.New(clientset, authtoken.Options{Audience: authnWrongAudience})
		Expect(err).NotTo(HaveOccurred(), "build the wrong-audience token source")

		unadmitted, err := authtoken.New(clientset, authtoken.Options{
			Namespace:      authnOutsiderNamespace,
			ServiceAccount: authnOutsiderServiceAccount,
			Audience:       audience,
		})
		Expect(err).NotTo(HaveOccurred(), "build the unadmitted token source")

		for _, probe := range []struct {
			name   string
			client *nvke.Client
		}{
			{"no token", authnClient(restConfig, nil)},
			{"wrong audience", authnClient(restConfig, wrongAudience)},
			{"unadmitted service account", authnClient(restConfig, unadmitted)},
		} {
			status, body, _ := authnListClusters(ctx, probe.client)
			Expect(status).To(Equal(http.StatusOK),
				"%s: permissive mode evaluates and then serves, so this is a 200 and not a rejection; response body: %s",
				probe.name, body)
		}

		// Exactly three: an operator decides whether it is safe to enforce by
		// reading this number, so double-counting matters.
		Eventually(func() (int, error) {
			count, readErr := authWouldRejectCount(ctx, metrics)
			return count - before, readErr
		}).WithTimeout(30*time.Second).WithPolling(2*time.Second).Should(Equal(3),
			"three requests that enforcement would have refused must advance nvke_auth_requests_total{outcome=\"would_reject\"} by three")

		// The admitted caller must not be counted, or a middleware that counted
		// every request would pass everything above.
		admitted, err := authtoken.New(clientset, authtoken.Options{Audience: audience})
		Expect(err).NotTo(HaveOccurred(), "build the admitted token source")

		status, body, _ := authnListClusters(ctx, authnClient(restConfig, admitted))
		Expect(status).To(Equal(http.StatusOK), "response body: %s", body)

		Consistently(func() (int, error) {
			count, readErr := authWouldRejectCount(ctx, metrics)
			return count - before, readErr
		}).WithTimeout(6*time.Second).WithPolling(2*time.Second).Should(Equal(3),
			"an admitted caller is authenticated, not would_reject")
	})
})

// permissiveRolloutTimeout bounds one flip of apiAuth.permissive and the restart
// that follows it.
const permissiveRolloutTimeout = 6 * time.Minute

// The counter permissive mode's behavior lands in, and the label separating it
// from authenticated and from enforced rejections.
const (
	authMetricName   = "nvke_auth_requests_total"
	wouldRejectLabel = `outcome="would_reject"`
)

// authWouldRejectCount sums every sample of nvke_auth_requests_total carrying
// wouldRejectLabel. A sum, because the counter is also labeled by reason and
// issuer, so the spec's three cases land in three series.
func authWouldRejectCount(ctx context.Context, metrics *kube.ServiceForwarder) (int, error) {
	return controllerMetric(ctx, metrics, authMetricName, wouldRejectLabel)
}

// A parser that silently returned zero would make the delta assertion above
// pass for an NVKE that counted nothing.
func TestSumCounterWouldReject(t *testing.T) {
	const exposition = `# HELP nvke_auth_requests_total Total API requests evaluated by authentication.
# TYPE nvke_auth_requests_total counter
nvke_auth_requests_total{issuer="local-kubernetes",outcome="authenticated",reason=""} 7
nvke_auth_requests_total{issuer="local-kubernetes",outcome="would_reject",reason="not_admitted"} 1
nvke_auth_requests_total{issuer="local-kubernetes",outcome="would_reject",reason="audience_mismatch"} 1
nvke_auth_requests_total{issuer="unknown",outcome="would_reject",reason="no_token"} 1
nvke_auth_requests_total{issuer="unknown",outcome="rejected",reason="no_token"} 4
`

	// Returning 3 from an exposition whose samples total 14 is also what proves
	// the label filter is applied at all.
	t.Run("sums every would_reject series", func(t *testing.T) {
		got, err := sumCounter(exposition, authMetricName, wouldRejectLabel)
		if err != nil {
			t.Fatalf("sumCounter: %v", err)
		}
		// Three series, one each; reading any single one would give 1.
		if got != 3 {
			t.Fatalf("sumCounter = %d, want 3", got)
		}
	})

	t.Run("does not match another counter with the same suffix", func(t *testing.T) {
		// A prefix match would fold the _shadow series into the total.
		shadowed := exposition + authMetricName + `_shadow{outcome="would_reject"} 99` + "\n"
		got, err := sumCounter(shadowed, authMetricName, wouldRejectLabel)
		if err != nil {
			t.Fatalf("sumCounter: %v", err)
		}
		if got != 3 {
			t.Fatalf("sumCounter = %d, want 3", got)
		}
	})

	t.Run("no matching series is zero", func(t *testing.T) {
		got, err := sumCounter("# no samples yet\n", authMetricName, wouldRejectLabel)
		if err != nil {
			t.Fatalf("sumCounter: %v", err)
		}
		if got != 0 {
			t.Fatalf("sumCounter = %d, want 0", got)
		}
	})

	t.Run("a value that is not a number is an error", func(t *testing.T) {
		// Returning zero would read as "nothing was counted", which is what a
		// broken deployment produces.
		broken := authMetricName + `{outcome="would_reject",reason="x"} NaNsense` + "\n"
		if _, err := sumCounter(broken, authMetricName, wouldRejectLabel); err == nil {
			t.Fatal("expected an error for an unparseable sample value")
		}
	})
}
