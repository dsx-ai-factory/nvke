// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/controller"
)

func TestUnit_SiteLaneExpectations(t *testing.T) {
	expect := siteLaneExpectations("local-path")
	require.Equal(t, map[string]string{componentCertManager: "cert-manager"}, expect.components)
	require.Equal(t, []string{"local-path"}, expect.storageClasses)
	require.Equal(t, "managementCluster.components", expect.field(fieldComponents), "the lane's are a management cluster's expectations")
	require.Contains(t, expect.describe(), "managementCluster.components: cert-manager=cert-manager")
	require.Contains(t, expect.describe(), "managementCluster.storageClasses: local-path")
}

func TestUnit_SiteNodeProblems(t *testing.T) {
	ready := corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}
	tests := []struct {
		name  string
		nodes []corev1.Node
		want  []string
	}{
		{name: "no nodes", want: []string{"the cluster has no nodes"}},
		{name: "ready and untainted", nodes: []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "n"}, Status: ready}}},
		{
			name: "PreferNoSchedule does not stop scheduling",
			nodes: []corev1.Node{{
				ObjectMeta: metav1.ObjectMeta{Name: "n"}, Status: ready,
				Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: "k", Effect: corev1.TaintEffectPreferNoSchedule}}},
			}},
		},
		{
			name: "control-plane taint left on",
			nodes: []corev1.Node{{
				ObjectMeta: metav1.ObjectMeta{Name: "n"}, Status: ready,
				Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule}}},
			}},
			want: []string{"n: tainted node-role.kubernetes.io/control-plane:NoSchedule"},
		},
		{
			name: "control-plane taint with a worker to take the work",
			nodes: []corev1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "cp"}, Status: ready,
					Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: controlPlaneTaint, Effect: corev1.TaintEffectNoSchedule}}},
				},
				{ObjectMeta: metav1.ObjectMeta{Name: "worker"}, Status: ready},
			},
		},
		{
			name: "control-plane taint when the only other node is cordoned",
			nodes: []corev1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "cp"}, Status: ready,
					Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: controlPlaneTaint, Effect: corev1.TaintEffectNoSchedule}}},
				},
				{ObjectMeta: metav1.ObjectMeta{Name: "worker"}, Status: ready, Spec: corev1.NodeSpec{Unschedulable: true}},
			},
			want: []string{"cp: tainted node-role.kubernetes.io/control-plane:NoSchedule", "worker: cordoned"},
		},
		{
			name: "another taint is not excused by a worker",
			nodes: []corev1.Node{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "cp"}, Status: ready,
					Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: "node.kubernetes.io/disk-pressure", Effect: corev1.TaintEffectNoSchedule}}},
				},
				{ObjectMeta: metav1.ObjectMeta{Name: "worker"}, Status: ready},
			},
			want: []string{"cp: tainted node.kubernetes.io/disk-pressure:NoSchedule"},
		},
		{
			name:  "not ready and cordoned",
			nodes: []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "n"}, Spec: corev1.NodeSpec{Unschedulable: true}}},
			want:  []string{"n: not Ready (no Ready condition)", "n: cordoned"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, nodeProblems(tt.nodes, nil))
		})
	}
}

