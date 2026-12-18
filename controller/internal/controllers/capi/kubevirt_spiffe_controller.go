// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package capi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	spirev1alpha1 "github.com/spiffe/spire-controller-manager/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/keys"
)

const (
	// CAPK's API is named rather than imported because its Go module pulls in
	// KubeVirt's module tree.
	kubeVirtInfraGroup      = "infrastructure.cluster.x-k8s.io"
	kubeVirtInfraAPIVersion = "v1alpha1"
	kubeVirtMachineKind     = "KubevirtMachine"
	kubeVirtClusterKind     = "KubevirtCluster"

	kubeVirtMachineNameLabel      = "capk.cluster.x-k8s.io/kubevirt-machine-name"
	kubeVirtMachineNamespaceLabel = "capk.cluster.x-k8s.io/kubevirt-machine-namespace"

	kubeVirtVMAPIVersion = "kubevirt.io/v1"
	kubeVirtVMKind       = "VirtualMachine"

	// Must match the DSX metadata sidecar's --svid-hint.
	kubeVirtSVIDHint = "dsx-imds-vm"

	metalLBAddressPoolAnnotation = "metallb.universe.tf/address-pool"
	namespaceNameLabel           = "kubernetes.io/metadata.name"

	infraKubeconfigSecretKey = "kubeconfig"
	infraNamespaceSecretKey  = "namespace"

	kubeVirtAgentFinalizer = "nvke.nvidia.com/kubevirt-agent-endpoint"

	// Infra-cluster objects (VirtualMachine, Service status) are not watched from here.
	kubeVirtRequeueAfter = 15 * time.Second
)

func isKubeVirtMachineRef(ref clusterv1.ContractVersionedObjectReference) bool {
	return ref.APIGroup == kubeVirtInfraGroup && ref.Kind == kubeVirtMachineKind
}

func newKubeVirtMachine() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: kubeVirtInfraGroup, Version: kubeVirtInfraAPIVersion, Kind: kubeVirtMachineKind})
	return obj
}

// KubeVirtSpiffeController creates the per-VM LoadBalancer Service (and
// ClusterSPIFFEID for metadataService nodes) in the infra cluster where CAPK
// runs VMs, and publishes the Service IP on the CAPI Machine.
type KubeVirtSpiffeController struct {
	k8sClient client.Client
	cfg       config.Config
	logger    *slog.Logger

	newInfraClient func(*rest.Config, client.Options) (client.Client, error)
}

func NewKubeVirtSpiffeController(k8sClient client.Client, cfg config.Config, logger *slog.Logger) *KubeVirtSpiffeController {
	return &KubeVirtSpiffeController{
		k8sClient: k8sClient,
		cfg:       cfg,
		logger:    logger,
	}
}

func KubeVirtMachineCRDInstalled(mapper meta.RESTMapper) (bool, error) {
	return crdInstalled(mapper, schema.GroupVersion{Group: kubeVirtInfraGroup, Version: kubeVirtInfraAPIVersion}, kubeVirtMachineKind)
}

func (c *KubeVirtSpiffeController) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(newKubeVirtMachine()).
		Watches(
			&clusterv1.Machine{},
			handler.EnqueueRequestsFromMapFunc(kubeVirtMachineRequestsForMachine),
			builder.WithPredicates(machineIdentityWatchPredicate()),
		).
		Named("kubevirt-spiffe").
		Complete(c)
}

func kubeVirtMachineRequestsForMachine(_ context.Context, obj client.Object) []reconcile.Request {
	machine, ok := obj.(*clusterv1.Machine)
	if !ok || !isKubeVirtMachineRef(machine.Spec.InfrastructureRef) || machine.Spec.InfrastructureRef.Name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{
		Namespace: machine.Namespace,
		Name:      machine.Spec.InfrastructureRef.Name,
	}}}
}

