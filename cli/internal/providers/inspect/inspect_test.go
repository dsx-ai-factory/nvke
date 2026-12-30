// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package inspect

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dsx-ai-factory/nvke/cli/internal/providers"
	"github.com/dsx-ai-factory/nvke/cli/internal/providers/credentials"
	"github.com/dsx-ai-factory/nvke/cli/internal/providers/inspect/inspecttest"
)

// clientsOf returns a factory of the clients of cluster.
func clientsOf(cluster *inspecttest.Cluster) ClientsFactory {
	return func(string) (Clients, error) {
		return Clients{Kube: cluster.Kube(), Dynamic: cluster.Dynamic()}, nil
	}
}

// unusedLister is a lister factory for tests whose cluster serves no Identity
// CRD, so Inspect must not build a client to read Identities.
func unusedLister(t *testing.T) credentials.ListerFactory {
	t.Helper()
	return func(string) (credentials.Lister, error) {
		t.Error("Inspect built an Identity lister although no Identity CRD is established")
		return nil, errors.New("unexpected")
	}
}

// fakeIdentities answers Identity lists with fixed results and records each
// request.
type fakeIdentities struct {
	identities []credentials.Identity
	err        error
	requests   []string
}

func (f *fakeIdentities) List(_ context.Context, kind providers.IdentityKind, namespace string) ([]credentials.Identity, error) {
	f.requests = append(f.requests, kind.Kind+" in "+namespace)
	return f.identities, f.err
}

// listerOf returns a factory serving f, and a counter of how often it was
// called.
func listerOf(f *fakeIdentities) (credentials.ListerFactory, *int) {
	calls := 0
	return func(string) (credentials.Lister, error) {
		calls++
		return f, nil
	}, &calls
}

// checkedIdentity returns an Identity in namespace naming secret, whose last
// check of its current spec finished age ago with the given Ready status.
func checkedIdentity(namespace, secret string, age time.Duration, status, reason string) credentials.Identity {
	return credentials.Identity{
		Namespace:   namespace,
		Name:        "nico-default",
		Generation:  1,
		Created:     time.Now().Add(-time.Hour),
		SecretName:  secret,
		Ready:       &credentials.Condition{Status: status, Reason: reason, Message: "checked", ObservedGeneration: 1},
		LastChecked: new(time.Now().Add(-age)),
	}
}

// nicoWithIdentityCRD returns NICo's CRDs plus its Identity CRD.
func nicoWithIdentityCRD(t *testing.T) string {
	t.Helper()
	nico := supported(t, providers.TypeNico)
	return crdJSON(slices.Concat(nico.CRDNames, []string{nico.Identity.CRDName()})...)
}

// supported returns the entry for typ from the set nvkectl supports.
func supported(t *testing.T, typ providers.Type) providers.Provider {
	t.Helper()
	for _, p := range providers.Supported() {
		if p.Type == typ {
			return p
		}
	}
	t.Fatalf("%s is not in the supported set", typ)
	return providers.Provider{}
}

// kubeconfig writes a throwaway file so Inspect's existence check passes.
func kubeconfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte("apiVersion: v1\n"), 0o600); err != nil {
		t.Fatalf("writing kubeconfig: %v", err)
	}
	return path
}

// crdJSON renders a CRD list where every named CRD is established and serving.
func crdJSON(names ...string) string {
	items := make([]string, 0, len(names))
	for _, n := range names {
		items = append(items, `{"metadata":{"name":"`+n+`"},`+
			`"spec":{"versions":[{"served":true}]},`+
			`"status":{"conditions":[{"type":"Established","status":"True"}]}}`)
	}
	return `{"items":[` + strings.Join(items, ",") + `]}`
}

const emptyList = `{"items":[]}`