func TestUnit_TenantNodeProblemsTaints(t *testing.T) {
	ready := corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}
	gpuTaint := corev1.Taint{Key: "nvidia.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule}
	gpuPool := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-1"}, Spec: corev1.NodeSpec{Taints: []corev1.Taint{gpuTaint}}, Status: ready}
	controlPlane := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-1", Labels: map[string]string{controlPlaneTaint: ""}},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{{Key: controlPlaneTaint, Effect: corev1.TaintEffectNoSchedule}}},
		Status:     ready,
	}
	declared := map[string][]corev1.Taint{"gpu-1": {gpuTaint}}

	require.Equal(t, []string{"gpu-1: tainted nvidia.com/gpu:NoSchedule"}, nodeProblems([]corev1.Node{gpuPool}, nil), "a site declares no pool taints")
	require.Empty(t, nodeProblems([]corev1.Node{gpuPool, controlPlane}, declared), "a declared pool taint and kubeadm's control-plane taint are expected")

	undeclared := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-1"},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{{Key: "example.com/drain", Effect: corev1.TaintEffectNoSchedule}}},
		Status:     ready,
	}
	require.Equal(t, []string{"worker-1: tainted example.com/drain:NoSchedule"}, nodeProblems([]corev1.Node{gpuPool, undeclared}, declared))

	otherValue := gpuPool
	otherValue.Spec.Taints = []corev1.Taint{{Key: gpuTaint.Key, Value: "absent", Effect: gpuTaint.Effect}}
	require.Equal(t, []string{"gpu-1: tainted nvidia.com/gpu:NoSchedule"}, nodeProblems([]corev1.Node{otherValue}, declared), "a taint differing from its pool's is not excused")

	evicting := controlPlane
	evicting.Spec.Taints = []corev1.Taint{{Key: controlPlaneTaint, Effect: corev1.TaintEffectNoExecute}}
	require.Equal(t, []string{"cp-1: tainted node-role.kubernetes.io/control-plane:NoExecute"}, nodeProblems([]corev1.Node{evicting}, declared), "only kubeadm's NoSchedule taint is excused")
	declaredEvicting := map[string][]corev1.Taint{"cp-1": evicting.Spec.Taints}
	require.Empty(t, nodeProblems([]corev1.Node{evicting}, declaredEvicting), "a pool may declare another effect")

	worker := controlPlane
	worker.Labels = nil
	require.Equal(t, []string{"cp-1: tainted node-role.kubernetes.io/control-plane:NoSchedule"}, nodeProblems([]corev1.Node{worker}, declared), "kubeadm's taint is excused only on a control-plane node")

	cordoned := gpuPool
	cordoned.Spec.Unschedulable = true
	require.Equal(t, []string{"gpu-1: cordoned"}, nodeProblems([]corev1.Node{cordoned}, declared))
}

func TestUnit_SiteWorkloadProblems(t *testing.T) {
	required := []siteNamespace{{name: "a", source: "item a"}, {name: "b", source: "item b"}}
	meta := func(ns, name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: ns, Name: name, Generation: 2}
	}
	available := appsv1.Deployment{
		ObjectMeta: meta("a", "ok"),
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: 2, UpdatedReplicas: 2, AvailableReplicas: 2},
	}
	// Nothing to schedule is healthy: a DaemonSet selecting no node on the
	// site wants zero pods and has them. It does not run anything, though.
	idle := appsv1.DaemonSet{ObjectMeta: meta("b", "idle"), Status: appsv1.DaemonSetStatus{ObservedGeneration: 2}}
	agent := appsv1.DaemonSet{ObjectMeta: meta("b", "agent"), Status: appsv1.DaemonSetStatus{ObservedGeneration: 2, DesiredNumberScheduled: 1, NumberReady: 1, NumberAvailable: 1}}

	t.Run("healthy", func(t *testing.T) {
		require.Empty(t, workloadProblems(required, []appsv1.Deployment{available}, nil, []appsv1.DaemonSet{idle, agent}))
	})
	t.Run("a required namespace with nothing in it", func(t *testing.T) {
		require.Equal(t, []string{"namespace b: no workload running (expected from item b)"},
			workloadProblems(required, []appsv1.Deployment{available}, nil, nil))
	})
	t.Run("a required namespace whose only workloads run nothing", func(t *testing.T) {
		scaledDown := appsv1.Deployment{ObjectMeta: meta("b", "off"), Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](0)}, Status: appsv1.DeploymentStatus{ObservedGeneration: 2}}
		require.Equal(t, []string{"namespace b: no workload running (expected from item b)"},
			workloadProblems(required, []appsv1.Deployment{available, scaledDown}, nil, []appsv1.DaemonSet{idle}))
	})
	t.Run("unset replicas default to one", func(t *testing.T) {
		d := appsv1.Deployment{ObjectMeta: meta("a", "d"), Status: appsv1.DeploymentStatus{ObservedGeneration: 2}}
		require.Equal(t, []string{"Deployment a/d: 0 of 1 available, 0 updated", "namespace a: no workload running (expected from item a)"},
			workloadProblems(required, []appsv1.Deployment{d}, nil, []appsv1.DaemonSet{agent}))
	})
	t.Run("status from an older generation is not trusted", func(t *testing.T) {
		stale := available
		stale.Status.ObservedGeneration = 1
		require.Equal(t, []string{"Deployment a/ok: 2 of 2 available, 2 updated"},
			workloadProblems(required, []appsv1.Deployment{stale}, nil, []appsv1.DaemonSet{agent}))
	})
	t.Run("an unready StatefulSet and DaemonSet outside the required namespaces", func(t *testing.T) {
		st := appsv1.StatefulSet{ObjectMeta: meta("other", "db"), Spec: appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)}, Status: appsv1.StatefulSetStatus{ObservedGeneration: 2}}
		ds := appsv1.DaemonSet{ObjectMeta: meta("cni", "ovnkube-node"), Status: appsv1.DaemonSetStatus{ObservedGeneration: 2, DesiredNumberScheduled: 1, NumberReady: 0, NumberAvailable: 0}}
		require.Equal(t, []string{
			"DaemonSet cni/ovnkube-node: 0 of 1 ready, 0 available",
			"StatefulSet other/db: 0 of 1 ready",
		}, workloadProblems(required, []appsv1.Deployment{available}, []appsv1.StatefulSet{st}, []appsv1.DaemonSet{agent, ds}))
	})
}

