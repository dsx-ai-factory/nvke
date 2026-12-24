// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package nvkedeploy deploys the NVKE stack from a fetched bundle on an explicit Kubernetes cluster.
package nvkedeploy

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"

	coordv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	coordclient "k8s.io/client-go/kubernetes/typed/coordination/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/dsx-ai-factory/nvke/cli/internal/installmanifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/redact"
)

const (
	// requestTimeout bounds each Kubernetes API request.
	requestTimeout = 30 * time.Second

	deployLeaseName = "nvke-stack-install"
	// A deploy that dies without releasing the Lease stops holding it after one term.
	leaseDuration = time.Minute
	// Leaves room for more than one renewal attempt before the deadline at half the term.
	renewInterval = 10 * time.Second
	// Bounds one Lease request, so a stalled request leaves time for another attempt.
	leaseRequestTimeout = 5 * time.Second
)

var (
	errDeployBusy      = errors.New("an NVKE install is already running on this cluster")
	errDeployLeaseLost = errors.New("another holder has the install Lease")
)

// BundleDeployer deploys a fetched NVKE bundle on the cluster selected by Kubeconfig.
type BundleDeployer struct {
	Bundle      installmanifest.FetchedBundle
	Kubeconfig  string
	Diagnostics io.Writer
}

// Deploy creates the cluster's database Secrets and runs the bundle's deployment tool.
// Overlapping deploys on the same cluster fail. A later deploy reuses existing credentials.
// Deploy masks them in the tool output.
func (d BundleDeployer) Deploy(ctx context.Context) error {
	if d.Kubeconfig == "" || d.Diagnostics == nil {
		return errors.New("bundle deploy requires an explicit kubeconfig and diagnostics")
	}
	tool, err := installmanifest.LookupDeploymentTool(d.Bundle.DeploymentTool)
	if err != nil {
		return err
	}
	rules := &clientcmd.ClientConfigLoadingRules{ExplicitPath: d.Kubeconfig}
	kubeconfig, err := rules.Load()
	if err != nil {
		return fmt.Errorf("load stack kubeconfig %s: %w", d.Kubeconfig, err)
	}
	// The direct client config fails on an empty kubeconfig. The deferred one falls back to the in-cluster config.
	cfg, err := clientcmd.NewNonInteractiveClientConfig(*kubeconfig, kubeconfig.CurrentContext, &clientcmd.ConfigOverrides{}, rules).ClientConfig()
	if err != nil {
		return fmt.Errorf("load stack kubeconfig %s: %w", d.Kubeconfig, err)
	}
	cfg.Timeout = requestTimeout
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}
	return withDeployLease(ctx, client.CoordinationV1().Leases(metav1.NamespaceSystem), func(ctx context.Context) error {
		if err := ensureDatabaseSecrets(ctx, client.CoreV1()); err != nil {
			return fmt.Errorf("ensure database Secrets: %w", err)
		}
		output := &redactedLines{out: d.Diagnostics}
		err := tool.Deploy(ctx, d.Bundle.Directory, d.Kubeconfig, output)
		return errors.Join(err, output.flush())
	})
}

// redactedLines writes each complete line to out with credentials masked.
// It holds an unfinished line, so a credential split across two writes is masked too.
type redactedLines struct {
	mu         sync.Mutex
	out        io.Writer
	unfinished []byte
}

func (w *redactedLines) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.unfinished = append(w.unfinished, p...)
	end := bytes.LastIndexByte(w.unfinished, '\n') + 1
	if end == 0 {
		return len(p), nil
	}
	lines := redact.Text(string(w.unfinished[:end]))
	w.unfinished = append(w.unfinished[:0], w.unfinished[end:]...)
	_, err := io.WriteString(w.out, lines)
	return len(p), err
}

// flush writes the unfinished line. It writes nothing while out still blocks a Write.
func (w *redactedLines) flush() error {
	if !w.mu.TryLock() {
		return nil
	}
	defer w.mu.Unlock()
	if len(w.unfinished) == 0 {
		return nil
	}
	_, err := io.WriteString(w.out, redact.Text(string(w.unfinished)))
	w.unfinished = nil
	return err
}