// deployJSON renders one manager Deployment.
func deployJSON(namespace, name, appName string, available bool, ready, desired int, args string) string {
	cond := "False"
	if available {
		cond = "True"
	}
	return `{"items":[{"metadata":{"name":"` + name + `","namespace":"` + namespace + `",` +
		`"labels":{"app.kubernetes.io/name":"` + appName + `"},"generation":1},` +
		`"spec":{"template":{"spec":{"containers":[{"args":[` + args + `]}]}}},` +
		`"status":{"observedGeneration":1,"readyReplicas":` + itoa(ready) + `,"replicas":` + itoa(desired) +
		`,"conditions":[{"type":"Available","status":"` + cond + `"}]}}]}`
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	digits := ""
	for ; i > 0; i /= 10 {
		digits = string(rune('0'+i%10)) + digits
	}
	return digits
}

// statusFor picks one provider's result out of the slice.
func statusFor(t *testing.T, all []Status, typ providers.Type) Status {
	t.Helper()
	for _, s := range all {
		if s.Type == typ {
			return s
		}
	}
	t.Fatalf("no status reported for %s", typ)
	return Status{}
}

func TestInspect_NoCRDsInstalled(t *testing.T) {
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        emptyList,
		inspecttest.ListDeployments: emptyList,
	}}

	got, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect returned an error for a cluster with no providers: %v", err)
	}
	if len(got) != len(providers.Supported()) {
		t.Fatalf("reported %d providers, want %d", len(got), len(providers.Supported()))
	}
	for _, s := range got {
		if s.State != StateNotInstalled {
			t.Errorf("%s state = %s, want %s", s.Type, s.State, StateNotInstalled)
		}
	}
	if r.Requested(inspecttest.GetSecret) {
		t.Error("probed for a Secret even though no provider was installed")
	}
}

func TestInspect_OneInstalledOneNot(t *testing.T) {
	nico := supported(t, providers.TypeNico)
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        crdJSON(nico.CRDNames...),
		inspecttest.ListDeployments: emptyList,
		inspecttest.GetSecret:       "",
	}}

	got, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if s := statusFor(t, got, providers.TypeNico); s.State != StateNotConfigured {
		t.Errorf("nico state = %s (%s), want %s", s.State, s.Detail, StateNotConfigured)
	}
	if s := statusFor(t, got, providers.TypeLaunchLayer); s.State != StateNotInstalled {
		t.Errorf("launchlayer state = %s, want %s", s.State, StateNotInstalled)
	}
}

func TestInspect_CRDNotEstablished(t *testing.T) {
	nico := supported(t, providers.TypeNico)
	notEstablished := `{"items":[{"metadata":{"name":"` + nico.CRDNames[0] + `"},` +
		`"spec":{"versions":[{"served":true}]},` +
		`"status":{"conditions":[{"type":"Established","status":"False"}]}}]}`
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        notEstablished,
		inspecttest.ListDeployments: emptyList,
	}}

	got, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if s := statusFor(t, got, providers.TypeNico); s.State != StateNotInstalled {
		t.Errorf("state = %s, want %s for a CRD that is not established", s.State, StateNotInstalled)
	}
}

func TestInspect_CRDNoServedVersion(t *testing.T) {
	nico := supported(t, providers.TypeNico)
	unserved := `{"items":[{"metadata":{"name":"` + nico.CRDNames[0] + `"},` +
		`"spec":{"versions":[{"served":false}]},` +
		`"status":{"conditions":[{"type":"Established","status":"True"}]}}]}`
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        unserved,
		inspecttest.ListDeployments: emptyList,
	}}

	got, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if s := statusFor(t, got, providers.TypeNico); s.State != StateNotInstalled {
		t.Errorf("state = %s, want %s for a CRD serving no version", s.State, StateNotInstalled)
	}
}

func TestInspect_ConfiguredWhenManagerAvailable(t *testing.T) {
	nico := supported(t, providers.TypeNico)
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        crdJSON(nico.CRDNames...),
		inspecttest.ListDeployments: deployJSON("capnico-system", "controller-manager", nico.AppName, true, 1, 1, ""),
		inspecttest.GetSecret:       "secret/nico-credentials\n",
	}}

	got, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	s := statusFor(t, got, providers.TypeNico)
	if s.State != StateConfigured {
		t.Errorf("state = %s (%s), want %s", s.State, s.Detail, StateConfigured)
	}
	if !r.Requested("get secret capnico-system/nico-credentials") {
		t.Errorf("did not probe the expected Secret; requests were %v", r.Requests())
	}
}

