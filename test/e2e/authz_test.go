// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/authtoken"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/controller"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/kube"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/nvke"
)

// Every operation in the API, called by each service account the e2e
// controller overlays grant a role to, and by one that holds none. Every
// request is built to change nothing: path IDs are random UUIDs, and every
// write names something that does not exist or that the handler refuses
// before it writes. A handler that answers a write with 2xx fails the spec.
var _ = Describe("NVKE API authorization", Ordered, Label("authz"), func() {
	var (
		restConfig *rest.Config
		clientset  kubernetes.Interface
		forwarder  *kube.ServiceForwarder
		metrics    *kube.ServiceForwarder
		audience   string
		operations []authzOperation
	)

	BeforeAll(func(ctx SpecContext) {
		restConfig, clientset = authnCluster()
		audience = authzDeployment(ctx, clientset)

		var err error
		operations, err = authzOperations([]byte(api.OpenapiYAML), authzRequests)
		Expect(err).NotTo(HaveOccurred(), "pair each operation in controller/api/openapi.yaml with its request in authzRequests")

		forwarder = authnForwarder(restConfig)
		metrics = controllerMetricsForwarder(ctx, restConfig)
	})

	It("refuses every operation with no token with 401", func(ctx SpecContext) {
		for _, op := range operations {
			status, body := authzCall(ctx, forwarder, nil, op)
			Expect(status).To(Equal(http.StatusUnauthorized),
				"%s with no token: authentication answers before authorization; response body: %s", op, body)
		}
	})

	It("lets the admin through on every operation", func(ctx SpecContext) {
		admin := authzSource(clientset, authtoken.DefaultServiceAccount, audience)
		for _, op := range operations {
			status, body := authzCall(ctx, forwarder, admin, op)
			expectHandlerAnswered(op, status, body, admin.Identity())
		}
	})

	It("lets the viewer read, refuses its writes with 403, and counts and logs each refusal", func(ctx SpecContext) {
		viewer := authzSource(clientset, authzViewerServiceAccount, audience)
		start := time.Now()
		before, err := authzDenyCounts(ctx, metrics, operations)
		Expect(err).NotTo(HaveOccurred(), "read %s", authzDecisionsMetricName)

		var writes []authzOperation
		for _, op := range operations {
			status, body := authzCall(ctx, forwarder, viewer, op)
			if op.read() {
				expectHandlerAnswered(op, status, body, viewer.Identity())
				continue
			}
			writes = append(writes, op)
			expectAuthzRefusal(op, status, body, viewer.Identity())
		}
		Expect(writes).NotTo(BeEmpty(), "the API has no write operation, so this spec proves nothing about refusing one")

		expectDenyDeltas(ctx, metrics, operations, before, writes)
		expectRefusalLogs(ctx, clientset, start, authzRefusedLog, authzSubject(authzViewerServiceAccount), writes)
	})

	It("refuses every operation for a caller with no role with 403, and counts and logs each refusal", func(ctx SpecContext) {
		norole := authzSource(clientset, authzNoRoleServiceAccount, audience)
		start := time.Now()
		before, err := authzDenyCounts(ctx, metrics, operations)
		Expect(err).NotTo(HaveOccurred(), "read %s", authzDecisionsMetricName)

		for _, op := range operations {
			status, body := authzCall(ctx, forwarder, norole, op)
			expectAuthzRefusal(op, status, body, norole.Identity())
		}

		expectDenyDeltas(ctx, metrics, operations, before, operations)
		expectRefusalLogs(ctx, clientset, start, authzRefusedLog, authzSubject(authzNoRoleServiceAccount), operations)
	})

	It("reports enforcing mode in nvke_authz_enabled", func(ctx SpecContext) {
		Expect(controllerMetric(ctx, metrics, authzEnabledMetricName, `mode="enforcing"`)).To(Equal(1),
			"%s{mode=\"enforcing\"} must be 1 on a deployment enforcing authorization", authzEnabledMetricName)
	})
})

// From controller/deploy/k8s/nvke-auth-dev.yaml, in authtoken.DefaultNamespace.
// The e2e controller overlays admit both, grant nvke-viewer the viewer role and
// grant nvke-norole nothing.
const (
	authzViewerServiceAccount = "nvke-viewer"
	authzNoRoleServiceAccount = "nvke-norole"
)

