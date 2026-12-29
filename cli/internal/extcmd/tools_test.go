// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package extcmd_test

import (
	"context"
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
	ctx := t.Context()

	for _, tc := range []struct {
		name string
		run  func() (string, error)
		want string
	}{
		{
			name: "container runtime command",
			run:  func() (string, error) { return nerdctl.Command(ctx, "ps", "-a") },
			want: "nerdctl ps -a",
		},
		{
			name: "inspect an image",
			run:  func() (string, error) { return nerdctl.InspectImage(ctx, "nvke:dev") },
			want: "nerdctl image inspect nvke:dev",
		},
		{
			name: "inspect the containerd record of an image",
			run:  func() (string, error) { return nerdctl.InspectNativeImage(ctx, "nvke:dev", "{{.Image.Target.Digest}}") },
			want: "nerdctl image inspect --mode=native --format {{.Image.Target.Digest}} nvke:dev",
		},
		{
			name: "pull an image",
			run:  func() (string, error) { return nerdctl.Pull(ctx, "nvke:dev") },
			want: "nerdctl pull nvke:dev",
		},
		{
			name: "pull every platform of an image",
			run:  func() (string, error) { return nerdctl.PullAllPlatforms(ctx, "nvke:dev") },
			want: "nerdctl pull --all-platforms nvke:dev",
		},
		{
			name: "tag an image",
			run:  func() (string, error) { return nerdctl.Tag(ctx, "nvke@sha256:abc", "nvke:dev") },
			want: "nerdctl tag nvke@sha256:abc nvke:dev",
		},
		{
			name: "save images",
			run: func() (string, error) {
				return nerdctl.Save(ctx, extcmd.ImageArchive{Path: "images.tar", Images: []string{"nvke:dev", "nvke:pinned"}})
			},
			want: "nerdctl save -o images.tar nvke:dev nvke:pinned",
		},
		{
			name: "save every platform of an image",
			run: func() (string, error) {
				return nerdctl.Save(ctx, extcmd.ImageArchive{Path: "images.tar", Images: []string{"nvke:dev"}, AllPlatforms: true})
			},
			want: "nerdctl save --all-platforms -o images.tar nvke:dev",
		},
		{
			name: "run a command in a container",
			run:  func() (string, error) { return nerdctl.Exec(ctx, "seed-control-plane", "sh", "-c", "crictl pods") },
			want: "nerdctl exec seed-control-plane sh -c crictl pods",
		},
		{
			name: "kubectl command",
			run:  func() (string, error) { return kubectl.Command(ctx, "get", "pods") },
			want: "kubectl --kubeconfig seed.kubeconfig get pods",
		},
		{
			name: "kubectl server-side apply",
			run:  func() (string, error) { return kubectl.ApplyServerSide(ctx, "crds.yaml") },
			want: "kubectl --kubeconfig seed.kubeconfig apply --server-side --force-conflicts -f crds.yaml",
		},
		{
			name: "kubectl apply in a namespace",
			run:  func() (string, error) { return kubectl.Apply(ctx, "spire", "nodeport.yaml") },
			want: "kubectl --kubeconfig seed.kubeconfig -n spire apply -f nodeport.yaml",
		},
		{
			name: "kubectl rollout status",
			run:  func() (string, error) { return kubectl.RolloutStatus(ctx, "capi", "manager", 90*time.Second) },
			want: "kubectl --kubeconfig seed.kubeconfig -n capi rollout status deployment/manager --timeout 1m30s",
		},
		{
			name: "kubectl raw get",
			run:  func() (string, error) { return kubectl.GetRaw(ctx, "/readyz") },
			want: "kubectl --kubeconfig seed.kubeconfig get --raw /readyz",
		},
		{
			name: "helm command",
			run:  func() (string, error) { return helm.Command(ctx, "upgrade", "--install", "spire") },
			want: "helm --kubeconfig seed.kubeconfig upgrade --install spire",
		},
		{
			name: "helm list",
			run:  func() (string, error) { return helm.ListAllNamespaces(ctx) },
			want: "helm --kubeconfig seed.kubeconfig list -A",
		},
		{
			name: "clusterctl init",
			run:  func() (string, error) { return clusterctl.Init(ctx, "seed.kubeconfig", "v1.2.3") },
			want: "clusterctl init --kubeconfig seed.kubeconfig --core cluster-api:v1.2.3 --bootstrap kubeadm:v1.2.3 --control-plane kubeadm:v1.2.3 --wait-providers",
		},
		{
			name: "clusterctl move",
			run:  func() (string, error) { return clusterctl.Move(ctx, "seed.kubeconfig", "site.kubeconfig", "nvke") },
			want: "clusterctl move --kubeconfig seed.kubeconfig --to-kubeconfig site.kubeconfig --namespace nvke",
		},
		{
			name: "kind create with every option",
			run: func() (string, error) {
				return kind.CreateCluster(ctx, extcmd.KindCluster{Name: "seed", Config: "kind.yaml", Retain: true, Wait: time.Minute})
			},
			want: "kind create cluster --name seed --config kind.yaml --retain --wait 1m0s",
		},
		{
			name: "kind create with no option",
			run: func() (string, error) {
				return kind.CreateCluster(ctx, extcmd.KindCluster{Name: "seed", Config: "kind.yaml"})
			},
			want: "kind create cluster --name seed --config kind.yaml",
		},
		{
			name: "kind delete",
			run:  func() (string, error) { return kind.DeleteCluster(ctx, "seed") },
			want: "kind delete cluster --name seed",
		},
		{
			name: "kind clusters",
			run:  func() (string, error) { return kind.Clusters(ctx) },
			want: "kind get clusters",
		},
		{
			name: "kind export kubeconfig",
			run:  func() (string, error) { return kind.ExportKubeconfig(ctx, "seed", "seed.kubeconfig") },
			want: "kind export kubeconfig --name seed --kubeconfig seed.kubeconfig",
		},
		{
			name: "kind load image archive",
			run:  func() (string, error) { return kind.LoadImageArchive(ctx, "seed", "image.tar") },
			want: "kind load image-archive image.tar --name seed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.run()
			require.NoError(t, err)
			require.Equal(t, tc.want, commandLine)
		})
	}
}

func TestRunOnHostReturnsOutputOfAFailedProgram(t *testing.T) {
	out, err := extcmd.RunOnHost(t.Context(), "sh", "-c", "echo failed; exit 2")
	require.Error(t, err)
	require.Equal(t, "failed\n", out)
}
