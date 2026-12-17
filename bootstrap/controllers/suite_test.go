// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"encoding/base64"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	bootstrapv1 "github.com/dsx-ai-factory/nvke/bootstrap/api/v1alpha1"
	providerconfig "github.com/dsx-ai-factory/nvke/bootstrap/internal/config"
	"github.com/dsx-ai-factory/nvke/tools/pkg/test/fixture"
	// +kubebuilder:scaffold:imports
)

const (
	testNamespace       = "default"
	testConfig          = "nvkeconfig-1"
	timeout             = 15 * time.Second
	pollInterval        = 100 * time.Millisecond
	userdataGoldenFile  = "expected_userdata.yaml"
	userdataPlaceholder = "<decoded in expected_userdata.yaml>"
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

func capiCRDPath() string {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/cluster-api").Output()
	Expect(err).NotTo(HaveOccurred(), "resolve the Cluster API module directory")
	return filepath.Join(strings.TrimSpace(string(out)), "config", "crd", "bases")
}

func newEnvironment(*fixture.Case) *envtest.Environment {
	return &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "config", "crd", "bases"), capiCRDPath()},
		ErrorIfCRDPathMissing: true,
	}
}

func maskBootstrapSecretValue(object *unstructured.Unstructured) error {
	secretType, _, err := unstructured.NestedString(object.Object, "type")
	if err != nil || secretType != string(clusterv1.ClusterSecretType) {
		return err
	}
	data, found, err := unstructured.NestedStringMap(object.Object, "data")
	if err != nil || !found {
		return err
	}
	if data["format"] != base64.StdEncoding.EncodeToString([]byte(bootstrapv1.CloudConfigFormat)) || data["value"] == "" {
		return nil
	}
	return unstructured.SetNestedField(object.Object, userdataPlaceholder, "data", "value")
}

func controllerCaseSet(description, dirPrefix string, defineSteps func(*fixture.Case, fixture.CaseSet)) fixture.CaseSet {
	reconcileLocks := make(map[*fixture.Case]*sync.RWMutex)
	return fixture.CaseSet{
		Description:          description,
		DirPrefix:            dirPrefix,
		MaskExpectedMetadata: true,
		MaskObjectFn:         maskBootstrapSecretValue,
		SchemeFn:             newScheme,
		EnvironmentFn:        newEnvironment,
		CompareObjects: func() []client.ObjectList {
			return []client.ObjectList{&bootstrapv1.NVKEConfigList{}, &corev1.SecretList{}}
		},
		Setup: func(ctx SpecContext, tc *fixture.Case, _ fixture.CaseSet) {
			tc.Client = client.WithFieldOwner(tc.Client, "bootstrap-envtest")
			Expect(tc.CreateObjects(ctx)).To(Succeed())
			Expect(wireOwnerReferences(ctx, tc.Client, tc.Scheme)).To(Succeed())

			lock := new(sync.RWMutex)
			reconcileLocks[tc] = lock
			setupWithManager(ctx, tc, lock)
		},
		DefineSteps: func(tc *fixture.Case, set fixture.CaseSet) {
			defineSteps(tc, set)
			It("waits for reconciliation to complete", func(ctx SpecContext) {
				reconcileLocks[tc].Lock()

				expectedUserDataPath := filepath.Join(filepath.Dir(tc.ExpectedFilepath), userdataGoldenFile)
				_, goldenErr := os.Stat(expectedUserDataPath)
				secretErr := tc.Client.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: testConfig}, &corev1.Secret{})
				if goldenErr == nil || secretErr == nil {
					tc.AddGolden(userdataGoldenFile, func(ctx context.Context) (string, error) {
						var secret corev1.Secret
						if err := tc.Client.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: testConfig}, &secret); err != nil {
							return "", err
						}
						return string(secret.Data["value"]), nil
					})
				}
			})
		},
	}
}

