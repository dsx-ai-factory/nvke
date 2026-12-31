// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/external"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	controlplanev1alpha1 "github.com/dsx-ai-factory/nvke/controller/control-plane/api/v1alpha1"
	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
)

// NVKEControlPlaneReconciler reconciles a NVKEControlPlane object.
type NVKEControlPlaneReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// APIReader reads the infrastructure template and its CRD metadata without the manager's cache, which
	// would need cluster-wide list and watch on CustomResourceDefinitions. When nil, Client is used.
	APIReader client.Reader
}

// templateReader returns the reader used for infrastructure templates.
func (r *NVKEControlPlaneReconciler) templateReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=nvkecontrolplanes,verbs=get;list;watch
// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=nvkecontrolplanes/finalizers,verbs=update
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=*,verbs=get;create
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// It creates the Machines and infrastructure Machines a NVKEControlPlane is missing, paced by
// spec.lifecycle.provisioning.maxInFlight. It does not write status, join Machines or scale down.
// Objects that are gone, being deleted, or paused are skipped, as are those whose Cluster is
// missing, paused, or not yet infrastructure provisioned.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/reconcile
func (r *NVKEControlPlaneReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	cp := &controlplanev1alpha1.NVKEControlPlane{}
	if err := r.Get(ctx, req.NamespacedName, cp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !cp.DeletionTimestamp.IsZero() {
		log.V(1).Info("NVKEControlPlane is being deleted, skipping")
		return ctrl.Result{}, nil
	}
	if annotations.HasPaused(cp) {
		log.V(1).Info("NVKEControlPlane is paused, skipping")
		return ctrl.Result{}, nil
	}

	cluster, err := util.GetOwnerCluster(ctx, r.Client, cp.ObjectMeta)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("getting the owner Cluster: %w", err)
	}
	if cluster == nil {
		log.V(1).Info("Cluster has not set its owner reference on the NVKEControlPlane yet, skipping")
		return ctrl.Result{}, nil
	}
	if !cluster.DeletionTimestamp.IsZero() {
		log.V(1).Info("Cluster is being deleted, skipping")
		return ctrl.Result{}, nil
	}
	if annotations.IsPaused(cluster, cp) {
		log.V(1).Info("Cluster is paused, skipping")
		return ctrl.Result{}, nil
	}
	if !ptr.Deref(cluster.Status.Initialization.InfrastructureProvisioned, false) {
		log.V(1).Info("Cluster infrastructure is not provisioned yet, skipping")
		return ctrl.Result{}, nil
	}

	return ctrl.Result{}, r.reconcileReplicas(ctx, cp, cluster)
}

// reconcileReplicas creates the replicas that have no Machine yet, lowest ordinal first, while fewer
// than maxInFlight owned Machines are still waiting on their infrastructure.
func (r *NVKEControlPlaneReconciler) reconcileReplicas(
	ctx context.Context,
	cp *controlplanev1alpha1.NVKEControlPlane,
	cluster *clusterv1.Cluster,
) error {
	machines := &clusterv1.MachineList{}
	if err := r.List(ctx, machines, client.InNamespace(cp.Namespace), client.MatchingLabels{clusterv1.ClusterNameLabel: cluster.Name}); err != nil {
		return fmt.Errorf("listing Machines: %w", err)
	}
	owned := make([]clusterv1.Machine, 0, len(machines.Items))
	present := map[string]bool{}
	inFlight := 0
	for _, m := range machines.Items {
		if !metav1.IsControlledBy(&m, cp) {
			continue
		}
		owned = append(owned, m)
		present[m.Name] = true
		if !ptr.Deref(m.Status.Initialization.InfrastructureProvisioned, false) {
			inFlight++
		}
	}

	budget := int(max(cp.Spec.Lifecycle.Provisioning.MaxInFlight, 1)) - inFlight
	domains := make([]string, 0, len(cluster.Status.FailureDomains))
	for _, d := range cluster.Status.FailureDomains {
		// Like KubeadmControlPlane, use only the domains the Cluster marks as able to host control plane Machines.
		if ptr.Deref(d.ControlPlane, false) {
			domains = append(domains, d.Name)
		}
	}

	for i := 0; i < int(ptr.Deref(cp.Spec.Replicas, 0)) && budget > 0; i++ {
		name := replicaName(cp.Name, i)
		if present[name] {
			continue
		}
		infraRef, err := r.createInfraMachine(ctx, cp, cluster, name)
		if err != nil {
			return err
		}
		machine := buildMachine(cp, cluster.Name, name, infraRef, pickFailureDomain(domains, owned))
		if err := r.Create(ctx, machine); err != nil {
			return fmt.Errorf("creating Machine %s: %w", name, err)
		}
		owned = append(owned, *machine)
		budget--
	}
	return nil
}

