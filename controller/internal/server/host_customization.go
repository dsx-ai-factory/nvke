// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig"
)

// These 2 files written by ReconcileKubeVip are reserved only when NVKE configures kube-vip.
// With an external load balancer, the operator may write their own kube-vip manifest.
const (
	kubeVIPManifestPath   = "/etc/kubernetes/manifests/kube-vip.yaml"
	kubeVIPKubeconfigPath = "/etc/kubernetes/kube-vip.conf"
)

// validateHostCustomization checks the files and commands from hostCustomization.preBootstrap
// When kubeVIPManaged is true, hostCustomization cannot provide file names which are owned
// by ReconcileKubeVip.
func validateHostCustomization(hc *db.HostCustomization, kubeVIPManaged bool) error {
	if hc == nil || hc.PreBootstrap == nil {
		return nil
	}
	// The etcd encryption config is always reserved because encryption can be turned on after the cluster is created.
	reserved := append(kubeadmconfig.ManagedFilePaths(), constants.CAPISpireAgentConfigPath, constants.CAPISpireTrustBundlePath,
		constants.KubeAPIEncryptionConfigPath)
	if kubeVIPManaged {
		reserved = append(reserved, kubeVIPManifestPath, kubeVIPKubeconfigPath)
	}
	step := hc.PreBootstrap
	seen := make(map[string]bool, len(step.Files))
	for i, file := range step.Files {
		if err := validateHostCustomizationFile(file, seen, reserved); err != nil {
			return fmt.Errorf("hostCustomization.preBootstrap.files[%d]: %w", i, err)
		}
	}
	for i, command := range step.Commands {
		if strings.TrimSpace(command) == "" {
			return fmt.Errorf("hostCustomization.preBootstrap.commands[%d] must not be blank", i)
		}
		if strings.ContainsRune(command, 0) {
			return fmt.Errorf("hostCustomization.preBootstrap.commands[%d] must not contain a NUL character", i)
		}
	}
	return nil
}

func validateHostCustomizationFile(file db.HostCustomizationFile, seen map[string]bool, reserved []string) error {
	for _, field := range []struct{ name, value string }{{"path", file.Path}, {"content", file.Content}, {"owner", file.Owner}} {
		if strings.ContainsRune(field.value, 0) {
			return fmt.Errorf("%s must not contain a NUL character", field.name)
		}
	}
	if file.Path == "" {
		return fmt.Errorf("path is required")
	}
	cleaned := filepath.Clean(file.Path)
	if !filepath.IsAbs(cleaned) {
		return fmt.Errorf("path %q must be absolute", file.Path)
	}
	if slices.Contains(reserved, cleaned) {
		return fmt.Errorf("path %q is managed by NVKE and must not be provided", file.Path)
	}
	if _, exists := seen[cleaned]; exists {
		return fmt.Errorf("duplicate path %q", cleaned)
	}
	seen[cleaned] = true

	if _, err := file.Mode(); err != nil {
		return fmt.Errorf("path %q: %w", file.Path, err)
	}
	user, group, ok := strings.Cut(file.Owner, ":")
	if !ok || user == "" || group == "" || strings.Contains(group, ":") {
		return fmt.Errorf("path %q: owner must use user:group format", file.Path)
	}
	return nil
}

func dbHostCustomizationFromAPI(hc *api.HostCustomization) *db.HostCustomization {
	if hc == nil || hc.PreBootstrap == nil {
		return nil
	}
	step := &db.HostCustomizationStep{Commands: append([]string(nil), hc.PreBootstrap.Commands...)}
	for _, file := range hc.PreBootstrap.Files {
		step.Files = append(step.Files, db.HostCustomizationFile{
			Path:        file.Path,
			Content:     file.Content,
			Owner:       file.Owner,
			Permissions: file.Permissions,
		})
	}
	if len(step.Files) == 0 && len(step.Commands) == 0 {
		return nil
	}
	return &db.HostCustomization{PreBootstrap: step}
}

func apiHostCustomizationFromDB(hc *db.HostCustomization) *api.HostCustomization {
	if hc == nil || hc.PreBootstrap == nil {
		return nil
	}
	step := &api.HostCustomizationStep{Commands: append([]string(nil), hc.PreBootstrap.Commands...)}
	for _, file := range hc.PreBootstrap.Files {
		step.Files = append(step.Files, api.HostCustomizationFile{
			Path:        file.Path,
			Content:     file.Content,
			Owner:       file.Owner,
			Permissions: file.Permissions,
		})
	}
	return &api.HostCustomization{PreBootstrap: step}
}
