// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkectl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	oras "oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/memory"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/controllerdeploy"
	bootstrapengine "github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/engine"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/manifest"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/sitecluster"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/sitespec"
	"github.com/dsx-ai-factory/nvke/cli/internal/clients"
	"github.com/dsx-ai-factory/nvke/cli/internal/config"
	"github.com/dsx-ai-factory/nvke/cli/internal/deploypath/stackconfig"
	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile/helmfiletest"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy"
	"github.com/dsx-ai-factory/nvke/cli/internal/nvkedeploy/nvkedeploytest"
	"github.com/dsx-ai-factory/nvke/cli/internal/telemetry"
	"github.com/dsx-ai-factory/nvke/cli/schemas/v1alpha1"
	api "github.com/dsx-ai-factory/nvke/controller/api"
)

// fakeCWERunner is a scripted controllerdeploy.CommandRunner: every helm call
// succeeds, and every `kubectl get --raw .../readyz` call reports healthy
// immediately, so runBootstrapSite's controller deploy step can be exercised
// without a real helm binary, kubectl binary or cluster.
type fakeCWERunner struct{}

func (r fakeCWERunner) Run(_ context.Context, name string, args ...string) (string, error) {
	joined := strings.Join(args, " ")
	if name == "kubectl" && strings.Contains(joined, "readyz") {
		return `{"status":"ok","checks":{"database":"ok","temporal":"ok"}}`, nil
	}
	if name == "kubectl" && strings.Contains(joined, "capi-controller-manager") {
		// CAPI is not installed yet, so controllerdeploy runs clusterctl.
		return "Error from server (NotFound)", errors.New("exit status 1")
	}
	return "", nil
}

const fakeBreakglassCertPEM = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"

var kubeAPICodecs = serializer.NewCodecFactory(scheme.Scheme)

// bootstrapSecrets serves the Secrets a bootstrap reads from the bootstrap kind
// cluster: the kubeconfig of the finished cluster and its etcd encryption key.
type bootstrapSecrets struct {
	// kubeconfig is the kubeconfig the controller publishes. Nil means it is never published.
	kubeconfig []byte
	// etcdKeyErr fails the read of the key Secret.
	etcdKeyErr error

	mu   sync.Mutex
	read []string
}

func newBootstrapSecrets(t *testing.T) *bootstrapSecrets {
	t.Helper()
	return &bootstrapSecrets{kubeconfig: fakeSiteKubeconfig(t)}
}

func (b *bootstrapSecrets) client(string) (kubernetes.Interface, error) {
	kube := fake.NewClientset()
	kube.PrependReactor("get", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		namespace, name := action.GetNamespace(), action.(clienttesting.GetAction).GetName()
		b.mu.Lock()
		b.read = append(b.read, namespace+"/"+name)
		b.mu.Unlock()

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
		switch {
		case strings.HasPrefix(name, "etcd-encryption-key-") && b.etcdKeyErr != nil:
			return true, nil, b.etcdKeyErr
		case strings.HasPrefix(name, "etcd-encryption-key-"):
			secret.Data = map[string][]byte{"active": []byte(fakeEtcdKey), "active-since": []byte("1")}
		case strings.HasSuffix(name, "-kubeconfig") && b.kubeconfig != nil:
			secret.Data = map[string][]byte{"value": b.kubeconfig}
		default:
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, name)
		}
		return true, secret, nil
	})
	return kube, nil
}

// readSecret reports whether a Secret whose name holds fragment was read.
func (b *bootstrapSecrets) readSecret(fragment string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.ContainsFunc(b.read, func(secret string) bool { return strings.Contains(secret, fragment) })
}

// fakeSiteKubeconfig is an admin.conf that points at an httptest kube-apiserver.
// That server signs kube-apiserver-client CSRs so bootstrap can run
// GenerateBreakglassKubeconfig without a cluster.
func fakeSiteKubeconfig(t *testing.T) []byte {
	t.Helper()

	var mu sync.Mutex
	bindings := map[string]struct{}{}
	csrs := map[string]*certificatesv1.CertificateSigningRequest{}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /apis/rbac.authorization.k8s.io/v1/clusterrolebindings", func(w http.ResponseWriter, r *http.Request) {
		var b rbacv1.ClusterRoleBinding
		if err := decodeK8sObject(r, &b); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if _, ok := bindings[b.Name]; ok {
			writeK8sObject(w, r, http.StatusConflict, &metav1.Status{
				TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
				Status:   metav1.StatusFailure,
				Reason:   metav1.StatusReasonAlreadyExists,
				Code:     http.StatusConflict,
				Message:  b.Name + " already exists",
			})
			return
		}
		bindings[b.Name] = struct{}{}
		writeK8sObject(w, r, http.StatusCreated, &b)
	})
	mux.HandleFunc("POST /apis/certificates.k8s.io/v1/certificatesigningrequests", func(w http.ResponseWriter, r *http.Request) {
		var csr certificatesv1.CertificateSigningRequest
		if err := decodeK8sObject(r, &csr); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		csrs[csr.Name] = csr.DeepCopy()
		mu.Unlock()
		writeK8sObject(w, r, http.StatusCreated, &csr)
	})
	mux.HandleFunc("PUT /apis/certificates.k8s.io/v1/certificatesigningrequests/{name}/approval", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		var csr certificatesv1.CertificateSigningRequest
		if err := decodeK8sObject(r, &csr); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		stored, ok := csrs[name]
		if !ok {
			mu.Unlock()
			http.NotFound(w, r)
			return
		}
		stored.Status.Conditions = csr.Status.Conditions
		stored.Status.Certificate = []byte(fakeBreakglassCertPEM)
		csrs[name] = stored
		out := stored.DeepCopy()
		mu.Unlock()
		writeK8sObject(w, r, http.StatusOK, out)
	})
	mux.HandleFunc("GET /apis/certificates.k8s.io/v1/certificatesigningrequests/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		mu.Lock()
		stored, ok := csrs[name]
		mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeK8sObject(w, r, http.StatusOK, stored)
	})
	mux.HandleFunc("DELETE /apis/certificates.k8s.io/v1/certificatesigningrequests/{name}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		delete(csrs, r.PathValue("name"))
		mu.Unlock()
		writeK8sObject(w, r, http.StatusOK, &metav1.Status{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
			Status:   metav1.StatusSuccess,
			Code:     http.StatusOK,
		})
	})

	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["cluster"] = &clientcmdapi.Cluster{
		Server:                   srv.URL,
		CertificateAuthorityData: ca,
	}
	cfg.AuthInfos["kubernetes-admin"] = &clientcmdapi.AuthInfo{Token: "test"}
	cfg.Contexts["admin"] = &clientcmdapi.Context{Cluster: "cluster", AuthInfo: "kubernetes-admin"}
	cfg.CurrentContext = "admin"
	raw, err := clientcmd.Write(*cfg)
	if err != nil {
		t.Fatalf("write fake site kubeconfig: %v", err)
	}
	return raw
}

func decodeK8sObject(r *http.Request, into runtime.Object) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	_, _, err = kubeAPICodecs.UniversalDeserializer().Decode(body, nil, into)
	return err
}

func writeK8sObject(w http.ResponseWriter, r *http.Request, code int, obj runtime.Object) {
	mediaType := runtime.ContentTypeJSON
	if strings.Contains(r.Header.Get("Accept"), runtime.ContentTypeProtobuf) {
		mediaType = runtime.ContentTypeProtobuf
	}
	info, ok := runtime.SerializerInfoForMediaType(kubeAPICodecs.SupportedMediaTypes(), mediaType)
	if !ok {
		http.Error(w, "no serializer for "+mediaType, http.StatusInternalServerError)
		return
	}
	if gvks, _, err := scheme.Scheme.ObjectKinds(obj); err == nil && len(gvks) > 0 {
		obj.GetObjectKind().SetGroupVersionKind(gvks[0])
	}
	w.Header().Set("Content-Type", info.MediaType)
	w.WriteHeader(code)
	_ = info.Serializer.Encode(obj, w)
}

// startFakeCWEAPI stands up an HTTP server that answers the two calls
// `bootstrap site` makes after the deploy — create the cluster, then poll it —
// and points nvkectl at it through the port it dials.
//
// A real server rather than an injected client: the address is the thing under
// test on this path. nvkectl builds it from the host port the controller NodePort was
// mapped to, and a client handed in by a test would prove nothing about that.
func startFakeCWEAPI(t *testing.T, provisioned bool) {
	t.Helper()
	joined := 0
	if provisioned {
		joined = 1
	}
	startFakeCWEAPIWithNodes(t, provisioned, 1, joined)
}

// startFakeCWEAPIWithNodes is startFakeCWEAPI with the control-plane node list
// spelled out: total nodes, of which the first joined have finished
// provisioning. It is how a test holds a control plane short of the count the
// site spec asked for, which is the state the cluster's own Provisioned
// condition cannot distinguish from a finished one.
func startFakeCWEAPIWithNodes(t *testing.T, provisioned bool, total, joined int) {
	t.Helper()

	id := uuid.New()
	status := api.ConditionStatusTrue
	if !provisioned {
		status = api.ConditionStatusFalse
	}
	cluster := api.Cluster{
		ID:   id,
		Name: "nvke-site",
		Conditions: api.ClusterConditions{
			Provisioned:  api.Condition{Status: status},
			Provisioning: api.Condition{Status: api.ConditionStatusTrue},
			Deleting:     api.Condition{Status: api.ConditionStatusFalse},
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /api/clusters", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(cluster)
	})
	mux.HandleFunc("GET /api/clusters/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cluster)
	})
	mux.HandleFunc("GET /api/nodes", func(w http.ResponseWriter, _ *http.Request) {
		nodes := make([]api.Node, 0, total)
		for i := range total {
			status, message := api.ConditionStatusFalse, "Joining node"
			if i < joined {
				status, message = api.ConditionStatusTrue, "Provisioned node"
			}
			nodes = append(nodes, api.Node{
				Name:         fmt.Sprintf("node%d", i+1),
				ControlPlane: true,
				Conditions: api.NodeConditions{
					Provisioned: api.Condition{Status: status, Message: message},
				},
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.ListNodesResponse{Nodes: nodes})
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for fake controller API: %v", err)
	}
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener = listener
	srv.Start()
	t.Cleanup(srv.Close)

	_, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("parsing the test server address %q: %v", srv.URL, err)
	}
	t.Setenv("NVKECTL_NVKE_CONTROLLER_PORT", port)
}

// fakeBootstrapRunner is a scripted bootstrapengine.CommandRunner so
// runBootstrapSite can be exercised without a real kind binary or container
// runtime. It answers every invocation the happy path issues: no existing
// cluster, a successful create, and a resolvable host manifest digest.
type fakeBootstrapRunner struct{}

func (fakeBootstrapRunner) Run(_ context.Context, _ map[string]string, name string, args ...string) (string, error) {
	if len(args) < 2 {
		return "", nil
	}
	if name == "kind" && args[0] == "get" && args[1] == "clusters" {
		// Mirrors kind's own exit-1-with-message behavior when no
		// clusters exist, which bootstrapengine.Exists treats as
		// "false, nil" rather than a real error.
		return "No kind clusters found.\n", errors.New("exit status 1")
	}
	if args[0] == "image" && args[1] == "inspect" {
		// Target digest and host manifest digest, equal: nothing to flatten.
		d := "sha256:" + strings.Repeat("a", 64)
		return d + " " + d + "\n", nil
	}
	return "", nil
}

const validSiteSpec = `
clusterName: nvke-site
cluster:
  nodes:
    - name: node1
      ip: 10.0.0.1
  k8sVersion: "1.32.0"
  cniName: ovn-kubernetes
  podCidr: "10.100.0.0/16"
  serviceCidr: "10.200.0.0/16"
`

const threeNodeSiteSpec = `
clusterName: nvke-site
cluster:
  nodes:
    - name: node1
      ip: 10.0.0.1
    - name: node2
      ip: 10.0.0.2
    - name: node3
      ip: 10.0.0.3
  controlPlaneVIP: 10.0.0.100
  k8sVersion: "1.32.0"
  cniName: ovn-kubernetes
  podCidr: "10.100.0.0/16"
  serviceCidr: "10.200.0.0/16"
`

// TestBootstrapSiteCommandWired verifies the command tree exposes
// "nvkectl bootstrap site" — the runnable command required by the ticket.
func TestBootstrapSiteCommandWired(t *testing.T) {
	root := NewRootCmd("test", "test", "test", "test")
	cmd, _, err := root.Find([]string{"bootstrap", siteSubcommand})
	if err != nil {
		t.Fatalf("find bootstrap site: %v", err)
	}
	if cmd.Name() != siteSubcommand {
		t.Fatalf("resolved command = %q, want %q", cmd.Name(), siteSubcommand)
	}
}

// TestBootstrapSiteImageFlags pins the two image flags by name, so the
// registration cannot drift from the help text and the docs that name them.
func TestBootstrapSiteImageFlags(t *testing.T) {
	root := NewRootCmd("test", "test", "test", "test")
	cmd, _, err := root.Find([]string{"bootstrap", siteSubcommand})
	if err != nil {
		t.Fatalf("find bootstrap site: %v", err)
	}
	for _, name := range []string{"nvke-controller-image", "provisioned-provider-image"} {
		if cmd.Flags().Lookup(name) == nil {
			t.Errorf("bootstrap site has no --%s flag", name)
		}
	}
	for _, name := range []string{"controller-image", "cwe-image"} {
		if cmd.Flags().Lookup(name) != nil {
			t.Errorf("bootstrap site still registers --%s", name)
		}
	}
}

// TestRunBootstrapSiteDryRunValid confirms a valid site spec passes validation
// and dry-run returns no error without dispatching anything.
func TestRunBootstrapSiteDryRunValid(t *testing.T) {
	path := writeSiteSpec(t, validSiteSpec)
	if err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{siteSpec: path, dryRun: true}); err != nil {
		t.Fatalf("dry-run of valid site spec returned error: %v", err)
	}
}

// A pipe yields its bytes once, so the dry run reads a site spec pipe a single time.
func TestRunBootstrapSiteDryRunReadsASiteSpecPipeOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sitespec.yaml")
	require.NoError(t, syscall.Mkfifo(path, 0o600))
	written := make(chan error, 1)
	go func() { written <- os.WriteFile(path, []byte(validSiteSpec), 0o600) }()

	var out bytes.Buffer
	err := runBootstrapSite(t.Context(), &out, &bootstrapSiteOptions{siteSpec: path, dryRun: true})
	require.NoError(t, err)
	require.NoError(t, <-written)
	require.Contains(t, out.String(), "Dry run: site spec is valid.")
}

// TestRunBootstrapSiteInvalidFailsFast confirms an invalid site spec errors
// before reaching the (stubbed) dispatch step.
func TestRunBootstrapSiteInvalidFailsFast(t *testing.T) {
	const bad = `
clusterName: nvke-site
cluster:
  nodes:
    - name: node1
      ip: not-an-ip
  k8sVersion: "1.32.0"
  cniName: ovn-kubernetes
  podCidr: "10.100.0.0/16"
  serviceCidr: "10.200.0.0/16"
`
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{siteSpec: writeSiteSpec(t, bad)})
	if err == nil {
		t.Fatal("invalid site spec did not error")
	}
	if strings.Contains(err.Error(), "creating cluster") {
		t.Errorf("reached the create call before validation failed: %v", err)
	}
	if !strings.Contains(err.Error(), "cluster.nodes[0].ip") {
		t.Errorf("error does not name the bad field: %v", err)
	}
}

// TestRunBootstrapSiteCreatesTheCluster is the whole command on its happy
// path: a valid site spec passes validation, the ephemeral bootstrap kind
// cluster is stood up and torn down again, the controller is asked to create the cluster,
// and the finished cluster's kubeconfig is written out.
//
// Every binary is faked, so this needs no kind, no container runtime and no
// cluster; the controller API is a real HTTP server on the port nvkectl dials.
func TestRunBootstrapSiteCreatesTheCluster(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPI(t, true)

	kubeconfigOut := filepath.Join(t.TempDir(), "nvke-site.kubeconfig")
	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	spireEntriesDumped := false
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		kubeconfigOut:       kubeconfigOut,
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		dumpSpireEntries: func(_ context.Context, source, outputDir string) (int, error) {
			spireEntriesDumped = true
			if source == "" {
				t.Error("source kubeconfig path is empty")
			}
			if outputDir != filepath.Dir(kubeconfigOut) {
				t.Errorf("output directory = %q, want %q", outputDir, filepath.Dir(kubeconfigOut))
			}
			return 1, nil
		},
		encryptionKeyOut: filepath.Join(t.TempDir(), "key.json"),
	})
	if err != nil {
		t.Fatalf("runBootstrapSite returned error: %v", err)
	}

	if !runner.sawArgs("create", "cluster") {
		t.Errorf("runBootstrapSite did not create the bootstrap kind cluster; calls: %v", runner.calls)
	}
	if !runner.sawArgs("delete", "cluster") {
		t.Errorf("runBootstrapSite did not tear down the bootstrap kind cluster; calls: %v", runner.calls)
	}
	if !spireEntriesDumped {
		t.Error("runBootstrapSite did not dump SPIRE bootstrap entries")
	}
	body, readErr := os.ReadFile(kubeconfigOut)
	if readErr != nil {
		t.Fatalf("no kubeconfig written for the finished cluster: %v", readErr)
	}
	if !strings.Contains(string(body), "kind: Config") {
		t.Errorf("the written kubeconfig is not one: %q", body)
	}
}