func setupWithManager(ctx SpecContext, tc *fixture.Case, lock *sync.RWMutex) {
	mgr, err := ctrl.NewManager(tc.Config, ctrl.Options{
		Scheme:     tc.Scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: new(true)},
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: []client.Object{&corev1.Secret{}},
			},
		},
	})
	Expect(err).NotTo(HaveOccurred())

	cfg := providerconfig.Default()
	if input, ok := tc.Input("input_provider_flags.txt"); ok {
		fs := flag.NewFlagSet("manager", flag.ContinueOnError)
		cfg.BindFlags(fs)
		Expect(fs.Parse(strings.Fields(input))).To(Succeed())
		Expect(cfg.Finalize()).To(Succeed())
	}

	reconciler := &NVKEConfigReconciler{
		Client: mgr.GetClient(),
		Config: cfg,
	}
	wrap := func(next reconcile.Reconciler) reconcile.Reconciler {
		return reconcile.Func(func(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
			if !lock.TryRLock() {
				<-ctx.Done()
				return ctrl.Result{}, ctx.Err()
			}
			defer lock.RUnlock()

			return next.Reconcile(ctx, req)
		})
	}
	Expect(reconciler.SetupWithManager(mgr, wrap)).To(Succeed())
	tc.StartManager(ctx, mgr)
}

func wireOwnerReferences(ctx context.Context, c client.Client, scheme *runtime.Scheme) error {
	for _, list := range []client.ObjectList{
		&bootstrapv1.NVKEConfigList{},
		&clusterv1.MachineList{},
	} {
		if err := c.List(ctx, list); err != nil {
			return fmt.Errorf("list %T: %w", list, err)
		}

		objects, err := extractItems(list, scheme)
		if err != nil {
			return err
		}

		for _, object := range objects {
			owners := object.GetOwnerReferences()
			if len(owners) == 0 {
				continue
			}

			changed := false
			for i := range owners {
				uid, err := resolveOwnerUID(ctx, c, scheme, object.GetNamespace(), owners[i])
				if err != nil {
					return err
				}
				if owners[i].UID != uid {
					owners[i].UID = uid
					changed = true
				}
			}
			if !changed {
				continue
			}

			object.SetOwnerReferences(owners)
			if err := c.Update(ctx, object); err != nil {
				return fmt.Errorf("wire owner references on %s: %w", client.ObjectKeyFromObject(object), err)
			}
		}
	}
	return nil
}

func extractItems(list client.ObjectList, scheme *runtime.Scheme) ([]client.Object, error) {
	switch typed := list.(type) {
	case *bootstrapv1.NVKEConfigList:
		return toObjects(typed.Items), nil
	case *clusterv1.MachineList:
		return toObjects(typed.Items), nil
	default:
		return nil, fmt.Errorf("unsupported list %T for scheme %v", list, scheme.Name())
	}
}

func toObjects[T any, PT interface {
	*T
	client.Object
}](items []T) []client.Object {
	objects := make([]client.Object, 0, len(items))
	for i := range items {
		objects = append(objects, PT(&items[i]))
	}
	return objects
}

func resolveOwnerUID(ctx context.Context, c client.Client, scheme *runtime.Scheme, namespace string, owner metav1.OwnerReference) (types.UID, error) {
	gv, err := schema.ParseGroupVersion(owner.APIVersion)
	if err != nil {
		return "", fmt.Errorf("parse owner apiVersion %q: %w", owner.APIVersion, err)
	}

	object, err := scheme.New(gv.WithKind(owner.Kind))
	if err != nil {
		return "", fmt.Errorf("owner kind %s is not in the scheme: %w", owner.Kind, err)
	}

	typed, ok := object.(client.Object)
	if !ok {
		return "", fmt.Errorf("owner kind %s is not a Kubernetes object", owner.Kind)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: owner.Name}, typed); err != nil {
		return "", fmt.Errorf("read owner %s/%s: %w", owner.Kind, owner.Name, err)
	}
	return typed.GetUID(), nil
}
