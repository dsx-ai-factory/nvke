// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package publicapi

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"

	"github.com/dsx-ai-factory/nvke/auth/authz"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

const (
	tenantNamespaceLabel  = "nvke.nvidia.com/tenant"
	tenantIDLabel         = "nvke.nvidia.com/tenant-id"
	tenantNamespacePrefix = "tenant-"

	// maxTenantIDLen leaves room for the tenant- prefix in a DNS-1123 label (63).
	maxTenantIDLen = validation.DNS1123LabelMaxLength - len(tenantNamespacePrefix)

	// defaultTenantNamespace holds every cluster when --authz-dir is empty.
	// With authorization on, middleware refuses a request that has no caller before this runs.
	defaultTenantNamespace = "default-tenant"
)

// applyTenantNamespace selects the caller's namespace and creates it on cluster create.
// With --authz-dir empty there is no caller, and every cluster uses defaultTenantNamespace.
func applyTenantNamespace(cfg *resource.ClientConfig) error {
	client, err := kubernetes.NewForConfig(cfg.Datastore)
	if err != nil {
		return fmt.Errorf("configure tenant namespace client: %w", err)
	}
	cfg.Namespace = func(ctx context.Context) (string, error) {
		return tenantNamespace(ctx)
	}
	cfg.CreateNamespace = func(ctx context.Context, namespace string) error {
		return ensureTenantNamespace(ctx, client, namespace)
	}
	return nil
}

// tenantNamespace is the caller's tenant with a tenant- prefix.
// A context without a caller means authorization is off, so the namespace is defaultTenantNamespace.
// An empty, non-DNS-1123, or too-long tenant is refused.
func tenantNamespace(ctx context.Context) (string, error) {
	caller, ok := authz.CallerFromContext(ctx)
	if !ok {
		return defaultTenantNamespace, nil
	}
	if err := validTenantNamespace(caller.Tenant); err != nil {
		return "", err
	}
	return tenantNamespacePrefix + caller.Tenant, nil
}

// validTenantNamespace refuses a tenant ID that would not be a DNS-1123 namespace after the tenant- prefix.
func validTenantNamespace(name string) error {
	if len(name) > maxTenantIDLen || len(validation.IsDNS1123Label(name)) != 0 {
		return resource.Forbidden()
	}
	return nil
}

// ensureTenantNamespace creates the tenant namespace when it is missing.
// AlreadyExists is success, including a second create of the same cluster's tenant.
func ensureTenantNamespace(ctx context.Context, client kubernetes.Interface, name string) error {
	_, err := client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		Name: name, Labels: map[string]string{
			tenantNamespaceLabel: "true",
			tenantIDLabel:        strings.TrimPrefix(name, tenantNamespacePrefix),
		},
	}, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}