// TestInspect_NoManagerDeployment covers the state the end-to-end suite
// produces: CRDs applied and a Secret written, but no controller running.
func TestInspect_NoManagerDeployment(t *testing.T) {
	nico := supported(t, providers.TypeNico)
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        crdJSON(nico.CRDNames...),
		inspecttest.ListDeployments: emptyList,
		inspecttest.GetSecret:       "secret/nico-credentials\n",
	}}

	got, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	s := statusFor(t, got, providers.TypeNico)
	if s.State != StateDegraded {
		t.Errorf("state = %s, want %s when the manager is absent", s.State, StateDegraded)
	}
	if !strings.Contains(s.Detail, "no manager Deployment found") {
		t.Errorf("detail = %q, want it to say the manager was not found", s.Detail)
	}
}

func TestInspect_ManagerNotAvailable(t *testing.T) {
	nico := supported(t, providers.TypeNico)
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        crdJSON(nico.CRDNames...),
		inspecttest.ListDeployments: deployJSON("capnico-system", "controller-manager", nico.AppName, false, 0, 1, ""),
		inspecttest.GetSecret:       "secret/nico-credentials\n",
	}}

	got, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	s := statusFor(t, got, providers.TypeNico)
	if s.State != StateDegraded {
		t.Errorf("state = %s, want %s", s.State, StateDegraded)
	}
	if s.ReadyReplicas != 0 || s.DesiredReplicas != 1 {
		t.Errorf("replicas = %d/%d, want 0/1", s.ReadyReplicas, s.DesiredReplicas)
	}
}

// TestInspect_ManagerFlagsOverrideSecretLocation covers a manager told to read
// its credentials from somewhere other than the provider's default.
func TestInspect_ManagerFlagsOverrideSecretLocation(t *testing.T) {
	nico := supported(t, providers.TypeNico)
	args := `"--provider-credentials-namespace=other-ns","--provider-credentials-secret-name","other-secret"`
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        crdJSON(nico.CRDNames...),
		inspecttest.ListDeployments: deployJSON("capnico-system", "controller-manager", nico.AppName, true, 1, 1, args),
		inspecttest.GetSecret:       "secret/other-secret\n",
	}}

	got, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	s := statusFor(t, got, providers.TypeNico)
	if s.SecretNamespace != "other-ns" || s.SecretName != "other-secret" {
		t.Errorf("secret = %s/%s, want other-ns/other-secret", s.SecretNamespace, s.SecretName)
	}
	if !r.Requested("get secret other-ns/other-secret") {
		t.Errorf("did not probe the overridden Secret; requests were %v", r.Requests())
	}
}

// TestInspect_ManagerFoundByNamespaceAndName covers a provider whose manager
// carries no recognisable app label, so only the registry's fallback finds it.
func TestInspect_ManagerFoundByNamespaceAndName(t *testing.T) {
	nico := supported(t, providers.TypeNico)
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        crdJSON(nico.CRDNames...),
		inspecttest.ListDeployments: deployJSON("capnico-system", "controller-manager", "something-else", true, 1, 1, ""),
		inspecttest.GetSecret:       "secret/nico-credentials\n",
	}}

	got, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if s := statusFor(t, got, providers.TypeNico); s.State != StateConfigured {
		t.Errorf("state = %s (%s), want %s via the namespace/name fallback", s.State, s.Detail, StateConfigured)
	}
}