func TestUnit_SiteExcusePods(t *testing.T) {
	probe := map[string]string{validationProbeLabel: "true"}
	pods := []corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "runner", Name: "earlier-run"}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "etcd"}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "e2e-node-local-dns-x", Labels: probe}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "app", Labels: map[string]string{validationProbeLabel: "false"}}},
	}
	names := func(pods []corev1.Pod) []string {
		names := make([]string, 0, len(pods))
		for _, pod := range pods {
			names = append(names, pod.Name)
		}
		return names
	}
	kept, excused := excusePods(pods, "runner")
	require.Equal(t, 2, excused)
	require.Equal(t, []string{"etcd", "app"}, names(kept))
	require.Len(t, pods, 4, "the caller's list is not changed")
	kept, excused = excusePods(pods, "")
	require.Equal(t, 1, excused, "an earlier run's probe pod is left out wherever it is")
	require.Equal(t, []string{"earlier-run", "etcd", "app"}, names(kept))
}

func TestUnit_SiteControlPlaneProblems(t *testing.T) {
	cp := func(name string) corev1.Node {
		return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{controlPlaneTaint: ""}}}
	}
	worker := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker"}}
	static := func(name string, phase corev1.PodPhase, ready bool) corev1.Pod {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: name},
			Status:     corev1.PodStatus{Phase: phase, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
		}
	}
	healthy := []corev1.Pod{
		static("kube-scheduler-cp1", corev1.PodRunning, true),
		static("kube-controller-manager-cp1", corev1.PodRunning, true),
	}

	t.Run("healthy, workers ignored", func(t *testing.T) {
		require.Empty(t, controlPlaneProblems([]corev1.Node{cp("cp1"), worker}, healthy))
	})
	t.Run("a component missing on a second control plane", func(t *testing.T) {
		pods := append(slices.Clone(healthy), static("kube-scheduler-cp2", corev1.PodRunning, true))
		require.Equal(t, []string{"cp2: no kube-controller-manager pod"},
			controlPlaneProblems([]corev1.Node{cp("cp1"), cp("cp2")}, pods))
	})
	t.Run("a component not Ready", func(t *testing.T) {
		pods := []corev1.Pod{healthy[0], static("kube-controller-manager-cp1", corev1.PodRunning, false)}
		require.Equal(t, []string{"cp1: kube-controller-manager not Ready (phase Running)"},
			controlPlaneProblems([]corev1.Node{cp("cp1")}, pods))
	})
	t.Run("no control-plane node", func(t *testing.T) {
		require.Equal(t, []string{"no node is labeled " + controlPlaneTaint},
			controlPlaneProblems([]corev1.Node{worker}, nil))
	})
}