const (
	authzDecisionsMetricName = "nvke_authz_decisions_total"
	authzEnabledMetricName   = "nvke_authz_enabled"

	// authzRefusedMessage is the message in authorization's 403 body.
	// Authentication's 403 says "Not admitted", so this tells the two apart.
	authzRefusedMessage = "Not authorized"

	// The messages auth/authz logs a refusal under, enforcing and permissive.
	authzRefusedLog     = "refused request"
	authzWouldRefuseLog = "authorization would have refused this request"

	// authzLogMargin widens each log read past the time elapsed since the
	// spec started, so the spec's first requests stay inside the window.
	authzLogMargin = 5 * time.Second

	// authzObserveTimeout and authzObservePolling bound the wait for the
	// counters and the log to show the calls a spec made.
	authzObserveTimeout = 30 * time.Second
	authzObservePolling = 2 * time.Second
)

// authzOperation is one operation of the API; authzRequests holds its request.
type authzOperation struct {
	id     string
	method string
	path   string
}

func (o authzOperation) String() string { return fmt.Sprintf("%s (%s %s)", o.id, o.method, o.path) }

// read reports whether the chart's viewer role covers the operation: it grants
// every get and list, which are the GET operations.
func (o authzOperation) read() bool { return o.method == http.MethodGet }

// authzRequests holds the JSON body each operation sends, keyed by
// operationId; nil sends none. Every operation needs an entry, so a new one
// fails authzOperations until someone decides what calling it sends. The
// request validator runs before authorization, so a body must be valid against
// the API description, or every caller gets 400 and nothing is authorized.
var authzRequests = map[string]func() string{
	"listClusters": nil,
	// Refused either way: a deployment without the launchLayer provider
	// refuses launchLayer, and one with it refuses a request naming neither
	// vpcID nor orgID.
	"createCluster": func() string {
		return `{"name":"authz-e2e-probe","controlPlaneKubernetesVersion":"1.34.2","etcdEncrypted":false,"launchLayer":{"siteID":"authz-e2e"}}`
	},
	// The handler refuses a nil nico.siteID before it reads the cluster, and
	// a controller without clusterSelfAdoptionEnabled refuses every request.
	"selfAdoptCluster": func() string {
		return `{"name":"authz-e2e-probe","nico":{},"etcdEncrypted":false,"spireAttestationMethod":"tpm"}`
	},
	"getCluster":                          nil,
	"updateCluster":                       func() string { return `{}` },
	"deleteCluster":                       nil,
	"getClusterControlPlane":              nil,
	"getClusterControlPlaneConfigHistory": nil,
	"getClusterSpireServer":               nil,
	"updateClusterSpireServer":            func() string { return `{"address":"192.0.2.1","port":30440}` },
	"listNodePools":                       nil,
	"createNodePool": func() string {
		return fmt.Sprintf(`{"clusterID":%q,"name":"authz-e2e-probe","nodeNamePrefix":"p","desiredNodeCount":0,"nico":{}}`, uuid.NewString())
	},
	"getNodePool":        nil,
	"updateNodePool":     func() string { return `{}` },
	"deleteNodePool":     nil,
	"listNodeSets":       nil,
	"getNodeSet":         nil,
	"listNodes":          nil,
	"getNode":            nil,
	"deleteNode":         nil,
	"listReleases":       nil,
	"listConfigProfiles": nil,
}

