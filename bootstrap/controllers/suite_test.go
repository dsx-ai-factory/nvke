// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/dsx-ai-factory/cluster-api-provider-nico/pkg/test/fixture"
	bootstrapv1 "github.com/dsx-ai-factory/nvke/bootstrap/api/v1alpha1"
	// +kubebuilder:scaffold:imports
)

const (
	testNamespace = "default"
	testConfig    = "config-1"
	timeout       = 15 * time.Second
	pollInterval  = 100 * time.Millisecond
)

func TestControllers(t *testing.T) {
	t.Setenv("USE_EXISTING_CLUSTER", "false")
	RegisterFailHandler(Fail)
	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))
})

func newScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	Expect(corev1.AddToScheme(scheme)).To(Succeed())
	Expect(clusterv1.AddToScheme(scheme)).To(Succeed())
	Expect(bootstrapv1.AddToScheme(scheme)).To(Succeed())
	// +kubebuilder:scaffold:scheme
	return scheme
}

func newEnvironment(*fixture.Case) *envtest.Environment {
	return &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
}

func controllerCaseSet(description, dirPrefix string, defineSteps func(*fixture.Case, fixture.CaseSet)) fixture.CaseSet {
	completed := make(map[*fixture.Case]chan struct{})
	return fixture.CaseSet{
		Description:          description,
		DirPrefix:            dirPrefix,
		MaskExpectedMetadata: true,
		SchemeFn:             newScheme,
		EnvironmentFn:        newEnvironment,
		CompareObjects: func() []client.ObjectList {
			return []client.ObjectList{&bootstrapv1.NVKEConfigList{}}
		},
		Setup: func(ctx SpecContext, tc *fixture.Case, _ fixture.CaseSet) {
			tc.Client = client.WithFieldOwner(tc.Client, "bootstrap-envtest")
			Expect(tc.CreateObjects(ctx)).To(Succeed())
			setupWithManager(ctx, tc, completed[tc])
		},
		DefineSteps: func(tc *fixture.Case, set fixture.CaseSet) {
			done := make(chan struct{}, 1)
			completed[tc] = done
			defineSteps(tc, set)
			It("waits for reconciliation to complete", func(ctx SpecContext) {
				waitCtx, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()
				select {
				case <-done:
				case <-waitCtx.Done():
					Fail("waiting for reconciliation: " + waitCtx.Err().Error())
				}
			})
		},
	}
}

func setupWithManager(ctx SpecContext, tc *fixture.Case, completed chan struct{}) {
	mgr, err := ctrl.NewManager(tc.Config, ctrl.Options{
		Scheme:     tc.Scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: new(true)},
	})
	Expect(err).NotTo(HaveOccurred())
	reconciler := &NVKEConfigReconciler{Client: mgr.GetClient()}
	wrap := func(next reconcile.Reconciler) reconcile.Reconciler {
		return reconcile.Func(func(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
			select {
			case <-completed:
			default:
			}

			result, err := next.Reconcile(ctx, req)

			select {
			case completed <- struct{}{}:
			default:
			}
			return result, err
		})
	}
	Expect(reconciler.SetupWithManager(mgr, wrap)).To(Succeed())
	tc.StartManager(ctx, mgr)
}
