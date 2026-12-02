// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imageprovenance

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	nicov1 "github.com/dsx-ai-factory/cluster-api-provider-nico/api/v1alpha1"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	internalv1 "github.com/dsx-ai-factory/nvke/controller/k8s-apis/v1"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/nico"
	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// TestDemo holds controller/hack/image-verification-demo's scenarios. Each provisions a
// node through the real CreateMachine and verifier with verification enabled; only nvkr
// is a stand-in.
func TestDemo(t *testing.T) {
	arm64SHA := strings.Repeat("ef", 32)
	scenarios := []struct {
		name         string
		script       string
		untrusted    bool
		wantRefusal  string
		wantProvided bool
	}{
		{
			name:         "a conforming image is provisioned",
			script:       renderedScript(testImager, testSHA),
			wantProvided: true,
		},
		{
			name:        "a tampered image is refused at provisioning",
			script:      renderedScript(testImager, strings.Repeat("01", 32)),
			wantRefusal: "is not the signed digest of any disk in release",
		},
		{
			name:        "an incompatible image is refused at provisioning",
			script:      renderedScript(testImager, arm64SHA),
			wantRefusal: "built for linux/arm64",
		},
		{
			name:        "an image whose release has an untrusted signer is refused at provisioning",
			script:      renderedScript(testImager, testSHA),
			untrusted:   true,
			wantRefusal: "NVKR-E-UNTRUSTED-SIGNER",
		},
		{
			name:        "an image whose script NVKE cannot bind is refused at provisioning",
			script:      "#!ipxe\nset boot-loader " + testImager + "\nchain ${boot-loader} image_url=" + testDisk + "\n",
			wantRefusal: "iPXE script",
		},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			stdout, stderr, exit := authenticityFixture(t), "", 0
			if sc.untrusted {
				stdout, stderr, exit = "", "nvkr: [NVKR-E-UNTRUSTED-SIGNER] no trusted signer matched", 24
			}
			binary, dir := fakeNVKR(t, stdout, stderr, exit, false)
			verifier := newTestVerifier(t, newTestCommand(t, binary, dir))

			k8sClient, deps := demoCluster(t, sc.script, verifier)
			// Temporal retries CreateMachine until the release's authentication,
			// which runs in the background, has an answer.
			var err error
			require.Eventually(t, func() bool {
				err = nico.New().CreateMachine(context.Background(), deps, demoNode(), demoNodeSet(), demoNodePool(), demoClusterRecord())
				return !errors.Is(err, errAuthenticating)
			}, 10*time.Second, 10*time.Millisecond)

			nicoMachines := &nicov1.NicoMachineList{}
			require.NoError(t, k8sClient.List(context.Background(), nicoMachines))
			machines := &clusterv1.MachineList{}
			require.NoError(t, k8sClient.List(context.Background(), machines))
			secrets := &corev1.SecretList{}
			require.NoError(t, k8sClient.List(context.Background(), secrets))

			if sc.wantProvided {
				require.NoError(t, err)
				require.Len(t, nicoMachines.Items, 1)
				t.Logf("provisioned: NicoMachine %s", nicoMachines.Items[0].Name)
				return
			}
			require.ErrorIs(t, err, shared.ErrImageRejected)
			assert.Contains(t, err.Error(), sc.wantRefusal)
			assert.Empty(t, nicoMachines.Items, "no NicoMachine for a refused image")
			assert.Empty(t, machines.Items, "no Machine for a refused image")
			assert.Empty(t, secrets.Items, "no bootstrap Secret for a refused image")
			t.Logf("refused: %v", err)
		})
	}
}

const demoRelease = "demo-release"

// demoCluster holds a NodePoolRelease and its MachineImage, and returns the
// CreateMachine dependencies with verification enabled.
func demoCluster(t *testing.T, script string, verifier *Verifier) (ctrlclient.Client, shared.MachineCreateDeps) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, clusterv1.AddToScheme(scheme))
	require.NoError(t, nicov1.AddToScheme(scheme))
	require.NoError(t, internalv1.AddToScheme(scheme))

	image := testImage(testRelease, script)
	image.Name = demoRelease + "-image"
	image.Spec.OperatingSystem = internalv1.OperatingSystem{Family: "ubuntu", Version: "24.04"}
	image.Spec.BuildDate = "2026-11-24"
	release := &internalv1.NodePoolRelease{
		ObjectMeta: metav1.ObjectMeta{Name: demoRelease, Annotations: map[string]string{
			internalv1.MachineInitKubernetesVersionAnnotation:         "",
			internalv1.MachineInitKubernetesVersionInjectedAnnotation: "true",
		}},
		Spec: internalv1.NodePoolReleaseSpec{
			MachineImageRef: internalv1.MachineImageReference{Name: internalv1.ResourceName(image.Name)},
			MachineInit:     internalv1.MachineInit{UserDataTemplate: "#cloud-config\n"},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(image, release).Build()

	deps := shared.MachineCreateDeps{
		K8sClient:        k8sClient,
		FieldManagerName: "nvke-controller",
		Namespace:        constants.LegacyManagementNamespace,
		Config: config.Config{
			DgxcTenantUser:           "example-user",
			DgxcTenantPassword:       "REDACTED",
			NodeAgent:                config.NodeAgentConfig{Port: "15005"},
			ImageVerificationEnabled: true,
		},
		NodeAgentBootstrapFiles: func(db.Node) ([]db.CloudInitFile, error) { return nil, nil },
		GetTrustDomainBundle: func(context.Context, config.Config) (string, string, error) {
			return "example.com", "trust-bundle", nil
		},
		SeedControlPlaneInstanceType: func(_ context.Context, _ db.Node, nodePool db.NodePool) (db.NodePool, error) {
			return nodePool, nil
		},
		ImageVerifier: verifier,
	}
	return k8sClient, deps
}

func demoNode() db.Node { return db.Node{Name: "worker-0", Nico: &db.NicoNodeProvider{}} }

func demoNodeSet() db.NodeSet {
	nodeSet := db.NodeSet{KubernetesVersion: "1.32.1"}
	nodeSet.SetNico(db.NicoNodePoolProvider{Release: demoRelease, DiskSelectionStrategy: db.DiskSelectionStrategySmallest})
	return nodeSet
}

func demoNodePool() db.NodePool {
	nodePool := db.NodePool{}
	nodePool.SetNico(db.NicoNodePoolProvider{
		InstanceTypeID: uuid.MustParse("73000000-0000-0000-0000-000000000001"),
		VpcPrefixIDs:   []uuid.UUID{uuid.MustParse("73000000-0000-0000-0000-000000000002")},
	})
	return nodePool
}

func demoClusterRecord() db.Cluster {
	cluster := db.Cluster{Name: "demo-cluster", CniPlugin: db.CNICalico}
	cluster.SetNicoProvider(db.NicoClusterProvider{VpcID: uuid.MustParse("73000000-0000-0000-0000-000000000003")})
	return cluster
}
