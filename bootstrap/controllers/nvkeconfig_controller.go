// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	corev1apply "k8s.io/client-go/applyconfigurations/core/v1"
	metav1apply "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capiutil "sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	bootstrapv1 "github.com/dsx-ai-factory/nvke/bootstrap/api/v1alpha1"
	"github.com/dsx-ai-factory/nvke/bootstrap/internal/cloudinit"
	"github.com/dsx-ai-factory/nvke/bootstrap/internal/config"
	"github.com/dsx-ai-factory/nvke/bootstrap/internal/identity"
	"github.com/dsx-ai-factory/nvke/bootstrap/internal/join"
)

const (
	requeueWaitInterval    = 10 * time.Second
	fieldManagerNVKEConfig = "nvkeconfig-controller"
	rootFileOwner          = "root:root"
	capiSentinelCommand    = "mkdir -p /run/cluster-api && echo success > /run/cluster-api/bootstrap-success.complete"
)

var (
	nvkeConfigOwnedConditions = []string{
		bootstrapv1.ReadyCondition,
		bootstrapv1.PausedCondition,
		bootstrapv1.DataSecretAvailableCondition,
		clusterv1.DeletingCondition,
	}

	errClusterCANotReady = errors.New("cluster CA secret not ready")
	errSecretNotReady    = errors.New("secret not ready")
)

type workerUserDataInput struct {
	nvkeConfig    *bootstrapv1.NVKEConfig
	machine       *clusterv1.Machine
	cluster       *clusterv1.Cluster
	caCertPEM     []byte
	bootstrapCred identity.BootstrapCredential
	operatorFiles []bootstrapv1.File
	users         []bootstrapv1.User
	clusterDNS    []string
}

// NVKEConfigReconciler reconciles NVKEConfig objects into worker cloud-init
// bootstrap Secrets per the Cluster API v1beta2 bootstrap contract.
type NVKEConfigReconciler struct {
	client.Client
	Config config.Config
}

// +kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=nvkeconfigs,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=nvkeconfigs/status,verbs=update;patch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;clusters/status;machines;machines/status,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;create;patch

// Reconcile renders worker cloud-init bootstrap data for an NVKEConfig.
func (r *NVKEConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	log := ctrl.LoggerFrom(ctx)

	var nvkeConfig bootstrapv1.NVKEConfig
	if err := r.Get(ctx, req.NamespacedName, &nvkeConfig); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	patchHelper, err := patch.NewHelper(&nvkeConfig, r.Client)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("create nvkeconfig patch helper: %w", err)
	}
	defer func() {
		if conditionErr := setNVKEConfigConditions(&nvkeConfig); conditionErr != nil {
			retErr = errors.Join(retErr, conditionErr)
		}
		patchOpts := []patch.Option{patch.WithOwnedConditions{Conditions: nvkeConfigOwnedConditions}}
		if retErr == nil {
			patchOpts = append(patchOpts, patch.WithStatusObservedGeneration{})
		}
		if patchErr := patchHelper.Patch(ctx, &nvkeConfig, patchOpts...); client.IgnoreNotFound(patchErr) != nil {
			retErr = errors.Join(retErr, patchErr)
		}
	}()

	if !nvkeConfig.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	machine, err := capiutil.GetOwnerMachine(ctx, r.Client, nvkeConfig.ObjectMeta)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("getting owning Machine: %w", err)
	}

	var cluster *clusterv1.Cluster
	if machine != nil {
		cluster, err = capiutil.GetClusterByName(ctx, r.Client, machine.Namespace, machine.Spec.ClusterName)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("getting Cluster %s/%s: %w", machine.Namespace, machine.Spec.ClusterName, err)
		}
	}

	if setPausedCondition(&nvkeConfig, cluster) {
		log.V(1).Info("Reconciliation is paused")
		return ctrl.Result{}, nil
	}

	if machine == nil {
		setDataSecretCondition(&nvkeConfig, metav1.ConditionFalse, bootstrapv1.DataSecretNotAvailableReason, "Waiting for owning Machine")
		return ctrl.Result{}, nil
	}

	if cluster == nil {
		setDataSecretCondition(&nvkeConfig, metav1.ConditionFalse, bootstrapv1.DataSecretNotAvailableReason, fmt.Sprintf("Waiting for Cluster %s/%s", machine.Namespace, machine.Spec.ClusterName))
		return ctrl.Result{}, nil
	}

	if capiutil.IsControlPlaneMachine(machine) {
		setDataSecretCondition(&nvkeConfig, metav1.ConditionFalse, bootstrapv1.InvalidConfigurationReason, "NVKEConfig only supports worker Machines")
		return ctrl.Result{}, nil
	}

	if setExistingDataSecretStatus(&nvkeConfig, machine) {
		setDataSecretCondition(&nvkeConfig, metav1.ConditionTrue, bootstrapv1.DataSecretAvailableReason, "")
		return ctrl.Result{}, nil
	}

	return r.reconcileBootstrapDataSecret(ctx, &nvkeConfig, machine, cluster)
}