// TestInspect_SecretProbeForbidden covers a kubeconfig that may list providers
// but not read their credentials. That is not knowledge of a broken provider,
// and it must not fail the whole table.
func TestInspect_SecretProbeForbidden(t *testing.T) {
	nico := supported(t, providers.TypeNico)
	r := &inspecttest.Cluster{
		Responses: map[string]string{
			inspecttest.ListCRDs:        crdJSON(nico.CRDNames...),
			inspecttest.ListDeployments: deployJSON("capnico-system", "controller-manager", nico.AppName, true, 1, 1, ""),
		},
		Failures: map[string]string{
			inspecttest.GetSecret: `Error from server (Forbidden): secrets "nico-credentials" is forbidden`,
		},
	}

	got, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect returned an error for an unreadable Secret: %v", err)
	}
	s := statusFor(t, got, providers.TypeNico)
	if s.State != StateUnknown {
		t.Errorf("state = %s, want %s", s.State, StateUnknown)
	}
	if !strings.Contains(s.Detail, "forbidden") {
		t.Errorf("detail = %q, want it to carry the reason", s.Detail)
	}
	if s := statusFor(t, got, providers.TypeLaunchLayer); s.State != StateNotInstalled {
		t.Errorf("one unreadable provider changed another's state to %s", s.State)
	}
}

// TestInspect_LaunchLayerUnconfiguredIsNoted covers the provider that runs
// unauthenticated by design, where a missing Secret is a choice.
func TestInspect_LaunchLayerUnconfiguredIsNoted(t *testing.T) {
	ll := supported(t, providers.TypeLaunchLayer)
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        crdJSON(ll.CRDNames...),
		inspecttest.ListDeployments: emptyList,
	}}

	got, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	s := statusFor(t, got, providers.TypeLaunchLayer)
	if s.State != StateNotConfigured {
		t.Errorf("state = %s, want %s", s.State, StateNotConfigured)
	}
	if !strings.Contains(s.Detail, "unauthenticated") {
		t.Errorf("detail = %q, want it to say running without a Secret is supported", s.Detail)
	}
}

// TestInspect_LaunchLayerWithoutBaseURL covers credentials with nowhere to send
// them. CAPLL takes its address from --base-url rather than the Secret, and an
// absent address is not a startup failure, so this is otherwise invisible.
func TestInspect_LaunchLayerWithoutBaseURL(t *testing.T) {
	ll := supported(t, providers.TypeLaunchLayer)
	args := `"--identity-secret=ll-credentials"`
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        crdJSON(ll.CRDNames...),
		inspecttest.ListDeployments: deployJSON("capll-system", "mgr", ll.AppName, true, 1, 1, args),
		inspecttest.GetSecret:       "secret/ll-credentials\n",
	}}

	got, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	s := statusFor(t, got, providers.TypeLaunchLayer)
	if s.State != StateDegraded {
		t.Errorf("state = %s (%s), want %s when the manager has no --base-url", s.State, s.Detail, StateDegraded)
	}
	if !strings.Contains(s.Detail, "--base-url") {
		t.Errorf("detail = %q, want it to name the missing flag", s.Detail)
	}
}

func TestInspect_LaunchLayerWithBaseURLIsConfigured(t *testing.T) {
	ll := supported(t, providers.TypeLaunchLayer)
	args := `"--identity-secret=ll-credentials","--base-url","https://ll.example.com"`
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        crdJSON(ll.CRDNames...),
		inspecttest.ListDeployments: deployJSON("capll-system", "mgr", ll.AppName, true, 1, 1, args),
		inspecttest.GetSecret:       "secret/ll-credentials\n",
	}}

	got, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if s := statusFor(t, got, providers.TypeLaunchLayer); s.State != StateConfigured {
		t.Errorf("state = %s (%s), want %s", s.State, s.Detail, StateConfigured)
	}
}

// TestInspect_NicoNeedsNoEndpointFlag guards the asymmetry: NICo carries its
// endpoint in the credentials Secret, so it must not be judged on manager flags.
func TestInspect_NicoNeedsNoEndpointFlag(t *testing.T) {
	nico := supported(t, providers.TypeNico)
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        crdJSON(nico.CRDNames...),
		inspecttest.ListDeployments: deployJSON("capnico-system", "controller-manager", nico.AppName, true, 1, 1, ""),
		inspecttest.GetSecret:       "secret/nico-credentials\n",
	}}

	got, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if s := statusFor(t, got, providers.TypeNico); s.State != StateConfigured {
		t.Errorf("state = %s (%s), want %s with no endpoint flag on the manager", s.State, s.Detail, StateConfigured)
	}
}