// authzOperations reads every operation from spec, an OpenAPI description, the
// way the controller's authorization does, and pairs it with its entry in
// requests. It fails on an operation with no entry, and on an entry that names
// no operation.
func authzOperations(spec []byte, requests map[string]func() string) ([]authzOperation, error) {
	doc, err := openapi3.NewLoader().LoadFromData(spec)
	if err != nil {
		return nil, fmt.Errorf("loading the OpenAPI description: %w", err)
	}

	var (
		operations []authzOperation
		missing    []string
		seen       = map[string]bool{}
	)
	if doc.Paths != nil {
		for path, item := range doc.Paths.Map() {
			for method, op := range item.Operations() {
				if op.OperationID == "" {
					return nil, fmt.Errorf("%s %s has no operationId", method, path)
				}
				seen[op.OperationID] = true
				if _, ok := requests[op.OperationID]; !ok {
					missing = append(missing, op.OperationID)
					continue
				}
				operations = append(operations, authzOperation{id: op.OperationID, method: method, path: path})
			}
		}
	}

	var stale []string
	for id := range requests {
		if !seen[id] {
			stale = append(stale, id)
		}
	}
	slices.Sort(missing)
	slices.Sort(stale)
	switch {
	case len(missing) > 0:
		return nil, fmt.Errorf("no request in authzRequests for %s: add one that changes nothing and passes request validation", strings.Join(missing, ", "))
	case len(stale) > 0:
		return nil, fmt.Errorf("authzRequests names %s, which the API does not have", strings.Join(stale, ", "))
	case len(operations) == 0:
		return nil, errors.New("the OpenAPI description has no operations")
	}
	slices.SortFunc(operations, func(a, b authzOperation) int { return strings.Compare(a.id, b.id) })
	return operations, nil
}

var authzPathParameter = regexp.MustCompile(`\{[^}]+\}`)

// authzCall calls op with tokens' credential, or none when tokens is nil, and
// returns the status and body. It fails only on a transport error.
func authzCall(ctx context.Context, forwarder *kube.ServiceForwarder, tokens *authtoken.Source, op authzOperation) (int, []byte) {
	GinkgoHelper()
	tctx, cancel := context.WithTimeout(ctx, authnTimeout)
	defer cancel()

	path := authzPathParameter.ReplaceAllStringFunc(op.path, func(string) string { return uuid.NewString() })
	var body io.Reader = http.NoBody
	request := authzRequests[op.id]
	if request != nil {
		body = strings.NewReader(request())
	}
	req, err := http.NewRequestWithContext(tctx, op.method, forwarder.BaseURL()+"/api"+path, body)
	Expect(err).NotTo(HaveOccurred(), "build the request for %s", op)
	if request != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tokens != nil {
		token, mintErr := tokens.Token(tctx)
		Expect(mintErr).NotTo(HaveOccurred(), "mint a token for %s", tokens.Identity())
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := forwarder.HTTPClient().Do(req)
	Expect(err).NotTo(HaveOccurred(), "%s %s", op.method, path)
	defer func() { _ = resp.Body.Close() }()
	payload, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred(), "read the response to %s", op)
	return resp.StatusCode, payload
}

// expectHandlerAnswered asserts authorization let op through: the handler
// answered below 500, with neither 401 nor 403. A write must answer 4xx,
// because a 2xx means its request changed something.
func expectHandlerAnswered(op authzOperation, status int, body []byte, identity string) {
	GinkgoHelper()
	Expect(status).NotTo(BeElementOf(http.StatusUnauthorized, http.StatusForbidden),
		"%s as %s: refused with %d where authorization should let it through; response body: %s", op, identity, status, body)
	Expect(status).To(BeNumerically("<", http.StatusInternalServerError),
		"%s as %s: the handler failed; response body: %s", op, identity, body)
	if !op.read() {
		Expect(status).To(BeNumerically(">=", http.StatusBadRequest),
			"%s as %s returned %d: its request in authzRequests must change nothing; response body: %s", op, identity, status, body)
	}
}

// expectAuthzRefusal asserts authorization, not authentication, refused op.
func expectAuthzRefusal(op authzOperation, status int, body []byte, identity string) {
	GinkgoHelper()
	Expect(status).To(Equal(http.StatusForbidden),
		"%s as %s: authorization must refuse an operation the caller's role does not allow; response body: %s", op, identity, body)
	var decoded struct {
		Message string `json:"message"`
	}
	Expect(json.Unmarshal(body, &decoded)).To(Succeed(), "the 403 body is not JSON: %s", body)
	Expect(decoded.Message).To(Equal(authzRefusedMessage),
		"%s as %s: a 403 that is not %q comes from authentication, so the caller is not admitted", op, identity, authzRefusedMessage)
}