func TestRunBootstrapSiteWritesIssuedBreakglassKubeconfig(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPI(t, true)

	kubeconfigOut := filepath.Join(t.TempDir(), "nvke-site.kubeconfig")
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     fakeBootstrapRunner{},
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		kubeconfigOut:       kubeconfigOut,
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		dumpSpireEntries:    func(context.Context, string, string) (int, error) { return 0, nil },
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
	})
	if err != nil {
		t.Fatalf("runBootstrapSite: %v", err)
	}
	body, readErr := os.ReadFile(kubeconfigOut)
	if readErr != nil {
		t.Fatalf("read kubeconfig: %v", readErr)
	}
	cfg, loadErr := clientcmd.Load(body)
	if loadErr != nil {
		t.Fatalf("parse kubeconfig: %v", loadErr)
	}
	if cfg.CurrentContext != "nvke-breakglass" {
		t.Errorf("current-context = %q, want nvke-breakglass", cfg.CurrentContext)
	}
	user := cfg.AuthInfos["nvke-breakglass"]
	if user == nil {
		t.Fatal("issued kubeconfig has no nvke-breakglass user")
	}
	if user.Token != "" {
		t.Error("issued kubeconfig kept the admin token")
	}
	if len(user.ClientCertificateData) == 0 || len(user.ClientKeyData) == 0 {
		t.Error("issued kubeconfig is missing the minted client cert or key")
	}
}

func TestRunBootstrapSiteRetainsBootstrapClusterWhenSpireEntryDumpFails(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPI(t, true)

	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		kubeconfigOut:       filepath.Join(t.TempDir(), "nvke-site.kubeconfig"),
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
		dumpSpireEntries: func(context.Context, string, string) (int, error) {
			return 0, errors.New("dump failed")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "writing SPIRE bootstrap resources") {
		t.Fatalf("error = %v, want SPIRE dump failure", err)
	}
	if runner.sawArgs("delete", "cluster") {
		t.Error("bootstrap cluster was deleted after the SPIRE copy failed")
	}
}

func TestRunBootstrapSiteSkipsSpireEntryDumpWhenMTLSDisabled(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPI(t, true)

	dumpCalled := false
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		disableMTLS:         true,
		bootstrapRunner:     fakeBootstrapRunner{},
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		kubeconfigOut:       filepath.Join(t.TempDir(), "nvke-site.kubeconfig"),
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
		dumpSpireEntries: func(context.Context, string, string) (int, error) {
			dumpCalled = true
			return 0, nil
		},
	})
	if err != nil {
		t.Fatalf("runBootstrapSite returned error: %v", err)
	}
	if dumpCalled {
		t.Error("SPIRE entries were dumped with mTLS disabled")
	}
}

// TestRunBootstrapSiteFailsWhenTheClusterNeverComesUp: the command's promise is
// a working cluster, so a cluster that never reports provisioned has to be a
// failure rather than a command that returns 0 and leaves the operator to find
// out later.
func TestRunBootstrapSiteFailsWhenTheClusterNeverComesUp(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPI(t, false)
	t.Setenv("NVKECTL_BOOTSTRAP_CLUSTER_TIMEOUT", "5ms")

	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		clusterTimeout:      5 * time.Millisecond,
		kubeconfigOut:       filepath.Join(t.TempDir(), "unused.kubeconfig"),
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
	})
	if err == nil {
		t.Fatal("expected an error when the cluster never reports provisioned")
	}
	if !strings.Contains(err.Error(), "did not report provisioned") {
		t.Errorf("error %q does not say the cluster never came up", err)
	}
	if runner.sawArgs("delete", "cluster") {
		t.Error("bootstrap cluster was deleted after site cluster creation started")
	}
	if !strings.Contains(err.Error(), "retained for recovery") || !strings.Contains(err.Error(), "kubeconfig:") {
		t.Errorf("error does not explain how to recover from the retained cluster: %v", err)
	}
}

func TestRunBootstrapSiteRetainsClusterWhenKubeconfigIsNotPublished(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPI(t, true)

	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: (&bootstrapSecrets{}).client,
		kubeconfigTimeout:   5 * time.Millisecond,
		kubeconfigOut:       filepath.Join(t.TempDir(), "unused.kubeconfig"),
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
	})
	if err == nil {
		t.Fatal("expected an error when the kubeconfig Secret is not published")
	}
	if runner.sawArgs("delete", "cluster") {
		t.Error("bootstrap cluster was deleted after the site cluster became provisioned")
	}
	// The env prefix specifically, not just the command: without it the
	// operator's copy-pasted `kind delete cluster` resolves through kind's
	// Docker default, reports the cluster as missing, exits 0, and leaves the
	// cluster behind for the next run to collide with.
	for _, want := range []string{
		"not published",
		"retained for recovery",
		"KIND_EXPERIMENTAL_PROVIDER=nerdctl kind delete cluster --name",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

// runtimeOnPath stands in for exec.LookPath finding the container runtime, so
// tests do not require a real nerdctl installation on the machine running
// `go test`. Tests about the preflight itself supply their own stub.
func runtimeOnPath(name string) (string, error) { return "/usr/local/bin/" + name, nil }

// setBootstrapEnv fills in the images `bootstrap site` requires, so a test
// about something else does not fail on one of them.
func setBootstrapEnv(t *testing.T) {
	t.Helper()
	t.Setenv("NVKECTL_NVKE_CONTROLLER_IMAGE", "nvcr.io/org/controller:edge")
	t.Setenv("NVKECTL_CAPI_PROVISIONED_IMAGE", "cluster-api-provider-provisioned:latest")
}

func TestCWEDeployConfigUsesSiteSpecTrustDomain(t *testing.T) {
	setBootstrapEnv(t)
	t.Setenv("NVKECTL_SPIFFE_TRUST_DOMAIN", "stale.example.com")

	cfg, err := cweDeployConfig(&sitespec.SiteSpec{
		Spire: sitespec.Spire{TrustDomain: "site.example.com"},
	}, "bootstrap-cluster", false, "", "")
	if err != nil {
		t.Fatalf("cweDeployConfig: %v", err)
	}
	if cfg.SPIFFETrustDomain != "site.example.com" {
		t.Errorf("SPIFFETrustDomain = %q, want site-spec value %q", cfg.SPIFFETrustDomain, "site.example.com")
	}
}

func TestCWEDeployConfigDefaultsTrustDomain(t *testing.T) {
	setBootstrapEnv(t)
	t.Setenv("NVKECTL_SPIFFE_TRUST_DOMAIN", "")

	cfg, err := cweDeployConfig(&sitespec.SiteSpec{ClusterName: "site-a"}, "bootstrap-cluster", false, "", "")
	if err != nil {
		t.Fatalf("cweDeployConfig: %v", err)
	}
	if cfg.SPIFFETrustDomain != "site-a.nvke.local" {
		t.Errorf("SPIFFETrustDomain = %q, want the site's default %q, not one from the kind cluster name", cfg.SPIFFETrustDomain, "site-a.nvke.local")
	}
}

// The image lookup must run against the runtime kind loads from, and a
// stale NVKECTL_BOOTSTRAP_PROVIDER export must not steer it back to a Docker
// daemon a host is no longer required to have.
func TestRunBootstrapSiteUsesNerdctl(t *testing.T) {
	setBootstrapEnv(t)
	t.Setenv("NVKECTL_BOOTSTRAP_PROVIDER", "docker")
	startFakeCWEAPI(t, true)

	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	_ = runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		kubeconfigOut:       filepath.Join(t.TempDir(), "nvke-site.kubeconfig"),
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
	})

	if !slices.Contains(runner.names, bootstrapengine.RuntimeCLI) {
		t.Errorf("no %s call; ran %v", bootstrapengine.RuntimeCLI, runner.names)
	}
	if slices.Contains(runner.names, "docker") {
		t.Errorf("shelled out to docker; ran %v", runner.names)
	}
}

// A Docker-only host must be told what it is missing, through the command
// itself rather than through a unit-level call. Without the preflight the
// first failure is kind's — "failed to list clusters", several steps in,
// with the runtime named only in nested output — because kind execs nerdctl
// internally rather than this process doing it.
func TestRunBootstrapSiteRequiresNerdctlOnPath(t *testing.T) {
	setBootstrapEnv(t)

	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		lookPath: func(name string) (string, error) {
			return "", fmt.Errorf("exec: %q: %w", name, exec.ErrNotFound)
		},
	})
	if err == nil {
		t.Fatal("expected an error when nerdctl is not on PATH")
	}
	if !strings.Contains(err.Error(), bootstrapengine.RuntimeCLI) {
		t.Errorf("error %q does not name the missing runtime", err)
	}
	if !strings.Contains(err.Error(), "Docker is not supported") {
		t.Errorf("error %q does not say Docker is unsupported", err)
	}
	// Before the cluster, not after: the point is to fail without having
	// stood anything up.
	if runner.sawArgs("create", "cluster") {
		t.Errorf("a missing runtime should be caught before the cluster is built; calls: %v", runner.calls)
	}
}

// An absent nerdctl is the first thing a Docker-only host hits, and pulling
// cannot fix it. The error has to name the requirement rather than blaming a
// registry login the operator has already done.
func TestEnsureImageAvailableDiagnosesMissingNerdctl(t *testing.T) {
	engine := bootstrapengine.New(runnerFunc(
		func(_ context.Context, _ map[string]string, _ string, _ ...string) (string, error) {
			return "", fmt.Errorf("exec %q: %w", bootstrapengine.RuntimeCLI, exec.ErrNotFound)
		},
	), nil)

	err := ensureImageAvailable(context.Background(), engine,
		&bootstrapengine.Cluster{Name: "c"}, "nvcr.io/org/controller:edge", slog.New(slog.DiscardHandler))
	if err == nil {
		t.Fatal("expected an error when nerdctl is not on PATH")
	}
	if !strings.Contains(err.Error(), bootstrapengine.RuntimeCLI) {
		t.Errorf("error %q does not name the missing runtime", err)
	}
	if strings.Contains(err.Error(), "authentication failure") {
		t.Errorf("a missing binary was reported as an auth failure: %v", err)
	}
}

// runnerFunc adapts a function to bootstrapengine.CommandRunner.
type runnerFunc func(ctx context.Context, env map[string]string, name string, args ...string) (string, error)

func (f runnerFunc) Run(ctx context.Context, env map[string]string, name string, args ...string) (string, error) {
	return f(ctx, env, name, args...)
}

// The flag is gone outright rather than rejecting "docker" by value, so
// cobra's own unknown-flag error is the contract.
func TestBootstrapSiteRejectsBootstrapProviderFlag(t *testing.T) {
	cmd := newBootstrapCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"site", "-f", writeSiteSpec(t, validSiteSpec), "--bootstrap-provider", "docker"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected --bootstrap-provider to be rejected")
	}
	if !strings.Contains(err.Error(), "unknown flag") {
		t.Errorf("error %q does not report an unknown flag", err)
	}
}

// TestRunBootstrapSiteDefaultsImagesToTheLocalBuild confirms the bootstrap
// side-loads the local build's tags when neither image variable is set.
func TestRunBootstrapSiteDefaultsImagesToTheLocalBuild(t *testing.T) {
	t.Setenv("NVKECTL_NVKE_CONTROLLER_IMAGE", "")
	t.Setenv("NVKECTL_CAPI_PROVISIONED_IMAGE", "")
	startFakeCWEAPI(t, true)

	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		kubeconfigOut:       filepath.Join(t.TempDir(), "site.kubeconfig"),
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		dumpSpireEntries:    func(context.Context, string, string) (int, error) { return 1, nil },
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
	})
	if err != nil {
		t.Fatalf("bootstrap with default images: %v", err)
	}
	for _, image := range []string{"nke-controller:latest", "cluster-api-provider-provisioned:latest"} {
		if !runner.sawArgs("image", "inspect", image) {
			t.Errorf("default image %s was not used; calls: %v", image, runner.calls)
		}
	}
}

// TestRunBootstrapSiteUsesTheImageFlags drives the two flags through the
// command: the images they name are the ones the bootstrap loads.
func TestRunBootstrapSiteUsesTheImageFlags(t *testing.T) {
	t.Setenv("NVKECTL_NVKE_CONTROLLER_IMAGE", "env.example/nke-controller:env")
	t.Setenv("NVKECTL_CAPI_PROVISIONED_IMAGE", "env.example/provisioned:env")
	startFakeCWEAPI(t, true)

	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:                 writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:          runner,
		cweRunner:                fakeCWERunner{},
		bootstrapKubeClient:      newBootstrapSecrets(t).client,
		kubeconfigOut:            filepath.Join(t.TempDir(), "site.kubeconfig"),
		lookPath:                 runtimeOnPath,
		dialContext:              refuseDial,
		untaintControlPlane:      skipUntaint,
		dumpSpireEntries:         func(context.Context, string, string) (int, error) { return 1, nil },
		encryptionKeyOut:         filepath.Join(t.TempDir(), "key.json"),
		controllerImage:          "nke-controller:flag",
		provisionedProviderImage: "cluster-api-provider-provisioned:flag",
	})
	if err != nil {
		t.Fatalf("bootstrap with image flags: %v", err)
	}
	for _, image := range []string{"nke-controller:flag", "cluster-api-provider-provisioned:flag"} {
		if !runner.sawArgs("image", "inspect", image) {
			t.Errorf("flag image %s was not used; calls: %v", image, runner.calls)
		}
	}
	for _, image := range []string{"env.example/nke-controller:env", "env.example/provisioned:env"} {
		if runner.sawArgs("image", "inspect", image) {
			t.Errorf("variable image %s was used although a flag named another; calls: %v", image, runner.calls)
		}
	}
}

// TestEnsureImageAvailableRefusesToPullAHostlessRef: a local build that is
// not in the image store fails with the build command and the flags and variables.
// Nothing is pulled, and the inspect failure stays in the message.
func TestEnsureImageAvailableRefusesToPullAHostlessRef(t *testing.T) {
	var pulled bool
	engine := bootstrapengine.New(runnerFunc(
		func(_ context.Context, _ map[string]string, _ string, args ...string) (string, error) {
			if len(args) > 0 && args[0] == "pull" {
				pulled = true
			}
			return "no such image: nke-controller:latest", errors.New("exit status 1")
		},
	), nil)

	err := ensureImageAvailable(context.Background(), engine,
		&bootstrapengine.Cluster{Name: "c"}, "nke-controller:latest", slog.New(slog.DiscardHandler))
	if err == nil {
		t.Fatal("expected an error for a local build that is not in the store")
	}
	for _, want := range []string{"make -C cli images", "--nvke-controller-image", "NVKECTL_NVKE_CONTROLLER_IMAGE", "docker.io/<org>/<name>", "no such image"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
	if pulled {
		t.Error("a reference without a registry was pulled")
	}
}

// TestRunBootstrapSiteRefusesMissingLocalImageBeforeCreate: with the default
// images and no local build, the command fails before any cluster is built.
func TestRunBootstrapSiteRefusesMissingLocalImageBeforeCreate(t *testing.T) {
	t.Setenv("NVKECTL_NVKE_CONTROLLER_IMAGE", "")
	t.Setenv("NVKECTL_CAPI_PROVISIONED_IMAGE", "")

	inner := runnerFunc(func(ctx context.Context, env map[string]string, name string, args ...string) (string, error) {
		if len(args) >= 3 && args[0] == "image" && args[1] == "inspect" && !hasRegistryHost(args[2]) {
			return "no such image: " + args[2], errors.New("exit status 1")
		}
		return fakeBootstrapRunner{}.Run(ctx, env, name, args...)
	})
	runner := &recordingRunner{next: inner}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
	})
	if err == nil {
		t.Fatal("expected an error when the default local image is not in the store")
	}
	for _, want := range []string{"nke-controller:latest", "make -C cli images", "--nvke-controller-image", "NVKECTL_NVKE_CONTROLLER_IMAGE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
	if runner.sawArgs("create", "cluster") {
		t.Errorf("a missing local image should be caught before the cluster is built; calls: %v", runner.calls)
	}
}

// TestRunBootstrapSiteRefusesAMissingProfilesImageWithItsOwnRemedy: the profiles
// image is not one `make -C cli images` builds, so the error says which variable
// sets it and does not send the operator to that target.
func TestRunBootstrapSiteRefusesAMissingProfilesImageWithItsOwnRemedy(t *testing.T) {
	const profiles = "example-profiles:e2e"
	t.Setenv(controllerdeploy.ProfilesImageEnv, profiles)

	inner := runnerFunc(func(ctx context.Context, env map[string]string, name string, args ...string) (string, error) {
		if len(args) >= 3 && args[0] == "image" && args[1] == "inspect" && args[2] == profiles {
			return "no such image: " + args[2], errors.New("exit status 1")
		}
		return fakeBootstrapRunner{}.Run(ctx, env, name, args...)
	})
	runner := &recordingRunner{next: inner}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
	})
	if err == nil {
		t.Fatal("expected an error when the profiles image is not in the store")
	}
	for _, want := range []string{profiles, controllerdeploy.ProfilesImageEnv, "other than latest"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
	for _, reject := range []string{"make -C cli images", "--controller-image", "NVKECTL_CONTROLLER_IMAGE"} {
		if strings.Contains(err.Error(), reject) {
			t.Errorf("error %q sends the operator to %q, which does not apply to the profiles image", err, reject)
		}
	}
	if runner.sawArgs("create", "cluster") {
		t.Errorf("a missing profiles image should be caught before the cluster is built; calls: %v", runner.calls)
	}
}