func TestInspect_KubeconfigNotConfigured(t *testing.T) {
	r := &inspecttest.Cluster{}
	_, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), "")
	if err == nil {
		t.Fatal("Inspect accepted an empty kubeconfig")
	}
	if !strings.Contains(err.Error(), "config set-site") {
		t.Errorf("error = %q, want it to name the command that fixes it", err)
	}
	if got := r.Requests(); len(got) != 0 {
		t.Errorf("made %d requests without a kubeconfig", len(got))
	}
}

func TestInspect_KubeconfigMissingFile(t *testing.T) {
	r := &inspecttest.Cluster{}
	missing := filepath.Join(t.TempDir(), "absent.kubeconfig")
	_, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), missing)
	if err == nil {
		t.Fatal("Inspect accepted a kubeconfig path that does not exist")
	}
	if !strings.Contains(err.Error(), missing) {
		t.Errorf("error = %q, want it to name the path", err)
	}
}

func TestInspect_ForbiddenListNamesThePermission(t *testing.T) {
	r := &inspecttest.Cluster{Failures: map[string]string{
		inspecttest.ListCRDs: `Error from server (Forbidden): customresourcedefinitions is forbidden`,
	}}

	_, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err == nil {
		t.Fatal("Inspect succeeded despite being unable to list CRDs")
	}
	if !strings.Contains(err.Error(), "cluster-wide") {
		t.Errorf("error = %q, want it to explain the permission it needs", err)
	}
}

func TestInspect_RefusedConnectionHasNoPermissionMessage(t *testing.T) {
	r := &inspecttest.Cluster{Failures: map[string]string{inspecttest.ListCRDs: "the connection to the server was refused"}}

	_, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t))
	if err == nil {
		t.Fatal("Inspect succeeded despite being unable to list CRDs")
	}
	if strings.Contains(err.Error(), "cluster-wide") {
		t.Errorf("error = %q, want no permission message for a refused connection", err)
	}
}

// TestInspect_RequestsAreExact pins the questions asked of the cluster.
func TestInspect_RequestsAreExact(t *testing.T) {
	nico := supported(t, providers.TypeNico)
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        crdJSON(nico.CRDNames...),
		inspecttest.ListDeployments: deployJSON("capnico-system", "controller-manager", nico.AppName, true, 1, 1, ""),
		inspecttest.GetSecret:       "secret/nico-credentials\n",
	}}

	if _, err := Inspect(context.Background(), clientsOf(r), unusedLister(t), kubeconfig(t)); err != nil {
		t.Fatalf("Inspect: %v", err)
	}

	want := []string{
		"list crds",
		"list deployments in all namespaces with app.kubernetes.io/name",
		"get secret capnico-system/nico-credentials",
	}
	if got := r.Requests(); !slices.Equal(got, want) {
		t.Errorf("requests = %q, want %q", got, want)
	}
}