// authzSource mints tokens for a service account in authtoken.DefaultNamespace.
func authzSource(clientset kubernetes.Interface, serviceAccount, audience string) *authtoken.Source {
	GinkgoHelper()
	source, err := authtoken.New(clientset, authtoken.Options{
		Namespace:      authtoken.DefaultNamespace,
		ServiceAccount: serviceAccount,
		Audience:       audience,
	})
	Expect(err).NotTo(HaveOccurred(), "build the token source for %s/%s", authtoken.DefaultNamespace, serviceAccount)
	return source
}

// authzSubject is the subject authentication records for a service account
// in authtoken.DefaultNamespace, and the one authorization logs.
func authzSubject(serviceAccount string) string {
	return "system:serviceaccount:" + authtoken.DefaultNamespace + ":" + serviceAccount
}

// authzDeployment ends the spec, through authnAbsentf, unless NVKE enforces
// both authentication and authorization, and returns the audience to mint
// tokens for.
func authzDeployment(ctx context.Context, clientset kubernetes.Interface) string {
	GinkgoHelper()
	audience, found, authnMode := authnDeployment(ctx, clientset)
	tctx, cancel := context.WithTimeout(ctx, authnTimeout)
	defer cancel()
	authzMode, err := detectEnforcement(tctx, clientset, nvke.APIAuthzSection)
	Expect(err).NotTo(HaveOccurred(), "read the NVKE deployment's authorization mode")

	if authzMode == enforcementDisabled {
		authnAbsentf(
			"authorization is OFF: apiAuthz.enabled in %s/%s is false, so every admitted caller may call every operation",
			controller.Namespace(), nvke.ControllerConfigMap,
		)
	}
	// The controller refuses to start with authorization on and
	// authentication off, so this is a broken read, not a deployment.
	Expect(found && authnMode != enforcementDisabled).To(BeTrue(),
		"apiAuthz.enabled is true in %s/%s but no authentication configuration was found", controller.Namespace(), nvke.ControllerConfigMap)
	if authnMode == enforcementPermissive || authzMode == enforcementPermissive {
		authnAbsentf(
			"authorization or authentication is PERMISSIVE in %s/%s, so a refused request is counted and then served",
			controller.Namespace(), nvke.ControllerConfigMap,
		)
	}
	return audience
}

// authzDenyCounts reads nvke_authz_decisions_total{outcome="deny"} for each
// operation. Permissive mode counts a request it lets through under the same
// outcome.
func authzDenyCounts(ctx context.Context, metrics *kube.ServiceForwarder, operations []authzOperation) (map[string]int, error) {
	exposition, err := metricsExposition(ctx, metrics)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int, len(operations))
	for _, op := range operations {
		count, err := sumCounter(exposition, authzDecisionsMetricName, `outcome="deny"`, fmt.Sprintf("action=%q", op.id))
		if err != nil {
			return nil, fmt.Errorf("parsing %s for %s: %w", authzDecisionsMetricName, op.id, err)
		}
		counts[op.id] = count
	}
	return counts, nil
}

// expectDenyDeltas asserts each refused operation advanced its deny counter by
// exactly one, and that no other operation's did.
func expectDenyDeltas(ctx context.Context, metrics *kube.ServiceForwarder, operations []authzOperation, before map[string]int, refused []authzOperation) {
	GinkgoHelper()
	want := make(map[string]int, len(operations))
	for _, op := range operations {
		want[op.id] = 0
	}
	for _, op := range refused {
		want[op.id] = 1
	}
	Eventually(func() (map[string]int, error) {
		after, err := authzDenyCounts(ctx, metrics, operations)
		if err != nil {
			return nil, err
		}
		delta := make(map[string]int, len(after))
		for id, count := range after {
			delta[id] = count - before[id]
		}
		return delta, nil
	}).WithTimeout(authzObserveTimeout).WithPolling(authzObservePolling).Should(Equal(want),
		"each refusal must advance %s{outcome=\"deny\"} for its action by one, and no other action's", authzDecisionsMetricName)
}

// authzLogRecord is the part of a controller log line a refusal check reads.
type authzLogRecord struct {
	Msg     string `json:"msg"`
	Action  string `json:"action"`
	Subject string `json:"subject"`
	Outcome string `json:"outcome"`
}