func withDeployLease(ctx context.Context, leases coordclient.LeaseInterface, deploy func(context.Context) error) (err error) {
	lease, err := acquireDeployLease(ctx, leases)
	if err != nil {
		return fmt.Errorf("acquire install Lease: %w", err)
	}

	holder := *lease.Spec.HolderIdentity

	workCtx, cancelWork := context.WithCancelCause(ctx)
	// Keep renewing until the work (including the deployment tool's child processes) has stopped.
	renewCtx, stopRenew := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := renewDeployLease(renewCtx, leases, holder); err != nil {
			cancelWork(fmt.Errorf("lost install Lease: %w", err))
		}
	}()
	defer func() {
		stopRenew()
		<-done
		cause := context.Cause(workCtx)
		cancelWork(nil)
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaseRequestTimeout)
		defer cancel()
		if cause != nil && !errors.Is(err, cause) {
			err = errors.Join(err, cause)
		}
		err = errors.Join(err, releaseDeployLease(cleanup, leases, holder))
	}()
	return deploy(workCtx)
}

func acquireDeployLease(ctx context.Context, leases coordclient.LeaseInterface) (*coordv1.Lease, error) {
	readCtx, cancel := context.WithTimeout(ctx, leaseRequestTimeout)
	current, err := leases.Get(readCtx, deployLeaseName, metav1.GetOptions{})
	cancel()
	create := apierrors.IsNotFound(err)
	if err != nil && !create {
		return nil, err
	}
	if !create {
		if current.Spec.RenewTime == nil || current.Spec.LeaseDurationSeconds == nil || *current.Spec.LeaseDurationSeconds <= 0 {
			return nil, fmt.Errorf("cannot determine expiry of Lease %s/%s", current.Namespace, current.Name)
		}
		duration := time.Duration(*current.Spec.LeaseDurationSeconds) * time.Second
		if expiry := current.Spec.RenewTime.Add(duration); time.Now().Before(expiry) {
			return nil, fmt.Errorf("%w: Lease %s/%s is held until %s", errDeployBusy, current.Namespace, current.Name, expiry.Format(time.RFC3339))
		}
		// A fast operator clock can make a live Lease look expired. Observe a full
		// term locally; the resource-version check below rejects any intervening renewal.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(duration):
		}
	}
	now := metav1.NowMicro()
	spec := coordv1.LeaseSpec{
		HolderIdentity: new(rand.Text()), LeaseDurationSeconds: new(int32(leaseDuration / time.Second)),
		AcquireTime: &now, RenewTime: &now,
	}
	writeCtx, cancel := context.WithTimeout(ctx, leaseRequestTimeout)
	defer cancel()
	if create {
		current, err = leases.Create(writeCtx, &coordv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: deployLeaseName}, Spec: spec,
		}, metav1.CreateOptions{})
	} else {
		current.Spec = spec
		current, err = leases.Update(writeCtx, current, metav1.UpdateOptions{})
	}
	if apierrors.IsAlreadyExists(err) || apierrors.IsConflict(err) {
		return nil, errDeployBusy
	}
	if err != nil {
		// The write can commit without a response. Remove the Lease if it carries this identity.
		cleanup, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), leaseRequestTimeout)
		defer cancelCleanup()
		_ = releaseDeployLease(cleanup, leases, *spec.HolderIdentity)
		return nil, err
	}
	return current, nil
}

func renewDeployLease(ctx context.Context, leases coordclient.LeaseInterface, holder string) error {
	ticker := time.NewTicker(renewInterval)
	defer ticker.Stop()
	lastRenewal := time.Now()
	var renewErr error
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		now := time.Now()
		// Leave time for a cancelled deployment tool to terminate before another deploy can take over.
		if now.Sub(lastRenewal) >= leaseDuration/2 {
			return errors.Join(errors.New("renewal deadline exceeded"), renewErr)
		}
		// Read before each write. A renewal that commits without a response makes a kept copy stale.
		request, cancel := context.WithTimeout(ctx, leaseRequestTimeout)
		lease, err := heldDeployLease(request, leases, holder)
		if err == nil {
			lease.Spec.RenewTime = new(metav1.NewMicroTime(now))
			_, err = leases.Update(request, lease, metav1.UpdateOptions{})
		}
		cancel()
		switch {
		case err == nil:
			lastRenewal, renewErr = now, nil
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, errDeployLeaseLost) || apierrors.IsNotFound(err) || apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err):
			return err
		default:
			renewErr = err
		}
	}
}