func (c *KubeVirtSpiffeController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := c.logger.With("namespace", req.Namespace, "kubevirtMachineName", req.Name)

	kubeVirtMachine := newKubeVirtMachine()
	if err := c.k8sClient.Get(ctx, req.NamespacedName, kubeVirtMachine); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get kubevirt machine: %w", err)
	}

	machine, err := util.GetOwnerMachine(ctx, c.k8sClient, metav1.ObjectMeta{
		Namespace:       kubeVirtMachine.GetNamespace(),
		OwnerReferences: kubeVirtMachine.GetOwnerReferences(),
	})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get owner machine: %w", err)
	}

	if kubeVirtMachine.GetDeletionTimestamp() != nil {
		return ctrl.Result{}, c.reconcileDelete(ctx, logger, kubeVirtMachine, machine)
	}

	if machine == nil {
		logger.Info("Waiting for Machine controller to set OwnerRef on KubevirtMachine")
		return ctrl.Result{}, nil
	}
	nodeID := keys.MachineHostID.Value(machine.GetAnnotations())
	if nodeID == "" {
		logger.Debug("Machine has no host-id annotation, skipping agent endpoint reconciliation")
		return ctrl.Result{}, nil
	}
	tokenSource, tokenSourceSet := keys.MachineAgentTokenSource.Get(machine.GetAnnotations())
	if !tokenSourceSet {
		logger.Info("Waiting for the agent token source annotation to be set on Machine", "nodeID", nodeID)
		return ctrl.Result{}, nil
	}

	if controllerutil.AddFinalizer(kubeVirtMachine, kubeVirtAgentFinalizer) {
		if err := c.k8sClient.Update(ctx, kubeVirtMachine); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to add finalizer to kubevirt machine: %w", err)
		}
	}

	infraClient, vmNamespace, err := c.infraCluster(ctx, kubeVirtMachine, machine)
	if err != nil {
		return ctrl.Result{}, err
	}

	vm := &unstructured.Unstructured{}
	vm.SetAPIVersion(kubeVirtVMAPIVersion)
	vm.SetKind(kubeVirtVMKind)
	if err := infraClient.Get(ctx, client.ObjectKey{Namespace: vmNamespace, Name: kubeVirtMachine.GetName()}, vm); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("Waiting for CAPK to create the VirtualMachine", "vmNamespace", vmNamespace)
			return ctrl.Result{RequeueAfter: kubeVirtRequeueAfter}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get VirtualMachine %s/%s: %w", vmNamespace, kubeVirtMachine.GetName(), err)
	}
	if vm.GetDeletionTimestamp() != nil {
		logger.Info("Waiting for the previous VirtualMachine with this name to finish deleting", "vmNamespace", vmNamespace)
		return ctrl.Result{RequeueAfter: kubeVirtRequeueAfter}, nil
	}

	service, err := c.buildService(kubeVirtMachine.GetName(), req.Namespace, nodeID, vmNamespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	service.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: kubeVirtVMAPIVersion,
		Kind:       kubeVirtVMKind,
		Name:       vm.GetName(),
		UID:        vm.GetUID(),
	}}
	if err := infraClient.Patch(ctx, service, client.Apply,
		client.FieldOwner(constants.FieldManagerKubeVirtSpiffe), client.ForceOwnership); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to apply node agent Service %s/%s: %w", service.Namespace, service.Name, err)
	}

	if db.NodeAgentTokenSource(tokenSource) == db.NodeAgentTokenSourceMetadataService {
		registration := c.buildClusterSPIFFEID(kubeVirtMachine.GetName(), req.Namespace, nodeID, vmNamespace)
		if err := infraClient.Patch(ctx, registration, client.Apply,
			client.FieldOwner(constants.FieldManagerKubeVirtSpiffe), client.ForceOwnership); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to apply node agent ClusterSPIFFEID %s: %w", registration.Name, err)
		}
	}

	if err := infraClient.Get(ctx, client.ObjectKeyFromObject(service), service); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get node agent Service %s/%s: %w", service.Namespace, service.Name, err)
	}
	dialAddress := loadBalancerAddress(service)
	if dialAddress == "" {
		logger.Info("Waiting for a load balancer address", "service", service.Name)
		return ctrl.Result{RequeueAfter: kubeVirtRequeueAfter}, nil
	}

	return ctrl.Result{}, c.recordDialAddress(ctx, logger, machine, dialAddress)
}

func (c *KubeVirtSpiffeController) reconcileDelete(
	ctx context.Context, logger *slog.Logger, kubeVirtMachine *unstructured.Unstructured, machine *clusterv1.Machine,
) error {
	if !controllerutil.ContainsFinalizer(kubeVirtMachine, kubeVirtAgentFinalizer) {
		return nil
	}
	if machine != nil {
		if nodeID := keys.MachineHostID.Value(machine.GetAnnotations()); nodeID != "" {
			infraClient, vmNamespace, err := c.infraCluster(ctx, kubeVirtMachine, machine)
			if err != nil {
				return err
			}
			name := kubeVirtAgentObjectName(nodeID)
			objects := []client.Object{
				&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: vmNamespace}},
				&spirev1alpha1.ClusterSPIFFEID{ObjectMeta: metav1.ObjectMeta{Name: name}},
			}
			for _, obj := range objects {
				if err := infraClient.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
					return fmt.Errorf("failed to delete node agent %T %s: %w", obj, obj.GetName(), err)
				}
			}
			logger.Info("Deleted node agent endpoint", "nodeID", nodeID, "vmNamespace", vmNamespace)
		}
	}
	controllerutil.RemoveFinalizer(kubeVirtMachine, kubeVirtAgentFinalizer)
	if err := c.k8sClient.Update(ctx, kubeVirtMachine); err != nil {
		return fmt.Errorf("failed to remove finalizer from kubevirt machine: %w", err)
	}
	return nil
}