// expectRefusalLogs asserts the controller logged message, with subject and
// outcome deny, for every operation in refused, from start onward. The window
// is the time elapsed since start plus authzLogMargin, measured by the
// kubelet's clock, so the runner's clock does not have to agree with it.
func expectRefusalLogs(ctx context.Context, clientset kubernetes.Interface, start time.Time, message, subject string, refused []authzOperation) {
	GinkgoHelper()
	want := make([]string, 0, len(refused))
	for _, op := range refused {
		want = append(want, op.id)
	}
	slices.Sort(want)
	Eventually(func() ([]string, error) {
		tctx, cancel := context.WithTimeout(ctx, authnTimeout)
		defer cancel()
		sinceSeconds := int64(math.Ceil((time.Since(start) + authzLogMargin).Seconds()))
		logs, err := controllerLogs(tctx, clientset, corev1.PodLogOptions{SinceSeconds: &sinceSeconds})
		if err != nil {
			return nil, err
		}
		return refusalActions(logs, message, subject), nil
	}).WithTimeout(authzObserveTimeout).WithPolling(authzObservePolling).Should(ContainElements(want),
		"the controller must log %q with subject %s for each refused operation", message, subject)
}

// refusalActions returns the actions of the log records carrying message and
// subject, sorted and without repeats. A line that is not JSON is skipped:
// the controller's log is JSON, and anything else is not a refusal.
func refusalActions(logs []byte, message, subject string) []string {
	var actions []string
	for line := range bytes.SplitSeq(logs, []byte{'\n'}) {
		var record authzLogRecord
		if json.Unmarshal(line, &record) != nil {
			continue
		}
		if record.Msg == message && record.Subject == subject && record.Outcome == "deny" && !slices.Contains(actions, record.Action) {
			actions = append(actions, record.Action)
		}
	}
	slices.Sort(actions)
	return actions
}

// A new operation must fail here, in the merge gate, and not only in a full
// e2e run that selects the authz label.
func TestAuthzRequestsCoverEveryOperation(t *testing.T) {
	operations, err := authzOperations([]byte(api.OpenapiYAML), authzRequests)
	if err != nil {
		t.Fatal(err)
	}
	var reads, writes int
	for _, op := range operations {
		if op.read() {
			reads++
		} else {
			writes++
		}
		if request := authzRequests[op.id]; request != nil && !json.Valid([]byte(request())) {
			t.Errorf("the request body for %s is not JSON", op)
		}
	}
	if reads == 0 || writes == 0 {
		t.Fatalf("found %d reads and %d writes; the specs need both", reads, writes)
	}
}

func TestAuthzOperations(t *testing.T) {
	const spec = `openapi: 3.0.3
info: {title: t, version: "1"}
paths:
  /things:
    get:
      operationId: listThings
      responses: {"200": {description: ok}}
    head:
      operationId: headThings
      responses: {"200": {description: ok}}
`
	const empty = `openapi: 3.0.3
info: {title: t, version: "1"}
paths: {}
`
	tests := []struct {
		name     string
		spec     string
		requests map[string]func() string
		want     []string
		wantErr  string
	}{
		{
			name:     "every operation, whatever its method, pairs with its request",
			spec:     spec,
			requests: map[string]func() string{"listThings": nil, "headThings": nil},
			want:     []string{"HEAD /things", "GET /things"},
		},
		{
			name:     "an operation without a request is an error",
			spec:     spec,
			requests: map[string]func() string{"listThings": nil},
			wantErr:  "no request in authzRequests for headThings",
		},
		{
			name:     "a request naming no operation is an error",
			spec:     spec,
			requests: map[string]func() string{"listThings": nil, "headThings": nil, "deleteThing": nil},
			wantErr:  "authzRequests names deleteThing",
		},
		{
			name:     "a description without operations is an error",
			spec:     empty,
			requests: map[string]func() string{},
			wantErr:  "has no operations",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			operations, err := authzOperations([]byte(tt.spec), tt.requests)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("authzOperations error = %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("authzOperations: %v", err)
			}
			var got []string
			for _, op := range operations {
				got = append(got, op.method+" "+op.path)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("authzOperations = %v, want %v", got, tt.want)
			}
		})
	}
}