// setExistingDataSecretStatus returns true when a bootstrap Secret already
// exists (restoring status from Machine.spec if needed) and no new Secret should be generated.
func setExistingDataSecretStatus(nvkeConfig *bootstrapv1.NVKEConfig, machine *clusterv1.Machine) bool {
	nvkeConfigHasDataSecret := ptr.Deref(nvkeConfig.Status.Initialization.DataSecretCreated, false) && nvkeConfig.Status.DataSecretName != ""
	machineDataSecretName := ptr.Deref(machine.Spec.Bootstrap.DataSecretName, "")

	if !nvkeConfigHasDataSecret && machineDataSecretName == "" {
		return false
	}

	if !nvkeConfigHasDataSecret && machineDataSecretName != "" {
		// Restore status from Machine.spec after a clusterctl pivot or backup restore, which drops status subresources.
		nvkeConfig.Status.Initialization.DataSecretCreated = new(true)
		nvkeConfig.Status.DataSecretName = machineDataSecretName
	}

	return true
}

func (r *NVKEConfigReconciler) reconcileBootstrapDataSecret(ctx context.Context, nvkeConfig *bootstrapv1.NVKEConfig, machine *clusterv1.Machine, cluster *clusterv1.Cluster) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	if !cluster.Spec.ControlPlaneEndpoint.IsValid() {
		setDataSecretCondition(nvkeConfig, metav1.ConditionFalse, bootstrapv1.DataSecretNotAvailableReason, "Waiting for Cluster.spec.controlPlaneEndpoint")
		return ctrl.Result{}, nil
	}

	caCertPEM, err := r.getClusterCA(ctx, cluster)
	if err != nil {
		if errors.Is(err, errClusterCANotReady) {
			setDataSecretCondition(nvkeConfig, metav1.ConditionFalse, bootstrapv1.DataSecretNotAvailableReason, err.Error())
			return ctrl.Result{RequeueAfter: requeueWaitInterval}, nil
		}
		setDataSecretCondition(nvkeConfig, metav1.ConditionFalse, bootstrapv1.DataSecretGenerationFailedReason, err.Error())
		return ctrl.Result{}, err
	}

	bootstrapCred, err := identity.Resolve(nvkeConfig)
	if err != nil {
		setDataSecretCondition(nvkeConfig, metav1.ConditionFalse, bootstrapv1.InvalidConfigurationReason, err.Error())
		return ctrl.Result{}, nil
	}

	operatorFiles, err := r.resolveFiles(ctx, nvkeConfig)
	if err != nil {
		setDataSecretCondition(nvkeConfig, metav1.ConditionFalse, bootstrapv1.DataSecretGenerationFailedReason, err.Error())
		if errors.Is(err, errSecretNotReady) {
			return ctrl.Result{RequeueAfter: requeueWaitInterval}, nil
		}
		return ctrl.Result{}, err
	}

	users, err := r.resolveUsers(ctx, nvkeConfig)
	if err != nil {
		setDataSecretCondition(nvkeConfig, metav1.ConditionFalse, bootstrapv1.DataSecretGenerationFailedReason, err.Error())
		if errors.Is(err, errSecretNotReady) {
			return ctrl.Result{RequeueAfter: requeueWaitInterval}, nil
		}
		return ctrl.Result{}, err
	}

	clusterDNS := r.Config.ClusterDNSOverride
	if len(clusterDNS) == 0 {
		clusterDNS, err = join.DeriveClusterDNS(cluster.Spec.ClusterNetwork.Services.CIDRBlocks)
		if err != nil {
			setDataSecretCondition(nvkeConfig, metav1.ConditionFalse, bootstrapv1.InvalidConfigurationReason, err.Error())
			return ctrl.Result{}, nil
		}
	}

	userData, err := r.renderWorkerUserData(workerUserDataInput{
		nvkeConfig:    nvkeConfig,
		machine:       machine,
		cluster:       cluster,
		caCertPEM:     caCertPEM,
		bootstrapCred: bootstrapCred,
		operatorFiles: operatorFiles,
		users:         users,
		clusterDNS:    clusterDNS,
	})
	if err != nil {
		setDataSecretCondition(nvkeConfig, metav1.ConditionFalse, bootstrapv1.DataSecretGenerationFailedReason, err.Error())
		return ctrl.Result{}, err
	}

	if err := r.applyBootstrapDataSecret(ctx, nvkeConfig, cluster, userData); err != nil {
		setDataSecretCondition(nvkeConfig, metav1.ConditionFalse, bootstrapv1.DataSecretGenerationFailedReason, err.Error())
		return ctrl.Result{}, err
	}

	nvkeConfig.Status.DataSecretName = nvkeConfig.Name
	nvkeConfig.Status.Initialization.DataSecretCreated = new(true)
	setDataSecretCondition(nvkeConfig, metav1.ConditionTrue, bootstrapv1.DataSecretAvailableReason, "")

	log.Info("Applied worker bootstrap data secret", "secret", nvkeConfig.Status.DataSecretName, "cluster", cluster.Name, "machine", machine.Name)
	return ctrl.Result{}, nil
}