// heldDeployLease reads the Lease. It returns errDeployLeaseLost when holder does not hold it.
func heldDeployLease(ctx context.Context, leases coordclient.LeaseInterface, holder string) (*coordv1.Lease, error) {
	current, err := leases.Get(ctx, deployLeaseName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if current.Spec.HolderIdentity == nil || *current.Spec.HolderIdentity != holder {
		return nil, errDeployLeaseLost
	}
	return current, nil
}

func releaseDeployLease(ctx context.Context, leases coordclient.LeaseInterface, holder string) error {
	current, err := heldDeployLease(ctx, leases, holder)
	if err == nil {
		err = leases.Delete(ctx, deployLeaseName, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{
			UID: &current.UID, ResourceVersion: &current.ResourceVersion,
		}})
	}
	if err != nil {
		return fmt.Errorf("release install Lease: %w", err)
	}
	return nil
}

// The stack's charts read their database credentials from these names.
const (
	databaseSecretName = "nvke-database"

	postgresNamespace       = "postgres"
	temporalNamespace       = "temporal"
	nvkeControllerNamespace = "nvke-controller"

	postgresUsername       = "postgres"
	postgresAddress        = "postgres-postgresql." + postgresNamespace + ".svc.cluster.local:5432"
	nvkeControllerDatabase = "nvke-controller"

	postgresUsernameKey               = "username"
	postgresPasswordKey               = "password"
	temporalPasswordKey               = "postgres-password"
	nvkeControllerConnectionStringKey = "database-connection-string"
)

var databaseSecretNamespaces = []string{temporalNamespace, nvkeControllerNamespace, postgresNamespace}

// ensureDatabaseSecrets creates the database namespaces and the database Secrets that are missing.
// It keeps existing Secrets and fails when one disagrees with the PostgreSQL Secret.
func ensureDatabaseSecrets(ctx context.Context, client coreclient.CoreV1Interface) error {
	existing := make(map[string]*corev1.Secret)
	var existingNames []string
	for _, namespace := range databaseSecretNamespaces {
		_, err := client.Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create namespace %s: %w", namespace, err)
		}
		secret, err := client.Secrets(namespace).Get(ctx, databaseSecretName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read Secret %s/%s: %w", namespace, databaseSecretName, err)
		}
		existing[namespace] = secret
		existingNames = append(existingNames, namespace+"/"+databaseSecretName)
	}

	postgresSecret := existing[postgresNamespace]
	if postgresSecret == nil {
		if len(existing) > 0 {
			return fmt.Errorf("missing Secret %s/%s, the source for existing %s",
				postgresNamespace, databaseSecretName, strings.Join(existingNames, " and "))
		}
		var err error
		postgresSecret, err = createDatabaseSecret(ctx, client, postgresNamespace, map[string][]byte{
			postgresUsernameKey: []byte(postgresUsername), postgresPasswordKey: []byte(rand.Text()),
		})
		if err != nil {
			return err
		}
	}
	if string(postgresSecret.Data[postgresUsernameKey]) != postgresUsername {
		return fmt.Errorf("key %s of Secret %s/%s is not %q", postgresUsernameKey, postgresNamespace, databaseSecretName, postgresUsername)
	}
	password := string(postgresSecret.Data[postgresPasswordKey])
	if password == "" {
		return fmt.Errorf("key %s of Secret %s/%s is empty", postgresPasswordKey, postgresNamespace, databaseSecretName)
	}
	redact.RegisterSecret(password)
	connection := url.URL{
		Scheme: "postgres", User: url.UserPassword(postgresUsername, password),
		Host: postgresAddress, Path: "/" + nvkeControllerDatabase, RawQuery: "sslmode=disable",
	}
	passwordCopies := []struct{ namespace, key, value string }{
		{temporalNamespace, temporalPasswordKey, password},
		{nvkeControllerNamespace, nvkeControllerConnectionStringKey, connection.String()},
	}
	for _, c := range passwordCopies {
		if s := existing[c.namespace]; s != nil && string(s.Data[c.key]) != c.value {
			return fmt.Errorf("key %s of Secret %s/%s does not match the value derived from Secret %s/%s",
				c.key, c.namespace, databaseSecretName, postgresNamespace, databaseSecretName)
		}
	}
	for _, c := range passwordCopies {
		if existing[c.namespace] != nil {
			continue
		}
		if _, err := createDatabaseSecret(ctx, client, c.namespace, map[string][]byte{c.key: []byte(c.value)}); err != nil {
			return err
		}
	}
	return nil
}

func createDatabaseSecret(ctx context.Context, client coreclient.CoreV1Interface, namespace string, data map[string][]byte) (*corev1.Secret, error) {
	secrets := client.Secrets(namespace)
	s, err := secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: databaseSecretName}, Data: data}, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("create Secret %s/%s: %w", namespace, databaseSecretName, err)
	}
	return s, nil
}