// TestRunBootstrapSiteRefusesAProfilesImageTheDeployWouldRefuse: a latest or
// untagged profiles image is refused by the dry run, which stands nothing up, and
// by a real run before it builds a cluster. The deploy refuses it too, but only
// after the Kind cluster, the side-load and several installs.
func TestRunBootstrapSiteRefusesAProfilesImageTheDeployWouldRefuse(t *testing.T) {
	for name, image := range map[string]string{
		"an explicit latest tag":       "example-profiles:latest",
		"an untagged reference":        "example-profiles",
		"a registry image with latest": "registry.example.com/team/profiles:latest",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(controllerdeploy.ProfilesImageEnv, image)
			spec := writeSiteSpec(t, validSiteSpec)

			err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{siteSpec: spec, dryRun: true})
			if err == nil || !strings.Contains(err.Error(), "other than latest") || !strings.Contains(err.Error(), controllerdeploy.ProfilesImageEnv) {
				t.Errorf("dry run error = %v, want one naming %s and the latest tag", err, controllerdeploy.ProfilesImageEnv)
			}

			runner := &recordingRunner{next: fakeBootstrapRunner{}}
			err = runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
				siteSpec:            spec,
				bootstrapRunner:     runner,
				cweRunner:           fakeCWERunner{},
				bootstrapKubeClient: newBootstrapSecrets(t).client,
				lookPath:            runtimeOnPath,
				dialContext:         refuseDial,
				encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
			})
			if err == nil || !strings.Contains(err.Error(), "other than latest") {
				t.Errorf("real run error = %v, want the latest tag refused", err)
			}
			if len(runner.calls) != 0 {
				t.Errorf("a refused profiles image must stand nothing up; calls: %v", runner.calls)
			}
		})
	}

	t.Run("a tagged image passes the dry run", func(t *testing.T) {
		t.Setenv(controllerdeploy.ProfilesImageEnv, "example-profiles:e2e")
		if err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{siteSpec: writeSiteSpec(t, validSiteSpec), dryRun: true}); err != nil {
			t.Errorf("dry run with a tagged profiles image: %v", err)
		}
	})
}

// TestMakefileImageTagsMatchTheManifest: the tags `make -C cli images` builds
// are the defaults `bootstrap site` looks for. Both come from the manifest;
// the Makefile copies them by hand, so this pins the copy.
func TestMakefileImageTagsMatchTheManifest(t *testing.T) {
	mk, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatalf("reading cli/Makefile: %v", err)
	}
	m := manifest.Load()
	for _, tc := range []struct{ variable, component, image string }{
		{"CONTROLLER_IMAGE", manifest.ComponentController, manifest.ImageController},
		{"CAPI_PROVISIONED_IMAGE", manifest.ComponentProvisioned, manifest.ImageManager},
	} {
		re := regexp.MustCompile(`(?m)^` + tc.variable + `\s*\?=\s*(\S+)\s*$`)
		match := re.FindSubmatch(mk)
		if match == nil {
			t.Fatalf("cli/Makefile does not set %s", tc.variable)
		}
		want := m.Components[tc.component].Images[tc.image].Ref
		if got := string(match[1]); got != want {
			t.Errorf("cli/Makefile %s = %q, manifest says %q", tc.variable, got, want)
		}
	}
}

// TestHasRegistryHost pins the rule: the first path component names a registry
// when it holds a dot or a colon, is localhost, or has an upper-case letter
// (the reference parser reads it as a domain). Docker Hub short names such as
// myorg/image:tag do not count; write docker.io/myorg/image:tag.
func TestHasRegistryHost(t *testing.T) {
	for ref, want := range map[string]bool{
		"nke-controller:latest":                   false,
		"cluster-api-provider-provisioned:latest": false,
		"nvcr.io/org/nvke-controller:edge":        true,
		"localhost:5000/nke-controller:dev":       true,
		"localhost/nke-controller:dev":            true,
		"ghcr.io/spiffe/spire-server@sha256:abcd": true,
		"library/postgres:18.6":                   false,
		"MyRegistry/nke-controller:1":             true,
	} {
		if got := hasRegistryHost(ref); got != want {
			t.Errorf("hasRegistryHost(%q) = %v, want %v", ref, got, want)
		}
	}
}

// recordingRunner wraps another CommandRunner and records the command name
// and args of every call, so a test can assert the bootstrap cluster was
// actually created and torn down without depending on bootstrapengine's own
// internals.
type recordingRunner struct {
	next  bootstrapengine.CommandRunner
	names []string
	calls [][]string
}

func (r *recordingRunner) Run(ctx context.Context, env map[string]string, name string, args ...string) (string, error) {
	r.names = append(r.names, name)
	r.calls = append(r.calls, args)
	return r.next.Run(ctx, env, name, args...)
}

func (r *recordingRunner) sawArgs(prefix ...string) bool {
	for _, call := range r.calls {
		if len(call) < len(prefix) {
			continue
		}
		match := true
		for i, p := range prefix {
			if call[i] != p {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func writeSiteSpec(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sitespec.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write site spec: %v", err)
	}
	return path
}

// TestRunBootstrapSite_DiagnosticsOnlyOnRealFailures guards the distinction the
// dump depends on. A pre-create failure still tears the bootstrap cluster down,
// so its bundle has to be collected first. A successful run writes no bundle.
func TestRunBootstrapSite_DiagnosticsOnlyOnRealFailures(t *testing.T) {
	setBootstrapEnv(t)

	t.Run("a successful bootstrap writes nothing", func(t *testing.T) {
		startFakeCWEAPI(t, true)
		dir := filepath.Join(t.TempDir(), "cluster-diagnostics")
		err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
			siteSpec:            writeSiteSpec(t, validSiteSpec),
			diagnosticsDir:      dir,
			bootstrapRunner:     fakeBootstrapRunner{},
			cweRunner:           fakeCWERunner{},
			bootstrapKubeClient: newBootstrapSecrets(t).client,
			kubeconfigOut:       filepath.Join(t.TempDir(), "nvke-site.kubeconfig"),
			lookPath:            runtimeOnPath,
			dialContext:         refuseDial,
			untaintControlPlane: skipUntaint,
			dumpSpireEntries: func(context.Context, string, string) (int, error) {
				return 0, nil
			},
			encryptionKeyOut: filepath.Join(t.TempDir(), "key.json"),
		})
		if err != nil {
			t.Fatalf("runBootstrapSite returned error: %v", err)
		}
		if _, statErr := os.Stat(dir); statErr == nil {
			t.Error("a successful bootstrap should leave no diagnostics behind")
		}
	})

	t.Run("a successful bootstrap with collectDiagnostics writes a bundle", func(t *testing.T) {
		startFakeCWEAPI(t, true)
		dir := filepath.Join(t.TempDir(), "cluster-diagnostics")
		err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
			siteSpec:            writeSiteSpec(t, validSiteSpec),
			diagnosticsDir:      dir,
			collectDiagnostics:  true,
			bootstrapRunner:     fakeBootstrapRunner{},
			cweRunner:           fakeCWERunner{},
			bootstrapKubeClient: newBootstrapSecrets(t).client,
			kubeconfigOut:       filepath.Join(t.TempDir(), "nvke-site.kubeconfig"),
			lookPath:            runtimeOnPath,
			dialContext:         refuseDial,
			untaintControlPlane: skipUntaint,
			dumpSpireEntries: func(context.Context, string, string) (int, error) {
				return 0, nil
			},
			encryptionKeyOut: filepath.Join(t.TempDir(), "key.json"),
		})
		if err != nil {
			t.Fatalf("runBootstrapSite returned error: %v", err)
		}
		if _, statErr := os.Stat(dir); statErr != nil {
			t.Errorf("no diagnostics written for a run that asked for them: %v", statErr)
		}
	})

	t.Run("a real failure writes a bundle", func(t *testing.T) {
		// Short, so the suite does not sit through the default five minutes
		// waiting for a controller that will never report healthy.
		t.Setenv("NVKECTL_NVKE_CONTROLLER_READY_TIMEOUT", "1s")
		dir := filepath.Join(t.TempDir(), "cluster-diagnostics")
		// The controller never reports healthy: the failure this exists for.
		err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
			siteSpec:            writeSiteSpec(t, validSiteSpec),
			diagnosticsDir:      dir,
			bootstrapRunner:     fakeBootstrapRunner{},
			cweRunner:           unhealthyCWERunner{},
			bootstrapKubeClient: newBootstrapSecrets(t).client,
			lookPath:            runtimeOnPath,
			dialContext:         refuseDial,
			untaintControlPlane: skipUntaint,
			encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
		})
		if err == nil {
			t.Fatal("expected a real failure")
		}
		if _, statErr := os.Stat(dir); statErr != nil {
			t.Errorf("no diagnostics written for a real failure: %v", statErr)
		}
	})
}

// unhealthyCWERunner deploys fine but never reports healthy, which is the
// shape of the failure the diagnostics bundle is meant to explain.
type unhealthyCWERunner struct{ fakeCWERunner }

func (u unhealthyCWERunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	if name == "kubectl" && strings.Contains(strings.Join(args, " "), "readyz") {
		return `{"status":"starting"}`, nil
	}
	return u.fakeCWERunner.Run(ctx, name, args...)
}

// TestRunBootstrapSiteWaitsForEveryControlPlaneNode: a cluster reports
// Provisioned as soon as the one node it chose as the initial control-plane
// node has run kubeadm init. The other two join afterwards, through workflows
// that run in the bootstrap cluster this command deletes on its way out.
// Deleting it on the cluster condition alone strands whichever nodes had not
// finished, and a full re-bootstrap is the only way back.
//
// Both ends of the range are covered. One node joined is the reported bug: the
// command called a three-node cluster ready on the strength of the first node.
// Two joined is the straggler that is hardest to notice — the cluster is one
// node short of what was asked for, which is a quorum that works today and a
// control plane that cannot lose a node tomorrow.
func TestRunBootstrapSiteWaitsForEveryControlPlaneNode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		joined   int
		stranded []string
	}{
		{name: "only the initial node joined", joined: 1, stranded: []string{"node2", "node3"}},
		{name: "one node never joins", joined: 2, stranded: []string{"node3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setBootstrapEnv(t)
			startFakeCWEAPIWithNodes(t, true, 3, tc.joined)

			runner := &recordingRunner{next: fakeBootstrapRunner{}}
			err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
				siteSpec:            writeSiteSpec(t, threeNodeSiteSpec),
				bootstrapRunner:     runner,
				cweRunner:           fakeCWERunner{},
				bootstrapKubeClient: newBootstrapSecrets(t).client,
				// Longer than the 5ms the timeout-only tests above use. This
				// one asserts the error names how many nodes joined, so the
				// first read of the fake API has to land before the deadline.
				// At 5ms it did on Linux and did not on the macOS runner,
				// which reported "0 of 3". The deadline still ends the test.
				clusterTimeout:      500 * time.Millisecond,
				kubeconfigOut:       filepath.Join(t.TempDir(), "unused.kubeconfig"),
				lookPath:            runtimeOnPath,
				dialContext:         refuseDial,
				untaintControlPlane: skipUntaint,
				encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
			})
			if err == nil {
				t.Fatalf("bootstrap reported success with %d of 3 control plane nodes joined", tc.joined)
			}
			if runner.sawArgs("delete", "cluster") {
				t.Error("bootstrap kind cluster was torn down while a control plane node was still joining")
			}
			want := append([]string{
				fmt.Sprintf("%d of 3", tc.joined),
				"retained for recovery",
			}, tc.stranded...)
			for _, w := range want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
			// The nodes that did finish are not stragglers, and naming them
			// would send the operator after the wrong host.
			for i := 1; i <= tc.joined; i++ {
				if node := fmt.Sprintf("node%d", i); strings.Contains(err.Error(), node) {
					t.Errorf("error %q lists %s, which had finished", err, node)
				}
			}
		})
	}
}

// TestRunBootstrapSiteTearsDownOnceEveryNodeHasJoined is the other half: the
// wait must end, and the ephemeral cluster must still be cleaned up.
func TestRunBootstrapSiteTearsDownOnceEveryNodeHasJoined(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPIWithNodes(t, true, 3, 3)

	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, threeNodeSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		kubeconfigOut:       filepath.Join(t.TempDir(), "nvke-site.kubeconfig"),
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		dumpSpireEntries: func(context.Context, string, string) (int, error) {
			return 0, nil
		},
		encryptionKeyOut: filepath.Join(t.TempDir(), "key.json"),
	})
	if err != nil {
		t.Fatalf("runBootstrapSite returned error: %v", err)
	}
	if !runner.sawArgs("delete", "cluster") {
		t.Errorf("runBootstrapSite did not tear down the bootstrap kind cluster; calls: %v", runner.calls)
	}
}

// fakeEtcdKey is the key material fakeCWERunner serves. Tests assert it
// reaches the file on disk and nothing else.
const fakeEtcdKey = "fake-etcd-key-material"

// recordingCWERunner records every controllerdeploy command so a test can assert one
// was never issued.
type recordingCWERunner struct {
	next  controllerdeploy.CommandRunner
	calls []string
}

func (r *recordingCWERunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	return r.next.Run(ctx, name, args...)
}

func (r *recordingCWERunner) saw(fragment string) bool {
	for _, call := range r.calls {
		if strings.Contains(call, fragment) {
			return true
		}
	}
	return false
}

