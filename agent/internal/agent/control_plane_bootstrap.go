// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/yaml"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

const (
	operationTypeControlPlaneBootstrap = "control_plane_bootstrap"
	controlPlaneBootstrapConfigPath    = "/var/lib/nvke/control-plane-bootstrap/kubeadm.yaml"
	isolatedKubeletDropInPath          = "/etc/systemd/system/kubelet.service.d/20-nvke-isolated.conf"
	isolatedKubeletDropIn              = "[Service]\nEnvironment=\"KUBELET_KUBECONFIG_ARGS=\"\n"
	controlPlaneSuperAdminConf         = "/etc/kubernetes/super-admin.conf"
	pkiDir                             = "/etc/kubernetes/pki"
	phaseCerts                         = "certs"
	phaseKubeconfig                    = "kubeconfig"
	phaseControlPlane                  = "control-plane"
	kubeadmArgName                     = "name"
	// Spike-only failure injection: the operation fails before the step named in this file.
	controlPlaneBootstrapFailAtPath = "/run/nvke-spike/fail-at"
	controlPlaneBootstrapWait       = 5 * time.Minute
	clusterAdminsBinding            = `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: kubeadm:cluster-admins
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: cluster-admin
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: Group
  name: kubeadm:cluster-admins
`
)

type controlPlaneStep struct {
	name string
	run  func(context.Context) error
}

// InitControlPlane starts bootstrapping the first control-plane host of an isolated cluster.
func (s *NodeAgentServer) InitControlPlane(ctx context.Context, req *pb.InitControlPlaneRequest) (*pb.InitControlPlaneResponse, error) {
	defer logRPCSpan(ctx, "InitControlPlane")()
	b := req.GetBootstrap()
	op, err := s.startControlPlaneBootstrap(req.GetOperationId(), b, func(ctx context.Context, progress nodeAgentOperationProgress) error {
		steps := append(s.controlPlaneHostSteps(b),
			controlPlaneStep{"etcd", s.kubeadmPhase("etcd", "local")},
			controlPlaneStep{phaseControlPlane, s.kubeadmPhase(phaseControlPlane, "all")},
			controlPlaneStep{"kubelet-start", s.kubeadmPhase("kubelet-start")},
			controlPlaneStep{"wait-etcd", func(ctx context.Context) error { return s.recordLocalEtcdMember(ctx, progress) }},
			controlPlaneStep{"wait-apiserver", func(ctx context.Context) error { return s.waitAPIServerReady(ctx, b) }},
			controlPlaneStep{"rbac", s.bindClusterAdmins},
		)
		return runControlPlaneSteps(ctx, progress, steps)
	})
	if err != nil {
		return nil, err
	}
	return &pb.InitControlPlaneResponse{Operation: nodeAgentOperationToProto(op)}, nil
}

// JoinControlPlane starts bootstrapping an additional control-plane host of an isolated cluster.
func (s *NodeAgentServer) JoinControlPlane(ctx context.Context, req *pb.JoinControlPlaneRequest) (*pb.JoinControlPlaneResponse, error) {
	defer logRPCSpan(ctx, "JoinControlPlane")()
	if len(req.GetExistingEtcdEndpoints()) == 0 || req.GetEtcdPeerUrl() == "" {
		return nil, status.Error(codes.InvalidArgument, "existing_etcd_endpoints and etcd_peer_url are required")
	}
	b := req.GetBootstrap()
	j := &etcdJoin{server: s, endpoints: req.GetExistingEtcdEndpoints(), peerURL: req.GetEtcdPeerUrl(), name: b.GetHost().GetName()}
	op, err := s.startControlPlaneBootstrap(req.GetOperationId(), b, func(ctx context.Context, progress nodeAgentOperationProgress) error {
		steps := append(s.controlPlaneHostSteps(b),
			controlPlaneStep{"etcd-member-add", func(ctx context.Context) error { return j.addLearner(ctx, progress) }},
			controlPlaneStep{"etcd", s.kubeadmPhase("etcd", "local")},
			controlPlaneStep{phaseControlPlane, s.kubeadmPhase(phaseControlPlane, "all")},
			controlPlaneStep{"kubelet-start", s.kubeadmPhase("kubelet-start")},
			controlPlaneStep{"etcd-promote", j.promote},
			controlPlaneStep{"wait-apiserver", func(ctx context.Context) error { return s.waitAPIServerReady(ctx, b) }},
		)
		return runControlPlaneSteps(ctx, progress, steps)
	})
	if err != nil {
		return nil, err
	}
	return &pb.JoinControlPlaneResponse{Operation: nodeAgentOperationToProto(op)}, nil
}