func TestUnit_SitePodProblems(t *testing.T) {
	running := func(name string, ready bool) corev1.Pod {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
		}
	}
	failedOf := func(name, job string) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, OwnerReferences: []metav1.OwnerReference{{Kind: "Job", Name: job}}},
			Status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Error"},
		}
	}
	complete := batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "schema"},
		Status:     batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}},
	}
	running2 := batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "migrate"}}
	pending := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "p"}, Status: corev1.PodStatus{Phase: corev1.PodPending}}
	succeeded := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "s"}, Status: corev1.PodStatus{Phase: corev1.PodSucceeded}}

	require.Equal(t, []string{
		"ns/migrate-1: Failed Error",
		"ns/p: Pending",
		"ns/unready: Running, not Ready",
	}, podProblems([]corev1.Pod{
		running("ok", true),
		running("unready", false),
		failedOf("schema-1", "schema"),
		failedOf("migrate-1", "migrate"),
		pending,
		succeeded,
	}, []batchv1.Job{complete, running2}))
}

func TestUnit_SiteCertificateProblems(t *testing.T) {
	cert := func(name, status string) unstructured.Unstructured {
		u := unstructured.Unstructured{Object: map[string]any{
			"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": status}}},
		}}
		u.SetNamespace("spire-server")
		u.SetName(name)
		return u
	}
	require.Equal(t, []string{"the cluster has no cert-manager Certificates"}, certificateProblems(nil))
	require.Empty(t, certificateProblems([]unstructured.Unstructured{cert("ca", "True")}))
	require.Equal(t, []string{"Certificate spire-server/pending: not Ready"},
		certificateProblems([]unstructured.Unstructured{cert("ca", "True"), cert("pending", "False")}))
}

func TestUnit_SiteHealthCheckProblems(t *testing.T) {
	healthy := "[+]ping ok\n[+]log ok\n[+]etcd ok\n[+]poststarthook/start-informers ok\nreadyz check passed\n"
	require.NoError(t, healthCheckProblems("/readyz", healthy))

	err := healthCheckProblems("/readyz", "[+]ping ok\n[-]etcd failed: reason withheld\nreadyz check failed\n")
	require.ErrorContains(t, err, "[-]etcd failed")
	require.ErrorContains(t, err, "no passing etcd check")

	require.NoError(t, healthCheckProblems("/livez", "[+]ping ok\nlivez check passed\n"))
	require.ErrorContains(t, healthCheckProblems("/livez", "[+]ping ok\n[-]log failed\n"), "[-]log failed")
}

func TestUnit_SiteVersionProblems(t *testing.T) {
	node := func(name, kubelet string) corev1.Node {
		return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: kubelet}}}
	}
	require.Empty(t, versionProblems("1.36.3", "v1.36.3", []corev1.Node{node("a", "v1.36.3")}))
	require.Empty(t, versionProblems("v1.36.3", "v1.36.3", []corev1.Node{node("a", "v1.36.3")}))
	require.Empty(t, versionProblems("1.36.3", "v1.36.3+abc", []corev1.Node{node("a", "v1.36.3-vendor.1")}),
		"a build suffix is the same Kubernetes")
	require.Equal(t, []string{"API server: v1.36.2, want 1.36.3", "a: kubelet: v1.35.0, want 1.36.3"},
		versionProblems("1.36.3", "v1.36.2", []corev1.Node{node("a", "v1.35.0")}))
	require.Equal(t, []string{`a: kubelet: version "" does not parse`},
		versionProblems("1.36.3", "v1.36.3", []corev1.Node{node("a", "")}))
	require.Len(t, versionProblems("", "v1.36.3", nil), 1, "an empty wanted version is a problem, not a pass")
}

func TestUnit_SitePodProblemsCatchStuckAndEvicted(t *testing.T) {
	crashLooping := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "loop"},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			}},
		},
	}
	initPull := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "pull"},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name: "init", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
			}},
		},
	}
	isController := true
	evictedOwned := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "evicted-owned", OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "rs", Controller: &isController}}},
		Status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
	}
	evictedBare := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "evicted-bare"},
		Status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
	}
	require.Equal(t, []string{
		"ns/evicted-bare: Failed Evicted",
		"ns/loop: container app CrashLoopBackOff",
		"ns/pull: container init ImagePullBackOff",
	}, podProblems([]corev1.Pod{crashLooping, initPull, evictedOwned, evictedBare}, nil))
}

