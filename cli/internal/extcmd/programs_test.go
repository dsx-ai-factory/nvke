// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package extcmd_test

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/internal/extcmd"
)

func TestToolsBuildTheirCommandLines(t *testing.T) {
	var commandLine string
	record := func(_ context.Context, name string, args ...string) (string, error) {
		commandLine = name + " " + strings.Join(args, " ")
		return "", nil
	}
	kubectl := extcmd.Kubectl{Run: record, Kubeconfig: "seed.kubeconfig"}
	helm := extcmd.Helm{Run: record, Kubeconfig: "seed.kubeconfig"}
	clusterctl := extcmd.Clusterctl{Run: record}
	kind := extcmd.Kind{Run: record}
	nerdctl := extcmd.ContainerRuntime{Run: record, Program: "nerdctl"}
	postgres := extcmd.Pod{Name: "postgres-0"}
	helper := extcmd.Pod{Name: "data", Container: "helper"}
	ctx := t.Context()
	// output adapts a method that also returns the output of the program.
	output := func(run func() (string, error)) func() error {
		return func() error { _, err := run(); return err }
	}

	for _, tc := range []struct {
		name string
		run  func() error
		want string
	}{
		{
			name: "kubectl server-side apply",
			run:  func() error { return kubectl.ApplyServerSide(ctx, "crds.yaml") },
			want: "kubectl --kubeconfig seed.kubeconfig apply --server-side --force-conflicts -f crds.yaml",
		},
		{
			name: "kubectl apply in a namespace",
			run:  func() error { return kubectl.In("spire").Apply(ctx, "nodeport.yaml") },
			want: "kubectl --kubeconfig seed.kubeconfig -n spire apply -f nodeport.yaml",
		},
		{
			name: "kubectl rollout status",
			run:  func() error { return kubectl.In("capi").RolloutStatus(ctx, "manager", 90*time.Second) },
			want: "kubectl --kubeconfig seed.kubeconfig -n capi rollout status deployment/manager --timeout 1m30s",
		},
		{
			name: "kubectl wait for a condition",
			run: func() error {
				return kubectl.In("cert-manager").WaitForCondition(ctx, "Available", time.Minute, "deployment/a", "deployment/b")
			},
			want: "kubectl --kubeconfig seed.kubeconfig -n cert-manager wait --for=condition=Available --timeout 1m0s deployment/a deployment/b",
		},
		{
			name: "kubectl raw get",
			run:  output(func() (string, error) { return kubectl.GetRaw(ctx, "/readyz") }),
			want: "kubectl --kubeconfig seed.kubeconfig get --raw /readyz",
		},
		{
			name: "kubectl get deployment",
			run:  func() error { return kubectl.In("capi").GetDeployment(ctx, "manager") },
			want: "kubectl --kubeconfig seed.kubeconfig -n capi get deployment manager",
		},
		{
			name: "kubectl list deployments with a label",
			run:  output(func() (string, error) { return kubectl.ListDeploymentsWithLabel(ctx, "app.kubernetes.io/name") }),
			want: "kubectl --kubeconfig seed.kubeconfig get deployments --all-namespaces -l app.kubernetes.io/name -o json",
		},
		{
			name: "kubectl list CRDs",
			run:  output(func() (string, error) { return kubectl.ListCRDs(ctx) }),
			want: "kubectl --kubeconfig seed.kubeconfig get crd -o json",
		},
		{
			name: "kubectl get secret",
			run:  output(func() (string, error) { return kubectl.In("nvke").GetSecret(ctx, "etcd-key") }),
			want: "kubectl --kubeconfig seed.kubeconfig -n nvke get secret etcd-key -o json",
		},
		{
			name: "kubectl get secret value",
			run:  output(func() (string, error) { return kubectl.In("nvke").GetSecretValue(ctx, "site-kubeconfig", "value") }),
			want: "kubectl --kubeconfig seed.kubeconfig -n nvke get secret site-kubeconfig -o jsonpath={.data.value}",
		},
		{
			name: "kubectl secret exists",
			run:  func() error { _, err := kubectl.In("nvke").SecretExists(ctx, "credentials"); return err },
			want: "kubectl --kubeconfig seed.kubeconfig -n nvke get secret credentials --ignore-not-found -o name",
		},
		{
			name: "kubectl list all resources",
			run:  output(func() (string, error) { return kubectl.ListAllResources(ctx) }),
			want: "kubectl --kubeconfig seed.kubeconfig get all,events -A -o wide",
		},
		{
			name: "kubectl describe all pods",
			run:  output(func() (string, error) { return kubectl.DescribeAllPods(ctx) }),
			want: "kubectl --kubeconfig seed.kubeconfig describe pods -A",
		},
		{
			name: "kubectl dump cluster info",
			run:  func() error { return kubectl.DumpClusterInfo(ctx, "diagnostics") },
			want: "kubectl --kubeconfig seed.kubeconfig cluster-info dump --all-namespaces --output-directory diagnostics",
		},
		{
			name: "kubectl exec in a pod",
			run:  output(func() (string, error) { return kubectl.In("db").Exec(ctx, postgres, "psql", "-c", "SELECT 1") }),
			want: "kubectl --kubeconfig seed.kubeconfig -n db exec postgres-0 -- psql -c SELECT 1",
		},
		{
			name: "kubectl exec in a container of a pod",
			run:  output(func() (string, error) { return kubectl.Exec(ctx, helper, "ls") }),
			want: "kubectl --kubeconfig seed.kubeconfig exec data -c helper -- ls",
		},
		{
			name: "kubectl copy from a pod",
			run:  func() error { return kubectl.In("db").CopyFromPod(ctx, postgres, "/tmp/db.dump", "db.dump") },
			want: "kubectl --kubeconfig seed.kubeconfig -n db cp postgres-0:/tmp/db.dump db.dump",
		},
		{
			name: "kubectl copy to a container of a pod",
			run:  func() error { return kubectl.CopyToPod(ctx, helper, "keys.json", "/data/keys.json") },
			want: "kubectl --kubeconfig seed.kubeconfig cp -c helper keys.json data:/data/keys.json",
		},
		{
			name: "helm command",
			run:  func() error { return helm.RunArgs(ctx, "upgrade", "--install", "spire") },
			want: "helm --kubeconfig seed.kubeconfig upgrade --install spire",
		},
		{
			name: "helm list",
			run:  output(func() (string, error) { return helm.ListAllNamespaces(ctx) }),
			want: "helm --kubeconfig seed.kubeconfig list -A",
		},
		{
			name: "clusterctl init",
			run:  func() error { return clusterctl.Init(ctx, "seed.kubeconfig", "v1.2.3") },
			want: "clusterctl init --kubeconfig seed.kubeconfig --core cluster-api:v1.2.3 --bootstrap kubeadm:v1.2.3 --control-plane kubeadm:v1.2.3 --wait-providers",
		},
		{
			name: "clusterctl move",
			run:  func() error { return clusterctl.Move(ctx, "seed.kubeconfig", "site.kubeconfig", "nvke") },
			want: "clusterctl move --kubeconfig seed.kubeconfig --to-kubeconfig site.kubeconfig --namespace nvke",
		},
		{
			name: "kind create cluster",
			run:  func() error { return kind.CreateCluster(ctx, extcmd.KindCluster{Name: "seed", Config: "kind.yaml"}) },
			want: "kind create cluster --name seed --config kind.yaml",
		},
		{
			name: "kind create cluster, retained, with a wait",
			run: func() error {
				return kind.CreateCluster(ctx, extcmd.KindCluster{Name: "seed", Config: "kind.yaml", Retain: true, Wait: time.Minute})
			},
			want: "kind create cluster --name seed --config kind.yaml --retain --wait 1m0s",
		},
		{
			name: "kind delete cluster",
			run:  func() error { return kind.DeleteCluster(ctx, "seed") },
			want: "kind delete cluster --name seed",
		},
		{
			name: "kind get clusters",
			run:  func() error { _, err := kind.Clusters(ctx); return err },
			want: "kind get clusters",
		},
		{
			name: "kind export kubeconfig",
			run:  func() error { return kind.ExportKubeconfig(ctx, "seed", "seed.kubeconfig") },
			want: "kind export kubeconfig --name seed --kubeconfig seed.kubeconfig",
		},
		{
			name: "kind load image archive",
			run:  func() error { return kind.LoadImageArchive(ctx, "seed", "image.tar") },
			want: "kind load image-archive image.tar --name seed",
		},
		{
			name: "container runtime command",
			run:  output(func() (string, error) { return nerdctl.RunArgs(ctx, "ps", "-a") }),
			want: "nerdctl ps -a",
		},
		{
			name: "inspect an image",
			run:  func() error { return nerdctl.InspectImage(ctx, "nvke:dev") },
			want: "nerdctl image inspect nvke:dev",
		},
		{
			name: "inspect the containerd record of an image",
			run:  output(func() (string, error) { return nerdctl.InspectNativeImage(ctx, "nvke:dev", "{{.Image.Target.Digest}}") }),
			want: "nerdctl image inspect --mode=native --format {{.Image.Target.Digest}} nvke:dev",
		},
		{
			name: "pull an image",
			run:  func() error { return nerdctl.Pull(ctx, "nvke:dev") },
			want: "nerdctl pull nvke:dev",
		},
		{
			name: "pull every platform of an image",
			run:  func() error { return nerdctl.PullAllPlatforms(ctx, "nvke:dev") },
			want: "nerdctl pull --all-platforms nvke:dev",
		},
		{
			name: "tag an image",
			run:  func() error { return nerdctl.Tag(ctx, "nvke@sha256:abc", "nvke:dev") },
			want: "nerdctl tag nvke@sha256:abc nvke:dev",
		},
		{
			name: "save images",
			run: func() error {
				return nerdctl.Save(ctx, extcmd.ImageArchive{Path: "images.tar", Images: []string{"nvke:dev", "nvke:pinned"}})
			},
			want: "nerdctl save -o images.tar nvke:dev nvke:pinned",
		},
		{
			name: "save every platform of an image",
			run: func() error {
				return nerdctl.Save(ctx, extcmd.ImageArchive{Path: "images.tar", Images: []string{"nvke:dev"}, AllPlatforms: true})
			},
			want: "nerdctl save --all-platforms -o images.tar nvke:dev",
		},
		{
			name: "run a command in a container",
			run:  func() error { return nerdctl.Exec(ctx, "seed-control-plane", "sh", "-c", "crictl pods") },
			want: "nerdctl exec seed-control-plane sh -c crictl pods",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, tc.run())
			require.Equal(t, tc.want, commandLine)
		})
	}
}