// GetControlPlaneBootstrapStatus returns the status of an InitControlPlane or JoinControlPlane operation.
func (s *NodeAgentServer) GetControlPlaneBootstrapStatus(
	ctx context.Context,
	req *pb.GetControlPlaneBootstrapStatusRequest,
) (*pb.GetControlPlaneBootstrapStatusResponse, error) {
	defer logRPCSpan(ctx, "GetControlPlaneBootstrapStatus")()
	op, err := s.getNodeAgentOperation(nodeAgentOperationSpec{ID: req.GetOperationId(), Type: operationTypeControlPlaneBootstrap})
	if err != nil {
		return nil, err
	}
	return &pb.GetControlPlaneBootstrapStatusResponse{Operation: nodeAgentOperationToProto(op), EtcdMemberId: op.Result}, nil
}

func (s *NodeAgentServer) startControlPlaneBootstrap(operationID string, b *pb.ControlPlaneBootstrap, fn nodeAgentOperationFunc) (NodeAgentOperation, error) {
	if err := validateControlPlaneBootstrap(b); err != nil {
		return NodeAgentOperation{}, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := s.refuseConflictingPKI(b.GetPki()); err != nil {
		return NodeAgentOperation{}, err
	}
	if err := s.dropInterruptedOperations(operationTypeControlPlaneBootstrap); err != nil {
		return NodeAgentOperation{}, err
	}
	slog.Info("starting control-plane bootstrap", "operationID", operationID, "host", b.GetHost().GetName(), "cluster", b.GetCluster().GetClusterId())
	return s.startNodeAgentOperation(nodeAgentOperationSpec{ID: operationID, Type: operationTypeControlPlaneBootstrap}, fn)
}

func validateControlPlaneBootstrap(b *pb.ControlPlaneBootstrap) error {
	local := b.GetPki().GetLocal()
	switch {
	case b == nil:
		return errors.New("bootstrap is required")
	case !b.GetCluster().GetIsolated():
		return errors.New("only isolated clusters are supported")
	case b.GetHost().GetName() == "" || net.ParseIP(b.GetHost().GetAdvertiseAddress()) == nil:
		return errors.New("host name and a valid advertise_address are required")
	case b.GetKubeadmConfig() == "":
		return errors.New("kubeadm_config is required")
	case local == nil || b.GetPki().GetServiceAccount() == nil:
		return errors.New("local PKI and the service-account key pair are required")
	}
	for name, ca := range map[string]*pb.CertificateAuthority{"cluster_ca": local.GetClusterCa(), "etcd_ca": local.GetEtcdCa(), "front_proxy_ca": local.GetFrontProxyCa()} {
		if len(ca.GetCertificatePem()) == 0 || len(ca.GetPrivateKeyPem()) == 0 {
			return fmt.Errorf("%s certificate and private key are required", name)
		}
	}
	return nil
}

// pkiFiles maps paths under /etc/kubernetes/pki to their contents and modes.
func pkiFiles(p *pb.ControlPlanePKI) map[string]struct {
	data []byte
	mode os.FileMode
} {
	l, sa := p.GetLocal(), p.GetServiceAccount()
	type f = struct {
		data []byte
		mode os.FileMode
	}
	return map[string]f{
		"ca.crt": {l.GetClusterCa().GetCertificatePem(), 0o644}, "ca.key": {l.GetClusterCa().GetPrivateKeyPem(), 0o600},
		"etcd/ca.crt": {l.GetEtcdCa().GetCertificatePem(), 0o644}, "etcd/ca.key": {l.GetEtcdCa().GetPrivateKeyPem(), 0o600},
		"front-proxy-ca.crt": {l.GetFrontProxyCa().GetCertificatePem(), 0o644}, "front-proxy-ca.key": {l.GetFrontProxyCa().GetPrivateKeyPem(), 0o600},
		"sa.pub": {sa.GetPublicKeyPem(), 0o644}, "sa.key": {sa.GetPrivateKeyPem(), 0o600},
	}
}

// refuseConflictingPKI rejects a request whose CA or service-account material differs from what is installed.
func (s *NodeAgentServer) refuseConflictingPKI(p *pb.ControlPlanePKI) error {
	for name, f := range pkiFiles(p) {
		onDisk, err := os.ReadFile(filepath.Join(s.RootPath, pkiDir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return status.Errorf(codes.Internal, "read %s: %v", name, err)
		}
		if !bytes.Equal(bytes.TrimSpace(onDisk), bytes.TrimSpace(f.data)) {
			return status.Errorf(codes.FailedPrecondition, "%s on this host differs from the request; refusing to replace installed PKI", name)
		}
	}
	return nil
}

// dropInterruptedOperations clears records of operationType left non-terminal by an agent restart,
// so a retry is not rejected as already running.
func (s *NodeAgentServer) dropInterruptedOperations(operationType string) error {
	s.mu.Lock()
	s.ensureNodeAgentOperationStateLocked()
	var stale []string
	for id, op := range s.NodeStatus.NodeAgentOperations {
		if _, active := s.activeOperations[id]; op.Type == operationType && !nodeAgentOperationTerminal(op.Phase) && !active {
			stale = append(stale, id)
			delete(s.NodeStatus.NodeAgentOperations, id)
		}
	}
	statusCopy := s.nodeStatusSnapshotLocked()
	s.mu.Unlock()
	if len(stale) == 0 || s.Persister == nil {
		return nil
	}
	slog.Warn("dropping operations interrupted by an agent restart", "type", operationType, "operationIDs", stale)
	if err := s.Persister.Persist(&statusCopy); err != nil {
		return status.Errorf(codes.Internal, "persist dropped operations: %v", err)
	}
	return nil
}

func runControlPlaneSteps(ctx context.Context, progress nodeAgentOperationProgress, steps []controlPlaneStep) error {
	for _, step := range steps {
		if failAt, err := os.ReadFile(controlPlaneBootstrapFailAtPath); err == nil && strings.TrimSpace(string(failAt)) == step.name {
			return fmt.Errorf("injected failure before %s", step.name)
		}
		progress.SetStep(step.name)
		if err := step.run(ctx); err != nil {
			return fmt.Errorf("%s: %w", step.name, err)
		}
	}
	return nil
}

// controlPlaneHostSteps stages the request's material and runs the steps Init and Join share.
func (s *NodeAgentServer) controlPlaneHostSteps(b *pb.ControlPlaneBootstrap) []controlPlaneStep {
	return []controlPlaneStep{
		{"stage", func(context.Context) error { return s.stageControlPlaneMaterial(b) }},
		{phaseCerts, s.kubeadmPhase(phaseCerts, "all")},
		{phaseKubeconfig, func(ctx context.Context) error {
			// No kubelet kubeconfig: a system:node credential would sit unused on an isolated host.
			for _, k := range []string{"admin", "super-admin", "controller-manager", "scheduler"} {
				if err := s.kubeadmPhase(phaseKubeconfig, k)(ctx); err != nil {
					return err
				}
			}
			return nil
		}},
	}
}

func (s *NodeAgentServer) stageControlPlaneMaterial(b *pb.ControlPlaneBootstrap) error {
	for name, f := range pkiFiles(b.GetPki()) {
		path := filepath.Join(s.RootPath, pkiDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, f.data, f.mode); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	if err := s.writeFilesToDisk(b.GetStagedFiles()); err != nil {
		return err
	}
	for path, data := range map[string]string{isolatedKubeletDropInPath: isolatedKubeletDropIn, controlPlaneBootstrapConfigPath: b.GetKubeadmConfig()} {
		path = filepath.Join(s.RootPath, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
	}
	_, err := s.Runner.Run("systemctl", []string{"daemon-reload"}, nil)
	return err
}

func (s *NodeAgentServer) kubeadmPhase(phase ...string) func(context.Context) error {
	return func(context.Context) error {
		args := append([]string{kubeadmCmdInit, kubeadmCmdPhase}, phase...)
		args = append(args, "--config", controlPlaneBootstrapConfigPath)
		if out, err := s.Runner.Run("kubeadm", args, nil); err != nil {
			return fmt.Errorf("kubeadm %s: %w: %s", strings.Join(args, " "), err, lastLines(out, 5))
		}
		return nil
	}
}

func (s *NodeAgentServer) bindClusterAdmins(context.Context) error {
	out, err := s.Runner.Run("kubectl", []string{"--kubeconfig", controlPlaneSuperAdminConf, "auth", "reconcile", "--filename", "-"},
		&nvkeutils.CommandOptions{Stdin: strings.NewReader(clusterAdminsBinding)})
	if err != nil {
		return fmt.Errorf("bind kubeadm:cluster-admins: %w: %s", err, lastLines(out, 5))
	}
	return nil
}

func (s *NodeAgentServer) recordLocalEtcdMember(ctx context.Context, progress nodeAgentOperationProgress) error {
	return poll(ctx, func() error {
		client, err := s.etcdClientFor([]string{etcdLocalEndpoint})
		if err != nil {
			return err
		}
		defer client.Close()
		st, err := client.Status(ctx, etcdLocalEndpoint)
		if err != nil {
			return err
		}
		progress.SetResult(strconv.FormatUint(st.Header.GetMemberId(), 16))
		return nil
	})
}

func (s *NodeAgentServer) waitAPIServerReady(ctx context.Context, b *pb.ControlPlaneBootstrap) error {
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(b.GetPki().GetLocal().GetClusterCa().GetCertificatePem())
	httpClient := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}
	url := "https://" + net.JoinHostPort(b.GetHost().GetAdvertiseAddress(), "6443") + "/readyz"
	return poll(ctx, func() error {
		resp, err := httpClient.Get(url) //nolint:noctx // bounded by the client timeout and poll deadline
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("readyz returned %d", resp.StatusCode)
		}
		return nil
	})
}

// etcdClientFor connects to endpoints with this host's kubeadm etcd healthcheck client certificate.
func (s *NodeAgentServer) etcdClientFor(endpoints []string) (*clientv3.Client, error) {
	cert, err := tls.LoadX509KeyPair(filepath.Join(s.RootPath, etcdHealthcheckClientCert), filepath.Join(s.RootPath, etcdHealthcheckClientKey))
	if err != nil {
		return nil, fmt.Errorf("load etcd client certificate: %w", err)
	}
	caPEM, err := os.ReadFile(filepath.Join(s.RootPath, etcdCACertPath))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)
	return clientv3.New(clientv3.Config{
		Endpoints:   endpoints,
		DialTimeout: etcdClientDialTimeout,
		TLS:         &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: roots, MinVersion: tls.VersionTLS12},
	})
}