// TestRunBootstrapSiteSavesTheEtcdEncryptionKey: the key the controller generated ends
// up on disk, as a Secret the operator can hand to a later controller, before
// the bootstrap cluster holding the controller's copy is deleted.
func TestRunBootstrapSiteSavesTheEtcdEncryptionKey(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPI(t, true)

	keyOut := filepath.Join(t.TempDir(), "site-key.json")
	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		kubeconfigOut:       filepath.Join(t.TempDir(), "site.kubeconfig"),
		encryptionKeyOut:    keyOut,
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		dumpSpireEntries: func(context.Context, string, string) (int, error) {
			return 0, nil
		},
	})
	if err != nil {
		t.Fatalf("runBootstrapSite: %v", err)
	}

	info, err := os.Stat(keyOut)
	if err != nil {
		t.Fatalf("the key file was not written: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("key file mode = %o, want 0600", mode)
	}
	body, err := os.ReadFile(keyOut)
	if err != nil {
		t.Fatal(err)
	}
	var secret struct {
		Metadata struct {
			Name        string            `json:"name"`
			Namespace   *string           `json:"namespace"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Data map[string][]byte `json:"data"`
	}
	if err := json.Unmarshal(body, &secret); err != nil {
		t.Fatalf("key file is not a Secret manifest: %v", err)
	}
	if !strings.HasPrefix(secret.Metadata.Name, "etcd-encryption-key-") {
		t.Errorf("metadata.name = %q, want the controller's etcd-encryption-key-<uuid>", secret.Metadata.Name)
	}
	if secret.Metadata.Namespace != nil {
		t.Errorf("metadata.namespace = %q, want none", *secret.Metadata.Namespace)
	}
	if secret.Metadata.Annotations["nvke.nvidia.com/cluster-name"] != "nvke-site" {
		t.Errorf("cluster-name annotation = %q, want %q", secret.Metadata.Annotations["nvke.nvidia.com/cluster-name"], "nvke-site")
	}
	if string(secret.Data["active"]) != fakeEtcdKey {
		t.Errorf("data.active is not the key the controller served")
	}
	if !runner.sawArgs("delete", "cluster") {
		t.Errorf("a successful bootstrap should still tear down the bootstrap kind cluster; calls: %v", runner.calls)
	}
}

// TestRunBootstrapSiteRetainsClusterWhenKeyCaptureFails: the cluster is up
// and encrypted, and the only copy of its key the operator does not have is in
// the bootstrap cluster. That cluster is kept, the message says how to get the
// key out, and it does not end — as the generic message does — by telling the
// operator to delete it.
func TestRunBootstrapSiteRetainsClusterWhenKeyCaptureFails(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPI(t, true)

	keyOut := filepath.Join(t.TempDir(), "key.json")
	kubeconfigOut := filepath.Join(t.TempDir(), "site.kubeconfig")
	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: (&bootstrapSecrets{kubeconfig: fakeSiteKubeconfig(t), etcdKeyErr: errors.New("the API server is not reachable")}).client,
		kubeconfigOut:       kubeconfigOut,
		encryptionKeyOut:    keyOut,
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
	})
	if err == nil {
		t.Fatal("expected an error when the key Secret cannot be read")
	}
	if runner.sawArgs("delete", "cluster") {
		t.Error("bootstrap cluster was deleted while it held the only reachable copy of the key")
	}
	// The recovery command writes what the tool would have: to the path the
	// operator chose, owner-readable only, the Secret the controller holds.
	for _, want := range []string{
		"was not saved to " + keyOut,
		"kubeconfig is at " + kubeconfigOut,
		"do not delete it",
		"umask 077 && kubectl --kubeconfig",
		"-n nvke-controller get secret etcd-encryption-key-",
		"-o json > " + keyOut,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
	for _, unwanted := range []string{fakeEtcdKey, "kind delete cluster"} {
		if strings.Contains(err.Error(), unwanted) {
			t.Errorf("error %q contains %q", err, unwanted)
		}
	}
	if _, statErr := os.Stat(kubeconfigOut); statErr != nil {
		t.Errorf("the kubeconfig was not written before the key capture failed: %v", statErr)
	}
}

// TestRequireNoKeyFile: only a path that does not exist is free. Anything that
// cannot be checked would fail the write at the very end of a bootstrap.
func TestRequireNoKeyFile(t *testing.T) {
	dir := t.TempDir()
	if err := requireNoKeyFile(filepath.Join(dir, "absent.json")); err != nil {
		t.Errorf("absent path: err = %v, want nil", err)
	}

	existing := filepath.Join(dir, "existing.json")
	if err := os.WriteFile(existing, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireNoKeyFile(existing); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("existing path: err = %v, want \"already exists\"", err)
	}

	// A regular file where a directory is needed: Lstat fails with ENOTDIR,
	// which is not "free".
	if err := requireNoKeyFile(filepath.Join(existing, "key.json")); err == nil || !strings.Contains(err.Error(), "checking") {
		t.Errorf("unwritable path: err = %v, want a check failure", err)
	}
}

// TestRunBootstrapSiteSkipsKeyCaptureWhenEncryptionIsOff: with encryption
// off there is no Secret to read, and a read that waited for one would fail a
// healthy bootstrap.
func TestRunBootstrapSiteSkipsKeyCaptureWhenEncryptionIsOff(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPI(t, true)

	keyOut := filepath.Join(t.TempDir(), "key.json")
	secrets := newBootstrapSecrets(t)
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, strings.Replace(validSiteSpec, "  k8sVersion:", "  etcdEncryption: false\n  k8sVersion:", 1)),
		bootstrapRunner:     &recordingRunner{next: fakeBootstrapRunner{}},
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: secrets.client,
		kubeconfigOut:       filepath.Join(t.TempDir(), "site.kubeconfig"),
		encryptionKeyOut:    keyOut,
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		dumpSpireEntries: func(context.Context, string, string) (int, error) {
			return 0, nil
		},
	})
	if err != nil {
		t.Fatalf("runBootstrapSite: %v", err)
	}
	if secrets.readSecret("etcd-encryption-key-") {
		t.Errorf("the key Secret was read for an unencrypted cluster; read: %v", secrets.read)
	}
	if _, statErr := os.Stat(keyOut); statErr == nil {
		t.Error("a key file was written for an unencrypted cluster")
	}
}

// TestRunBootstrapSiteRefusesAnExistingKeyFile: the file is never overwritten,
// and a run that would fail on that at the very end is refused at the start.
func TestRunBootstrapSiteRefusesAnExistingKeyFile(t *testing.T) {
	setBootstrapEnv(t)

	keyOut := filepath.Join(t.TempDir(), "key.json")
	if err := os.WriteFile(keyOut, []byte("earlier"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		encryptionKeyOut:    keyOut,
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
	})
	if err == nil {
		t.Fatal("expected an error when the key file already exists")
	}
	for _, want := range []string{keyOut, "already exists", "delete the file and re-run"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
	if runner.sawArgs("create", "cluster") {
		t.Errorf("the bootstrap kind cluster was created despite an existing key file; calls: %v", runner.calls)
	}
}

// skipUntaint keeps tests that are not about the untaint from building a
// client out of the fake kubeconfig.
func skipUntaint(context.Context, string, *slog.Logger) ([]string, error) { return nil, nil }

// refuseDial stands in for a site spec host with nothing on the API port, so
// the pre-create probe passes without dialling anything real.
func refuseDial(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("connection refused")
}

// TestRunBootstrapSiteRefusesHostsServingAControlPlane: a host that already
// answers on the API port is not provisioned over. The message names the host
// and the way out, and nothing has been built by the time it is printed.
func TestRunBootstrapSiteRefusesHostsServingAControlPlane(t *testing.T) {
	setBootstrapEnv(t)

	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, threeNodeSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
		lookPath:            runtimeOnPath,
		dialContext: func(_ context.Context, _, address string) (net.Conn, error) {
			if address != "10.0.0.2:6443" {
				return nil, errors.New("connection refused")
			}
			client, server := net.Pipe()
			_ = server.Close()
			return client, nil
		},
	})
	if err == nil {
		t.Fatal("expected an error when a site spec host already serves a control plane")
	}
	for _, want := range []string{"node2 (10.0.0.2)", "6443", "kubeadm reset -f"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "node1") || strings.Contains(err.Error(), "node3") {
		t.Errorf("error %q names a host that refused the connection", err)
	}
	if runner.sawArgs("create", "cluster") {
		t.Errorf("the bootstrap kind cluster was created despite a host already serving a control plane; calls: %v", runner.calls)
	}
}

// leftoverKindRunner reports the bootstrap cluster as already present, as a
// run that kept it — or failed and retained it — leaves things.
type leftoverKindRunner struct{ fakeBootstrapRunner }

func (r leftoverKindRunner) Run(ctx context.Context, env map[string]string, name string, args ...string) (string, error) {
	if name == "kind" && len(args) >= 2 && args[0] == "get" && args[1] == "clusters" {
		return "nvkectl-bootstrap\n", nil
	}
	return r.fakeBootstrapRunner.Run(ctx, env, name, args...)
}

// nicoSiteSpecFile writes examples/sitespec-nico.yaml with the files it names
// beside it, and points NVKECTL_NICO_CREDENTIALS at a token file, so the
// bootstrap checks pass.
func nicoSiteSpecFile(t *testing.T) string {
	t.Helper()
	example, err := os.ReadFile("../../examples/sitespec-nico.yaml")
	if err != nil {
		t.Fatal(err)
	}
	path := writeSiteSpec(t, string(example))
	dir := filepath.Dir(path)
	for _, name := range []string{"nico.token"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("example-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(sitespec.NicoCredentialsEnv, filepath.Join(dir, "nico.token"))
	t.Setenv(stackconfig.EnvNodeUser, "example-user")
	t.Setenv(stackconfig.EnvNodePassword, "example-password")
	if err := os.Mkdir(filepath.Join(dir, "bootstrap-releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	const releases = "apiVersion: internal.nvke.nvidia.com/v1\nkind: MachineImage\nmetadata:\n  name: img\n" +
		"---\napiVersion: internal.nvke.nvidia.com/v1\nkind: ClusterRelease\nmetadata:\n  name: example-ubuntu-24.04-amd64\n" +
		"spec:\n  machineImageRef:\n    name: img\n"
	if err := os.WriteFile(filepath.Join(dir, "bootstrap-releases", "r.yaml"), []byte(releases), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestRunBootstrapSiteDryRunReportsBootstrapProblemsTogether: the dry run is the
// complete pre-flight, so a missing SPIRE address does not hide the NICo token
// the bootstrap host also lacks.
func TestRunBootstrapSiteDryRunReportsBootstrapProblemsTogether(t *testing.T) {
	example, err := os.ReadFile("../../examples/sitespec-nico.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(example), `  externalAddress: "192.0.2.10"`, "", 1)
	if text == string(example) {
		t.Fatal("the example no longer sets spire.externalAddress; update this test")
	}
	t.Setenv(sitespec.NicoCredentialsEnv, "")

	err = runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{siteSpec: writeSiteSpec(t, text), dryRun: true})
	if err == nil {
		t.Fatal("the dry run passed a spec with no SPIRE address and no NICo token")
	}
	for _, want := range []string{"spire.externalAddress is required", sitespec.NicoCredentialsEnv + " must name"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

// TestRunBootstrapSiteNicoLeftoverClusterSaysToReleaseInstancesFirst: with nico
// the leftover-cluster refusal is the only re-run guard, and the "delete it and
// re-run" it ends with would orphan the NICo instances an earlier run
// allocated. The refusal names the release step before the delete.
func TestRunBootstrapSiteNicoLeftoverClusterSaysToReleaseInstancesFirst(t *testing.T) {
	setBootstrapEnv(t)

	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            nicoSiteSpecFile(t),
		bootstrapRunner:     &recordingRunner{next: leftoverKindRunner{}},
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
	})
	if err == nil {
		t.Fatal("expected an error while an earlier bootstrap cluster is still running")
	}
	msg := err.Error()
	for _, want := range []string{"`nvkectl delete cluster nvke-site`", "nvkectl config set-site --name nvkectl-bootstrap --url http://127.0.0.1:30080", "no longer lists it"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
	if strings.Index(msg, "nvkectl delete cluster") > strings.Index(msg, "kind delete cluster") {
		t.Errorf("error %q tells the operator to delete the Kind cluster before it releases the instances", msg)
	}
	// A leftover may hold a working site cluster, for which "delete it and
	// re-run" allocates a second set of machines behind the same VIP.
	for _, want := range []string{"succeeded, or failed after every control-plane node joined", "delete only this cluster", "do not re-run", "second control plane"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
}

// TestRunBootstrapSiteNicoSpireDumpFailureIsAdvisedAsAJoinedCluster: the SPIRE
// export runs after the site cluster is built. A failure there leaves a working
// site, so the error says to delete only the bootstrap cluster, not to release
// the NICo instances (which would delete the site and its machines).
func TestRunBootstrapSiteNicoSpireDumpFailureIsAdvisedAsAJoinedCluster(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPIWithNodes(t, true, 3, 3)

	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            nicoSiteSpecFile(t),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		kubeconfigOut:       filepath.Join(t.TempDir(), "nvke-site.kubeconfig"),
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		dumpSpireEntries: func(context.Context, string, string) (int, error) {
			return 0, errors.New("dump failed")
		},
	})
	if err == nil {
		t.Fatal("expected the SPIRE dump failure")
	}
	msg := err.Error()
	for _, want := range []string{
		"writing SPIRE bootstrap resources", "the site cluster is up and is not to be deleted",
		"delete only the bootstrap cluster with `KIND_EXPERIMENTAL_PROVIDER=nerdctl kind delete cluster --name nvkectl-bootstrap`",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
	for _, reject := range []string{"nvkectl delete cluster", "release the NICo instances", "set-site"} {
		if strings.Contains(msg, reject) {
			t.Errorf("error %q contains %q, which would delete a working site cluster", msg, reject)
		}
	}
	if runner.sawArgs("delete", "cluster") {
		t.Error("bootstrap cluster was deleted after the SPIRE copy failed")
	}
}

// TestRunBootstrapSiteNicoSuccessKeepsTheSeed: with no pivot, the bootstrap
// cluster is the only manager of a nico site, so a successful run keeps it.
func TestRunBootstrapSiteNicoSuccessKeepsTheSeed(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPIWithNodes(t, true, 3, 3)

	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            nicoSiteSpecFile(t),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		kubeconfigOut:       filepath.Join(t.TempDir(), "nvke-site.kubeconfig"),
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		dumpSpireEntries:    func(context.Context, string, string) (int, error) { return 1, nil },
	})
	require.NoError(t, err)
	if runner.sawArgs("delete", "cluster") {
		t.Error("bootstrap cluster was deleted while it still manages the nico site")
	}
}

// TestRunBootstrapSiteNicoFailureAfterTheHandoverKeepsTheSeed: the bootstrap
// cluster still manages the nico site when a later step fails on the site.
func TestRunBootstrapSiteNicoFailureAfterTheHandoverKeepsTheSeed(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPIWithNodes(t, true, 3, 3)

	failure := errors.New("nodes is forbidden")
	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(t.Context(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            nicoSiteSpecFile(t),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		kubeconfigOut:       filepath.Join(t.TempDir(), "nvke-site.kubeconfig"),
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: func(context.Context, string, *slog.Logger) ([]string, error) { return nil, failure },
		dumpSpireEntries:    func(context.Context, string, string) (int, error) { return 1, nil },
	})
	require.ErrorIs(t, err, failure)
	require.False(t, runner.sawArgs("delete", "cluster"), "the only manager of the nico site was deleted")
}

// TestRunBootstrapSiteNicoRefusesWhenTheVIPAlreadyAnswers: the one address a
// nico site's control plane is known by before it exists. When it answers, a
// site for this spec is running, and a second bootstrap would allocate another
// set of NICo machines behind the same VIP. Nothing is built before the refusal.
func TestRunBootstrapSiteNicoRefusesWhenTheVIPAlreadyAnswers(t *testing.T) {
	setBootstrapEnv(t)

	var dialed []string
	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            nicoSiteSpecFile(t),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
		lookPath:            runtimeOnPath,
		dialContext: func(_ context.Context, _, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			if address != "10.0.0.100:6443" {
				return nil, errors.New("connection refused")
			}
			client, server := net.Pipe()
			_ = server.Close()
			return client, nil
		},
	})
	if err == nil {
		t.Fatal("expected an error when the control-plane VIP already answers")
	}
	for _, want := range []string{"10.0.0.100", "6443", "do not re-run", "another set of NICo machines"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
	if !slices.Equal(dialed, []string{"10.0.0.100:6443"}) {
		t.Errorf("dialed %v, want only the VIP: a nico spec lists no hosts", dialed)
	}
	if runner.sawArgs("create", "cluster") {
		t.Errorf("the bootstrap kind cluster was created although the VIP already answers; calls: %v", runner.calls)
	}
}

// TestRequireNoSiteAtVIPSkipsAnEmptyVIP: a one-node nico spec may have no VIP,
// and then there is nothing to dial.
func TestRequireNoSiteAtVIPSkipsAnEmptyVIP(t *testing.T) {
	dial := func(context.Context, string, string) (net.Conn, error) {
		t.Error("dialed with no VIP configured")
		return nil, errors.New("unexpected dial")
	}
	if err := requireNoSiteAtVIP(context.Background(), "", dial); err != nil {
		t.Fatalf("requireNoSiteAtVIP with no VIP: %v", err)
	}
}

// TestCreateSiteCluster_KeepsKindAfterAnUnconfirmedNicoCreate: with nico, a
// create the controller may have committed may be allocating NICo instances,
// so the bootstrap cluster is kept. A refusal created nothing, and the
// provisioned provider allocates nothing, so both leave it to be deleted.
func TestCreateSiteCluster_KeepsKindAfterAnUnconfirmedNicoCreate(t *testing.T) {
	nico, err := sitespec.Load(nicoSiteSpecFile(t))
	if err != nil {
		t.Fatal(err)
	}
	provisioned, err := sitespec.Load(writeSiteSpec(t, validSiteSpec))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		inv      *sitespec.SiteSpec
		status   int
		wantKept bool
	}{
		{name: "nico, a 5xx", inv: nico, status: http.StatusInternalServerError, wantKept: true},
		{name: "nico, a 4xx refusal", inv: nico, status: http.StatusBadRequest},
		{name: "provisioned, a 5xx", inv: provisioned, status: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()
			port := srv.Listener.Addr().(*net.TCPAddr).Port

			client, err := clients.New(config.SiteConfig{URL: fmt.Sprintf("http://127.0.0.1:%d", port)})
			if err != nil {
				t.Fatal(err)
			}
			_, kept, err := createSiteCluster(context.Background(), nil, tt.inv, &bootstrapSiteOptions{}, client, slog.New(slog.DiscardHandler))
			if err == nil {
				t.Fatal("expected createSiteCluster to fail")
			}
			if kept != tt.wantKept {
				t.Errorf("createSiteCluster kept the bootstrap cluster = %v, want %v (err %v)", kept, tt.wantKept, err)
			}
		})
	}
}

// TestRetainedClusterError: the advice after a failure past CreateCluster. With
// nico it leads with releasing the instances; with provisioned it is unchanged.
func TestRetainedClusterError(t *testing.T) {
	cluster := &bootstrapengine.Cluster{Name: "nvkectl-bootstrap", KubeconfigPath: "/tmp/kc"}
	cause := errors.New("workflow failed")
	nico := &sitespec.SiteSpec{ClusterName: "nvke-site", Infra: sitespec.Infra{Provider: sitespec.ProviderNico}}
	provisioned := &sitespec.SiteSpec{ClusterName: "nvke-site"}

	t.Run("provisioned", func(t *testing.T) {
		msg := retainedClusterError(cause, provisioned, cluster, 30080).Error()
		if strings.Contains(msg, "NICo") || !strings.Contains(msg, "delete it after recovery with `KIND_EXPERIMENTAL_PROVIDER=nerdctl kind delete cluster --name nvkectl-bootstrap`") {
			t.Errorf("provisioned advice changed: %q", msg)
		}
	})
	t.Run("nico", func(t *testing.T) {
		msg := retainedClusterError(cause, nico, cluster, 30080).Error()
		for _, want := range []string{
			"release the NICo instances", "leaves them allocated and unmanaged", "tenant login",
			"`nvkectl config set-site --name nvkectl-bootstrap --url http://127.0.0.1:30080 --kubeconfig /tmp/kc`",
			"`nvkectl delete cluster nvke-site`", "nvkectl config use-site",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("nico advice %q does not contain %q", msg, want)
			}
		}
		if strings.Index(msg, "nvkectl delete cluster") > strings.Index(msg, "kind delete cluster") {
			t.Errorf("advice %q deletes the Kind cluster before it releases the instances", msg)
		}
	})
	// The create may have been committed without its answer arriving: the advice
	// says to check for the cluster before releasing it, then delete Kind.
	t.Run("nico with the create unconfirmed", func(t *testing.T) {
		unconfirmed := fmt.Errorf("sitecluster: creating cluster %q: %w: %w", "nvke-site", sitecluster.ErrCreateUnconfirmed, cause)
		msg := retainedClusterError(unconfirmed, nico, cluster, 30080).Error()
		for _, want := range []string{
			"no answer from the controller confirmed or refused the create",
			"`nvkectl config set-site --name nvkectl-bootstrap --url http://127.0.0.1:30080 --kubeconfig /tmp/kc`",
			"run `nvkectl get clusters`; if it lists nvke-site", "leaves them allocated and unmanaged",
			"`nvkectl delete cluster nvke-site`", "nvkectl config use-site",
			"then delete the bootstrap cluster with `KIND_EXPERIMENTAL_PROVIDER=nerdctl kind delete cluster --name nvkectl-bootstrap`",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("unconfirmed-create advice %q does not contain %q", msg, want)
			}
		}
		if strings.Index(msg, "nvkectl get clusters") > strings.Index(msg, "nvkectl delete cluster") {
			t.Errorf("advice %q deletes the site cluster before checking it exists", msg)
		}
	})
	// After every node joined the site cluster is working: following the release
	// steps would delete it and its NICo machines, so they are not given.
	t.Run("nico with the key unsaved", func(t *testing.T) {
		capture := &keyCaptureError{clusterName: "nvke-site", keyPath: "k.json", kubeconfigPath: "/tmp/kc", recover: "save-it", err: cause}
		msg := retainedClusterError(capture, nico, cluster, 30080).Error()
		for _, reject := range []string{"nvkectl delete cluster", "release the NICo instances", "set-site"} {
			if strings.Contains(msg, reject) {
				t.Errorf("key-unsaved advice %q contains %q, which would delete a working site cluster", msg, reject)
			}
		}
		if !strings.Contains(msg, "once the key is saved, delete only the bootstrap cluster with `KIND_EXPERIMENTAL_PROVIDER=nerdctl kind delete cluster --name nvkectl-bootstrap`") {
			t.Errorf("key-unsaved advice does not say to delete only the bootstrap cluster: %q", msg)
		}
	})
	t.Run("nico with the kubeconfig unwritten", func(t *testing.T) {
		msg := retainedClusterError(&clusterJoinedError{cause}, nico, cluster, 30080).Error()
		for _, reject := range []string{"nvkectl delete cluster", "release the NICo instances", "set-site"} {
			if strings.Contains(msg, reject) {
				t.Errorf("post-join advice %q contains %q, which would delete a working site cluster", msg, reject)
			}
		}
		for _, want := range []string{"site cluster is up", "delete only the bootstrap cluster", "kind delete cluster --name nvkectl-bootstrap"} {
			if !strings.Contains(msg, want) {
				t.Errorf("post-join advice %q does not contain %q", msg, want)
			}
		}
	})
}