func TestUnit_SitePodProblemsActiveJob(t *testing.T) {
	cronJob := []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "CronJob", Name: "inventory", Controller: ptr.To(true)}}
	job := func(name string, status batchv1.JobStatus) batchv1.Job {
		return batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, OwnerReferences: cronJob}, Status: status}
	}
	failedCondition := []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}}
	jobs := []batchv1.Job{
		job("active", batchv1.JobStatus{Active: 1}),
		job("idle", batchv1.JobStatus{}),
		job("completed", batchv1.JobStatus{Active: 1, CompletionTime: &metav1.Time{}}),
		job("failing", batchv1.JobStatus{Active: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue}}}),
		job("failed", batchv1.JobStatus{Failed: 1, Conditions: failedCondition}),
	}
	pod := func(owner string, status corev1.PodStatus) corev1.Pod {
		meta := metav1.ObjectMeta{Namespace: "ns", Name: "p", CreationTimestamp: metav1.Now()}
		if owner != "" {
			meta.OwnerReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: owner, Controller: ptr.To(true)}}
		}
		return corev1.Pod{ObjectMeta: meta, Status: status}
	}
	creating := corev1.PodStatus{
		Phase:             corev1.PodPending,
		ContainerStatuses: []corev1.ContainerStatus{{Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}}},
	}
	unready := corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "app"}}}
	stuck := func(reason string) corev1.PodStatus {
		return corev1.PodStatus{
			Phase:             corev1.PodPending,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}}},
		}
	}
	failedPod := corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Error"}
	unschedulable := corev1.PodStatus{
		Phase:      corev1.PodPending,
		Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: "0/2 nodes are available"}},
	}

	tests := []struct {
		name string
		pod  corev1.Pod
		want []string
	}{
		{name: "a Pending pod of an active Job is excused", pod: pod("active", creating)},
		{name: "a Running, not Ready pod of an active Job is excused", pod: pod("active", unready)},
		{name: "a crash-looping container in an active Job's pod counts", pod: pod("active", stuck("CrashLoopBackOff")), want: []string{"ns/p: container app CrashLoopBackOff"}},
		{name: "an image pull back-off in an active Job's pod counts", pod: pod("active", stuck("ImagePullBackOff")), want: []string{"ns/p: container app ImagePullBackOff"}},
		{name: "an image pull error in an active Job's pod counts", pod: pod("active", stuck("ErrImagePull")), want: []string{"ns/p: container app ErrImagePull"}},
		{name: "a config error in an active Job's pod counts", pod: pod("active", stuck("CreateContainerConfigError")), want: []string{"ns/p: container app CreateContainerConfigError"}},
		{name: "an unschedulable pod of an active Job counts", pod: pod("active", unschedulable), want: []string{"ns/p: Pending: PodScheduled=False Unschedulable (0/2 nodes are available)"}},
		{name: "a Failed pod of an active Job counts", pod: pod("active", failedPod), want: []string{"ns/p: Failed Error"}},
		{name: "a Failed pod of a failed Job counts", pod: pod("failed", failedPod), want: []string{"ns/p: Failed Error"}},
		{name: "a Pending pod of a failed Job counts", pod: pod("failed", creating), want: []string{"ns/p: Pending: container app waiting ContainerCreating"}},
		{name: "a Pending pod of a failing Job counts", pod: pod("failing", creating), want: []string{"ns/p: Pending: container app waiting ContainerCreating"}},
		{name: "a Pending pod of a Job with no active pods counts", pod: pod("idle", creating), want: []string{"ns/p: Pending: container app waiting ContainerCreating"}},
		{name: "a Pending pod of a completed Job counts", pod: pod("completed", creating), want: []string{"ns/p: Pending: container app waiting ContainerCreating"}},
		{name: "a Pending pod of a Job that is not listed counts", pod: pod("gone", creating), want: []string{"ns/p: Pending: container app waiting ContainerCreating"}},
		{name: "a Pending pod with no owner counts", pod: pod("", creating), want: []string{"ns/p: Pending: container app waiting ContainerCreating"}},
		{name: "a Running, not Ready pod with no owner counts", pod: pod("", unready), want: []string{"ns/p: Running, not Ready (containers app)"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, podProblems([]corev1.Pod{tt.pod}, jobs))
		})
	}

	t.Run("a Job of the same name in another namespace does not excuse the pod", func(t *testing.T) {
		other := job("active", batchv1.JobStatus{Active: 1})
		other.Namespace = "other"
		require.Equal(t, []string{"ns/p: Pending: container app waiting ContainerCreating"}, podProblems([]corev1.Pod{pod("active", creating)}, []batchv1.Job{other}))
	})
}