type etcdJoin struct {
	server    *NodeAgentServer
	endpoints []string
	peerURL   string
	name      string
	memberID  uint64
}

// addLearner adds this host as an etcd learner unless a member already has its peer URL,
// then writes initial-cluster and initial-cluster-state into the kubeadm config.
func (j *etcdJoin) addLearner(ctx context.Context, progress nodeAgentOperationProgress) error {
	client, err := j.server.etcdClientFor(j.endpoints)
	if err != nil {
		return err
	}
	defer client.Close()
	list, err := client.MemberList(ctx)
	if err != nil {
		return fmt.Errorf("list etcd members: %w", err)
	}
	members := list.Members
	if m, ok := memberWithPeerURL(members, j.peerURL); ok {
		slog.Info("etcd member for this host already exists; not adding", "peerURL", j.peerURL, "memberID", strconv.FormatUint(m.GetID(), 16))
	} else {
		added, err := client.MemberAddAsLearner(ctx, []string{j.peerURL})
		if err != nil {
			return fmt.Errorf("add etcd learner: %w", err)
		}
		members = added.Members
	}
	m, ok := memberWithPeerURL(members, j.peerURL)
	if !ok {
		return fmt.Errorf("etcd member list has no member for %s", j.peerURL)
	}
	j.memberID = m.GetID()
	progress.SetResult(strconv.FormatUint(j.memberID, 16))

	var initial []string
	for _, member := range members {
		name := member.GetName()
		if member.GetID() == j.memberID {
			name = j.name
		}
		initial = append(initial, name+"="+member.GetPeerURLs()[0])
	}
	return j.server.setEtcdJoinArgs(strings.Join(initial, ","))
}