func (r *NVKEConfigReconciler) renderWorkerUserData(in workerUserDataInput) ([]byte, error) {
	dnsDomain := in.cluster.Spec.ClusterNetwork.ServiceDomain
	if dnsDomain == "" {
		dnsDomain = r.Config.DefaultDNSDomain
	}

	criSocket := in.nvkeConfig.Spec.NodeRegistration.CRISocket
	if criSocket == "" {
		criSocket = r.Config.DefaultCRISocket
	}

	kubeletConfigYAML, err := join.RenderKubeletConfiguration(join.KubeletConfigInput{
		CertificatesDir: config.DefaultCertificatesDir,
		ClusterDomain:   dnsDomain,
		ClusterDNS:      in.clusterDNS,
		CRISocket:       criSocket,
	})
	if err != nil {
		return nil, fmt.Errorf("rendering KubeletConfiguration: %w", err)
	}

	nodeName := in.nvkeConfig.Spec.NodeRegistration.Name
	if nodeName == "" {
		nodeName = in.machine.Name
	}

	kubeletSystemdDropIn := join.RenderKubeletSystemdDropIn(join.KubeletDropInInput{
		BootstrapKubeconfigPath: in.bootstrapCred.KubeconfigPath,
		KubeletKubeconfigPath:   config.DefaultKubeletKubeconfigPath,
		KubeletConfigPath:       config.DefaultKubeletConfigPath,
		KubeletDropInDir:        config.DefaultKubeletDropInDir,
		NodeName:                nodeName,
		KubeletExtraArgs:        in.nvkeConfig.Spec.NodeRegistration.KubeletExtraArgs,
	})

	caCertPath := path.Join(config.DefaultCertificatesDir, "ca.crt")
	disableAfterJoin := ptr.Deref(in.nvkeConfig.Spec.NodeRegistration.DisableAfterJoin, true)

	bootstrapScript := join.RenderBootstrapScript(join.BootstrapScriptInput{
		CACertPath:                 caCertPath,
		BootstrapKubeconfigPath:    in.bootstrapCred.KubeconfigPath,
		KubeletKubeconfigPath:      config.DefaultKubeletKubeconfigPath,
		KubeletConfigPath:          config.DefaultKubeletConfigPath,
		KubeletDropInDir:           config.DefaultKubeletDropInDir,
		CRISocket:                  criSocket,
		NodeName:                   nodeName,
		CleanupBootstrapKubeconfig: in.bootstrapCred.CleanupKubeconfig,
		DisableAfterJoin:           disableAfterJoin,
	})

	writeFiles := slices.Concat(
		in.bootstrapCred.Files,
		[]bootstrapv1.File{
			{
				Path:        caCertPath,
				Owner:       rootFileOwner,
				Permissions: "0644",
				Content:     string(in.caCertPEM),
			},
			{
				Path:        config.DefaultKubeletConfigPath,
				Owner:       rootFileOwner,
				Permissions: "0640",
				Content:     string(kubeletConfigYAML),
			},
			{
				Path:        config.DefaultKubeletSystemdDropInPath,
				Owner:       rootFileOwner,
				Permissions: "0600",
				Content:     kubeletSystemdDropIn,
			},
			{
				Path:        config.DefaultBootstrapScriptPath,
				Owner:       rootFileOwner,
				Permissions: "0750",
				Content:     bootstrapScript,
			},
		},
		in.operatorFiles,
	)

	runCommands := slices.Concat(
		[]string{"mkdir -p " + config.DefaultKubeletDropInDir},
		in.nvkeConfig.Spec.PreBootstrapCommands,
		in.bootstrapCred.PreJoinCommands,
		[]string{config.DefaultJoinCommand + " && " + capiSentinelCommand},
		in.nvkeConfig.Spec.PostBootstrapCommands,
	)

	userData, err := cloudinit.Render(cloudinit.Input{
		ClusterName:  in.cluster.Name,
		MachineName:  in.machine.Name,
		WriteFiles:   writeFiles,
		BootCommands: in.nvkeConfig.Spec.BootCommands,
		RunCommands:  runCommands,
		Users:        in.users,
		NTP:          in.nvkeConfig.Spec.NTP,
		DiskSetup:    in.nvkeConfig.Spec.DiskSetup,
		Mounts:       in.nvkeConfig.Spec.Mounts,
	})
	if err != nil {
		return nil, fmt.Errorf("rendering worker cloud-init: %w", err)
	}
	return userData, nil
}