func TestFlagValue(t *testing.T) {
	cases := []struct {
		name string
		args []string
		flag string
		want string
		ok   bool
	}{
		{"equals form", []string{"--identity-secret=creds"}, "--identity-secret", "creds", true},
		{"space form", []string{"--identity-secret", "creds"}, "--identity-secret", "creds", true},
		{"absent", []string{"--other=1"}, "--identity-secret", "", false},
		{"empty flag name", []string{"--identity-secret=creds"}, "", "", false},
		{"trailing flag with no value", []string{"--identity-secret"}, "--identity-secret", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := flagValue(tc.args, tc.flag)
			if got != tc.want || ok != tc.ok {
				t.Errorf("flagValue() = %q, %v; want %q, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestInspect_CredentialsComeFromTheIdentityNamingTheSecret(t *testing.T) {
	nico := supported(t, providers.TypeNico)
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        nicoWithIdentityCRD(t),
		inspecttest.ListDeployments: deployJSON("capnico-system", "controller-manager", nico.AppName, true, 1, 1, ""),
		inspecttest.GetSecret:       "secret/nico-credentials\n",
	}}
	ids := &fakeIdentities{identities: []credentials.Identity{
		checkedIdentity("capnico-system", "nico-credentials", time.Minute, "True", "ValidationSucceeded"),
	}}
	newLister, calls := listerOf(ids)

	got, err := Inspect(t.Context(), clientsOf(r), newLister, kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	s := statusFor(t, got, providers.TypeNico)
	if s.State != StateConfigured {
		t.Errorf("state = %s (%s), want %s: credential health must not change STATE", s.State, s.Detail, StateConfigured)
	}
	if s.Credentials == nil || s.Credentials.Health != credentials.HealthHealthy {
		t.Fatalf("credentials = %+v, want HEALTHY", s.Credentials)
	}
	if strings.Join(ids.requests, ";") != "NicoIdentity in capnico-system" {
		t.Errorf("Identity lists = %v, want one list of NicoIdentity in capnico-system", ids.requests)
	}
	if *calls != 1 {
		t.Errorf("lister factory called %d times, want once", *calls)
	}
	if ll := statusFor(t, got, providers.TypeLaunchLayer); ll.Credentials != nil {
		t.Errorf("launchlayer credentials = %+v, want none: it publishes no Identity", ll.Credentials)
	}
}

func TestInspect_CredentialsFollowTheManagersSecretFlags(t *testing.T) {
	nico := supported(t, providers.TypeNico)
	args := `"--provider-credentials-namespace=other-ns","--provider-credentials-secret-name","other-secret"`
	r := &inspecttest.Cluster{Responses: map[string]string{
		inspecttest.ListCRDs:        nicoWithIdentityCRD(t),
		inspecttest.ListDeployments: deployJSON("capnico-system", "controller-manager", nico.AppName, true, 1, 1, args),
		inspecttest.GetSecret:       "secret/other-secret\n",
	}}
	ids := &fakeIdentities{identities: []credentials.Identity{
		checkedIdentity("other-ns", "nico-credentials", time.Minute, "True", "ValidationSucceeded"),
		checkedIdentity("other-ns", "other-secret", time.Minute, "False", "AuthenticationFailed"),
	}}
	newLister, _ := listerOf(ids)

	got, err := Inspect(t.Context(), clientsOf(r), newLister, kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if strings.Join(ids.requests, ";") != "NicoIdentity in other-ns" {
		t.Errorf("Identity lists = %v, want the manager's credentials namespace", ids.requests)
	}
	s := statusFor(t, got, providers.TypeNico)
	if s.Credentials == nil || s.Credentials.Health != credentials.HealthFailing {
		t.Errorf("credentials = %+v, want the Identity naming other-secret, which is FAILING", s.Credentials)
	}
}

func TestInspect_CredentialsReportedWhenTheSecretCannotBeRead(t *testing.T) {
	nico := supported(t, providers.TypeNico)
	r := &inspecttest.Cluster{
		Responses: map[string]string{
			inspecttest.ListCRDs:        nicoWithIdentityCRD(t),
			inspecttest.ListDeployments: deployJSON("capnico-system", "controller-manager", nico.AppName, true, 1, 1, ""),
		},
		Failures: map[string]string{
			inspecttest.GetSecret: `Error from server (Forbidden): secrets "nico-credentials" is forbidden`,
		},
	}
	ids := &fakeIdentities{identities: []credentials.Identity{
		checkedIdentity("capnico-system", "nico-credentials", time.Minute, "True", "ValidationSucceeded"),
	}}
	newLister, _ := listerOf(ids)

	got, err := Inspect(t.Context(), clientsOf(r), newLister, kubeconfig(t))
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	s := statusFor(t, got, providers.TypeNico)
	if s.State != StateUnknown {
		t.Errorf("state = %s, want %s", s.State, StateUnknown)
	}
	if s.Credentials == nil || s.Credentials.Health != credentials.HealthHealthy {
		t.Errorf("credentials = %+v, want HEALTHY: reading Identities needs no Secret access", s.Credentials)
	}
}