func TestRunBootstrapSiteReservesNameThroughFailedCreateCleanup(t *testing.T) {
	setBootstrapEnv(t)
	name := "lock-test-" + uuid.NewString()
	t.Setenv("NVKECTL_BOOTSTRAP_CLUSTER_NAME", name)
	spec := writeSiteSpec(t, validSiteSpec)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	createStarted, finishCreate := make(chan struct{}), make(chan struct{})
	deleteStarted, finishDelete := make(chan struct{}), make(chan struct{})
	simulatedFailure := errors.New("partial Kind create")
	wait := func(entered chan struct{}, proceed <-chan struct{}) {
		close(entered)
		select {
		case <-proceed:
		case <-ctx.Done():
		}
	}
	winner := runnerFunc(func(callCtx context.Context, env map[string]string, command string, args ...string) (string, error) {
		if command == "kind" {
			switch strings.Join(args[:2], " ") {
			case "create cluster":
				wait(createStarted, finishCreate)
				return "", simulatedFailure
			case "delete cluster":
				wait(deleteStarted, finishDelete)
			}
		}
		return fakeBootstrapRunner{}.Run(callCtx, env, command, args...)
	})
	options := func(runner bootstrapengine.CommandRunner) *bootstrapSiteOptions {
		return &bootstrapSiteOptions{
			siteSpec:         spec,
			bootstrapRunner:  runner,
			lookPath:         runtimeOnPath,
			dialContext:      refuseDial,
			encryptionKeyOut: filepath.Join(t.TempDir(), "key.json"),
		}
	}
	winnerOptions := options(winner)
	winnerErr := make(chan error, 1)
	go func() {
		winnerErr <- runBootstrapSite(ctx, io.Discard, winnerOptions)
	}()
	contender := &recordingRunner{next: runnerFunc(func(callCtx context.Context, env map[string]string, command string, args ...string) (string, error) {
		if command == "kind" && strings.Join(args[:2], " ") == "create cluster" {
			return "", errors.New("conflicting Kind create")
		}
		return fakeBootstrapRunner{}.Run(callCtx, env, command, args...)
	})}
	assertBusy := func() {
		t.Helper()
		err := runBootstrapSite(ctx, io.Discard, options(contender))
		require.ErrorContains(t, err, "another site bootstrap is using")
		require.ErrorContains(t, err, name)
		require.Empty(t, contender.calls)
	}
	select {
	case <-createStarted:
	case err := <-winnerErr:
		t.Fatalf("first invocation did not reach Kind create: %v", err)
	case <-ctx.Done():
		t.Fatal("first invocation did not reach Kind create")
	}
	assertBusy()
	otherName, err := lockBootstrapCluster(name + "-other")
	require.NoError(t, err)
	require.NoError(t, otherName.Close())
	close(finishCreate)
	select {
	case <-deleteStarted:
	case err := <-winnerErr:
		t.Fatalf("first invocation did not reach Kind delete: %v", err)
	case <-ctx.Done():
		t.Fatal("first invocation did not reach Kind delete")
	}
	assertBusy()
	close(finishDelete)
	require.ErrorIs(t, <-winnerErr, simulatedFailure)

	// A subsequent invocation can inspect the runtime after the owner exits.
	contender.next = runnerFunc(func(context.Context, map[string]string, string, ...string) (string, error) {
		return name + "\n", nil
	})
	err = runBootstrapSite(ctx, io.Discard, options(contender))
	require.NotEmpty(t, contender.calls)
	require.ErrorContains(t, err, "from an earlier run is still running")
}

// TestRunBootstrapSiteRefusesWhileAnEarlierBootstrapClusterRuns: the cluster
// left by an earlier run may hold the key that run did not save. The refusal
// says how to get it out before it says how to delete the cluster, and does
// not delete or reuse anything itself.
func TestRunBootstrapSiteRefusesWhileAnEarlierBootstrapClusterRuns(t *testing.T) {
	setBootstrapEnv(t)

	runner := &recordingRunner{next: leftoverKindRunner{}}
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
	})
	if err == nil {
		t.Fatal("expected an error while an earlier bootstrap cluster is still running")
	}
	msg := err.Error()
	for _, want := range []string{
		"still running",
		"kind get kubeconfig --name nvkectl-bootstrap",
		"etcd-encryption-key-",
		"get secrets -A | grep etcd-encryption-key-",
		"kind delete cluster --name nvkectl-bootstrap",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
	if strings.Index(msg, "get kubeconfig") > strings.Index(msg, "delete cluster") {
		t.Errorf("error %q tells the operator to delete before it tells them to save the key", msg)
	}
	if runner.sawArgs("create", "cluster") || runner.sawArgs("delete", "cluster") {
		t.Errorf("the check must neither create nor delete a bootstrap cluster; calls: %v", runner.calls)
	}
}

// TestRunBootstrapSiteRemovesTheControlPlaneTaint: the untaint runs by
// default, against the kubeconfig the command just wrote.
func TestRunBootstrapSiteRemovesTheControlPlaneTaint(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPI(t, true)

	kubeconfigOut := filepath.Join(t.TempDir(), "nvke-site.kubeconfig")
	untaintedWith := ""
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     &recordingRunner{next: fakeBootstrapRunner{}},
		cweRunner:           fakeCWERunner{},
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		kubeconfigOut:       kubeconfigOut,
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		dumpSpireEntries:    func(context.Context, string, string) (int, error) { return 0, nil },
		untaintControlPlane: func(_ context.Context, kubeconfigPath string, _ *slog.Logger) ([]string, error) {
			untaintedWith = kubeconfigPath
			return []string{"node1"}, nil
		},
	})
	if err != nil {
		t.Fatalf("runBootstrapSite: %v", err)
	}
	if untaintedWith != kubeconfigOut {
		t.Errorf("untaint ran against %q, want the written kubeconfig %q", untaintedWith, kubeconfigOut)
	}
}

// TestRunBootstrapSiteReportsAnUntaintFailure: the untaint is the last step,
// so everything else is on disk and already reported when it fails, and the
// bootstrap cluster is neither dumped nor kept.
func TestRunBootstrapSiteReportsAnUntaintFailure(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPI(t, true)

	kubeconfigOut := filepath.Join(t.TempDir(), "nvke-site.kubeconfig")
	keyOut := filepath.Join(t.TempDir(), "key.json")
	spireEntriesDumped := false
	runner := &recordingRunner{next: fakeBootstrapRunner{}}
	cwe := &recordingCWERunner{next: fakeCWERunner{}}
	var out bytes.Buffer
	err := runBootstrapSite(context.Background(), &out, &bootstrapSiteOptions{
		siteSpec:            writeSiteSpec(t, validSiteSpec),
		bootstrapRunner:     runner,
		cweRunner:           cwe,
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		kubeconfigOut:       kubeconfigOut,
		encryptionKeyOut:    keyOut,
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		dumpSpireEntries: func(context.Context, string, string) (int, error) {
			spireEntriesDumped = true
			return 1, nil
		},
		untaintControlPlane: func(context.Context, string, *slog.Logger) ([]string, error) {
			return nil, errors.New("nodes is forbidden")
		},
	})
	if err == nil {
		t.Fatal("runBootstrapSite returned nil, want the untaint failure")
	}
	if !spireEntriesDumped {
		t.Error("the SPIRE export did not run; the untaint must come after it")
	}
	if !runner.sawArgs("delete", "cluster") {
		t.Errorf("the bootstrap kind cluster was kept after the untaint failed, though nothing in it is needed; calls: %v", runner.calls)
	}
	if cwe.saw("all,events") {
		t.Errorf("bootstrap cluster diagnostics were collected for a failure in the site cluster; calls: %v", cwe.calls)
	}
	for _, want := range []string{"nodes is forbidden", "kubectl taint nodes --all node-role.kubernetes.io/control-plane:NoSchedule-", kubeconfigOut} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	for _, path := range []string{kubeconfigOut, keyOut} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Errorf("%s is missing after the untaint failure: %v", path, statErr)
		}
	}
	if !strings.Contains(out.String(), keyOut) {
		t.Errorf("the etcd key location was not reported before the untaint; output:\n%s", out.String())
	}
	if strings.Contains(out.String(), "is ready") {
		t.Errorf("the cluster was reported ready although the untaint failed; output:\n%s", out.String())
	}
}

// TestMakeControlPlaneSchedulableBuildsTheClientFromTheKubeconfig covers the
// production path, with a kubeconfig that cannot be loaded.
func TestMakeControlPlaneSchedulableBuildsTheClientFromTheKubeconfig(t *testing.T) {
	inv, err := sitespec.Load(writeSiteSpec(t, validSiteSpec))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "missing.kubeconfig")

	err = makeControlPlaneSchedulable(context.Background(), inv, missing, &bootstrapSiteOptions{}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err == nil {
		t.Fatal("makeControlPlaneSchedulable returned nil for a kubeconfig that does not exist")
	}
	for _, want := range []string{missing, "kubectl taint nodes --all"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// TestCWEDeployConfigImagePrecedence: a flag wins over its variable, and a
// variable wins over the manifest default.
func TestCWEDeployConfigImagePrecedence(t *testing.T) {
	t.Setenv("NVKECTL_NVKE_CONTROLLER_IMAGE", "env.example/nke-controller:env")
	t.Setenv("NVKECTL_CAPI_PROVISIONED_IMAGE", "env.example/provisioned:env")

	cfg, err := cweDeployConfig(&sitespec.SiteSpec{}, "c", false, "flag.example/nke-controller:flag", "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CWEImage != "flag.example/nke-controller:flag" {
		t.Errorf("CWEImage = %q, want the flag", cfg.CWEImage)
	}
	if cfg.ProvisionedProviderImage != "env.example/provisioned:env" {
		t.Errorf("ProvisionedProviderImage = %q, want the variable", cfg.ProvisionedProviderImage)
	}

	cfg, err = cweDeployConfig(&sitespec.SiteSpec{}, "c", false, "", "flag.example/provisioned:flag")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CWEImage != "env.example/nke-controller:env" {
		t.Errorf("CWEImage = %q, want the variable", cfg.CWEImage)
	}
	if cfg.ProvisionedProviderImage != "flag.example/provisioned:flag" {
		t.Errorf("ProvisionedProviderImage = %q, want the flag", cfg.ProvisionedProviderImage)
	}
}

// TestControllerImageOrder pins the whole order for the
// controller image: the flag, then NVKECTL_NVKE_CONTROLLER_IMAGE, then the
// manifest default. The earlier NVKECTL_CONTROLLER_IMAGE is never read.
func TestControllerImageOrder(t *testing.T) {
	for _, tc := range []struct {
		desc, flag, newV, oldV, want string
	}{
		{"flag over both settings", "flag.example/c:flag", "new.example/c:new", "old.example/c:old", "flag.example/c:flag"},
		{"new setting over old", "", "new.example/c:new", "old.example/c:old", "new.example/c:new"},
		{"old setting alone", "", "", "old.example/c:old", "nke-controller:latest"},
		{"neither", "", "", "", "nke-controller:latest"},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			t.Setenv("NVKECTL_NVKE_CONTROLLER_IMAGE", tc.newV)
			t.Setenv("NVKECTL_CONTROLLER_IMAGE", tc.oldV)
			cfg, err := cweDeployConfig(&sitespec.SiteSpec{}, "c", false, tc.flag, "")
			if err != nil {
				t.Fatal(err)
			}
			if cfg.CWEImage != tc.want {
				t.Errorf("CWEImage = %q, want %q", cfg.CWEImage, tc.want)
			}
		})
	}
}