func (c *KubeVirtSpiffeController) recordDialAddress(
	ctx context.Context, logger *slog.Logger, machine *clusterv1.Machine, dialAddress string,
) error {
	if keys.MachineAgentDialAddress.Value(machine.GetAnnotations()) == dialAddress {
		return nil
	}
	applyMachine := &clusterv1.Machine{
		TypeMeta: metav1.TypeMeta{
			APIVersion: clusterv1.GroupVersion.String(),
			Kind:       "Machine",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      machine.Name,
			Namespace: machine.Namespace,
			Annotations: map[string]string{
				keys.MachineAgentDialAddress.String(): dialAddress,
			},
		},
	}
	logger.Info("Applying Machine annotation", "machineName", applyMachine.Name,
		"annotation", keys.MachineAgentDialAddress.String(), "dialAddress", dialAddress)
	if err := c.k8sClient.Patch(ctx, applyMachine, client.Apply,
		client.FieldOwner(constants.FieldManagerKubeVirtSpiffe), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to apply machine: %w", err)
	}
	return nil
}

func loadBalancerAddress(service *corev1.Service) string {
	for _, ingress := range service.Status.LoadBalancer.Ingress {
		if ingress.IP != "" {
			return ingress.IP
		}
	}
	return ""
}

// Must stay within the 63-character Kubernetes Service name limit.
func kubeVirtAgentObjectName(nodeID string) string {
	return "nvke-node-agent-" + nodeID
}

func podSelector(machineName, machineNamespace string) map[string]string {
	return map[string]string{
		kubeVirtMachineNameLabel:      machineName,
		kubeVirtMachineNamespaceLabel: machineNamespace,
	}
}

func (c *KubeVirtSpiffeController) buildService(machineName, machineNamespace, nodeID, vmNamespace string) (*corev1.Service, error) {
	port, err := strconv.ParseInt(c.cfg.NodeAgent.Port, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("invalid node agent port %q: %w", c.cfg.NodeAgent.Port, err)
	}
	service := &corev1.Service{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      kubeVirtAgentObjectName(nodeID),
			Namespace: vmNamespace,
			Labels:    map[string]string{keys.NodeID.String(): nodeID},
		},
		Spec: corev1.ServiceSpec{
			Type:                  corev1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyLocal,
			Selector:              podSelector(machineName, machineNamespace),
			Ports: []corev1.ServicePort{{
				Name:       "node-agent",
				Protocol:   corev1.ProtocolTCP,
				Port:       int32(port),
				TargetPort: intstr.FromInt32(int32(port)),
			}},
		},
	}
	if pool := c.cfg.KubeVirtController.AddressPool; pool != "" {
		service.Annotations = map[string]string{metalLBAddressPoolAnnotation: pool}
	}
	return service, nil
}

func (c *KubeVirtSpiffeController) buildClusterSPIFFEID(
	machineName, machineNamespace, nodeID, vmNamespace string,
) *spirev1alpha1.ClusterSPIFFEID {
	tlsJWT := c.cfg.NodeAgent.TLSJWT
	selector := podSelector(machineName, machineNamespace)
	labels := map[string]string{keys.NodeID.String(): nodeID}
	return &spirev1alpha1.ClusterSPIFFEID{
		TypeMeta: metav1.TypeMeta{APIVersion: spirev1alpha1.SchemeGroupVersion.String(), Kind: "ClusterSPIFFEID"},
		ObjectMeta: metav1.ObjectMeta{
			Name:   kubeVirtAgentObjectName(nodeID),
			Labels: labels,
		},
		Spec: spirev1alpha1.ClusterSPIFFEIDSpec{
			SPIFFEIDTemplate: fmt.Sprintf("spiffe://{{ .TrustDomain }}/tenant/%s/service/%s/vm/%s",
				tlsJWT.SubjectTenant, tlsJWT.SubjectService, nodeID),
			ClassName:         c.cfg.KubeVirtController.SPIFFEIDClassName,
			Hint:              kubeVirtSVIDHint,
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceNameLabel: vmNamespace}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: selector},
		},
	}
}