func TestFailedProgramReturnsItsCommandLineOutputAndCause(t *testing.T) {
	fail := func(context.Context, string, ...string) (string, error) {
		return "error: the server is not ready\n", exec.ErrNotFound
	}

	err := extcmd.Kubectl{Run: fail, Kubeconfig: "seed.kubeconfig"}.In("nvke").Apply(t.Context(), "nodeport.yaml")

	require.EqualError(t, err,
		"kubectl --kubeconfig seed.kubeconfig -n nvke apply -f nodeport.yaml: "+exec.ErrNotFound.Error()+"\nerror: the server is not ready")
	require.ErrorIs(t, err, exec.ErrNotFound)
	require.Equal(t, "error: the server is not ready\n", extcmd.OutputOf(err))
	require.Empty(t, extcmd.OutputOf(errors.New("not a program")))
}

func answer(out string, err error) extcmd.RunFunc {
	return func(context.Context, string, ...string) (string, error) { return out, err }
}

func TestKindClusters(t *testing.T) {
	failed := errors.New("exit status 1")
	for _, tc := range []struct {
		name    string
		out     string
		err     error
		want    []string
		wantErr string
	}{
		{name: "one name on each line", out: "seed\nsite\n", want: []string{"seed", "site"}},
		// kind writes its notices to stderr, and the runner returns stdout and stderr together.
		{name: "notice before the names", out: "using nerdctl due to KIND_EXPERIMENTAL_PROVIDER\nseed\n", want: []string{"seed"}},
		{name: "no cluster", out: "No kind clusters found.\n"},
		{name: "no cluster and a failed exit", out: "No kind clusters found.\n", err: failed},
		{name: "failure", out: "cannot reach containerd\n", err: failed, wantErr: "cannot reach containerd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clusters, err := extcmd.Kind{Run: answer(tc.out, tc.err)}.Clusters(t.Context())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, clusters)
		})
	}
}

func TestSecretExists(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  string
		want bool
	}{
		{name: "kubectl names the secret", out: "secret/credentials\n", want: true},
		{name: "kubectl prints nothing", out: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			present, err := extcmd.Kubectl{Run: answer(tc.out, nil)}.SecretExists(t.Context(), "credentials")
			require.NoError(t, err)
			require.Equal(t, tc.want, present)
		})
	}
}