func TestUnit_SitePodProblemsStartupWindow(t *testing.T) {
	now := time.Now()
	cronJob := []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "CronJob", Name: "inventory", Controller: ptr.To(true)}}
	job := func(name string, status batchv1.JobStatus) batchv1.Job {
		return batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, OwnerReferences: cronJob}, Status: status}
	}
	active := batchv1.JobStatus{Active: 1}
	complete := batchv1.JobStatus{Succeeded: 1, CompletionTime: &metav1.Time{}, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
	failed := batchv1.JobStatus{Failed: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}}}
	// pod is a pod of Job owner, created age ago, whose one container has the
	// given probes.
	pod := func(name, owner string, age time.Duration, startup, readiness *corev1.Probe, status corev1.PodStatus) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns", Name: name, CreationTimestamp: metav1.NewTime(now.Add(-age)),
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: owner, Controller: ptr.To(true)}},
			},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "app", StartupProbe: startup, ReadinessProbe: readiness}}},
			Status: status,
		}
	}
	creating := corev1.PodStatus{
		Phase:             corev1.PodPending,
		ContainerStatuses: []corev1.ContainerStatus{{Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}}},
	}
	unready := corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "app"}}}
	succeeded := corev1.PodStatus{Phase: corev1.PodSucceeded}
	failedPod := corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Error"}
	pending := func(name string) string { return "ns/" + name + ": Pending: container app waiting ContainerCreating" }
	notReady := func(name string) string { return "ns/" + name + ": Running, not Ready (containers app)" }
	// slowStart declares 5 minutes: 30 + 27 * 10 seconds.
	slowStart := &corev1.Probe{InitialDelaySeconds: 30, FailureThreshold: 27}
	jobs := []batchv1.Job{job("run", active)}

	t.Run("a CronJob pod seconds old is excused", func(t *testing.T) {
		require.Empty(t, podProblems([]corev1.Pod{pod("p", "run", 2*time.Second, nil, nil, creating)}, jobs))
	})
	t.Run("with no probes the window is the floor", func(t *testing.T) {
		require.Equal(t, podStartFloor, startupWindow(pod("p", "run", 0, nil, nil, creating)))
		require.Empty(t, podProblems([]corev1.Pod{pod("p", "run", podStartFloor-5*time.Second, nil, nil, creating)}, jobs))
		require.Equal(t, []string{pending("p")}, podProblems([]corev1.Pod{pod("p", "run", podStartFloor+5*time.Second, nil, nil, creating)}, jobs))
	})
	t.Run("a startup probe raises the window above the floor", func(t *testing.T) {
		require.Equal(t, 150*time.Second, startupWindow(pod("p", "run", 0, &corev1.Probe{InitialDelaySeconds: 120}, nil, unready)),
			"failureThreshold 3 and periodSeconds 10 when unset")
		require.Equal(t, 100*time.Second, startupWindow(pod("p", "run", 0, nil, &corev1.Probe{InitialDelaySeconds: 100}, unready)),
			"a readiness probe's initial delay without a startup probe")
		require.Equal(t, 100*time.Second, startupWindow(pod("p", "run", 0, &corev1.Probe{PeriodSeconds: 1, FailureThreshold: 1}, &corev1.Probe{InitialDelaySeconds: 100}, unready)),
			"the longer of a short startup probe and the readiness probe's initial delay")
		require.Empty(t, podProblems([]corev1.Pod{pod("p", "run", 2*time.Minute, &corev1.Probe{InitialDelaySeconds: 120}, nil, unready)}, jobs))
	})
	t.Run("a Pending pod gets the floor whatever its probes declare", func(t *testing.T) {
		require.Equal(t, podStartFloor, startupWindow(pod("p", "run", 0, slowStart, nil, creating)))
		require.Equal(t, []string{pending("p")}, podProblems([]corev1.Pod{pod("p", "run", podStartFloor+5*time.Second, slowStart, nil, creating)}, jobs))
	})
	t.Run("the window is capped below the settle wait", func(t *testing.T) {
		require.Less(t, podStartCap, siteSettle)
		require.Equal(t, podStartCap, startupWindow(pod("p", "run", 0, slowStart, nil, unready)))
		require.Empty(t, podProblems([]corev1.Pod{pod("p", "run", podStartCap-5*time.Second, slowStart, nil, unready)}, jobs))
		require.Equal(t, []string{notReady("p")}, podProblems([]corev1.Pod{pod("p", "run", podStartCap+5*time.Second, slowStart, nil, unready)}, jobs),
			"past the cap, though within the probe's 5 minutes")
	})
	t.Run("a pod older than its window counts again", func(t *testing.T) {
		probe := &corev1.Probe{InitialDelaySeconds: 120}
		require.Equal(t, []string{notReady("p")}, podProblems([]corev1.Pod{pod("p", "run", 3*time.Minute, probe, nil, unready)}, jobs))
	})
	t.Run("each poll judges the pods and Jobs it is given", func(t *testing.T) {
		// Poll 1: run-1 completed; run-2 has just started its pod.
		require.Empty(t, podProblems(
			[]corev1.Pod{pod("p1", "run-1", 2*time.Minute, nil, nil, succeeded), pod("p2", "run-2", time.Second, nil, nil, creating)},
			[]batchv1.Job{job("run-1", complete), job("run-2", active)},
		))
		// Poll 2: run-2 completed and run-3 started a pod of its own.
		require.Empty(t, podProblems(
			[]corev1.Pod{pod("p2", "run-2", 10*time.Second, nil, nil, succeeded), pod("p3", "run-3", time.Second, nil, nil, creating)},
			[]batchv1.Job{job("run-2", complete), job("run-3", active)},
		))
		// Poll 3: run-3 failed; its pod counts though it is seconds old.
		require.Equal(t, []string{"ns/p3: Failed Error"}, podProblems(
			[]corev1.Pod{pod("p2", "run-2", 12*time.Second, nil, nil, succeeded), pod("p3", "run-3", 3*time.Second, nil, nil, failedPod)},
			[]batchv1.Job{job("run-2", complete), job("run-3", failed)},
		))
		// Poll 4: run-4's pod is still Pending past the floor.
		require.Equal(t, []string{pending("p4")}, podProblems(
			[]corev1.Pod{pod("p4", "run-4", podStartFloor+time.Second, nil, nil, creating)},
			[]batchv1.Job{job("run-4", active)},
		))
	})
	t.Run("each of several CronJobs' pods gets its own window", func(t *testing.T) {
		// Two CronJobs fired on the same minute; a third Job's pod is past its window.
		require.Empty(t, podProblems(
			[]corev1.Pod{pod("p1", "inventory-1", time.Second, nil, nil, creating), pod("p2", "reunseal-1", time.Second, nil, nil, creating)},
			[]batchv1.Job{job("inventory-1", active), job("reunseal-1", active)},
		))
		require.Equal(t, []string{pending("p3")}, podProblems(
			[]corev1.Pod{
				pod("p1", "inventory-1", time.Second, nil, nil, creating),
				pod("p2", "reunseal-1", 2*time.Second, nil, nil, unready),
				pod("p3", "syncer-1", podStartFloor+time.Second, nil, nil, creating),
			},
			[]batchv1.Job{job("inventory-1", active), job("reunseal-1", active), job("syncer-1", active)},
		))
	})
	t.Run("a stuck container counts at once in a starting pod", func(t *testing.T) {
		stuck := corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}}
		require.Equal(t, []string{"ns/p: container app ImagePullBackOff"}, podProblems([]corev1.Pod{pod("p", "run", time.Second, nil, nil, stuck)}, jobs))
	})
}

