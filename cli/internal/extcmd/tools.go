// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package extcmd

import (
	"context"
	"time"
)

// RunFunc runs a program with arguments and returns its stdout and stderr, also on failure.
// A package passes its command runner here, so its tests replace the programs below.
type RunFunc func(ctx context.Context, name string, args ...string) (string, error)

// RunOnHost is the RunFunc that runs the program on this host.
func RunOnHost(ctx context.Context, name string, args ...string) (string, error) {
	return New(name, args...).CombinedOutput(ctx)
}

// Kubectl runs kubectl against the cluster of Kubeconfig.
type Kubectl struct {
	Run        RunFunc
	Kubeconfig string
}

// Command runs kubectl with args.
func (k Kubectl) Command(ctx context.Context, args ...string) (string, error) {
	return k.Run(ctx, "kubectl", append([]string{"--kubeconfig", k.Kubeconfig}, args...)...)
}

// ApplyServerSide applies the manifests at path with server-side apply and takes over conflicting fields.
func (k Kubectl) ApplyServerSide(ctx context.Context, path string) (string, error) {
	return k.Command(ctx, "apply", "--server-side", "--force-conflicts", "-f", path)
}

// Apply applies the manifests at path in namespace.
func (k Kubectl) Apply(ctx context.Context, namespace, path string) (string, error) {
	return k.Command(ctx, "-n", namespace, "apply", "-f", path)
}

// RolloutStatus waits for the rollout of deployment to finish.
func (k Kubectl) RolloutStatus(ctx context.Context, namespace, deployment string, timeout time.Duration) (string, error) {
	return k.Command(ctx, "-n", namespace, "rollout", "status", "deployment/"+deployment, "--timeout", timeout.String())
}

// GetRaw returns the response of the API server for path.
func (k Kubectl) GetRaw(ctx context.Context, path string) (string, error) {
	return k.Command(ctx, "get", "--raw", path)
}

// Helm runs helm against the cluster of Kubeconfig.
type Helm struct {
	Run        RunFunc
	Kubeconfig string
}

// Command runs helm with args.
func (h Helm) Command(ctx context.Context, args ...string) (string, error) {
	return h.Run(ctx, "helm", append([]string{"--kubeconfig", h.Kubeconfig}, args...)...)
}

// ListAllNamespaces lists the releases of every namespace.
func (h Helm) ListAllNamespaces(ctx context.Context) (string, error) {
	return h.Command(ctx, "list", "-A")
}

// Clusterctl runs clusterctl.
type Clusterctl struct {
	Run RunFunc
}

// Init installs Cluster API core and the kubeadm providers at version and waits for them.
func (c Clusterctl) Init(ctx context.Context, kubeconfig, version string) (string, error) {
	return c.Run(ctx, "clusterctl", "init",
		"--kubeconfig", kubeconfig,
		"--core", "cluster-api:"+version,
		"--bootstrap", "kubeadm:"+version,
		"--control-plane", "kubeadm:"+version,
		"--wait-providers")
}

// Move moves the Cluster API objects of namespace from one cluster to another.
func (c Clusterctl) Move(ctx context.Context, fromKubeconfig, toKubeconfig, namespace string) (string, error) {
	return c.Run(ctx, "clusterctl", "move", "--kubeconfig", fromKubeconfig, "--to-kubeconfig", toKubeconfig, "--namespace", namespace)
}

// Kind runs kind.
type Kind struct {
	Run RunFunc
}

// KindCluster is the input of Kind.CreateCluster.
type KindCluster struct {
	Name   string
	Config string // Path of the kind cluster configuration.
	// Retain keeps the node container of a failed create, with its logs.
	Retain bool
	// Wait is how long kind waits for the control plane. Zero does not wait.
	Wait time.Duration
}

// CreateCluster creates a cluster.
func (k Kind) CreateCluster(ctx context.Context, cluster KindCluster) (string, error) {
	args := []string{"create", "cluster", "--name", cluster.Name, "--config", cluster.Config}
	if cluster.Retain {
		args = append(args, "--retain")
	}
	if cluster.Wait > 0 {
		args = append(args, "--wait", cluster.Wait.String())
	}
	return k.Run(ctx, "kind", args...)
}

// DeleteCluster deletes the cluster name.
func (k Kind) DeleteCluster(ctx context.Context, name string) (string, error) {
	return k.Run(ctx, "kind", "delete", "cluster", "--name", name)
}

// Clusters lists the cluster names, one per line.
func (k Kind) Clusters(ctx context.Context) (string, error) {
	return k.Run(ctx, "kind", "get", "clusters")
}

// ExportKubeconfig writes the kubeconfig of the cluster name to path.
func (k Kind) ExportKubeconfig(ctx context.Context, name, path string) (string, error) {
	return k.Run(ctx, "kind", "export", "kubeconfig", "--name", name, "--kubeconfig", path)
}

// LoadImageArchive loads the image archive at path into the nodes of the cluster name.
func (k Kind) LoadImageArchive(ctx context.Context, name, path string) (string, error) {
	return k.Run(ctx, "kind", "load", "image-archive", path, "--name", name)
}

// ContainerRuntime runs the container runtime command line Program, such as nerdctl.
type ContainerRuntime struct {
	Run     RunFunc
	Program string
}

// Command runs the container runtime with args.
func (r ContainerRuntime) Command(ctx context.Context, args ...string) (string, error) {
	return r.Run(ctx, r.Program, args...)
}

// InspectImage describes image as it is in the local image store. It fails when the image is not there.
func (r ContainerRuntime) InspectImage(ctx context.Context, image string) (string, error) {
	return r.Command(ctx, "image", "inspect", image)
}

// InspectNativeImage prints the containerd record of image through the Go template format.
func (r ContainerRuntime) InspectNativeImage(ctx context.Context, image, format string) (string, error) {
	return r.Command(ctx, "image", "inspect", "--mode=native", "--format", format, image)
}

// Pull pulls image for the platform of this host.
func (r ContainerRuntime) Pull(ctx context.Context, image string) (string, error) {
	return r.Command(ctx, "pull", image)
}

// PullAllPlatforms pulls every platform of image.
func (r ContainerRuntime) PullAllPlatforms(ctx context.Context, image string) (string, error) {
	return r.Command(ctx, "pull", "--all-platforms", image)
}

// Tag names the image source as target.
func (r ContainerRuntime) Tag(ctx context.Context, source, target string) (string, error) {
	return r.Command(ctx, "tag", source, target)
}

// ImageArchive is the input of ContainerRuntime.Save.
type ImageArchive struct {
	Path   string
	Images []string
	// AllPlatforms saves every platform of the images, not only the platform of this host.
	AllPlatforms bool
}

// Save writes the images of archive to its path.
func (r ContainerRuntime) Save(ctx context.Context, archive ImageArchive) (string, error) {
	args := []string{"save"}
	if archive.AllPlatforms {
		args = append(args, "--all-platforms")
	}
	args = append(args, "-o", archive.Path)
	return r.Command(ctx, append(args, archive.Images...)...)
}

// Exec runs command in container.
func (r ContainerRuntime) Exec(ctx context.Context, container string, command ...string) (string, error) {
	return r.Command(ctx, append([]string{"exec", container}, command...)...)
}