// TestCapnicoAccess: the bootstrap CAPNICo's endpoint and organization come from
// the site spec's infra.nico, its token from the file NVKECTL_NICO_CREDENTIALS
// names, and only for the nico provider.
func TestCapnicoAccess(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	nicoToken := write("nico.token", "example-nico-token\n")
	empty := write("empty.token", " \n")
	structured := write("client.yaml", "tokenURL: https://idp.example/token\nclientID: id\nclientSecret: secret\n")

	nico := &sitespec.SiteSpec{
		Infra: sitespec.Infra{
			Provider: sitespec.ProviderNico,
			Nico:     &sitespec.NicoInfra{OrgID: "example-org", Remote: &sitespec.NicoRemote{Endpoint: "https://nico.example"}},
		},
	}

	t.Run("provisioned needs nothing", func(t *testing.T) {
		got, err := capnicoAccess(&sitespec.SiteSpec{Infra: sitespec.Infra{Provider: sitespec.ProviderProvisioned}})
		if err != nil || got != (controllerdeploy.CAPNICoAccess{}) {
			t.Fatalf("capnicoAccess = %+v, %v; want the zero value", got, err)
		}
	})
	t.Run("nico reads the token file", func(t *testing.T) {
		t.Setenv(sitespec.NicoCredentialsEnv, nicoToken)
		got, err := capnicoAccess(nico)
		if err != nil {
			t.Fatalf("capnicoAccess: %v", err)
		}
		want := controllerdeploy.CAPNICoAccess{
			Endpoint: "https://nico.example", OrgID: "example-org", APIName: sitespec.DefaultNicoAPIName, Token: "example-nico-token",
		}
		if got != want {
			t.Errorf("capnicoAccess = %+v, want %+v", got, want)
		}
	})
	t.Run("nico takes the site spec's API name", func(t *testing.T) {
		t.Setenv(sitespec.NicoCredentialsEnv, nicoToken)
		carbide := *nico
		carbideNico := *nico.Infra.Nico
		carbideNico.Remote = &sitespec.NicoRemote{Endpoint: "https://nico.example", APIName: "carbide"}
		carbide.Infra.Nico = &carbideNico
		got, err := capnicoAccess(&carbide)
		if err != nil || got.APIName != "carbide" {
			t.Fatalf("capnicoAccess = %+v, %v; want APIName carbide", got, err)
		}
	})
	for name, tt := range map[string]struct {
		env     string
		inv     *sitespec.SiteSpec
		wantErr string
	}{
		"credentials variable unset": {"", nico, sitespec.NicoCredentialsEnv + " must name"},
		"missing NICo token file":    {filepath.Join(dir, "absent"), nico, sitespec.NicoCredentialsEnv},
		"empty NICo token file":      {empty, nico, "is empty"},
		"client credentials refused": {structured, nico, "client-credentials form is not supported"},
		"no NICo block in the spec":  {nicoToken, &sitespec.SiteSpec{Infra: sitespec.Infra{Provider: sitespec.ProviderNico}}, "infra.nico.remote"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(sitespec.NicoCredentialsEnv, tt.env)
			if _, err := capnicoAccess(tt.inv); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

// TestCapnicoReleaseImage: a release's capnico-controller artifact becomes the
// bootstrap CAPNICo image as repository@digest, for the architecture asked, and
// only with the nico provider.
func TestCapnicoReleaseImage(t *testing.T) {
	const release = "../../../deploy/testdata/nvkr-release/valid.json"
	nico := &sitespec.SiteSpec{Infra: sitespec.Infra{Provider: sitespec.ProviderNico}}
	provisioned := &sitespec.SiteSpec{Infra: sitespec.Infra{Provider: sitespec.ProviderProvisioned}}

	tests := []struct {
		name    string
		inv     *sitespec.SiteSpec
		release string
		arch    string
		want    string
		wantErr string
	}{
		{"no release leaves the manifest's image", nico, "", "linux/amd64", "", ""},
		{"amd64", nico, release, "linux/amd64", "ghcr.io/example/recipes/capnico-controller@sha256:" + strings.Repeat("d", 64), ""},
		{"arm64", nico, release, "linux/arm64", "ghcr.io/example/recipes/capnico-controller-arm64@sha256:" + strings.Repeat("e", 64), ""},
		{"provisioned refuses a release", provisioned, release, "linux/amd64", "", "only applies with infra.provider nico"},
		{"missing release file", nico, filepath.Join(t.TempDir(), "absent.json"), "linux/amd64", "", "absent.json"},
		{"unknown architecture", nico, release, "linux/riscv64", "", "arch linux/riscv64"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := capnicoReleaseImage(tt.inv, tt.release, tt.arch)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("capnicoReleaseImage = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

// TestCapnicoReleaseImage_DefaultsToTheHostArchitecture: an empty architecture,
// the flag's default, picks the artifact for the machine the bootstrap runs on.
func TestCapnicoReleaseImage_DefaultsToTheHostArchitecture(t *testing.T) {
	const release = "../../../deploy/testdata/nvkr-release/valid.json"
	nico := &sitespec.SiteSpec{Infra: sitespec.Infra{Provider: sitespec.ProviderNico}}

	got, err := capnicoReleaseImage(nico, release, "")
	if err != nil {
		t.Fatalf("capnicoReleaseImage with no architecture: %v", err)
	}
	want, err := capnicoReleaseImage(nico, release, "linux/"+goruntime.GOARCH)
	if err != nil {
		t.Fatalf("capnicoReleaseImage for the host architecture: %v", err)
	}
	if got != want {
		t.Fatalf("an empty architecture gave %q, want the host's %q", got, want)
	}
}

// TestRunBootstrapSiteWarnsAboutOldSettingNames: an old NKECTL_CWE_* name set
// without its replacement is logged as a warning naming the replacement, before
// anything else runs; a setting under its new name is not.
func TestRunBootstrapSiteWarnsAboutOldSettingNames(t *testing.T) {
	t.Setenv("NVKECTL_CAPI_PROVISIONED_IMAGE", "")
	t.Setenv("NKECTL_CAPI_PROVISIONED_IMAGE", "old.example/p:old")
	t.Setenv("NVKECTL_NVKE_CONTROLLER_HELM_TIMEOUT", "2m")

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	// A missing site spec stops the command right after the warnings.
	_ = runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec: filepath.Join(t.TempDir(), "missing.yaml"),
	})

	logged := buf.String()
	if !strings.Contains(logged, "level=WARN") ||
		!strings.Contains(logged, "NKECTL_CAPI_PROVISIONED_IMAGE is deprecated and will be removed in a future release; set NVKECTL_CAPI_PROVISIONED_IMAGE instead") {
		t.Errorf("no deprecation warning for NKECTL_CAPI_PROVISIONED_IMAGE in:\n%s", logged)
	}
	if strings.Contains(logged, "HELM_TIMEOUT") {
		t.Errorf("warned about a setting given under its new name:\n%s", logged)
	}
}

// TestRunBootstrapSiteIgnoresEarlierControllerNames: the earlier names of the
// NVKE controller settings (NKECTL_CWE_*, NKECTL_CONTROLLER_* and
// NVKECTL_CONTROLLER_*) are not read, so they neither stop bootstrap site nor
// draw a warning.
func TestRunBootstrapSiteIgnoresEarlierControllerNames(t *testing.T) {
	for _, name := range []string{"NKECTL_CWE_IMAGE", "NKECTL_CONTROLLER_PORT", "NVKECTL_CONTROLLER_IMAGE"} {
		t.Setenv(name, "old.example/c:pinned")
	}

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	// A missing site spec is the first thing that stops the command.
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec: filepath.Join(t.TempDir(), "missing.yaml"),
	})
	if err == nil || !strings.Contains(err.Error(), "missing.yaml") {
		t.Fatalf("runBootstrapSite error = %v, want the missing site spec", err)
	}
	if logged := buf.String(); strings.Contains(logged, "level=WARN") {
		t.Errorf("warned about a name nvkectl does not read:\n%s", logged)
	}
}

// TestBootstrapSite_ControllerImageFlagIsGone: the release candidates'
// --controller-image is not a flag of bootstrap site.
func TestBootstrapSite_ControllerImageFlagIsGone(t *testing.T) {
	_, _, err := runGenerate(t, "bootstrap", "site", "-f", "unused.yaml", "--controller-image", "c:1")
	if err == nil || !strings.Contains(err.Error(), "unknown flag: --controller-image") {
		t.Fatalf("err = %v, want --controller-image rejected as an unknown flag", err)
	}
}

// TestBootstrapSite_ArchNeedsARelease: --arch only picks a --release artifact,
// so an explicit one without --release is refused instead of ignored. The
// default does not count, which is why the check reads the flag's Changed.
func TestBootstrapSite_ArchNeedsARelease(t *testing.T) {
	_, _, err := runGenerate(t, "bootstrap", "site", "-f", "unused.yaml", "--arch", "linux/riscv64")
	if err == nil || !strings.Contains(err.Error(), "--arch") || !strings.Contains(err.Error(), "--release") {
		t.Fatalf("err = %v, want --arch refused without --release", err)
	}
}

func TestNvkeImages(t *testing.T) {
	tests := []struct {
		name     string
		nico     bool
		profiles string
		want     []string
	}{
		{"provisioned loads both images", false, "", []string{"cwe:1", "prov:1"}},
		{"nico loads only the CWE image", true, "", []string{"cwe:1"}},
		{"a profiles image is loaded too", false, "profiles:e2e", []string{"cwe:1", "prov:1", "profiles:e2e"}},
		{"nico with profiles loads the CWE and profiles images", true, "profiles:e2e", []string{"cwe:1", "profiles:e2e"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := controllerdeploy.Config{CWEImage: "cwe:1", ProvisionedProviderImage: "prov:1", NicoInfrastructure: tt.nico, ProfilesImage: tt.profiles}
			if got := nvkeImages(cfg); !slices.Equal(got, tt.want) {
				t.Errorf("nvkeImages = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestCWEDeployConfig_NicoTenantLoginAndReleases: the controller config carries
// the tenant login, read from NVKECTL_NODE_USER and NVKECTL_NODE_PASSWORD, and the release
// manifests' path resolved from the site spec, for the nico provider only.
func TestCWEDeployConfig_NicoTenantLoginAndReleases(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"nico.token"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("example-secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	inv, err := sitespec.Load(writeSiteSpec(t, validSiteSpec))
	if err != nil {
		t.Fatal(err)
	}
	if cfg, err := cweDeployConfig(inv, "c", false, "", ""); err != nil || cfg.DGXCTenant != (controllerdeploy.TenantLogin{}) || cfg.ReleasesPath != "" {
		t.Fatalf("provisioned: %+v, %v; want no tenant login or releases", cfg, err)
	}

	t.Setenv(sitespec.NicoCredentialsEnv, filepath.Join(dir, "nico.token"))
	t.Setenv(stackconfig.EnvNodeUser, "example-user")
	t.Setenv(stackconfig.EnvNodePassword, "example-secret")
	nico := &sitespec.SiteSpec{
		Infra: sitespec.Infra{
			Provider: sitespec.ProviderNico,
			Nico: &sitespec.NicoInfra{
				OrgID:    "o",
				Remote:   &sitespec.NicoRemote{Endpoint: "https://nico.example"},
				Releases: filepath.Join(dir, "releases"),
			},
		},
	}
	cfg, err := cweDeployConfig(nico, "c", true, "", "")
	if err != nil {
		t.Fatalf("nico: %v", err)
	}
	if want := (controllerdeploy.TenantLogin{User: "example-user", Password: "example-secret"}); cfg.DGXCTenant != want {
		t.Errorf("DGXCTenant = %+v, want %+v", cfg.DGXCTenant, want)
	}
	if cfg.ReleasesPath != filepath.Join(dir, "releases") {
		t.Errorf("ReleasesPath = %q", cfg.ReleasesPath)
	}

	t.Setenv(stackconfig.EnvNodePassword, "")
	if _, err := cweDeployConfig(nico, "c", true, "", ""); err == nil || !strings.Contains(err.Error(), stackconfig.EnvNodePassword) {
		t.Errorf("unset node password: err = %v, want %s", err, stackconfig.EnvNodePassword)
	}
}

// TestDumpSiteSpecNamesTheNicoControlPlaneAsDocumented: the block embeds the
// API's struct, which has json tags only, so the dump has to write the API's
// camelCase names and leave out what is unset, not yaml.v3's lower-cased ones.
func TestDumpSiteSpecNamesTheNicoControlPlaneAsDocumented(t *testing.T) {
	inv, err := sitespec.Load(nicoSiteSpecFile(t))
	if err != nil {
		t.Fatalf("load site spec: %v", err)
	}
	var buf bytes.Buffer
	if err := dumpSiteSpec(&buf, inv); err != nil {
		t.Fatalf("dumpSiteSpec: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"count: 3", "instanceTypePreference:", "vpcPrefixIDs:", "sshKeyGroupIDs:", "release: example-ubuntu-24.04-amd64"} {
		if !strings.Contains(out, want) {
			t.Errorf("the dump lacks %q:\n%s", want, out)
		}
	}
	// The example sets vpcPrefixIDs and no subnetIDs.
	for _, reject := range []string{"sshkeygroupids", "vpcprefixids", "instancetypepreference", "subnetids", "subnetIDs"} {
		if strings.Contains(out, reject) {
			t.Errorf("the dump has %q, which is lower-cased or unset:\n%s", reject, out)
		}
	}
}

// TestBootstrapPortMappings_ControllerAPIIsLoopbackOnly: the bootstrap
// controller serves its API with no authentication, so Kind publishes it on
// 127.0.0.1 alone; the SPIRE port stays on every address for the nodes.
func TestBootstrapPortMappings_ControllerAPIIsLoopbackOnly(t *testing.T) {
	cfg := controllerdeploy.Config{CWEPort: 30080, NicoInfrastructure: true}
	got := bootstrapPortMappings(cfg)
	if len(got) != 2 {
		t.Fatalf("mappings = %+v, want the controller API and SPIRE", got)
	}
	if got[0].ContainerPort != 30080 || got[0].ListenAddress != "127.0.0.1" {
		t.Errorf("controller API mapping = %+v, want port 30080 on 127.0.0.1", got[0])
	}
	if got[1].ContainerPort != controllerdeploy.SPIREServerNodePort || got[1].ListenAddress != "" {
		t.Errorf("SPIRE mapping = %+v, want it on every address", got[1])
	}
	cfg.DisableMTLS = true
	if got := bootstrapPortMappings(cfg); len(got) != 1 {
		t.Errorf("mappings without the TPM attestor = %+v, want only the controller API", got)
	}
}

func TestRequireIsolatedRuntimeCNI(t *testing.T) {
	dir := t.TempDir()
	if err := requireIsolatedRuntimeCNI(dir); err != nil {
		t.Fatalf("an empty directory should pass: %v", err)
	}
	if err := requireIsolatedRuntimeCNI(filepath.Join(dir, "missing")); err != nil {
		t.Fatalf("a missing directory should pass: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "10-ovn-kubernetes.conf"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireIsolatedRuntimeCNI(dir); err != nil {
		t.Fatalf("the cluster's own CNI config is not a runtime config: %v", err)
	}

	stale := filepath.Join(dir, "nerdctl-bridge.conflist")
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := requireIsolatedRuntimeCNI(dir)
	if err == nil {
		t.Fatal("a nerdctl config in the node's CNI directory should fail the preflight")
	}
	if !strings.HasPrefix(err.Error(), dir+" already holds nerdctl network config(s)") {
		t.Errorf("error should start with the directory that holds the configs, got:\n%v", err)
	}
	for _, want := range []string{stale, "CoreDNS", `grep -h '"bridge":' ` + dir + "/nerdctl-*.conflist", "ip link delete", "cni_netconfpath", bootstrapengine.IsolatedCNIConfDir} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q, got:\n%v", want, err)
		}
	}
}

func TestBootstrapControlPlaneVIPOverrideReachesController(t *testing.T) {
	setBootstrapEnv(t)
	startFakeCWEAPIWithNodes(t, true, 3, 3)
	runner := &recordingCWERunner{next: fakeCWERunner{}}
	body := strings.Replace(threeNodeSiteSpec, "  controlPlaneVIP: 10.0.0.100\n", "", 1)
	err := runBootstrapSite(context.Background(), io.Discard, &bootstrapSiteOptions{
		siteSpec:                    writeSiteSpec(t, body),
		bootstrapRunner:             fakeBootstrapRunner{},
		cweRunner:                   runner,
		bootstrapKubeClient:         newBootstrapSecrets(t).client,
		kubeconfigOut:               filepath.Join(t.TempDir(), "site.kubeconfig"),
		lookPath:                    runtimeOnPath,
		dialContext:                 refuseDial,
		untaintControlPlane:         skipUntaint,
		dumpSpireEntries:            func(context.Context, string, string) (int, error) { return 0, nil },
		encryptionKeyOut:            filepath.Join(t.TempDir(), "key.json"),
		allowControlPlaneWithoutVIP: true,
		clusterTimeout:              5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !runner.saw("--set allowControlPlaneWithoutVIP=true") {
		t.Fatal("bootstrap did not enable the VIP override in the temporary controller")
	}
}

// runBootstrapDryRun runs "bootstrap site --dry-run" through execute with extra
// flags, returning stdout, stderr and the error execute reports. These tests
// run commands through execute, so none is parallel.
func runBootstrapDryRun(t *testing.T, extra ...string) (stdout, stderr string, err error) {
	t.Helper()
	return runBootstrapDryRunEnv(t, nil, extra...)
}

// runBootstrapDryRunEnv is runBootstrapDryRun with environment variables set
// after the OTLP ones are cleared.
func runBootstrapDryRunEnv(t *testing.T, env map[string]string, extra ...string) (stdout, stderr string, err error) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// The OTLP configuration under test comes from flags alone, so a shell's own
	// does not leak in.
	for _, name := range []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_INSECURE",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_INSECURE",
		"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "OTEL_EXPORTER_OTLP_LOGS_HEADERS",
	} {
		t.Setenv(name, "")
	}
	for name, value := range env {
		t.Setenv(name, value)
	}
	root := NewRootCmd("test", "test", "test", "test")
	root.SetArgs(append([]string{"bootstrap", "site", "-f", writeSiteSpec(t, validSiteSpec), "--dry-run"}, extra...))
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)

	// The logger the command installs writes to the process's stderr, where the
	// export warning goes, so capture that too.
	r, w, pipeErr := os.Pipe()
	require.NoError(t, pipeErr)
	realStderr, realLogger := os.Stderr, slog.Default()
	t.Cleanup(func() { os.Stderr = realStderr; slog.SetDefault(realLogger) })
	os.Stderr = w
	var logs bytes.Buffer
	copied := make(chan struct{})
	go func() { _, _ = io.Copy(&logs, r); close(copied) }()
	err = execute(context.Background(), root, "test", &errOut)
	os.Stderr = realStderr
	slog.SetDefault(realLogger)
	require.NoError(t, w.Close())
	<-copied
	require.NoError(t, r.Close())
	return out.String(), errOut.String() + logs.String(), err
}

// exportWarning is the start of the warning a run logs, once, when it cannot
// export telemetry.
const exportWarning = "could not export telemetry"

// A flag value nvkectl cannot use is an error that names the flag, before
// bootstrap starts: --otlp-insecure without an endpoint, an endpoint that names
// no host or port or cannot be parsed, or one the temporary controller cannot
// reach.
func TestBootstrapSiteOTLPFlagErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"insecure without an endpoint", []string{"--otlp-insecure"}, "--otlp-endpoint"},
		{"insecure with an https endpoint", []string{"--otlp-endpoint", "https://collector.example:4317", "--otlp-insecure"}, "https"},
		{"unparsable endpoint", []string{"--otlp-endpoint", "http://"}, "--otlp-endpoint"},
		{"loopback", []string{"--otlp-endpoint", "localhost:4317"}, "loopback"},
		{"zoned loopback", []string{"--otlp-endpoint", "[::1%25lo0]:4317"}, "loopback"},
		{"no host", []string{"--otlp-endpoint", ":4317"}, "--otlp-endpoint"},
		{"no host with a scheme", []string{"--otlp-endpoint", "http://:4317"}, "--otlp-endpoint"},
		{"no port", []string{"--otlp-endpoint", "collector.example:"}, "--otlp-endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := runBootstrapDryRun(t, tc.args...)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "--otlp-endpoint")
			assert.Contains(t, err.Error(), tc.want)
			assert.Regexp(t, `(?m)^Trace ID: [0-9a-f]{32}$`, err.Error(), "a failure still carries the trace ID")
		})
	}
}

// A bad endpoint in the environment is one warning that says what to do; on
// "bootstrap site" it also offers the flag. The command runs as without it.
func TestBootstrapSiteOTLPBadEnvironmentWarnsAndRuns(t *testing.T) {
	baseOut, _, err := runBootstrapDryRun(t)
	require.NoError(t, err)

	stdout, stderr, err := runBootstrapDryRunEnv(t, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://user:secret@"})

	require.NoError(t, err)
	assert.Equal(t, baseOut, stdout, "stdout is unchanged")
	assert.Equal(t, 1, strings.Count(stderr, "nvkectl sends no telemetry"), "one warning:\n%s", stderr)
	assert.Contains(t, stderr, "nvkectl sends no telemetry because OTEL_EXPORTER_OTLP_ENDPOINT is not a usable OTLP/gRPC endpoint; "+
		"fix or unset the variable, or pass --otlp-endpoint to export from this command")
	assert.NotContains(t, stderr, "secret")
}

func TestBootstrapSiteOTLPFlagUnreachableNeverFailsTheCommand(t *testing.T) {
	lis, err := net.Listen("tcp", nonLoopbackIPv4(t, false)+":0")
	require.NoError(t, err)
	closed := lis.Addr().String()
	require.NoError(t, lis.Close())

	baseOut, baseErr, err := runBootstrapDryRun(t)
	require.NoError(t, err)
	assert.Zero(t, strings.Count(baseErr, exportWarning), "no flag, no export warning")

	started := time.Now()
	stdout, stderr, err := runBootstrapDryRun(t, "--otlp-endpoint", closed, "--otlp-insecure")

	require.NoError(t, err)
	assert.Less(t, time.Since(started), 6*time.Second, "the flush is bounded")
	assert.Equal(t, baseOut, stdout, "stdout is unchanged")
	assert.Regexp(t, traceIDLineRE, stderr)
	assert.Equal(t, 1, strings.Count(stderr, exportWarning), "one warning for the unreachable endpoint:\n%s", stderr)
}

func TestBootstrapSiteOTLPFlagWinsOverEnvironment(t *testing.T) {
	flagCollector := newOTLPCollector(t)
	envCollector := newOTLPCollector(t)
	// The helper clears these variables first, so they are passed through it.
	env := map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "http://" + envCollector.addr,
		"OTEL_EXPORTER_OTLP_HEADERS":  "authorization=Bearer example-token",
	}

	_, _, err := runBootstrapDryRunEnv(t, env, "--otlp-endpoint", "http://"+flagCollector.addr)
	require.NoError(t, err)

	spans, md := flagCollector.received()
	assert.NotEmpty(t, spans, "the flag's collector receives the run's spans")
	assert.Equal(t, []string{"Bearer example-token"}, md.Get("authorization"), "the environment's headers still apply")
	envSpans, _ := envCollector.received()
	assert.Empty(t, envSpans, "the environment's endpoint receives nothing")
}

// controllerTracing hands the run's OTLP endpoint and headers to the controller
// deploy. A loopback endpoint is not handed over, and with it go no headers.
func TestControllerTracing(t *testing.T) {
	tests := []struct {
		name         string
		cfg          *telemetry.OTLPConfig
		want         controllerdeploy.TracingConfig
		wantWarnings int
		wantMessage  string
	}{
		{name: "export off"},
		{
			name: "endpoint",
			cfg:  &telemetry.OTLPConfig{Endpoint: "collector.example:4317", Insecure: true},
			want: controllerdeploy.TracingConfig{Endpoint: "collector.example:4317", Insecure: true},
		},
		{
			name: "endpoint with headers",
			cfg:  &telemetry.OTLPConfig{Endpoint: "collector.example:4317", Headers: map[string]string{"authorization": "Bearer example-token"}},
			want: controllerdeploy.TracingConfig{
				Endpoint: "collector.example:4317",
				Headers:  map[string]string{"authorization": "Bearer example-token"},
			},
		},
		{
			name:         "loopback endpoint from the environment",
			cfg:          &telemetry.OTLPConfig{Endpoint: "127.0.0.1:4317", Insecure: true, Headers: map[string]string{"authorization": "Bearer example-token"}},
			wantWarnings: 1,
			wantMessage:  "the controller in the bootstrap cluster cannot reach 127.0.0.1:4317; its spans are not exported",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := telemetry.NewRun("test")
			if tt.cfg != nil {
				require.NoError(t, run.EnableOTLP(*tt.cfg))
			}
			var buf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&buf, nil))

			got := controllerTracing(telemetry.ContextWithRun(context.Background(), run), logger)

			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantWarnings, strings.Count(buf.String(), "level=WARN"), buf.String())
			if tt.wantWarnings > 0 {
				assert.Contains(t, buf.String(), tt.wantMessage)
			}
			assert.NotContains(t, buf.String(), "example-token", "a warning never holds a header value")
		})
	}
	// A context without a run, as a test or library caller has, exports nothing.
	assert.Equal(t, controllerdeploy.TracingConfig{}, controllerTracing(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil))))
}