func TestUnit_SiteProblemsSayWhy(t *testing.T) {
	looping := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "loop"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:                 "app",
				State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				RestartCount:         7,
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}},
			}},
		},
	}
	unready := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "unready"},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Ready: true}, {Name: "sidecar"}},
		},
	}
	pending := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "pending"},
		Status: corev1.PodStatus{
			Phase:      corev1.PodPending,
			Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "0/2 nodes are available"}},
		},
	}
	require.Equal(t, []string{
		"ns/loop: container app CrashLoopBackOff (container app restarted 7 times, last exit 1 Error)",
		"ns/pending: Pending: PodScheduled=False Unschedulable (0/2 nodes are available)",
		"ns/unready: Running, not Ready (containers sidecar)",
	}, podProblems([]corev1.Pod{looping, unready, pending}, nil))

	node := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "w-1"},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: corev1.ConditionFalse, Reason: "KubeletNotReady", Message: "container runtime network not ready",
		}}},
	}
	require.Equal(t, []string{"w-1: not Ready (False KubeletNotReady: container runtime network not ready)"}, nodeProblems([]corev1.Node{node}, nil))

	stuck := appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "api"}}
	stuck.Status.Conditions = []appsv1.DeploymentCondition{
		{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionFalse, Reason: "MinimumReplicasUnavailable", Message: "Deployment does not have minimum availability."},
		{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "ReplicaSetUpdated"},
		{Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate", Message: `pods "api-1" is forbidden: violates PodSecurity "restricted:latest"`},
	}
	require.Equal(t, []string{
		`Deployment ns/api: 0 of 1 available, 0 updated (Available MinimumReplicasUnavailable: Deployment does not have minimum availability.; ` +
			`ReplicaFailure FailedCreate: pods "api-1" is forbidden: violates PodSecurity "restricted:latest")`,
	}, workloadProblems(nil, []appsv1.Deployment{stuck}, nil, nil))
}