// infraCluster mirrors CAPK's cluster resolution: KubevirtCluster's
// infraClusterSecretRef, or the management cluster when unset.
func (c *KubeVirtSpiffeController) infraCluster(
	ctx context.Context, kubeVirtMachine *unstructured.Unstructured, machine *clusterv1.Machine,
) (client.Client, string, error) {
	infraClient := c.k8sClient
	namespace := kubeVirtMachine.GetNamespace()

	ref, found, err := c.infraClusterSecretRef(ctx, machine)
	if err != nil {
		return nil, "", err
	}
	if found {
		infraClient, namespace, err = c.connectInfraCluster(ctx, ref, kubeVirtMachine.GetNamespace())
		if err != nil {
			return nil, "", err
		}
	}

	templateNamespace, _, err := unstructured.NestedString(kubeVirtMachine.Object,
		"spec", "virtualMachineTemplate", "metadata", "namespace")
	if err != nil {
		return nil, "", fmt.Errorf("failed to read KubevirtMachine %s/%s VM template namespace: %w",
			kubeVirtMachine.GetNamespace(), kubeVirtMachine.GetName(), err)
	}
	if templateNamespace != "" {
		namespace = templateNamespace
	}
	return infraClient, namespace, nil
}

func (c *KubeVirtSpiffeController) infraClusterSecretRef(
	ctx context.Context, machine *clusterv1.Machine,
) (client.ObjectKey, bool, error) {
	kubeVirtCluster := &unstructured.Unstructured{}
	kubeVirtCluster.SetGroupVersionKind(schema.GroupVersionKind{
		Group: kubeVirtInfraGroup, Version: kubeVirtInfraAPIVersion, Kind: kubeVirtClusterKind,
	})
	key := client.ObjectKey{Namespace: machine.Namespace, Name: machine.Spec.ClusterName}
	if err := c.k8sClient.Get(ctx, key, kubeVirtCluster); err != nil {
		if apierrors.IsNotFound(err) {
			return client.ObjectKey{}, false, nil
		}
		return client.ObjectKey{}, false, fmt.Errorf("failed to get KubevirtCluster %s: %w", key, err)
	}
	ref, found, err := unstructured.NestedStringMap(kubeVirtCluster.Object, "spec", "infraClusterSecretRef")
	if err != nil {
		return client.ObjectKey{}, false, fmt.Errorf("failed to read infraClusterSecretRef on %s: %w", key, err)
	}
	if !found || ref["name"] == "" {
		return client.ObjectKey{}, false, nil
	}
	namespace := ref["namespace"]
	if namespace == "" {
		namespace = machine.Namespace
	}
	return client.ObjectKey{Namespace: namespace, Name: ref["name"]}, true, nil
}

func (c *KubeVirtSpiffeController) connectInfraCluster(
	ctx context.Context, ref client.ObjectKey, defaultNamespace string,
) (client.Client, string, error) {
	secret := &corev1.Secret{}
	if err := c.k8sClient.Get(ctx, ref, secret); err != nil {
		return nil, "", fmt.Errorf("failed to get infra cluster kubeconfig Secret %s: %w", ref, err)
	}
	kubeconfig, ok := secret.Data[infraKubeconfigSecretKey]
	if !ok {
		return nil, "", fmt.Errorf("infra cluster Secret %s has no %q key", ref, infraKubeconfigSecretKey)
	}
	clientConfig, err := clientcmd.NewClientConfigFromBytes(kubeconfig)
	if err != nil {
		return nil, "", fmt.Errorf("failed to parse infra cluster kubeconfig: %w", err)
	}
	restConfig, err := clientConfig.ClientConfig()
	if err != nil {
		return nil, "", fmt.Errorf("failed to build infra cluster REST config: %w", err)
	}
	namespace, _, err := clientConfig.Namespace()
	if err != nil {
		return nil, "", fmt.Errorf("failed to resolve infra cluster namespace: %w", err)
	}
	if namespace == "" {
		namespace = defaultNamespace
	}
	if ns, ok := secret.Data[infraNamespaceSecretKey]; ok {
		namespace = strings.TrimSpace(string(ns))
	}

	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), spirev1alpha1.AddToScheme(scheme)); err != nil {
		return nil, "", fmt.Errorf("failed to build infra cluster client scheme: %w", err)
	}
	newClient := c.newInfraClient
	if newClient == nil {
		newClient = client.New
	}
	infraClient, err := newClient(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return nil, "", fmt.Errorf("failed to create infra cluster client: %w", err)
	}
	return infraClient, namespace, nil
}