func (r *NVKEConfigReconciler) getClusterCA(ctx context.Context, cluster *clusterv1.Cluster) ([]byte, error) {
	secretName := cluster.Name + "-ca"
	s := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: secretName}, s); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: Secret %s/%s not found", errClusterCANotReady, cluster.Namespace, secretName)
		}
		return nil, fmt.Errorf("getting cluster CA Secret %s/%s: %w", cluster.Namespace, secretName, err)
	}
	caCert := s.Data["tls.crt"]
	if len(caCert) == 0 {
		return nil, fmt.Errorf("%w: Secret %s/%s has empty tls.crt", errClusterCANotReady, cluster.Namespace, secretName)
	}
	return caCert, nil
}

func (r *NVKEConfigReconciler) resolveFiles(ctx context.Context, nvkeConfig *bootstrapv1.NVKEConfig) ([]bootstrapv1.File, error) {
	out := make([]bootstrapv1.File, 0, len(nvkeConfig.Spec.Files))
	for _, f := range nvkeConfig.Spec.Files {
		if f.ContentFrom.IsDefined() {
			data, err := r.readSecretKey(ctx, nvkeConfig.Namespace, f.ContentFrom.Secret.Name, f.ContentFrom.Secret.Key)
			if err != nil {
				return nil, fmt.Errorf("resolving file %q: %w", f.Path, err)
			}
			f.Content = string(data)
			f.ContentFrom = bootstrapv1.FileSource{}
		}
		out = append(out, f)
	}
	return out, nil
}

func (r *NVKEConfigReconciler) resolveUsers(ctx context.Context, nvkeConfig *bootstrapv1.NVKEConfig) ([]bootstrapv1.User, error) {
	out := make([]bootstrapv1.User, 0, len(nvkeConfig.Spec.Users))
	for _, u := range nvkeConfig.Spec.Users {
		if u.PasswdFrom.IsDefined() {
			data, err := r.readSecretKey(ctx, nvkeConfig.Namespace, u.PasswdFrom.Secret.Name, u.PasswdFrom.Secret.Key)
			if err != nil {
				return nil, fmt.Errorf("resolving password for user %q: %w", u.Name, err)
			}
			u.Passwd = string(data)
			u.PasswdFrom = bootstrapv1.PasswdSource{}
		}
		out = append(out, u)
	}
	return out, nil
}

func (r *NVKEConfigReconciler) readSecretKey(ctx context.Context, namespace, name, key string) ([]byte, error) {
	s := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, s); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: Secret %s/%s not found", errSecretNotReady, namespace, name)
		}
		return nil, err
	}
	data, ok := s.Data[key]
	if !ok {
		return nil, fmt.Errorf("%w: Secret %s/%s missing key %q", errSecretNotReady, namespace, name, key)
	}
	return data, nil
}