// createInfraMachine clones the infrastructure template into an infrastructure Machine for a replica.
// An infrastructure Machine that already exists, as after a crash before the Machine was created, is reused.
func (r *NVKEControlPlaneReconciler) createInfraMachine(
	ctx context.Context,
	cp *controlplanev1alpha1.NVKEControlPlane,
	cluster *clusterv1.Cluster,
	name string,
) (clusterv1.ContractVersionedObjectReference, error) {
	template, err := external.GetObjectFromContractVersionedRef(ctx, r.templateReader(), cp.Spec.MachineTemplate.Spec.InfrastructureRef, cp.Namespace)
	if err != nil {
		return clusterv1.ContractVersionedObjectReference{}, fmt.Errorf("getting the infrastructure template: %w", err)
	}

	labels := maps.Clone(cp.Spec.MachineTemplate.ObjectMeta.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	maps.Copy(labels, shared.MachineLabels(cluster.Name, true))

	infra, err := external.GenerateTemplate(&external.GenerateTemplateInput{
		Template: template,
		TemplateRef: &corev1.ObjectReference{
			APIVersion: template.GetAPIVersion(),
			Kind:       template.GetKind(),
			Name:       template.GetName(),
			Namespace:  template.GetNamespace(),
		},
		Namespace:   cp.Namespace,
		Name:        name,
		ClusterName: cluster.Name,
		OwnerRef:    metav1.NewControllerRef(cp, controlplanev1alpha1.GroupVersion.WithKind("NVKEControlPlane")),
		Labels:      labels,
		Annotations: cp.Spec.MachineTemplate.ObjectMeta.Annotations,
	})
	if err != nil {
		return clusterv1.ContractVersionedObjectReference{}, fmt.Errorf("generating infrastructure Machine %s: %w", name, err)
	}
	if err := r.Create(ctx, infra); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return clusterv1.ContractVersionedObjectReference{}, fmt.Errorf("creating infrastructure Machine %s: %w", name, err)
		}
		if err := r.checkReusableInfraMachine(ctx, cp, infra); err != nil {
			return clusterv1.ContractVersionedObjectReference{}, err
		}
	}

	return clusterv1.ContractVersionedObjectReference{
		APIGroup: infra.GroupVersionKind().Group,
		Kind:     infra.GetKind(),
		Name:     infra.GetName(),
	}, nil
}

// checkReusableInfraMachine accepts an infrastructure Machine that already has the replica's name only when it
// is not being deleted and is either unowned or controlled by this control plane. Anything else is an error, so
// a Machine is never pointed at an object that is going away or belongs to something else.
func (r *NVKEControlPlaneReconciler) checkReusableInfraMachine(
	ctx context.Context,
	cp *controlplanev1alpha1.NVKEControlPlane,
	want *unstructured.Unstructured,
) error {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(want.GroupVersionKind())
	if err := r.Get(ctx, client.ObjectKeyFromObject(want), existing); err != nil {
		return fmt.Errorf("getting existing infrastructure Machine %s: %w", want.GetName(), err)
	}
	if !existing.GetDeletionTimestamp().IsZero() {
		return fmt.Errorf("infrastructure Machine %s is being deleted", want.GetName())
	}
	if owner := metav1.GetControllerOf(existing); owner != nil && owner.UID != cp.UID {
		return fmt.Errorf("infrastructure Machine %s is controlled by %s %s, not this control plane", want.GetName(), owner.Kind, owner.Name)
	}
	return nil
}

// clusterToControlPlane maps a Cluster to the NVKEControlPlane it references, so a change to the
// Cluster, such as infrastructure becoming provisioned, triggers a reconcile.
func clusterToControlPlane(_ context.Context, obj client.Object) []reconcile.Request {
	cluster, ok := obj.(*clusterv1.Cluster)
	if !ok {
		return nil
	}
	ref := cluster.Spec.ControlPlaneRef
	if ref.APIGroup != controlplanev1alpha1.GroupName || ref.Kind != "NVKEControlPlane" || ref.Name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: cluster.Namespace, Name: ref.Name}}}
}

// SetupWithManager sets up the controller with the Manager. It also reconciles when an owned Machine
// changes, such as its infrastructure becoming provisioned, and when the owner Cluster changes.
func (r *NVKEControlPlaneReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&controlplanev1alpha1.NVKEControlPlane{}).
		Owns(&clusterv1.Machine{}).
		Watches(&clusterv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(clusterToControlPlane)).
		Named("nvkecontrolplane").
		Complete(r)
}
