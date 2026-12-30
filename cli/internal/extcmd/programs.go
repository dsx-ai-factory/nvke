// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package extcmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The programs that nvkectl runs.
const (
	kubectlProgram    = "kubectl"
	helmProgram       = "helm"
	HelmfileProgram   = "helmfile"
	clusterctlProgram = "clusterctl"
	kindProgram       = "kind"
	CosignProgram     = "cosign"
)

// RunFunc runs a program with arguments and returns its stdout and stderr, also on failure.
// A package passes its command runner here, so its tests replace the programs below.
type RunFunc func(ctx context.Context, name string, args ...string) (string, error)

// RunOnHost is the RunFunc that runs the program on this host.
func RunOnHost(ctx context.Context, name string, args ...string) (string, error) {
	return New(name, args...).CombinedOutput(ctx)
}

// Error is a program that failed. The programs below return it.
type Error struct {
	Program string
	Args    []string
	Output  string // Stdout and stderr of the program.
	Err     error
}

// Error returns the command line, the cause and the output.
func (e *Error) Error() string {
	text := fmt.Sprintf("%s %s: %v", e.Program, strings.Join(e.Args, " "), e.Err)
	if output := strings.TrimSpace(e.Output); output != "" {
		text += "\n" + output
	}
	return text
}

// Unwrap returns the cause, such as an *exec.ExitError.
func (e *Error) Unwrap() error { return e.Err }

// OutputOf returns the output of the failed program in err, or "" when err holds none.
func OutputOf(err error) string {
	var failed *Error
	if errors.As(err, &failed) {
		return failed.Output
	}
	return ""
}

func output(ctx context.Context, program RunFunc, name string, args ...string) (string, error) {
	out, err := program(ctx, name, args...)
	if err != nil {
		return "", &Error{Program: name, Args: args, Output: out, Err: err}
	}
	return out, nil
}

func run(ctx context.Context, program RunFunc, name string, args ...string) error {
	_, err := output(ctx, program, name, args...)
	return err
}

// Kubectl runs kubectl against the cluster of Kubeconfig.
type Kubectl struct {
	Run        RunFunc
	Kubeconfig string
	// Namespace is the namespace of every command. Empty leaves the choice to kubectl.
	Namespace string
}

// Pod names a pod, or a workload such as deploy/name that kubectl resolves to a pod.
// Container selects one container of the pod. Empty leaves the choice to kubectl.
type Pod struct {
	Name      string
	Container string
}

// In returns k for namespace.
func (k Kubectl) In(namespace string) Kubectl {
	k.Namespace = namespace
	return k
}

func (k Kubectl) output(ctx context.Context, args ...string) (string, error) {
	full := []string{"--kubeconfig", k.Kubeconfig}
	if k.Namespace != "" {
		full = append(full, "-n", k.Namespace)
	}
	return output(ctx, k.Run, kubectlProgram, append(full, args...)...)
}

func (k Kubectl) run(ctx context.Context, args ...string) error {
	_, err := k.output(ctx, args...)
	return err
}

// ApplyServerSide applies the manifests at path with server-side apply and takes over conflicting fields.
func (k Kubectl) ApplyServerSide(ctx context.Context, path string) error {
	return k.run(ctx, "apply", "--server-side", "--force-conflicts", "-f", path)
}

// Apply applies the manifests at path.
func (k Kubectl) Apply(ctx context.Context, path string) error {
	return k.run(ctx, "apply", "-f", path)
}

// RolloutStatus waits for the rollout of deployment to finish.
func (k Kubectl) RolloutStatus(ctx context.Context, deployment string, timeout time.Duration) error {
	return k.run(ctx, "rollout", "status", "deployment/"+deployment, "--timeout", timeout.String())
}

// WaitForCondition waits until every resource, such as "deployment/name", has condition.
func (k Kubectl) WaitForCondition(ctx context.Context, condition string, timeout time.Duration, resources ...string) error {
	return k.run(ctx, append([]string{"wait", "--for=condition=" + condition, "--timeout", timeout.String()}, resources...)...)
}

// GetRaw returns the response of the API server for path.
func (k Kubectl) GetRaw(ctx context.Context, path string) (string, error) {
	return k.output(ctx, "get", "--raw", path)
}

// GetDeployment fails when the deployment name cannot be read.
func (k Kubectl) GetDeployment(ctx context.Context, name string) error {
	return k.run(ctx, "get", "deployment", name)
}

