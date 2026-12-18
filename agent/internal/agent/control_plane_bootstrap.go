// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/dsx-ai-factory/nvke/agent/internal/k8s"
	"github.com/dsx-ai-factory/nvke/agent/internal/material"
	"github.com/dsx-ai-factory/nvke/agent/internal/pkidir"
	"github.com/dsx-ai-factory/nvke/agent/internal/redact"
	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	"github.com/dsx-ai-factory/nvke/agent/pkg/kubeadmconfig"
)

const (
	bootstrapFileOwner              = "root:root"
	initControlPlaneOperation       = "init-control-plane"
	controlPlaneBootstrapConfigPath = NVKEDir + "/control-plane-bootstrap/kubeadm.yaml"
	isolatedKubeletDropInPath       = "/etc/systemd/system/kubelet.service.d/20-nvke-isolated.conf"
	kubeadmPhaseMarkControlPlane    = "mark-control-plane"
	kubeadmPhaseKubeletFinalize     = "kubelet-finalize"
	controlPlaneBootstrapRunning    = "control-plane bootstrap is running"
)

type controlPlaneKubeadmPlan struct {
	initSkipPhases    []string
	joinPreparePhases [][]string
	joinStartPhases   [][]string
	joinFinishPhases  [][]string
	registered        bool
}

func newControlPlaneKubeadmPlan(cluster *pb.ControlPlaneCluster) controlPlaneKubeadmPlan {
	plan := controlPlaneKubeadmPlan{
		initSkipPhases: []string{"upload-certs", "show-join-command"},
		joinPreparePhases: [][]string{
			{kubeadmPhaseCerts, kubeadmPhaseAll},
			{kubeadmPhaseKubeconfig, "admin"},
			{kubeadmPhaseKubeconfig, "controller-manager"},
			{kubeadmPhaseKubeconfig, "scheduler"},
		},
		joinStartPhases: [][]string{{"etcd", "local"}, {"control-plane", kubeadmPhaseAll}},
		registered:      cluster.GetMode() == pb.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_REGISTERED,
	}
	// Seed init retains the kubeadm ConfigMap and token phases needed by workers.
	if plan.registered {
		// Create the kubelet credentials only after etcd admits the join. A
		// failed learner add leaves the host eligible for another attempt.
		plan.joinStartPhases = append(plan.joinStartPhases, []string{kubeadmPhaseKubeconfig, "kubelet"})
		plan.joinFinishPhases = [][]string{{kubeadmPhaseMarkControlPlane}, {kubeadmPhaseKubeletFinalize, kubeadmPhaseAll}}
	} else {
		plan.initSkipPhases = append([]string{"kubeconfig/kubelet", kubeadmPhaseMarkControlPlane, kubeadmPhaseKubeletFinalize}, plan.initSkipPhases...)
	}
	plan.joinStartPhases = append(plan.joinStartPhases, []string{"kubelet-start"})
	if cluster.GetSkipKubeProxy() {
		plan.initSkipPhases = append(plan.initSkipPhases, "addon/kube-proxy")
	}
	return plan
}

func (p controlPlaneKubeadmPlan) operationTarget(clusterID, host string) string {
	target := clusterID + "/" + host
	if p.registered {
		// Keep existing isolated attempts pollable under their original target.
		return target + "/registered"
	}
	return target
}