// The assertions the specs rest on, against the answers a broken deployment
// gives. Not parallel: RegisterTestingT and InterceptGomegaFailures set
// Gomega's global fail handler.
func TestAuthzExpectations(t *testing.T) {
	RegisterTestingT(t)
	read := authzOperation{id: "getThing", method: http.MethodGet, path: "/things/{id}"}
	write := authzOperation{id: "deleteThing", method: http.MethodDelete, path: "/things/{id}"}
	refused := []byte(`{"message":"Not authorized"}`)
	notAdmitted := []byte(`{"message":"Not admitted"}`)

	tests := []struct {
		name   string
		assert func()
		fails  bool
	}{
		{name: "a read answered 404 is let through", assert: func() { expectHandlerAnswered(read, http.StatusNotFound, nil, "x") }},
		{name: "a read answered 200 is let through", assert: func() { expectHandlerAnswered(read, http.StatusOK, nil, "x") }},
		{name: "a write answered 400 is let through", assert: func() { expectHandlerAnswered(write, http.StatusBadRequest, nil, "x") }},
		{name: "a 403 is not let through", assert: func() { expectHandlerAnswered(read, http.StatusForbidden, refused, "x") }, fails: true},
		{name: "a 401 is not let through", assert: func() { expectHandlerAnswered(read, http.StatusUnauthorized, nil, "x") }, fails: true},
		{name: "a 500 is a failed handler", assert: func() { expectHandlerAnswered(read, http.StatusInternalServerError, nil, "x") }, fails: true},
		{name: "a write answered 2xx changed something", assert: func() { expectHandlerAnswered(write, http.StatusNoContent, nil, "x") }, fails: true},
		{name: "authorization's 403 is a refusal", assert: func() { expectAuthzRefusal(write, http.StatusForbidden, refused, "x") }},
		{name: "authentication's 403 is not authorization's", assert: func() { expectAuthzRefusal(write, http.StatusForbidden, notAdmitted, "x") }, fails: true},
		{name: "a 403 body that is not JSON is not authorization's", assert: func() { expectAuthzRefusal(write, http.StatusForbidden, []byte("no"), "x") }, fails: true},
		{name: "a 401 is not authorization's refusal", assert: func() { expectAuthzRefusal(write, http.StatusUnauthorized, refused, "x") }, fails: true},
		{name: "a handler's 404 is not a refusal", assert: func() { expectAuthzRefusal(write, http.StatusNotFound, refused, "x") }, fails: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			failures := InterceptGomegaFailures(tt.assert)
			if tt.fails && len(failures) == 0 {
				t.Fatal("the assertion passed; it must fail")
			}
			if !tt.fails && len(failures) > 0 {
				t.Fatalf("the assertion failed: %v", failures)
			}
		})
	}
}

func TestRefusalActions(t *testing.T) {
	const subject = "system:serviceaccount:nke-clients:nvke-viewer"
	logs := []byte(`{"msg":"refused request","action":"deleteCluster","subject":"system:serviceaccount:nke-clients:nvke-viewer","outcome":"deny"}
not json
{"msg":"refused request","action":"deleteCluster","subject":"system:serviceaccount:nke-clients:nvke-viewer","outcome":"deny"}
{"msg":"refused request","action":"createCluster","subject":"system:serviceaccount:nke-clients:nvke-norole","outcome":"deny"}
{"msg":"authorization would have refused this request","action":"updateCluster","subject":"system:serviceaccount:nke-clients:nvke-viewer","outcome":"deny"}
{"msg":"refused request","action":"createNodePool","subject":"system:serviceaccount:nke-clients:nvke-viewer","outcome":"deny"}
{"msg":"refused request","action":"updateNodePool","subject":"system:serviceaccount:nke-clients:nvke-viewer","outcome":"error"}
`)
	got := refusalActions(logs, authzRefusedLog, subject)
	want := []string{"createNodePool", "deleteCluster"}
	if !slices.Equal(got, want) {
		t.Fatalf("refusalActions = %v, want %v", got, want)
	}
}