// promote retries until the learner has caught up; etcd refuses promotion before then.
func (j *etcdJoin) promote(ctx context.Context) error {
	client, err := j.server.etcdClientFor(j.endpoints)
	if err != nil {
		return err
	}
	defer client.Close()
	return poll(ctx, func() error {
		list, err := client.MemberList(ctx)
		if err != nil {
			return err
		}
		if m, ok := memberWithPeerURL(list.Members, j.peerURL); ok && !m.GetIsLearner() {
			return nil
		}
		_, err = client.MemberPromote(ctx, j.memberID)
		return err
	})
}

func memberWithPeerURL[M interface{ GetPeerURLs() []string }](members []M, peerURL string) (M, bool) {
	for _, m := range members {
		if slices.Contains(m.GetPeerURLs(), peerURL) {
			return m, true
		}
	}
	var zero M
	return zero, false
}

// setEtcdJoinArgs rewrites the staged kubeadm config with initial-cluster and initial-cluster-state=existing.
func (s *NodeAgentServer) setEtcdJoinArgs(initialCluster string) error {
	path := filepath.Join(s.RootPath, controlPlaneBootstrapConfigPath)
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	docs := strings.Split(string(raw), "\n---\n")
	for i, doc := range docs {
		var obj map[string]any
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil || obj["kind"] != "ClusterConfiguration" {
			continue
		}
		etcd, _ := obj["etcd"].(map[string]any)
		local, _ := etcd["local"].(map[string]any)
		if local == nil {
			return errors.New("ClusterConfiguration has no etcd.local section")
		}
		var args []any
		if existing, ok := local["extraArgs"].([]any); ok {
			for _, a := range existing {
				if m, _ := a.(map[string]any); m[kubeadmArgName] != "initial-cluster" && m[kubeadmArgName] != "initial-cluster-state" {
					args = append(args, a)
				}
			}
		}
		local["extraArgs"] = append(args,
			map[string]any{kubeadmArgName: "initial-cluster", "value": initialCluster},
			map[string]any{kubeadmArgName: "initial-cluster-state", "value": "existing"})
		out, err := yaml.Marshal(obj)
		if err != nil {
			return err
		}
		docs[i] = string(out)
		return os.WriteFile(path, []byte(strings.Join(docs, "\n---\n")), 0o600)
	}
	return errors.New("kubeadm config has no ClusterConfiguration")
}

// poll retries fn every 5 seconds until it succeeds or controlPlaneBootstrapWait passes.
func poll(ctx context.Context, fn func() error) error {
	ctx, cancel := context.WithTimeout(ctx, controlPlaneBootstrapWait)
	defer cancel()
	for {
		err := fn()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out: %w", err)
		case <-time.After(5 * time.Second):
		}
	}
}

func lastLines(out []byte, n int) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}