// seedBundleRepository is where the tests' registry serves the seed bundle.
const seedBundleRepository = "registry.example.com/nvke/seed"

// pushSeedBundle returns a registry that holds a seed bundle, and the bundle's digest.
func pushSeedBundle(t *testing.T) (*memory.Store, string) {
	t.Helper()
	return pushBundleOf(t, helmfiletest.BundleMembers("chart"))
}

// pushBundleOf returns a registry that holds a bundle made of members, and the bundle's digest.
func pushBundleOf(t *testing.T, members []helmfiletest.TarMember) (*memory.Store, string) {
	t.Helper()
	store := memory.New()
	archive := helmfiletest.BundleArchive(t, members...)
	layer, err := oras.PushBytes(t.Context(), store, "application/vnd.nvke.helmfile.v1+gzip", archive)
	require.NoError(t, err)
	manifest, err := oras.PackManifest(t.Context(), store, oras.PackManifestVersion1_1, "application/vnd.nvke.install.v1",
		oras.PackManifestOptions{Layers: []ocispec.Descriptor{layer}})
	require.NoError(t, err)
	pin := manifest.Digest.String()
	require.NoError(t, store.Tag(t.Context(), manifest, pin))
	return store, pin
}

func TestRunBootstrapSiteFetchesBundlesBeforeKind(t *testing.T) {
	const repository = seedBundleRepository
	store, pin := pushSeedBundle(t)

	tests := []struct {
		name       string
		seed       string
		signerKey  string
		cosignExit string
		dryRun     bool
		want       string
	}{
		{name: "rejected signature", seed: repository + "@" + pin, signerKey: "operator.pub", cosignExit: "1", want: "verify signature"},
		{name: "registry host without a dot in a dry run", seed: "registry/nvke/seed@" + pin, signerKey: "operator.pub", dryRun: true, want: "must contain a dot or a port"},
		{name: "no signer key", seed: repository + "@" + pin, want: "a signed bundle requires the operator's Cosign public key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cosign := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(cosign, "cosign"), []byte("#!/bin/sh\nexit \"$COSIGN_EXIT\"\n"), 0o700))
			t.Setenv("PATH", cosign)
			t.Setenv("COSIGN_EXIT", tt.cosignExit)
			t.Setenv("NVKECTL_ENABLE_INSTALL_MANIFEST", "1")
			t.Setenv("NVKECTL_BUNDLE_SIGNER_KEY", tt.signerKey)
			kind := &recordingRunner{next: fakeBootstrapRunner{}}
			err := runBootstrapSite(t.Context(), io.Discard, &bootstrapSiteOptions{
				siteSpec:        writeManagementPlane(t, bundlesInRegistry(tt.seed, "")),
				dryRun:          tt.dryRun,
				bootstrapRunner: kind,
				lookPath:        runtimeOnPath,
				openRepository:  func(string) (oras.ReadOnlyTarget, error) { return store, nil },
			})
			require.ErrorContains(t, err, tt.want)
			require.Empty(t, kind.calls, "Kind ran before the bundles were fetched")
		})
	}
}

func TestRunBootstrapSiteRequiresCAPNICoInTheSeedBundleOfANICoSite(t *testing.T) {
	withoutCAPNICo := helmfiletest.BundleMembers("chart")
	withCAPNICo := slices.Clone(withoutCAPNICo)
	withCAPNICo[0].Data += "  - name: capnico\n    namespace: capnico-system\n    chart: ./charts/postgres.tgz\n"
	for _, tt := range []struct {
		name    string
		members []helmfiletest.TarMember
		want    string
		kindRan bool
	}{
		{"bundle without CAPNICo", withoutCAPNICo, `the seed bundle has no "capnico" component, which infra.provider nico requires`, false},
		// The run passes the check and stops at the cluster that an earlier run left.
		{"bundle with CAPNICo", withCAPNICo, "from an earlier run is still running", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store, pin := pushBundleOf(t, tt.members)
			cosign := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(cosign, "cosign"), []byte("#!/bin/sh\nexit 0\n"), 0o700))
			t.Setenv("PATH", cosign)
			t.Setenv("NVKECTL_ENABLE_INSTALL_MANIFEST", "1")
			t.Setenv("NVKECTL_BUNDLE_SIGNER_KEY", "operator.pub")
			// nicoSiteSpecFile writes the release manifests and sets the NICo token and the node login.
			releases := filepath.Join(filepath.Dir(nicoSiteSpecFile(t)), "bootstrap-releases")
			kind := &recordingRunner{next: leftoverKindRunner{}}
			err := runBootstrapSite(t.Context(), io.Discard, &bootstrapSiteOptions{
				siteSpec:            writeManagementPlane(t, bundlesInRegistry(seedBundleRepository+"@"+pin, ""), nodesFromNICo(releases)),
				bootstrapRunner:     kind,
				cweRunner:           fakeCWERunner{},
				bootstrapKubeClient: newBootstrapSecrets(t).client,
				encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
				lookPath:            runtimeOnPath,
				dialContext:         refuseDial,
				openRepository:      func(string) (oras.ReadOnlyTarget, error) { return store, nil },
			})
			require.ErrorContains(t, err, tt.want)
			require.Equal(t, tt.kindRan, len(kind.calls) > 0, "Kind runs only after the seed bundle passed the check")
		})
	}
}

func TestRunBootstrapSiteUnpacksBundlesBeforeKind(t *testing.T) {
	const managementPlaneRepository = "registry.example.com/nvke/management-plane"
	valid := helmfiletest.BundleMembers("chart")
	rejected := slices.Clone(valid)
	rejected[len(rejected)-1].Data = "changed"
	for _, tt := range []struct {
		name                  string
		seed, managementPlane []helmfiletest.TarMember
		want                  string
	}{
		// The management-plane bundle is unpacked before the seed bundle.
		{"seed bundle after the management-plane bundle", rejected, valid, "unpack seed bundle sha256:"},
		{"management-plane bundle", valid, rejected, "unpack management-plane bundle sha256:"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			seed, seedPin := pushBundleOf(t, tt.seed)
			managementPlane, managementPlanePin := pushBundleOf(t, tt.managementPlane)
			registry := map[string]*memory.Store{seedBundleRepository: seed, managementPlaneRepository: managementPlane}
			cosign := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(cosign, "cosign"), []byte("#!/bin/sh\nexit 0\n"), 0o700))
			t.Setenv("PATH", cosign)
			t.Setenv("NVKECTL_ENABLE_INSTALL_MANIFEST", "1")
			t.Setenv("NVKECTL_BUNDLE_SIGNER_KEY", "operator.pub")
			bundles := t.TempDir()
			t.Setenv("TMPDIR", bundles)

			kind := &recordingRunner{next: fakeBootstrapRunner{}}
			err := runBootstrapSite(t.Context(), io.Discard, &bootstrapSiteOptions{
				siteSpec: writeManagementPlane(t,
					bundlesInRegistry(seedBundleRepository+"@"+seedPin, managementPlaneRepository+"@"+managementPlanePin)),
				bootstrapRunner: kind,
				lookPath:        runtimeOnPath,
				openRepository:  func(repository string) (oras.ReadOnlyTarget, error) { return registry[repository], nil },
			})
			require.ErrorContains(t, err, tt.want)
			require.ErrorContains(t, err, "chart digest mismatch")
			require.Empty(t, kind.calls, "Kind ran before the bundles were unpacked")
			left, err := filepath.Glob(filepath.Join(bundles, "nvke-bundle-*"))
			require.NoError(t, err)
			require.Empty(t, left, "a rejected bundle leaves no files")
		})
	}
}

func TestRequireBundleToolsRequiresCosignOnlyForABundleInARegistry(t *testing.T) {
	withoutCosign := func(name string) (string, error) {
		if name == "cosign" {
			return "", exec.ErrNotFound
		}
		return runtimeOnPath(name)
	}
	local := v1alpha1.Bundle{Location: "file:./seed.tar.gz"}
	inRegistry := v1alpha1.Bundle{Location: "oci://registry.example.com/nvke/site"}

	manifest := &v1alpha1.InstallManifest{}
	manifest.Spec.SeedBundle = local
	require.NoError(t, requireBundleTools(withoutCosign, manifest))

	manifest.Spec.ManagementPlaneBundle = &inRegistry
	require.ErrorContains(t, requireBundleTools(withoutCosign, manifest), "cosign is required to verify the bundle signatures")
}

func TestRunBootstrapSiteChecksTheHostBeforeFetchingBundles(t *testing.T) {
	_, pin := pushSeedBundle(t)
	for _, tt := range []struct{ name, missingTool, want string }{
		{"no container runtime", bootstrapengine.RuntimeCLI, "is required to bootstrap a site"},
		{"no cosign", "cosign", "cosign is required to verify the bundle signatures"},
		{"no helmfile", "helmfile", "helmfile is required to deploy the seed bundle"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("NVKECTL_ENABLE_INSTALL_MANIFEST", "1")
			t.Setenv("NVKECTL_BUNDLE_SIGNER_KEY", "operator.pub")
			kind := &recordingRunner{next: fakeBootstrapRunner{}}
			err := runBootstrapSite(t.Context(), io.Discard, &bootstrapSiteOptions{
				siteSpec:        writeManagementPlane(t, bundlesInRegistry(seedBundleRepository+"@"+pin, "")),
				bootstrapRunner: kind,
				lookPath: func(name string) (string, error) {
					if name == tt.missingTool {
						return "", exec.ErrNotFound
					}
					return runtimeOnPath(name)
				},
				openRepository: func(string) (oras.ReadOnlyTarget, error) {
					t.Fatal("the bundle was fetched before the host checks")
					return nil, nil
				},
			})
			require.ErrorContains(t, err, tt.want)
			require.Empty(t, kind.calls, "Kind ran after a failed host check")
		})
	}
}

// seedKindRunner answers as fakeBootstrapRunner does and writes a kubeconfig for api when Kind exports one.
type seedKindRunner struct{ api string }

func (r seedKindRunner) Run(ctx context.Context, env map[string]string, name string, args ...string) (string, error) {
	if i := slices.Index(args, "--kubeconfig"); name == "kind" && args[0] == "export" && i >= 0 {
		return "", nvkedeploytest.WriteKubeconfig(args[i+1], r.api)
	}
	return fakeBootstrapRunner{}.Run(ctx, env, name, args...)
}

func TestRunBootstrapSiteDeploysTheSeedBundle(t *testing.T) {
	startFakeCWEAPI(t, true)
	store, pin := pushSeedBundle(t)
	tools := t.TempDir()
	syncs := filepath.Join(tools, "syncs")
	require.NoError(t, os.WriteFile(filepath.Join(tools, "cosign"), []byte("#!/bin/sh\nexit 0\n"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tools, "helmfile"), []byte("#!/bin/sh\necho \"$*\" >> \"$SYNCS\"\n"), 0o700))
	t.Setenv("PATH", tools)
	t.Setenv("SYNCS", syncs)
	t.Setenv("NVKECTL_ENABLE_INSTALL_MANIFEST", "1")
	t.Setenv("NVKECTL_BUNDLE_SIGNER_KEY", "operator.pub")
	bundles := t.TempDir()
	t.Setenv("TMPDIR", bundles)

	kind := &recordingRunner{next: seedKindRunner{api: nvkedeploytest.ServeKubernetesAPI(t, func() {})}}
	cwe := &recordingCWERunner{next: fakeCWERunner{}}
	kubeconfigOut := filepath.Join(t.TempDir(), "nvke-site.kubeconfig")
	err := runBootstrapSite(t.Context(), io.Discard, &bootstrapSiteOptions{
		siteSpec:            writeManagementPlane(t, bundlesInRegistry(seedBundleRepository+"@"+pin, "")),
		bootstrapRunner:     kind,
		cweRunner:           cwe,
		bootstrapKubeClient: newBootstrapSecrets(t).client,
		kubeconfigOut:       kubeconfigOut,
		lookPath:            runtimeOnPath,
		dialContext:         refuseDial,
		untaintControlPlane: skipUntaint,
		dumpSpireEntries:    func(context.Context, string, string) (int, error) { return 1, nil },
		encryptionKeyOut:    filepath.Join(t.TempDir(), "key.json"),
		openRepository:      func(string) (oras.ReadOnlyTarget, error) { return store, nil },
		deployManagementPlane: func(context.Context, nvkedeploy.BundleDeployer) error {
			t.Error("a manifest without a management-plane bundle deployed one")
			return nil
		},
	})
	require.NoError(t, err)

	synced, err := os.ReadFile(syncs)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(synced), "\n"), "the seed bundle is synced once")
	require.Contains(t, string(synced), "--file helmfile.yaml sync")
	require.False(t, cwe.saw("helm "), "the bundle replaces the controller stack install: %v", cwe.calls)
	require.True(t, cwe.saw("readyz"), "the run waits for the controller of the bundle")
	require.FileExists(t, kubeconfigOut, "the site cluster is created after the seed bundle is deployed")
	require.True(t, kind.sawArgs("delete", "cluster"))
	left, err := filepath.Glob(filepath.Join(bundles, "nvke-bundle-*"))
	require.NoError(t, err)
	require.Empty(t, left, "the unpacked bundles are removed")
}