func (r *NVKEConfigReconciler) applyBootstrapDataSecret(ctx context.Context, nvkeConfig *bootstrapv1.NVKEConfig, cluster *clusterv1.Cluster, data []byte) error {
	secret := corev1apply.Secret(nvkeConfig.Name, nvkeConfig.Namespace).
		WithLabels(map[string]string{
			clusterv1.ClusterNameLabel: cluster.Name,
		}).
		WithOwnerReferences(
			metav1apply.OwnerReference().
				WithAPIVersion(bootstrapv1.GroupVersion.String()).
				WithKind("NVKEConfig").
				WithName(nvkeConfig.Name).
				WithUID(nvkeConfig.UID).
				WithController(true),
		).
		WithType(clusterv1.ClusterSecretType).
		WithData(map[string][]byte{
			"value":  data,
			"format": []byte(bootstrapv1.CloudConfigFormat),
		})

	if err := r.Apply(
		ctx,
		secret,
		client.FieldOwner(fieldManagerNVKEConfig),
		client.ForceOwnership,
	); err != nil {
		return fmt.Errorf("applying bootstrap data Secret %s/%s: %w", nvkeConfig.Namespace, nvkeConfig.Name, err)
	}
	return nil
}

func setPausedCondition(nvkeConfig *bootstrapv1.NVKEConfig, cluster *clusterv1.Cluster) bool {
	clusterPaused := cluster != nil && ptr.Deref(cluster.Spec.Paused, false)
	configPaused := annotations.HasPaused(nvkeConfig)
	if clusterPaused || configPaused {
		var messages []string
		if clusterPaused {
			messages = append(messages, "Cluster spec.paused is set to true")
		}
		if configPaused {
			messages = append(messages, "NVKEConfig has the cluster.x-k8s.io/paused annotation")
		}
		conditions.Set(nvkeConfig, metav1.Condition{
			Type:    bootstrapv1.PausedCondition,
			Status:  metav1.ConditionTrue,
			Reason:  bootstrapv1.PausedReason,
			Message: strings.Join(messages, ", "),
		})
		if !conditions.Has(nvkeConfig, bootstrapv1.DataSecretAvailableCondition) {
			setDataSecretCondition(nvkeConfig, metav1.ConditionFalse, bootstrapv1.DataSecretNotAvailableReason, "Reconciliation is paused")
		}
		return true
	}
	conditions.Set(nvkeConfig, metav1.Condition{
		Type:   bootstrapv1.PausedCondition,
		Status: metav1.ConditionFalse,
		Reason: bootstrapv1.NotPausedReason,
	})
	return false
}

func setDataSecretCondition(nvkeConfig *bootstrapv1.NVKEConfig, status metav1.ConditionStatus, reason, message string) {
	conditions.Set(nvkeConfig, metav1.Condition{
		Type:    bootstrapv1.DataSecretAvailableCondition,
		Status:  status,
		Reason:  reason,
		Message: message,
	})
}

func setNVKEConfigConditions(nvkeConfig *bootstrapv1.NVKEConfig) error {
	if nvkeConfig.DeletionTimestamp.IsZero() {
		conditions.Set(nvkeConfig, metav1.Condition{
			Type:   clusterv1.DeletingCondition,
			Status: metav1.ConditionFalse,
			Reason: clusterv1.NotDeletingReason,
		})
	} else {
		conditions.Set(nvkeConfig, metav1.Condition{
			Type:   clusterv1.DeletingCondition,
			Status: metav1.ConditionTrue,
			Reason: clusterv1.DeletingReason,
		})
	}

	if err := conditions.SetSummaryCondition(
		nvkeConfig,
		nvkeConfig,
		bootstrapv1.ReadyCondition,
		conditions.ForConditionTypes{
			bootstrapv1.DataSecretAvailableCondition,
		},
		conditions.CustomMergeStrategy{
			MergeStrategy: conditions.DefaultMergeStrategy(
				conditions.ComputeReasonFunc(conditions.GetDefaultComputeMergeReasonFunc(
					bootstrapv1.NotReadyReason,
					bootstrapv1.ReadyUnknownReason,
					bootstrapv1.ReadyReason,
				)),
			),
		},
	); err != nil {
		return fmt.Errorf("summarize NVKEConfig Ready condition: %w", err)
	}
	return nil
}

