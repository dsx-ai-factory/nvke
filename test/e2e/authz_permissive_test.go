// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/controller"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/kube"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/nvke"
)

// Permissive authorization serves every request, so the counter and the log
// are the only evidence of what it would have refused.
//
// The spec puts the deployment into permissive authorization itself and puts
// it back afterwards, so it runs in the same lane as the enforcing specs.
// Authentication stays enforcing throughout. Ordered, because the flip is
// container-wide setup.
var _ = Describe("NVKE API authorization in permissive mode", Ordered, Label("authz-permissive"), func() {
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

		runtimeClient, err := kube.RuntimeClient(restConfig)
		Expect(err).NotTo(HaveOccurred(), "build a controller-runtime client")

		rolloutCtx, rolloutCancel := context.WithTimeout(ctx, permissiveRolloutTimeout)
		defer rolloutCancel()
		previous, written, err := nvke.SetControllerSettings(rolloutCtx, runtimeClient, map[string]any{nvke.AuthzPermissiveKey: true})
		// Registered before the error check: a restart that fails after the
		// ConfigMap write still leaves the deployment permissive.
		if written {
			DeferCleanup(func(ctx SpecContext) {
				restoreCtx, restoreCancel := context.WithTimeout(ctx, permissiveRolloutTimeout)
				defer restoreCancel()

				_, _, restoreErr := nvke.SetControllerSettings(restoreCtx, runtimeClient, previous)
				Expect(restoreErr).NotTo(HaveOccurred(), "restore %v", previous)

				// The enforcing authz specs skip themselves while the deployment
				// is permissive, so a restore that failed quietly would leave
				// the rest of the pass green without running them.
				mode, modeErr := detectEnforcement(restoreCtx, clientset, nvke.APIAuthzSection)
				Expect(modeErr).NotTo(HaveOccurred(), "re-read the authorization mode after restoring it")
				Expect(mode).NotTo(Equal(enforcementPermissive),
					"the deployment was left with permissive authorization; every enforcing authz spec after this one would skip")
			})
		}
		Expect(err).NotTo(HaveOccurred(), "put Deployment %s/%s into permissive authorization",
			controller.Namespace(), controller.Deployment())

		forwarder = authnForwarder(restConfig)
		metrics = controllerMetricsForwarder(ctx, restConfig)
	})

	It("serves every operation for a caller with no role, and counts and logs each as deny", func(ctx SpecContext) {
		norole := authzSource(clientset, authzNoRoleServiceAccount, audience)
		start := time.Now()
		before, err := authzDenyCounts(ctx, metrics, operations)
		Expect(err).NotTo(HaveOccurred(), "read %s", authzDecisionsMetricName)

		for _, op := range operations {
			status, body := authzCall(ctx, forwarder, norole, op)
			expectHandlerAnswered(op, status, body, norole.Identity())
		}

		expectDenyDeltas(ctx, metrics, operations, before, operations)
		expectRefusalLogs(ctx, clientset, start, authzWouldRefuseLog, authzSubject(authzNoRoleServiceAccount), operations)
	})

	It("reports permissive mode in nvke_authz_enabled", func(ctx SpecContext) {
		Expect(controllerMetric(ctx, metrics, authzEnabledMetricName, `mode="permissive"`)).To(Equal(1),
			"%s{mode=\"permissive\"} must be 1 while authorization is permissive", authzEnabledMetricName)
	})
})