// writeManagementPlane writes a local seed bundle, an install manifest that names it,
// and a management plane document that pins the manifest. It returns the path of the document.
// Each change edits the install manifest or the document before it is written and pinned.
func writeManagementPlane(t *testing.T, changes ...func(manifest, plane *string)) string {
	t.Helper()
	dir := t.TempDir()
	archive := helmfiletest.BundleArchive(t, helmfiletest.BundleMembers("chart")...)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "seed.tar.gz"), archive, 0o600))
	manifest := fmt.Sprintf(`apiVersion: nvke.nvidia.com/v1alpha1
kind: InstallManifest
metadata:
  name: nvke
spec:
  bootstrapInfraProvider: provisioned
  seedBundle:
    deploymentTool: helmfile
    location: file:./seed.tar.gz
    digest: sha256:%x
`, sha256.Sum256(archive))
	plane := `apiVersion: nvke.nvidia.com/v1alpha1
kind: ManagementPlane
metadata:
  name: nvke-site
spec:
  cluster:
    nodes:
      - name: node1
        ip: 10.0.0.1
    k8sVersion: 1.32.0
    podCidr: 10.100.0.0/16
    serviceCidr: 10.200.0.0/16
`
	for _, change := range changes {
		change(&manifest, &plane)
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "install-manifest.yaml"), []byte(manifest), 0o600))
	plane += fmt.Sprintf("  installManifestRef: file:./install-manifest.yaml@sha256:%x\n", sha256.Sum256([]byte(manifest)))
	path := filepath.Join(dir, "management-plane.yaml")
	require.NoError(t, os.WriteFile(path, []byte(plane), 0o600))
	return path
}

// bundlesInRegistry returns a change that makes the install manifest name bundles in a registry.
// Each bundle is <repository>@<digest>. An empty managementPlane leaves that bundle out of the manifest.
func bundlesInRegistry(seed, managementPlane string) func(manifest, plane *string) {
	return func(manifest, _ *string) {
		*manifest, _, _ = strings.Cut(*manifest, "  seedBundle:\n")
		for _, bundle := range [][2]string{{"seedBundle", seed}, {"managementPlaneBundle", managementPlane}} {
			if repository, pin, _ := strings.Cut(bundle[1], "@"); repository != "" {
				*manifest += fmt.Sprintf("  %s:\n    deploymentTool: helmfile\n    location: oci://%s\n    digest: %s\n", bundle[0], repository, pin)
			}
		}
	}
}

// nodesFromNICo returns a change that makes NICo allocate the node of the management plane.
// releases is the path of the release manifests.
func nodesFromNICo(releases string) func(manifest, plane *string) {
	return func(manifest, plane *string) {
		*manifest = strings.Replace(*manifest, "bootstrapInfraProvider: provisioned", "bootstrapInfraProvider: nico", 1)
		*plane = strings.Replace(*plane, "    nodes:\n      - name: node1\n        ip: 10.0.0.1\n", "", 1) + `  infra:
    nico:
      orgID: example-org
      releases: ` + releases + `
      remote:
        endpoint: https://nico.example
        siteID: 00000000-0000-0000-0000-000000000001
        vpcID: 00000000-0000-0000-0000-000000000002
      controlPlane:
        count: 1
        instanceTypePreference: [00000000-0000-0000-0000-000000000003]
        vpcPrefixIDs: [00000000-0000-0000-0000-000000000004]
        sshKeyGroupIDs: [00000000-0000-0000-0000-000000000005]
        release: example-ubuntu-24.04-amd64
  spire:
    externalAddress: 192.0.2.10
`
	}
}

func TestRunBootstrapSiteFetchesTheBundlesOfAManagementPlaneDocument(t *testing.T) {
	t.Setenv("NVKECTL_ENABLE_INSTALL_MANIFEST", "1")
	t.Setenv("NVKECTL_ALLOW_UNSIGNED_LOCAL_BUNDLE", "1")
	path := writeManagementPlane(t)
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "seed.tar.gz"), []byte("another archive"), 0o600))
	kind := &recordingRunner{next: fakeBootstrapRunner{}}
	err := runBootstrapSite(t.Context(), io.Discard, &bootstrapSiteOptions{siteSpec: path, bootstrapRunner: kind, lookPath: runtimeOnPath})
	require.ErrorContains(t, err, "local bundle digest is")
	require.Empty(t, kind.calls, "Kind ran before the bundles were fetched")
}

func TestRunBootstrapSiteRejectsAManagementPlaneDocument(t *testing.T) {
	inPlane := func(old, replacement string) func(manifest, plane *string) {
		return func(_, plane *string) { *plane = strings.Replace(*plane, old, replacement, 1) }
	}
	enabled := map[string]string{"NVKECTL_ENABLE_INSTALL_MANIFEST": "1", "NVKECTL_ALLOW_UNSIGNED_LOCAL_BUNDLE": "1"}
	with := func(name, value string) map[string]string {
		env := maps.Clone(enabled)
		env[name] = value
		return env
	}
	for _, tt := range []struct {
		name   string
		env    map[string]string
		change func(manifest, plane *string)
		want   string
	}{
		{name: "the feature is off", env: with("NVKECTL_ENABLE_INSTALL_MANIFEST", ""), want: "set NVKECTL_ENABLE_INSTALL_MANIFEST=1 to enable it"},
		{
			name:   "a field that the schema does not have",
			change: inPlane("    podCidr:", "    controlPlaneVIP: 10.0.0.100\n    podCidr:"), want: "additional properties 'controlPlaneVIP' not allowed",
		},
		{
			name:   "a field value that the site spec checks reject",
			change: inPlane("podCidr: 10.100.0.0/16", "podCidr: 10.200.0.0/16"), want: "cluster.podCidr",
		},
		{
			name: "a local bundle without the opt-in", env: with("NVKECTL_ALLOW_UNSIGNED_LOCAL_BUNDLE", ""),
			want: "a local archive is unsigned and requires operator opt-in: set NVKECTL_ALLOW_UNSIGNED_LOCAL_BUNDLE=1",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := tt.env
			if env == nil {
				env = enabled
			}
			for name, value := range env {
				t.Setenv(name, value)
			}
			var changes []func(manifest, plane *string)
			if tt.change != nil {
				changes = append(changes, tt.change)
			}
			err := runBootstrapSite(t.Context(), io.Discard, &bootstrapSiteOptions{siteSpec: writeManagementPlane(t, changes...), dryRun: true})
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestRunBootstrapSiteRejectsAnImageOverrideWithAManagementPlaneDocument(t *testing.T) {
	for _, tt := range []struct {
		name string
		env  [2]string
		opts bootstrapSiteOptions
		want string
	}{
		{name: "controller image flag", opts: bootstrapSiteOptions{controllerImage: "registry.example/nvke-controller:edge"}, want: "--nvke-controller-image cannot be set"},
		{name: "provider image flag", opts: bootstrapSiteOptions{provisionedProviderImage: "registry.example/provisioned:edge"}, want: "--provisioned-provider-image cannot be set"},
		{name: "controller image variable", env: [2]string{"NVKECTL_NVKE_CONTROLLER_IMAGE", "registry.example/nvke-controller:edge"}, want: "NVKECTL_NVKE_CONTROLLER_IMAGE cannot be set"},
		{name: "provider image variable", env: [2]string{"NVKECTL_CAPI_PROVISIONED_IMAGE", "registry.example/provisioned:edge"}, want: "NVKECTL_CAPI_PROVISIONED_IMAGE cannot be set"},
		{name: "release flag", opts: bootstrapSiteOptions{release: "release.json"}, want: "--release cannot be set"},
		{name: "provider image variable under its previous name", env: [2]string{"NKECTL_CAPI_PROVISIONED_IMAGE", "registry.example/provisioned:edge"}, want: "NKECTL_CAPI_PROVISIONED_IMAGE cannot be set"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("NVKECTL_ENABLE_INSTALL_MANIFEST", "1")
			t.Setenv("NVKECTL_ALLOW_UNSIGNED_LOCAL_BUNDLE", "1")
			if tt.env[0] != "" {
				t.Setenv(tt.env[0], tt.env[1])
			}
			opts := tt.opts
			opts.siteSpec, opts.dryRun = writeManagementPlane(t), true
			err := runBootstrapSite(t.Context(), io.Discard, &opts)
			require.ErrorContains(t, err, tt.want)
			require.ErrorContains(t, err, "the bundles of its install manifest select the images")
		})
	}
}

func TestRunBootstrapSiteDryRunAcceptsAManagementPlaneDocument(t *testing.T) {
	t.Setenv("NVKECTL_ENABLE_INSTALL_MANIFEST", "1")
	t.Setenv("NVKECTL_ALLOW_UNSIGNED_LOCAL_BUNDLE", "1")
	var out bytes.Buffer
	err := runBootstrapSite(t.Context(), &out, &bootstrapSiteOptions{siteSpec: writeManagementPlane(t), dryRun: true})
	require.NoError(t, err)
	require.Contains(t, out.String(), "Dry run: management plane is valid.")
}

func TestRunBootstrapSiteDryRunReadsTheInstallManifestFromARegistry(t *testing.T) {
	t.Setenv("NVKECTL_ENABLE_INSTALL_MANIFEST", "1")
	t.Setenv("NVKECTL_BUNDLE_SIGNER_KEY", "operator.pub")
	store := memory.New()
	manifest := `apiVersion: nvke.nvidia.com/v1alpha1
kind: InstallManifest
metadata:
  name: nvke
spec:
  bootstrapInfraProvider: provisioned
  seedBundle:
    deploymentTool: helmfile
    location: oci://registry.example.com/nvke/seed
    digest: sha256:` + strings.Repeat("a", 64) + "\n"
	layer, err := oras.PushBytes(t.Context(), store, "application/yaml", []byte(manifest))
	require.NoError(t, err)
	artifact, err := oras.PackManifest(t.Context(), store, oras.PackManifestVersion1_1, "application/vnd.example.install-manifest",
		oras.PackManifestOptions{Layers: []ocispec.Descriptor{layer}})
	require.NoError(t, err)
	require.NoError(t, store.Tag(t.Context(), artifact, artifact.Digest.String()))

	plane := fmt.Sprintf(`apiVersion: nvke.nvidia.com/v1alpha1
kind: ManagementPlane
metadata:
  name: nvke-site
spec:
  cluster:
    nodes:
      - name: node1
        ip: 10.0.0.1
    k8sVersion: 1.32.0
    podCidr: 10.100.0.0/16
    serviceCidr: 10.200.0.0/16
  installManifestRef: oci://registry.example.com/nvke/install-manifest@%s
`, artifact.Digest)
	path := filepath.Join(t.TempDir(), "management-plane.yaml")
	require.NoError(t, os.WriteFile(path, []byte(plane), 0o600))
	var opened []string
	run := func() error {
		return runBootstrapSite(t.Context(), io.Discard, &bootstrapSiteOptions{
			siteSpec: path, dryRun: true,
			openRepository: func(repository string) (oras.ReadOnlyTarget, error) {
				opened = append(opened, repository)
				return store, nil
			},
		})
	}
	require.NoError(t, run())
	require.Equal(t, []string{"registry.example.com/nvke/install-manifest"}, opened, "a dry run reads the manifest and no bundle")

	t.Setenv("NVKECTL_BUNDLE_SIGNER_KEY", "")
	require.ErrorContains(t, run(), "a signed bundle requires the operator's Cosign public key: set NVKECTL_BUNDLE_SIGNER_KEY")
}

func TestRunBootstrapSiteDeploysTheManagementPlaneBundle(t *testing.T) {
	const managementPlaneRepository = "registry.example.com/nvke/management-plane"
	failure := errors.New("injected failure")
	for _, tc := range []struct {
		name        string
		deployErr   error
		keepCluster bool
	}{
		{name: "the bundle is deployed on the site cluster"},
		{name: "a failed deploy names the site kubeconfig", deployErr: failure},
		{name: "a failed deploy keeps the bootstrap cluster on request", deployErr: failure, keepCluster: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startFakeCWEAPI(t, true)
			seed, seedPin := pushSeedBundle(t)
			siteMembers := helmfiletest.BundleMembers("chart")
			siteMembers[0].Data += "  - name: site-only\n    namespace: site\n    chart: ./charts/postgres.tgz\n"
			managementPlane, managementPlanePin := pushBundleOf(t, siteMembers)
			registry := map[string]*memory.Store{seedBundleRepository: seed, managementPlaneRepository: managementPlane}
			tools := t.TempDir()
			syncs := filepath.Join(tools, "syncs")
			require.NoError(t, os.WriteFile(filepath.Join(tools, "cosign"), []byte("#!/bin/sh\nexit 0\n"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(tools, "helmfile"), []byte("#!/bin/sh\necho \"$*\" >> \"$SYNCS\"\n"), 0o700))
			t.Setenv("PATH", tools)
			t.Setenv("SYNCS", syncs)
			t.Setenv("NVKECTL_ENABLE_INSTALL_MANIFEST", "1")
			t.Setenv("NVKECTL_BUNDLE_SIGNER_KEY", "operator.pub")
			t.Setenv("TMPDIR", t.TempDir())

			kind := &recordingRunner{next: seedKindRunner{api: nvkedeploytest.ServeKubernetesAPI(t, func() {})}}
			kubeconfigOut := filepath.Join(t.TempDir(), "nvke-site.kubeconfig")
			var events []string
			var out bytes.Buffer
			err := runBootstrapSite(t.Context(), &out, &bootstrapSiteOptions{
				siteSpec: writeManagementPlane(t,
					bundlesInRegistry(seedBundleRepository+"@"+seedPin, managementPlaneRepository+"@"+managementPlanePin)),
				bootstrapRunner:     kind,
				cweRunner:           fakeCWERunner{},
				bootstrapKubeClient: newBootstrapSecrets(t).client,
				kubeconfigOut:       kubeconfigOut,
				lookPath:            runtimeOnPath,
				dialContext:         refuseDial,
				keepBootstrapKind:   tc.keepCluster,
				untaintControlPlane: func(context.Context, string, *slog.Logger) ([]string, error) {
					events = append(events, "untaint")
					return nil, nil
				},
				dumpSpireEntries: func(context.Context, string, string) (int, error) { return 1, nil },
				encryptionKeyOut: filepath.Join(t.TempDir(), "key.json"),
				openRepository:   func(repository string) (oras.ReadOnlyTarget, error) { return registry[repository], nil },
				deployManagementPlane: func(_ context.Context, site nvkedeploy.BundleDeployer) error {
					events = append(events, "deploy on "+site.Kubeconfig)
					require.Contains(t, site.Bundle.Components, "site-only", "the site gets the management-plane bundle")
					require.FileExists(t, site.Kubeconfig)
					require.DirExists(t, site.Bundle.Directory, "the unpacked bundle lives until the deploy returns")
					require.False(t, kind.sawArgs("delete", "cluster"), "the bootstrap cluster runs during the deploy")
					return tc.deployErr
				},
			})
			if tc.deployErr != nil {
				require.ErrorIs(t, err, failure)
				require.ErrorContains(t, err, kubeconfigOut)
				var recovery *recoveryError
				require.ErrorAs(t, err, &recovery, "an interrupted run prints the kubeconfig too")
				require.NotContains(t, out.String(), "is ready")
			} else {
				require.NoError(t, err)
				require.Contains(t, out.String(), "is ready")
			}
			// The control plane is schedulable before the stack is deployed on it.
			require.Equal(t, []string{"untaint", "deploy on " + kubeconfigOut}, events)
			synced, err := os.ReadFile(syncs)
			require.NoError(t, err)
			require.Equal(t, 1, strings.Count(string(synced), "\n"), "only the seed bundle is synced on the bootstrap cluster")
			require.FileExists(t, kubeconfigOut)
			require.Equal(t, !tc.keepCluster, kind.sawArgs("delete", "cluster"), "only the operator keeps the bootstrap cluster after the handover")
		})
	}
}