// The deploy path is what the required namespaces are copied from, so a
// renamed or added item has to change the list with it.
func TestUnit_SiteNamespacesCoverTheDeployPath(t *testing.T) {
	const deployPath = "../../../deploy/nico"
	// The backend E2E lanes run this package as a compiled binary from /state
	// or from controller/, so nothing is at the deploy path, and go test runs
	// every Test in it, not just TestE2E. Only the checkout-based unit lane can
	// answer this; there, a missing manifest still fails.
	if _, err := os.Stat(deployPath); os.IsNotExist(err) {
		t.Skipf("no deploy path beside the test binary: %v", err)
	}
	var manifest struct {
		Items []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"items"`
	}
	raw, err := os.ReadFile(filepath.Join(deployPath, "nvke-deploy.yaml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(raw, &manifest))
	require.NotEmpty(t, manifest.Items)

	installed := map[string]string{}
	for _, item := range manifest.Items {
		dir := filepath.Join(deployPath, item.Name)
		switch item.Type {
		case "helm":
			var release struct {
				Release struct {
					Namespace string `json:"namespace"`
				} `json:"release"`
			}
			raw, err := os.ReadFile(filepath.Join(dir, "release.yaml"))
			require.NoError(t, err)
			require.NoError(t, yaml.Unmarshal(raw, &release))
			require.NotEmpty(t, release.Release.Namespace, "item %s names no release namespace", item.Name)
			installed[release.Release.Namespace] = item.Name
		case "manifest":
			files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
			require.NoError(t, err)
			for _, file := range files {
				raw, err := os.ReadFile(file)
				require.NoError(t, err)
				for _, doc := range strings.Split(string(raw), "\n---") {
					var object struct {
						Kind     string `json:"kind"`
						Metadata struct {
							Namespace string `json:"namespace"`
						} `json:"metadata"`
					}
					require.NoError(t, yaml.Unmarshal([]byte(doc), &object), "%s", file)
					if slices.Contains([]string{"Deployment", "StatefulSet", "DaemonSet"}, object.Kind) {
						installed[object.Metadata.Namespace] = item.Name
					}
				}
			}
		}
	}

	listed := map[string]bool{}
	for _, ns := range siteNamespaces(controller.ServiceNamespace) {
		listed[ns.name] = true
		if strings.HasPrefix(ns.source, "deploy path item") {
			require.Contains(t, installed, ns.name, "%s is listed as coming from the deploy path, which no longer installs into it", ns.name)
		}
	}
	for ns, item := range installed {
		require.True(t, listed[ns], "deploy path item %s installs into %s, which siteNamespaces does not require", item, ns)
	}
}