// ListDeploymentsWithLabel returns, as JSON, the deployments of every namespace that carry label.
func (k Kubectl) ListDeploymentsWithLabel(ctx context.Context, label string) (string, error) {
	return k.output(ctx, "get", "deployments", "--all-namespaces", "-l", label, "-o", "json")
}

// ListCRDs returns the custom resource definitions as JSON.
func (k Kubectl) ListCRDs(ctx context.Context) (string, error) {
	return k.output(ctx, "get", "crd", "-o", "json")
}

// GetSecret returns the Secret name as JSON.
func (k Kubectl) GetSecret(ctx context.Context, name string) (string, error) {
	return k.output(ctx, "get", "secret", name, "-o", "json")
}

// GetSecretValue returns the value of key in the Secret name, base64-encoded.
func (k Kubectl) GetSecretValue(ctx context.Context, name, key string) (string, error) {
	return k.output(ctx, "get", "secret", name, "-o", "jsonpath={.data."+key+"}")
}

// SecretExists reports whether the Secret name exists.
func (k Kubectl) SecretExists(ctx context.Context, name string) (bool, error) {
	out, err := k.output(ctx, "get", "secret", name, "--ignore-not-found", "-o", "name")
	return strings.TrimSpace(out) != "", err
}

// ListAllResources lists the workloads and events of every namespace.
func (k Kubectl) ListAllResources(ctx context.Context) (string, error) {
	return k.output(ctx, "get", "all,events", "-A", "-o", "wide")
}

// DescribeAllPods describes the pods of every namespace.
func (k Kubectl) DescribeAllPods(ctx context.Context) (string, error) {
	return k.output(ctx, "describe", "pods", "-A")
}

// DumpClusterInfo writes the objects and pod logs of every namespace to directory.
func (k Kubectl) DumpClusterInfo(ctx context.Context, directory string) error {
	return k.run(ctx, "cluster-info", "dump", "--all-namespaces", "--output-directory", directory)
}

// Exec runs command in pod and returns its output.
func (k Kubectl) Exec(ctx context.Context, pod Pod, command ...string) (string, error) {
	args := []string{"exec", pod.Name}
	if pod.Container != "" {
		args = append(args, "-c", pod.Container)
	}
	return k.output(ctx, append(append(args, "--"), command...)...)
}

// CopyFromPod copies the file remote of pod to the file local on this host.
func (k Kubectl) CopyFromPod(ctx context.Context, pod Pod, remote, local string) error {
	return k.run(ctx, append(pod.copyArgs(), pod.Name+":"+remote, local)...)
}

// CopyToPod copies the file local on this host to the file remote of pod.
func (k Kubectl) CopyToPod(ctx context.Context, pod Pod, local, remote string) error {
	return k.run(ctx, append(pod.copyArgs(), local, pod.Name+":"+remote)...)
}

func (p Pod) copyArgs() []string {
	if p.Container == "" {
		return []string{"cp"}
	}
	return []string{"cp", "-c", p.Container}
}

// Helm runs helm against the cluster of Kubeconfig.
type Helm struct {
	Run        RunFunc
	Kubeconfig string
}

// RunArgs runs helm with args.
func (h Helm) RunArgs(ctx context.Context, args ...string) error {
	return run(ctx, h.Run, helmProgram, append([]string{"--kubeconfig", h.Kubeconfig}, args...)...)
}

// ListAllNamespaces lists the releases of every namespace.
func (h Helm) ListAllNamespaces(ctx context.Context) (string, error) {
	return output(ctx, h.Run, helmProgram, "--kubeconfig", h.Kubeconfig, "list", "-A")
}

// Clusterctl runs clusterctl.
type Clusterctl struct {
	Run RunFunc
}

// Init installs Cluster API core and the kubeadm providers at version and waits for them.
func (c Clusterctl) Init(ctx context.Context, kubeconfig, version string) error {
	return run(ctx, c.Run, clusterctlProgram, "init",
		"--kubeconfig", kubeconfig,
		"--core", "cluster-api:"+version,
		"--bootstrap", "kubeadm:"+version,
		"--control-plane", "kubeadm:"+version,
		"--wait-providers")
}