// InitControlPlane starts or reports the recorded state of a seed initialization.
func (s *NodeAgentServer) InitControlPlane(ctx context.Context, req *pb.InitControlPlaneRequest) (*pb.InitControlPlaneResponse, error) {
	defer logRPCSpan(ctx, "InitControlPlane")()

	bootstrap := req.GetBootstrap()
	clusterID, host, err := controlPlaneBootstrapIdentity(bootstrap)
	if err != nil {
		return nil, err
	}

	s.controlPlaneBootstrapMu.Lock()
	defer s.controlPlaneBootstrapMu.Unlock()

	plan := newControlPlaneKubeadmPlan(bootstrap.GetCluster())
	var artifacts *kubeadmconfig.BootstrapArtifacts
	spec := nodeAgentOperationSpec{
		ID:              req.GetOperationId(),
		Type:            initControlPlaneOperation,
		Target:          plan.operationTarget(clusterID, host),
		MarkInterrupted: true,
		Preflight: func() error {
			rendered, err := kubeadmconfig.RenderControlPlaneBootstrap(bootstrap)
			if err != nil {
				return status.Errorf(codes.InvalidArgument, "rendering control-plane configuration: %v", err)
			}
			if err := validateControlPlaneBootstrapEncryption(bootstrap.GetApiEncryption()); err != nil {
				return status.Errorf(codes.InvalidArgument, "invalid API encryption configuration: %v", err)
			}
			if err := s.claimSeedPKI(clusterID, plan.registered); err != nil {
				return err
			}
			artifacts = rendered
			return nil
		},
	}
	op, err := s.startNodeAgentOperation(spec, func(ctx context.Context, progress nodeAgentOperationProgress) error {
		return s.runControlPlaneInit(ctx, artifacts, bootstrap, plan, progress)
	})
	if err != nil {
		return nil, err
	}

	return &pb.InitControlPlaneResponse{
		Operation:     nodeAgentOperationToProto(op),
		EtcdMemberId:  op.Result,
		FailureReason: controlPlaneBootstrapFailure(op),
	}, nil
}

func controlPlaneBootstrapIdentity(bootstrap *pb.ControlPlaneBootstrap) (string, string, error) {
	id, err := uuid.Parse(bootstrap.GetCluster().GetClusterId())
	if err != nil || id == uuid.Nil {
		return "", "", status.Error(codes.InvalidArgument, "cluster_id must be a non-nil UUID")
	}
	host := bootstrap.GetHost().GetName()
	if len(validation.IsDNS1123Subdomain(host)) != 0 {
		return "", "", status.Error(codes.InvalidArgument, "host name must be a DNS subdomain")
	}
	return id.String(), host, nil
}

func controlPlaneBootstrapFailure(op NodeAgentOperation) pb.ControlPlaneBootstrapFailureReason {
	switch {
	case op.Interrupted:
		return pb.ControlPlaneBootstrapFailureReason_CONTROL_PLANE_BOOTSTRAP_FAILURE_REASON_INTERRUPTED
	case op.FailureReason == etcdRecoveryRequired:
		return pb.ControlPlaneBootstrapFailureReason_CONTROL_PLANE_BOOTSTRAP_FAILURE_REASON_ETCD_RECOVERY_REQUIRED
	case op.Phase == NodeAgentOperationPhaseFailed:
		return pb.ControlPlaneBootstrapFailureReason_CONTROL_PLANE_BOOTSTRAP_FAILURE_REASON_EXECUTION_FAILED
	default:
		return pb.ControlPlaneBootstrapFailureReason_CONTROL_PLANE_BOOTSTRAP_FAILURE_REASON_UNSPECIFIED
	}
}