// SetupWithManager registers the reconciler and watches for Machine and Cluster changes.
func (r *NVKEConfigReconciler) SetupWithManager(mgr ctrl.Manager, wrappers ...func(reconcile.Reconciler) reconcile.Reconciler) error {
	var reconciler reconcile.Reconciler = r
	for _, wrap := range wrappers {
		reconciler = wrap(reconciler)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&bootstrapv1.NVKEConfig{}).
		Watches(
			&clusterv1.Machine{},
			handler.EnqueueRequestsFromMapFunc(nvkeConfigRequestForMachine),
			builder.WithPredicates(machineWatchPredicate()),
		).
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(r.nvkeConfigRequestsForCluster),
			builder.WithPredicates(clusterWatchPredicate()),
		).
		Named("nvkeconfig").
		Complete(reconciler)
}

func nvkeConfigRequestForMachine(_ context.Context, obj client.Object) []reconcile.Request {
	machine, ok := obj.(*clusterv1.Machine)
	if !ok {
		return nil
	}
	if !isNVKEConfigRef(machine.Spec.Bootstrap.ConfigRef) {
		return nil
	}
	return []reconcile.Request{{
		Namespace: machine.Namespace,
		Name:      machine.Spec.Bootstrap.ConfigRef.Name,
	}}
}

func (r *NVKEConfigReconciler) nvkeConfigRequestsForCluster(ctx context.Context, obj client.Object) []reconcile.Request {
	cluster, ok := obj.(*clusterv1.Cluster)
	if !ok {
		return nil
	}
	machineList := &clusterv1.MachineList{}
	if err := r.List(ctx, machineList,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels{clusterv1.ClusterNameLabel: cluster.Name},
	); err != nil {
		return nil
	}

	reqs := make([]reconcile.Request, 0, len(machineList.Items))
	for i := range machineList.Items {
		ref := machineList.Items[i].Spec.Bootstrap.ConfigRef
		if isNVKEConfigRef(ref) {
			reqs = append(reqs, reconcile.Request{
				Namespace: machineList.Items[i].Namespace,
				Name:      ref.Name,
			})
		}
	}
	return reqs
}

func machineWatchPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			machine, ok := e.Object.(*clusterv1.Machine)
			return ok && isNVKEConfigRef(machine.Spec.Bootstrap.ConfigRef)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldMachine, okOld := e.ObjectOld.(*clusterv1.Machine)
			newMachine, okNew := e.ObjectNew.(*clusterv1.Machine)
			if !okOld || !okNew || !isNVKEConfigRef(newMachine.Spec.Bootstrap.ConfigRef) {
				return false
			}
			return oldMachine.Spec.Bootstrap.ConfigRef != newMachine.Spec.Bootstrap.ConfigRef ||
				ptr.Deref(oldMachine.Spec.Bootstrap.DataSecretName, "") != ptr.Deref(newMachine.Spec.Bootstrap.DataSecretName, "") ||
				oldMachine.Spec.ClusterName != newMachine.Spec.ClusterName ||
				capiutil.IsControlPlaneMachine(oldMachine) != capiutil.IsControlPlaneMachine(newMachine)
		},
		DeleteFunc: func(event.DeleteEvent) bool {
			return false
		},
		GenericFunc: func(event.GenericEvent) bool {
			return false
		},
	}
}

func clusterWatchPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool {
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCluster, okOld := e.ObjectOld.(*clusterv1.Cluster)
			newCluster, okNew := e.ObjectNew.(*clusterv1.Cluster)
			if !okOld || !okNew {
				return false
			}
			return ptr.Deref(oldCluster.Spec.Paused, false) != ptr.Deref(newCluster.Spec.Paused, false) ||
				oldCluster.Spec.ControlPlaneEndpoint != newCluster.Spec.ControlPlaneEndpoint ||
				oldCluster.Spec.ClusterNetwork.ServiceDomain != newCluster.Spec.ClusterNetwork.ServiceDomain ||
				!slices.Equal(oldCluster.Spec.ClusterNetwork.Services.CIDRBlocks, newCluster.Spec.ClusterNetwork.Services.CIDRBlocks)
		},
		DeleteFunc: func(event.DeleteEvent) bool {
			return false
		},
		GenericFunc: func(event.GenericEvent) bool {
			return false
		},
	}
}

func isNVKEConfigRef(ref clusterv1.ContractVersionedObjectReference) bool {
	return ref.IsDefined() && ref.GroupKind() == bootstrapv1.GroupVersion.WithKind("NVKEConfig").GroupKind()
}