// Move moves the Cluster API objects of namespace from one cluster to another.
func (c Clusterctl) Move(ctx context.Context, fromKubeconfig, toKubeconfig, namespace string) error {
	return run(ctx, c.Run, clusterctlProgram, "move", "--kubeconfig", fromKubeconfig, "--to-kubeconfig", toKubeconfig, "--namespace", namespace)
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
func (k Kind) CreateCluster(ctx context.Context, cluster KindCluster) error {
	args := []string{"create", "cluster", "--name", cluster.Name, "--config", cluster.Config}
	if cluster.Retain {
		args = append(args, "--retain")
	}
	if cluster.Wait > 0 {
		args = append(args, "--wait", cluster.Wait.String())
	}
	return run(ctx, k.Run, kindProgram, args...)
}

// DeleteCluster deletes the cluster name.
func (k Kind) DeleteCluster(ctx context.Context, name string) error {
	return run(ctx, k.Run, kindProgram, "delete", "cluster", "--name", name)
}

// Clusters returns the names of the clusters.
func (k Kind) Clusters(ctx context.Context) ([]string, error) {
	out, err := output(ctx, k.Run, kindProgram, "get", "clusters")
	if err != nil {
		// Some kind versions exit with 1 and this message when there is no cluster.
		if strings.Contains(OutputOf(err), "No kind clusters found") {
			return nil, nil
		}
		return nil, err
	}
	// The output also holds the notices of kind. A notice has spaces and a cluster name has none.
	var clusters []string
	for line := range strings.Lines(out) {
		if name := strings.TrimSpace(line); name != "" && !strings.ContainsAny(name, " \t") {
			clusters = append(clusters, name)
		}
	}
	return clusters, nil
}

// ExportKubeconfig writes the kubeconfig of the cluster name to path.
func (k Kind) ExportKubeconfig(ctx context.Context, name, path string) error {
	return run(ctx, k.Run, kindProgram, "export", "kubeconfig", "--name", name, "--kubeconfig", path)
}

// LoadImageArchive loads the image archive at path into the nodes of the cluster name.
func (k Kind) LoadImageArchive(ctx context.Context, name, path string) error {
	return run(ctx, k.Run, kindProgram, "load", "image-archive", path, "--name", name)
}

// ContainerRuntime runs the container runtime command line Program, such as nerdctl.
type ContainerRuntime struct {
	Run     RunFunc
	Program string
}

// RunArgs runs the container runtime with args and returns its output.
func (r ContainerRuntime) RunArgs(ctx context.Context, args ...string) (string, error) {
	return output(ctx, r.Run, r.Program, args...)
}

// InspectImage fails when image is not in the local image store.
func (r ContainerRuntime) InspectImage(ctx context.Context, image string) error {
	return run(ctx, r.Run, r.Program, "image", "inspect", image)
}

// InspectNativeImage prints the containerd record of image through the Go template format.
func (r ContainerRuntime) InspectNativeImage(ctx context.Context, image, format string) (string, error) {
	return r.RunArgs(ctx, "image", "inspect", "--mode=native", "--format", format, image)
}

// Pull pulls image for the platform of this host.
func (r ContainerRuntime) Pull(ctx context.Context, image string) error {
	return run(ctx, r.Run, r.Program, "pull", image)
}

// PullAllPlatforms pulls every platform of image.
func (r ContainerRuntime) PullAllPlatforms(ctx context.Context, image string) error {
	return run(ctx, r.Run, r.Program, "pull", "--all-platforms", image)
}

// Tag names the image source as target.
func (r ContainerRuntime) Tag(ctx context.Context, source, target string) error {
	return run(ctx, r.Run, r.Program, "tag", source, target)
}

// ImageArchive is the input of ContainerRuntime.Save.
type ImageArchive struct {
	Path   string
	Images []string
	// AllPlatforms saves every platform of the images, not only the platform of this host.
	AllPlatforms bool
}

// Save writes the images of archive to its path.
func (r ContainerRuntime) Save(ctx context.Context, archive ImageArchive) error {
	args := []string{"save"}
	if archive.AllPlatforms {
		args = append(args, "--all-platforms")
	}
	args = append(args, "-o", archive.Path)
	return run(ctx, r.Run, r.Program, append(args, archive.Images...)...)
}

// Exec runs command in container.
func (r ContainerRuntime) Exec(ctx context.Context, container string, command ...string) error {
	return run(ctx, r.Run, r.Program, append([]string{"exec", container}, command...)...)
}