func (s *NodeAgentServer) checkControlPlaneBootstrapAdmission(registered bool) error {
	if s.controlPlaneBootstrapInProgress() {
		return status.Error(codes.FailedPrecondition, controlPlaneBootstrapRunning)
	}
	s.mu.Lock()
	kubeadmPending := s.NodeStatus.Status == PendingStatus &&
		(s.NodeStatus.Phase == InitPhase || s.NodeStatus.Phase == JoinPhase)
	s.mu.Unlock()
	if kubeadmPending {
		return status.Error(codes.FailedPrecondition, "legacy kubeadm bootstrap is pending")
	}

	if registered {
		if err := s.checkKubeletRegistration(); err != nil {
			return err
		}
	}

	for _, path := range []string{"/etc/kubernetes/kubelet.conf", "/etc/kubernetes/bootstrap-kubelet.conf"} {
		if _, err := os.Lstat(s.resolveFilePath(path)); err == nil {
			return status.Errorf(codes.FailedPrecondition, "existing kubelet credential %s requires recovery before bootstrap", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return status.Errorf(codes.Internal, "checking for kubelet credentials: %v", err)
		}
	}
	return nil
}

func (s *NodeAgentServer) controlPlanePKIDirectory() (string, error) {
	pkiDir := s.pkiDir()
	for _, name := range append(material.FileNames(), pkidir.MarkerFile) {
		if err := validateKubeadmFileDestination(filepath.Join(pkiDir, name)); err != nil {
			return "", status.Errorf(codes.FailedPrecondition, "unsafe PKI path %s: %v", name, err)
		}
	}
	return pkiDir, nil
}

func (s *NodeAgentServer) claimSeedPKI(clusterID string, registered bool) error {
	if err := s.checkControlPlaneBootstrapAdmission(registered); err != nil {
		return err
	}
	pkiDir, err := s.controlPlanePKIDirectory()
	if err != nil {
		return err
	}
	existingControlPlane, err := s.hasLocalControlPlaneState()
	if err != nil {
		return status.Errorf(codes.Internal, "inspecting local control-plane state: %v", err)
	}
	if existingControlPlane {
		return status.Error(codes.FailedPrecondition, "local control-plane manifests or etcd data require recovery before init")
	}

	// kubeadm can reuse keys from disk. Claim the directory before it can
	// generate shared material for this cluster.
	if err := pkidir.Claim(pkiDir, clusterID); errors.Is(err, pkidir.ErrNotOwned) {
		return status.Error(codes.FailedPrecondition, err.Error())
	} else if err != nil {
		return status.Errorf(codes.Internal, "claiming the seed PKI directory: %v", err)
	}
	return nil
}

func validateControlPlaneBootstrapEncryption(config *pb.ControlPlaneAPIEncryption) error {
	if config == nil {
		return nil
	}
	if err := validateEncryptionKey(config.GetKey()); err != nil {
		return err
	}
	if config.GetKeyName() != "" {
		if err := validateEncryptionKeyName(config.GetKeyName()); err != nil {
			return err
		}
	}
	for _, resource := range config.GetResources() {
		if len(validation.IsDNS1123Subdomain(resource)) != 0 {
			return errors.New("encryption resources must be named Kubernetes resources, optionally qualified by API group")
		}
	}
	return nil
}

func (s *NodeAgentServer) runControlPlaneInit(
	ctx context.Context,
	artifacts *kubeadmconfig.BootstrapArtifacts,
	bootstrap *pb.ControlPlaneBootstrap,
	plan controlPlaneKubeadmPlan,
	progress nodeAgentOperationProgress,
) error {
	s.staticPodMutationMu.Lock()
	defer s.staticPodMutationMu.Unlock()

	progress.SetStep("prepare-host")
	cleanup, err := s.stageControlPlaneBootstrap(artifacts, bootstrap.GetApiEncryption(), plan.registered)
	if err != nil {
		return err
	}
	defer cleanup()
	configPath := s.resolveFilePath(controlPlaneBootstrapConfigPath)

	progress.SetStep("kubeadm-init")
	args := []string{kubeadmCmdInit, kubeadmConfigFlag, configPath, "--skip-phases=" + strings.Join(plan.initSkipPhases, ",")}
	output, runErr := s.Runner.Run("kubeadm", args, nil)
	if err := s.hardenKubeletFileModes(); err != nil {
		slog.Error("failed to tighten kubelet file modes", "err", err)
	}
	if runErr != nil {
		credentials := redact.New()
		credentials.AddConfig(string(artifacts.ConfigYAML))
		credentials.AddSecret(bootstrap.GetApiEncryption().GetKey())
		return errors.New(kubeadmFailureMessage(runErr, output, credentials))
	}

	progress.SetStep("verify-control-plane")
	etcd, err := s.newEtcdMemberClient()
	if err != nil {
		return fmt.Errorf("opening local etcd client: %w", err)
	}
	defer etcd.Close()
	etcdStatus, err := s.waitForLocalEtcdHealthy(ctx, etcd)
	if err != nil {
		return fmt.Errorf("waiting for the seed etcd member: %w", err)
	}
	progress.SetResult(strconv.FormatUint(etcdStatus.Header.GetMemberId(), 16))
	return s.completeControlPlaneBootstrap(ctx, InitPhase, "control plane initialized", "init succeeded", nil)
}

func (s *NodeAgentServer) stageControlPlaneBootstrap(
	artifacts *kubeadmconfig.BootstrapArtifacts, encryption *pb.ControlPlaneAPIEncryption, registered bool,
) (func(), error) {
	if encryption != nil {
		if err := s.writeAPIEncryptionConfig(encryption.GetKey(), encryption.GetKeyName(), false, encryption.GetResources(), true); err != nil {
			return nil, fmt.Errorf("preparing API encryption configuration: %w", err)
		}
	}

	configPath := s.resolveFilePath(controlPlaneBootstrapConfigPath)
	files := make([]*pb.File, 0, len(artifacts.Files)+2)
	for _, file := range artifacts.Files {
		files = append(files, &pb.File{Path: file.Path, Content: file.Content, Mode: file.Mode, Owner: file.Owner})
	}
	if !registered {
		files = append(files,
			&pb.File{Path: isolatedKubeletDropInPath, Mode: 0o600, Owner: bootstrapFileOwner, Content: []byte("[Service]\nEnvironment=\"KUBELET_KUBECONFIG_ARGS=\"\n")},
		)
	}
	files = append(files, &pb.File{Path: controlPlaneBootstrapConfigPath, Mode: 0o600, Owner: bootstrapFileOwner, Content: artifacts.ConfigYAML})
	if err := s.writeFilesToDisk(files); err != nil {
		return nil, fmt.Errorf("staging control-plane files: %w", err)
	}
	cleanup := func() {
		if err := os.Remove(configPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Error("failed to remove temporary control-plane kubeadm configuration", "path", configPath, "err", err)
		}
	}
	if registered {
		return cleanup, nil
	}
	if _, err := s.Runner.Run("systemctl", []string{"daemon-reload"}, nil); err != nil {
		cleanup()
		return nil, fmt.Errorf("reloading systemd for the isolated kubelet: %w", err)
	}
	return cleanup, nil
}

func (s *NodeAgentServer) completeControlPlaneBootstrap(ctx context.Context, phase, message, kubeadmStatus string, finalize func() error) error {
	if registry, ok := s.clientRegistry.(*k8s.ClientRegistry); ok {
		registry.Invalidate()
	}
	if err := s.waitForAPIServerReady(ctx); err != nil {
		return fmt.Errorf("waiting for the local API server: %w", err)
	}
	if finalize != nil {
		if err := finalize(); err != nil {
			return err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.NodeStatus.Role = ControlPlaneRole
	s.NodeStatus.IsMaster = true
	s.NodeStatus.Phase = phase
	s.NodeStatus.Status = ReadyStatus
	if !slices.Contains(s.NodeStatus.CompletedPhases, phase) {
		s.NodeStatus.CompletedPhases = append(s.NodeStatus.CompletedPhases, phase)
	}
	s.NodeStatus.CurrentMessage = message
	s.NodeStatus.KubeadmStatus = kubeadmStatus
	s.NodeStatus.KubeadmErrorMessage = ""
	return nil
}

// controlPlaneBootstrapInProgress is called with controlPlaneBootstrapMu held, so
// the seed, join, and legacy paths share admission.
func (s *NodeAgentServer) controlPlaneBootstrapInProgress() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.activeOperations {
		switch s.NodeStatus.NodeAgentOperations[id].Type {
		case initControlPlaneOperation, joinControlPlaneOperation:
			return true
		}
	}
	return false
}

func (s *NodeAgentServer) checkLegacyKubeadmBootstrap() error {
	if s.controlPlaneBootstrapInProgress() {
		return status.Error(codes.FailedPrecondition, controlPlaneBootstrapRunning)
	}
	return s.checkKubeletRegistration()
}

func (s *NodeAgentServer) checkKubeletRegistration() error {
	if _, err := os.Lstat(s.resolveFilePath(isolatedKubeletDropInPath)); err == nil {
		return status.Error(codes.FailedPrecondition, "reset the isolated kubelet before registering the host")
	} else if !errors.Is(err, os.ErrNotExist) {
		return status.Errorf(codes.Internal, "checking for isolated kubelet configuration: %v", err)
	}
	return nil
}

func (s *NodeAgentServer) removeIsolatedKubeletDropIn() error {
	if err := os.Remove(s.resolveFilePath(controlPlaneBootstrapConfigPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing control-plane kubeadm configuration: %w", err)
	}
	if err := os.Remove(s.resolveFilePath(isolatedKubeletDropInPath)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("removing isolated kubelet drop-in: %w", err)
	}
	if _, err := s.Runner.Run("systemctl", []string{"daemon-reload"}, nil); err != nil {
		return fmt.Errorf("reloading systemd after removing isolated kubelet drop-in: %w", err)
	}
	return nil
}
