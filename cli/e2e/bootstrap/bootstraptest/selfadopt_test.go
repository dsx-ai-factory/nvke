// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build e2e_bootstrap

package bootstraptest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	"github.com/dsx-ai-factory/nvke/cli/e2e/bootstrap/bootstraptest"
	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/sitespec"
	"github.com/dsx-ai-factory/nvke/controller/deploy/charts"
)

// EnvSelfAdoptKubeconfig names the site cluster's admin kubeconfig.
// TestE2E_SelfAdopt runs only when it is set, so the bootstrap's own
// -run '^TestE2E_' skips it.
const EnvSelfAdoptKubeconfig = "NVKECTL_E2E_SELF_ADOPT_KUBECONFIG"

// EnvSelfAdoptURL is the base URL of the site controller's REST API, ending in /api.
const EnvSelfAdoptURL = "NVKECTL_E2E_SELF_ADOPT_URL"

const (
	controllerNamespace = "nvke-controller"
	controllerRelease   = "nvke-controller"
	controlPlaneLabel   = "node-role.kubernetes.io/control-plane"
	// nodeLabel is the label on each of the provisioned suite's fake node
	// containers, the hosts the site's control plane runs on.
	nodeLabel = "nvkectl-e2e=true"
	// spireClass is the SPIRE controller manager class the site's SPIRE server
	// reconciles ClusterStaticEntries for.
	spireClass = "spire-mgmt-spire"
	// The CNI version the provisioned suite's site runs.
	cniVersion = "2.4.2"
	// adoptedAttestationMethod is how the site's own nodes attest, which the
	// adopt request has to state. They are the suite's fake hosts, built with a
	// software TPM and attested over it in stage 1, whatever method the
	// controller adopting them creates new nodes with.
	adoptedAttestationMethod = "tpm"
	pollEvery                = 10 * time.Second
)

// What nico-sim seeds for its container site, which run.sh starts as the
// site's NICo. The IDs are the simulator's own. See
// controller/hack/create-local-nico-cluster.sh, which uses the same ones.
const (
	nicoOrgID          = "novxwn552ssc"
	nicoSiteID         = "00000000-0000-0000-0000-000000000001"
	nicoVPCID          = "00000000-0000-0000-0000-000000000002"
	nicoSubnetID       = "00000000-0000-0000-0000-000000000003"
	nicoSSHKeyGroupID  = "00000000-0000-0000-0000-000000000004"
	nicoInstanceTypeID = "00000000-0000-0000-0000-000000000005"
	// workerRelease is the ClusterRelease run.sh applies from the releases
	// fixture, and workerConfigProfile a profile in the profiles fixture.
	workerRelease       = "nvke-local-dev-kindest-arm64"
	workerConfigProfile = "dev-only-empty"
)

// siteUnderTest is the site cluster the bootstrap built and the NVKE
// controller installed on it.
type siteUnderTest struct {
	t          *testing.T
	kubeconfig string
	kube       kubernetes.Interface
	inv        *sitespec.SiteSpec
	api        string
	chartDir   string
	// cpCount is how many control-plane Nodes the site has.
	cpCount int
	// clusterID is the adopted cluster's NVKE ID.
	clusterID string
}

type condition struct {
	Status string `json:"status"`
}

type nodeRecord struct {
	ID           string               `json:"id"`
	Name         string               `json:"name"`
	ControlPlane bool                 `json:"controlPlane"`
	NodePoolID   string               `json:"nodePoolID"`
	Conditions   map[string]condition `json:"conditions"`
	// SpireAttestationMethod is how this node attests, as NVKE recorded it.
	SpireAttestationMethod string `json:"spireAttestationMethod"`
}

type clusterRecord struct {
	ID                            string `json:"id"`
	Name                          string `json:"name"`
	ControlPlaneKubernetesVersion string `json:"controlPlaneKubernetesVersion"`
	EnableCPNodeRecycling         bool   `json:"enableCPNodeRecycling"`
	Network                       struct {
		PodCIDR     string `json:"podCIDR"`
		ServiceCIDR string `json:"serviceCIDR"`
	} `json:"network"`
	ControlPlaneConfig struct {
		DesiredCount          int  `json:"desiredCount"`
		AutoScaleDownDisabled bool `json:"autoScaleDownDisabled"`
		NodeRebalanceDisabled bool `json:"nodeRebalanceDisabled"`
	} `json:"controlPlaneConfig"`
	Conditions map[string]condition `json:"conditions"`
}

func (c condition) isTrue() bool { return c.Status == "True" }

// TestE2E_SelfAdopt has the NVKE controller on the provisioned site the
// bootstrap built adopt the cluster it runs on through POST
// /clusters/self-adopt, and checks what docs/adrs/20261123-adopt-own-cluster.md
// promises: the feature flag, the refusals, the records, the control-plane
// guards, a NICo worker pool from nico-sim, the records-only DELETE and
// adopting again. The lane first deletes the bootstrap cluster and installs
// the stack on the site with deploy/nvke-deploy-local.sh, so the site's
// controller is the only one managing it. Every step depends on the one before
// it, so the first failure stops the test.
func TestE2E_SelfAdopt(t *testing.T) {
	kubeconfig := os.Getenv(EnvSelfAdoptKubeconfig)
	if kubeconfig == "" {
		t.Skipf("%s is not set", EnvSelfAdoptKubeconfig)
	}
	s := newSiteUnderTest(t, kubeconfig)
	s.api = os.Getenv(EnvSelfAdoptURL)
	if s.api == "" {
		t.Fatalf("%s is not set", EnvSelfAdoptURL)
	}
	s.waitForAPI()

	s.checkFlagOff()
	s.setFlag(true)
	dnsBefore := s.dnsState()
	cpBeforeAdopt := s.controlPlaneSnapshot()
	s.adopt()
	s.checkRecords()
	s.waitProvisioned("before any adopted agent answers", 10*time.Minute)
	if got := s.dnsState(); got != dnsBefore {
		t.Fatalf("adoption changed DNS or the kube-system PSA labels:\nbefore:\n%s\nafter:\n%s", dnsBefore, got)
	}
	t.Log("PASS: kube-dns, CoreDNS, node-local-dns and the kube-system PSA labels are unchanged")
	if got := s.controlPlaneSnapshot(); got != cpBeforeAdopt {
		t.Fatalf("adoption changed the control plane:\nbefore:\n%s\nafter:\n%s", cpBeforeAdopt, got)
	}
	t.Log("PASS: adoption left kubeadm-config, the control-plane pods and the kubelets unchanged")

	s.moveSPIRE()
	cpBefore := s.controlPlaneSnapshot()
	s.checkGuards()
	s.checkWorkerPool()
	if got := s.controlPlaneSnapshot(); got != cpBefore {
		t.Fatalf("the worker pool changed the adopted control plane:\nbefore:\n%s\nafter:\n%s", cpBefore, got)
	}
	t.Log("PASS: kubeadm-config, the control-plane pods and the kubelets are unchanged")

	s.setFlag(false)
	s.expect("self-adopt with the flag off again", http.StatusBadRequest, "self-adoption is not enabled", http.MethodPost, "/clusters/self-adopt", s.adoptBody())
	s.expect("the adopted cluster is still served", http.StatusOK, "", http.MethodGet, "/clusters/"+s.clusterID, nil)
	s.checkRecordsOnlyDelete(cpBefore)
	s.setFlag(true)
	oldID := s.clusterID
	s.adopt()
	if s.clusterID == oldID {
		t.Fatalf("adopting again reused the cluster ID %s", oldID)
	}
	s.waitProvisioned("after adopting again", 10*time.Minute)
	t.Logf("PASS: adopted again under a new cluster ID %s", s.clusterID)
}

func newSiteUnderTest(t *testing.T, kubeconfig string) *siteUnderTest {
	t.Helper()
	inv, err := sitespec.Load(os.Getenv(bootstraptest.EnvSiteSpec))
	if err != nil {
		t.Fatalf("loading the site spec %s: %v", bootstraptest.EnvSiteSpec, err)
	}
	restConfig, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatalf("loading %s: %v", kubeconfig, err)
	}
	kube, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		t.Fatal(err)
	}
	chartDir := t.TempDir()
	if err := charts.Extract(charts.NVKEController, chartDir); err != nil {
		t.Fatal(err)
	}
	s := &siteUnderTest{t: t, kubeconfig: kubeconfig, kube: kube, inv: inv, chartDir: chartDir}
	s.cpCount = len(s.controlPlaneNodes())
	if s.cpCount == 0 {
		t.Fatal("the site has no control-plane Node")
	}
	return s
}

// ── HTTP ────────────────────────────────────────────────────────────────

// call sends a request to the site controller and returns the status and
// body. The controller restarts whenever the flag changes, so a GET that gets
// no answer is retried. Any other request is retried only when the controller
// refused the connection, so it never reached the controller: replaying a
// POST whose answer was lost could adopt twice.
func (s *siteUnderTest) call(method, path string, body any) (int, []byte) {
	s.t.Helper()
	var payload []byte
	switch b := body.(type) {
	case nil:
	case string:
		payload = []byte(b)
	default:
		var err error
		if payload, err = json.Marshal(b); err != nil {
			s.t.Fatal(err)
		}
	}
	var lastErr error
	for range 6 {
		req, err := http.NewRequest(method, s.api+path, bytes.NewReader(payload))
		if err != nil {
			s.t.Fatal(err)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
		if err != nil {
			if method != http.MethodGet && !errors.Is(err, syscall.ECONNREFUSED) {
				s.t.Fatalf("%s %s: %v", method, path, err)
			}
			lastErr = err
			time.Sleep(pollEvery)
			continue
		}
		out, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			s.t.Fatal(err)
		}
		return resp.StatusCode, out
	}
	s.t.Fatalf("%s %s: no answer: %v", method, path, lastErr)
	return 0, nil
}

// expect sends a request and fails the test unless the controller answers
// want with a body containing substr.
func (s *siteUnderTest) expect(name string, want int, substr, method, path string, body any) []byte {
	s.t.Helper()
	code, out := s.call(method, path, body)
	if code != want || !strings.Contains(string(out), substr) {
		s.t.Fatalf("%s: want HTTP %d containing %q, got %d: %s", name, want, substr, code, out)
	}
	s.t.Logf("PASS: %s: HTTP %d", name, code)
	return out
}

func (s *siteUnderTest) getJSON(path string, into any) {
	s.t.Helper()
	code, out := s.call(http.MethodGet, path, nil)
	if code != http.StatusOK {
		s.t.Fatalf("GET %s: HTTP %d: %s", path, code, out)
	}
	if err := json.Unmarshal(out, into); err != nil {
		s.t.Fatalf("GET %s: %v: %s", path, err, out)
	}
}

func (s *siteUnderTest) cluster() clusterRecord {
	var c clusterRecord
	s.getJSON("/clusters/"+s.clusterID, &c)
	return c
}

func (s *siteUnderTest) nodes() []nodeRecord {
	var resp struct {
		Nodes []nodeRecord `json:"nodes"`
	}
	s.getJSON("/nodes?clusterID="+s.clusterID, &resp)
	return resp.Nodes
}

func (s *siteUnderTest) waitForAPI() {
	s.t.Helper()
	s.eventually("the site controller answers at "+s.api, 5*time.Minute, func() (bool, string) {
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(s.api + "/clusters")
		if err != nil {
			return false, err.Error()
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK, resp.Status
	})
}

// eventually polls cond until it holds or timeout passes, and then fails the
// test with what cond last reported.
func (s *siteUnderTest) eventually(what string, timeout time.Duration, cond func() (bool, string)) {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		ok, detail := cond()
		if ok {
			s.t.Logf("PASS: %s", what)
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("%s: not within %s: %s", what, timeout, detail)
		}
		time.Sleep(pollEvery)
	}
}

// ── Commands ────────────────────────────────────────────────────────────

// run runs a command with stdin and returns its combined output.
func (s *siteUnderTest) run(stdin, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (s *siteUnderTest) kubectl(stdin string, args ...string) string {
	s.t.Helper()
	out, err := s.run(stdin, "kubectl", append([]string{"--kubeconfig", s.kubeconfig}, args...)...)
	if err != nil {
		s.t.Fatalf("kubectl %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// ── Steps ───────────────────────────────────────────────────────────────

func (s *siteUnderTest) adoptBody() map[string]any {
	cni := "ovn-kubernetes"
	if _, err := s.kube.CoreV1().Namespaces().Get(context.Background(), cni, metav1.GetOptions{}); err != nil {
		cni = "calico"
	}
	return map[string]any{
		"name":          s.inv.ClusterName,
		"nico":          map[string]any{"orgID": nicoOrgID, "siteID": nicoSiteID, "vpcID": nicoVPCID},
		"cniPlugin":     cni,
		"cniVersion":    cniVersion,
		"etcdEncrypted": true,
		// Required, and the suite is the case it exists for: these nodes attested
		// with a TPM, while the controller adopting them may be deployed for
		// dsxImds.
		"spireAttestationMethod": adoptedAttestationMethod,
	}
}

func withField(body map[string]any, key string, value any) map[string]any {
	out := make(map[string]any, len(body)+1)
	for k, v := range body {
		out[k] = v
	}
	out[key] = value
	return out
}

func (s *siteUnderTest) checkFlagOff() {
	s.expect("self-adopt while clusterSelfAdoptionEnabled is off", http.StatusBadRequest, "self-adoption is not enabled",
		http.MethodPost, "/clusters/self-adopt", s.adoptBody())
}

// setFlag sets clusterSelfAdoptionEnabled through the chart, as an operator
// would, and waits for the restarted controller to answer.
func (s *siteUnderTest) setFlag(on bool) {
	s.t.Helper()
	out, err := s.run("", "helm", "--kubeconfig", s.kubeconfig, "upgrade", controllerRelease, s.chartDir,
		"-n", controllerNamespace, "--reuse-values", "--set", fmt.Sprintf("clusterSelfAdoptionEnabled=%t", on),
		"--wait", "--timeout", "5m")
	if err != nil {
		s.t.Fatalf("helm upgrade clusterSelfAdoptionEnabled=%t: %v\n%s", on, err, out)
	}
	s.eventually(fmt.Sprintf("the controller runs with clusterSelfAdoptionEnabled=%t", on), 5*time.Minute, func() (bool, string) {
		pods, err := s.kube.CoreV1().Pods(controllerNamespace).List(context.Background(), metav1.ListOptions{
			LabelSelector: "app.kubernetes.io/name=nvke-controller",
		})
		if err != nil {
			return false, err.Error()
		}
		return len(pods.Items) == 1, fmt.Sprintf("%d controller pods", len(pods.Items))
	})
	s.waitForAPI()
}

func (s *siteUnderTest) adopt() {
	s.t.Helper()
	body := s.adoptBody()
	nico := body["nico"].(map[string]any)
	s.expect("a zero NICo VPC is refused", http.StatusBadRequest, "nico.siteID and nico.vpcID are required",
		http.MethodPost, "/clusters/self-adopt", withField(body, "nico", map[string]any{"siteID": nico["siteID"], "vpcID": "00000000-0000-0000-0000-000000000000"}))
	s.expect("an invalid CNI version is refused", http.StatusBadRequest, "", http.MethodPost, "/clusters/self-adopt", withField(body, "cniVersion", "v2.4"))
	s.expect("a field the request does not define is refused", http.StatusBadRequest, "", http.MethodPost, "/clusters/self-adopt",
		withField(body, "adoption", map[string]any{"nodes": []string{"x"}}))
	out := s.expect("self-adopt", http.StatusCreated, "", http.MethodPost, "/clusters/self-adopt", body)
	var c clusterRecord
	if err := json.Unmarshal(out, &c); err != nil || c.ID == "" {
		s.t.Fatalf("self-adopt returned no cluster ID: %v: %s", err, out)
	}
	s.clusterID = c.ID
	s.expect("a second adoption is refused", http.StatusBadRequest, "already adopted", http.MethodPost, "/clusters/self-adopt",
		withField(body, "name", "site-duplicate"))
}

func (s *siteUnderTest) controlPlaneNodes() []corev1.Node {
	s.t.Helper()
	nodes, err := s.kube.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{LabelSelector: controlPlaneLabel})
	if err != nil {
		s.t.Fatal(err)
	}
	return nodes.Items
}

// checkRecords compares the adopted records with the live cluster.
func (s *siteUnderTest) checkRecords() {
	s.t.Helper()
	var live, recorded []string
	for _, n := range s.controlPlaneNodes() {
		live = append(live, n.Name)
	}
	for _, n := range s.nodes() {
		if !n.ControlPlane || !n.Conditions["adopted"].isTrue() {
			s.t.Fatalf("node record %s is not an adopted control-plane node: %+v", n.Name, n)
		}
		// The adopt request said how these nodes attest, so the record has to
		// carry that and not whatever this controller creates new nodes with.
		if n.SpireAttestationMethod != adoptedAttestationMethod {
			s.t.Fatalf("adopted node %s recorded spireAttestationMethod %q, want %q",
				n.Name, n.SpireAttestationMethod, adoptedAttestationMethod)
		}
		recorded = append(recorded, n.Name)
	}
	sort.Strings(live)
	sort.Strings(recorded)
	if !slices.Equal(live, recorded) {
		s.t.Fatalf("adopted node records %v, control-plane Nodes %v", recorded, live)
	}
	s.t.Logf("PASS: one adopted control-plane record per control-plane Node: %v", recorded)

	cm, err := s.kube.CoreV1().ConfigMaps("kube-system").Get(context.Background(), "kubeadm-config", metav1.GetOptions{})
	if err != nil {
		s.t.Fatal(err)
	}
	var cc struct {
		KubernetesVersion string `json:"kubernetesVersion"`
		Networking        struct {
			PodSubnet     string `json:"podSubnet"`
			ServiceSubnet string `json:"serviceSubnet"`
		} `json:"networking"`
	}
	if err := yaml.Unmarshal([]byte(cm.Data["ClusterConfiguration"]), &cc); err != nil {
		s.t.Fatal(err)
	}
	c := s.cluster()
	if c.ControlPlaneKubernetesVersion != strings.TrimPrefix(cc.KubernetesVersion, "v") ||
		c.Network.PodCIDR != cc.Networking.PodSubnet || c.Network.ServiceCIDR != cc.Networking.ServiceSubnet {
		s.t.Fatalf("recorded version %s, pod CIDR %s, service CIDR %s; kubeadm-config has %s, %s, %s",
			c.ControlPlaneKubernetesVersion, c.Network.PodCIDR, c.Network.ServiceCIDR,
			cc.KubernetesVersion, cc.Networking.PodSubnet, cc.Networking.ServiceSubnet)
	}
	s.t.Logf("PASS: version %s and CIDRs %s, %s recorded from kubeadm-config", c.ControlPlaneKubernetesVersion, c.Network.PodCIDR, c.Network.ServiceCIDR)
	cp := c.ControlPlaneConfig
	if c.EnableCPNodeRecycling || !cp.AutoScaleDownDisabled || !cp.NodeRebalanceDisabled || cp.DesiredCount != s.cpCount {
		s.t.Fatalf("adopted settings: recycling %t, autoScaleDownDisabled %t, nodeRebalanceDisabled %t, desiredCount %d (want %d)",
			c.EnableCPNodeRecycling, cp.AutoScaleDownDisabled, cp.NodeRebalanceDisabled, cp.DesiredCount, s.cpCount)
	}
	s.t.Log("PASS: recycling off, automatic scale-down and rebalancing disabled, desiredCount is the control-plane Node count")
}

func (s *siteUnderTest) waitProvisioned(when string, timeout time.Duration) {
	s.t.Helper()
	s.eventually("the adopted cluster is provisioned "+when, timeout, func() (bool, string) {
		c := s.cluster()
		return c.Conditions["provisioned"].isTrue(), fmt.Sprintf("conditions %+v", c.Conditions)
	})
}

// dnsState is what adoption must leave alone: the cluster DNS objects and the
// kube-system Pod Security labels.
func (s *siteUnderTest) dnsState() string {
	s.t.Helper()
	ctx := context.Background()
	var lines []string
	svc, err := s.kube.CoreV1().Services("kube-system").Get(ctx, "kube-dns", metav1.GetOptions{})
	if err != nil {
		s.t.Fatal(err)
	}
	lines = append(lines, fmt.Sprintf("Service/kube-dns rv=%s selector=%v", svc.ResourceVersion, svc.Spec.Selector))
	deployments, err := s.kube.AppsV1().Deployments("kube-system").List(ctx, metav1.ListOptions{})
	if err != nil {
		s.t.Fatal(err)
	}
	for _, d := range deployments.Items {
		lines = append(lines, fmt.Sprintf("Deployment/%s generation=%d", d.Name, d.Generation))
	}
	daemonSets, err := s.kube.AppsV1().DaemonSets("kube-system").List(ctx, metav1.ListOptions{})
	if err != nil {
		s.t.Fatal(err)
	}
	for _, d := range daemonSets.Items {
		if strings.Contains(d.Name, "node-local-dns") {
			lines = append(lines, fmt.Sprintf("DaemonSet/%s generation=%d", d.Name, d.Generation))
		}
	}
	ns, err := s.kube.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
	if err != nil {
		s.t.Fatal(err)
	}
	for k, v := range ns.Labels {
		if strings.HasPrefix(k, "pod-security") {
			lines = append(lines, fmt.Sprintf("Namespace/kube-system %s=%s", k, v))
		}
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// controlPlaneSnapshot is what NVKE must never change on an adopted control
// plane: kubeadm-config, the static control-plane pods and the kubelets.
func (s *siteUnderTest) controlPlaneSnapshot() string {
	s.t.Helper()
	ctx := context.Background()
	cm, err := s.kube.CoreV1().ConfigMaps("kube-system").Get(ctx, "kubeadm-config", metav1.GetOptions{})
	if err != nil {
		s.t.Fatal(err)
	}
	lines := []string{"kubeadm-config rv=" + cm.ResourceVersion}
	pods, err := s.kube.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{LabelSelector: "tier=control-plane"})
	if err != nil {
		s.t.Fatal(err)
	}
	// Restarts are left out: leader-election loss and liveness probes restart
	// control-plane containers on their own. config.hash changes only when the
	// static-pod manifest on disk does.
	for _, p := range pods.Items {
		lines = append(lines, fmt.Sprintf("%s uid=%s config.hash=%s", p.Name, p.UID, p.Annotations["kubernetes.io/config.hash"]))
	}
	for _, n := range s.controlPlaneNodes() {
		lines = append(lines, fmt.Sprintf("%s kubelet=%s", n.Name, n.Status.NodeInfo.KubeletVersion))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// moveSPIRE registers each adopted node's nvke-agent with the site's SPIRE
// server under the node ID NVKE assigned, and points the node's SPIRE agent at
// that server with its trust bundle. The site's nodes are containers on this
// host, so the host runs it with nerdctl exec.
func (s *siteUnderTest) moveSPIRE() {
	s.t.Helper()
	var serverConf struct {
		Server struct {
			TrustDomain string `json:"trust_domain"`
		} `json:"server"`
	}
	conf := s.kubectl("", "-n", "spire-server", "get", "cm", "spire-server", "-o", `jsonpath={.data.server\.conf}`)
	if err := json.Unmarshal([]byte(conf), &serverConf); err != nil {
		s.t.Fatalf("reading the site SPIRE trust domain: %v", err)
	}
	td := serverConf.Server.TrustDomain
	port := s.kubectl("", "-n", "spire-server", "get", "svc", "spire-server-np", "-o", "jsonpath={.spec.ports[0].nodePort}")
	bundle := s.kubectl("", "-n", "spire-server", "exec", "spire-server-0", "-c", "spire-server", "--",
		"/opt/spire/bin/spire-server", "bundle", "show")
	containers := s.nodeContainers()
	for _, n := range s.nodes() {
		container, ok := containers[n.Name]
		if !ok {
			s.t.Fatalf("no node container runs node %s", n.Name)
		}
		hash := strings.TrimSpace(s.onNode(container, `f=$(mktemp); tpm2_nvread 0x01c00002 -o "$f" >/dev/null 2>&1
openssl x509 -inform der -in "$f" -pubkey -noout | openssl pkey -pubin -outform der | sha256sum | cut -d" " -f1; rm -f "$f"`))
		if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(hash) {
			s.t.Fatalf("node %s: unexpected EK hash %q", n.Name, hash)
		}
		// The managed-by label is what makes the tpm-pubhashes controller allowlist
		// the node's EK hash. It also puts the entry under the orphan sweep, which
		// keeps an entry while its node has an NVKE record.
		s.kubectl(fmt.Sprintf(`apiVersion: spire.spiffe.io/v1alpha1
kind: ClusterStaticEntry
metadata:
  name: adopted-%[1]s
  labels:
    nvke.nvidia.com/managed-by: machine-spire-entry-controller
spec:
  className: %[2]s
  spiffeID: spiffe://%[3]s/host/%[1]s
  parentID: spiffe://%[3]s/spire/agent/tpm/%[4]s
  selectors: ["unix:uid:0"]
`, n.ID, spireClass, td, hash), "apply", "-f", "-")
		s.eventually("the controller allowlists node "+n.Name+"'s EK hash", 2*time.Minute, func() (bool, string) {
			out, err := s.run("", "kubectl", "--kubeconfig", s.kubeconfig, "-n", "spire-server", "get", "cm", "tpm-pubhashes", "-o", "jsonpath={.data}")
			return err == nil && strings.Contains(out, hash), out
		})
		// trust_bundle_path names bootstrap-ca.crt, and data_dir is /run/spire-agent.
		s.onNode(container, fmt.Sprintf(`cat > /etc/spire-agent/bootstrap-ca.crt <<'BUNDLE'
%[1]s
BUNDLE
sed -i -E 's|^([[:space:]]*server_address[[:space:]]*=).*|\1 "%[2]s"|; s|^([[:space:]]*server_port[[:space:]]*=).*|\1 "%[3]s"|; s|^([[:space:]]*trust_domain[[:space:]]*=).*|\1 "%[4]s"|' /etc/spire-agent/agent.conf
rm -f /run/spire-agent/agent-data.json
systemctl restart spire-agent
for i in $(seq 90); do spire-agent api fetch x509 2>/dev/null | grep -q 'spiffe://%[4]s/host/%[5]s' && break; sleep 2; done
spire-agent api fetch x509 | grep -q 'spiffe://%[4]s/host/%[5]s'
systemctl restart nvke-agent`, strings.TrimSpace(bundle), s.inv.Cluster.ControlPlaneEndpoint(), port, td, n.ID))
		s.t.Logf("moved node %s's SPIRE agent to the site and registered host/%s", n.Name, n.ID)
	}
	s.eventually("every adopted node's agent is ready", 10*time.Minute, func() (bool, string) {
		var notReady []string
		for _, n := range s.nodes() {
			if !n.Conditions["nodeAgentReady"].isTrue() {
				notReady = append(notReady, n.Name)
			}
		}
		return len(notReady) == 0, fmt.Sprintf("not ready: %v", notReady)
	})
	s.eventually("the site's kubeconfig Secret is published", 5*time.Minute, func() (bool, string) {
		out, err := s.run("", "kubectl", "--kubeconfig", s.kubeconfig, "get", "secret", "-A",
			"--field-selector", "metadata.name="+s.inv.ClusterName+"-kubeconfig", "-o", "name")
		return err == nil && strings.TrimSpace(out) != "", out
	})
	if !strings.Contains(s.kubectl("", "get", "clusters.cluster.x-k8s.io", "-A", "-o", "name"), "/"+s.inv.ClusterName) {
		s.t.Fatalf("no Cluster API Cluster %s", s.inv.ClusterName)
	}
	s.t.Logf("PASS: the Cluster API Cluster %s is scaffolded", s.inv.ClusterName)
}

// nodeContainers maps each control-plane Node's name to the fake node
// container it runs in, matched by the Node's InternalIP: the Node is named by
// the controller, not after the container's hostname.
func (s *siteUnderTest) nodeContainers() map[string]string {
	s.t.Helper()
	byIP := map[string]string{}
	for _, n := range s.controlPlaneNodes() {
		for _, a := range n.Status.Addresses {
			if a.Type == corev1.NodeInternalIP {
				byIP[a.Address] = n.Name
			}
		}
	}
	out, err := s.run("", "nerdctl", "ps", "-q", "--filter", "label="+nodeLabel)
	if err != nil {
		s.t.Fatalf("listing the node containers: %v\n%s", err, out)
	}
	m := map[string]string{}
	for _, c := range strings.Fields(out) {
		ips, err := s.run("", "nerdctl", "exec", c, "hostname", "-I")
		if err != nil {
			continue
		}
		for _, ip := range strings.Fields(ips) {
			if name, ok := byIP[ip]; ok {
				m[name] = c
			}
		}
	}
	return m
}

func (s *siteUnderTest) onNode(container, script string) string {
	s.t.Helper()
	out, err := s.run("", "nerdctl", "exec", container, "sh", "-ec", script)
	if err != nil {
		s.t.Fatalf("on node container %s: %v\n%s", container, err, out)
	}
	return out
}

// checkGuards checks the API refuses every control-plane change on the
// adopted cluster and accepts a PATCH that keeps the adopted settings.
func (s *siteUnderTest) checkGuards() {
	s.t.Helper()
	path := "/clusters/" + s.clusterID
	cur := s.cluster().ControlPlaneKubernetesVersion
	var major, minor int
	if _, err := fmt.Sscanf(cur, "%d.%d", &major, &minor); err != nil {
		s.t.Fatalf("parsing the recorded version %q: %v", cur, err)
	}
	next := fmt.Sprintf("%d.%d.0", major, minor+1)
	for _, c := range []struct {
		name   string
		body   string
		want   int
		substr string
	}{
		{"a Kubernetes upgrade is refused", `{"controlPlaneKubernetesVersion":"` + next + `"}`, http.StatusBadRequest, "controlPlaneKubernetesVersion"},
		{"a same-version PATCH is refused", `{"controlPlaneKubernetesVersion":"` + cur + `"}`, http.StatusBadRequest, "controlPlaneKubernetesVersion"},
		{"a desiredCount change is refused", fmt.Sprintf(`{"controlPlaneConfig":{"desiredCount":%d}}`, s.cpCount+2), http.StatusBadRequest, "desiredCount"},
		{"turning recycling on is refused", `{"enableCPNodeRecycling":true}`, http.StatusBadRequest, "enableCPNodeRecycling"},
		{
			"turning scale-down and rebalancing on is refused", `{"controlPlaneConfig":{"autoScaleDownDisabled":false,"nodeRebalanceDisabled":false}}`,
			http.StatusBadRequest, "nodeRebalanceDisabled",
		},
		{
			"controlPlaneConfig.nico is refused", mustJSON(s.t, map[string]any{"controlPlaneConfig": map[string]any{"nico": map[string]any{"subnetIDs": []string{nicoSubnetID}}}}),
			http.StatusBadRequest, "controlPlaneConfig.nico",
		},
		{"turning OIDC on is refused", `{"enableOidc":true}`, http.StatusBadRequest, "enableOidc"},
		// The adoption recorded etcdEncrypted true, so asking for encryption again changes nothing.
		{"enableEtcdEncryption on a cluster adopted as encrypted is accepted as a no-op", `{"enableEtcdEncryption":true}`, http.StatusOK, ""},
		{"keeping rebalancing off is accepted", `{"controlPlaneConfig":{"nodeRebalanceDisabled":true}}`, http.StatusOK, ""},
		{"an unchanged desiredCount is accepted", fmt.Sprintf(`{"controlPlaneConfig":{"desiredCount":%d}}`, s.cpCount), http.StatusOK, ""},
	} {
		s.expect(c.name, c.want, c.substr, http.MethodPatch, path, c.body)
	}
	s.expect("DELETE of an adopted node is refused", http.StatusConflict, "adopted control plane", http.MethodDelete, "/nodes/"+s.nodes()[0].ID, nil)
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// workersReady reports whether the pool has want joined, Ready workers and the
// cluster has want worker Nodes.
func (s *siteUnderTest) workersReady(pool string, want int) (bool, string) {
	var joined int
	for _, n := range s.nodes() {
		if n.NodePoolID == pool && n.Conditions["joined"].isTrue() && n.Conditions["kubernetesReady"].isTrue() {
			joined++
		}
	}
	nodes, err := s.kube.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{LabelSelector: "!" + controlPlaneLabel})
	if err != nil {
		return false, err.Error()
	}
	var ready int
	for _, n := range nodes.Items {
		for _, c := range n.Status.Conditions {
			if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
				ready++
			}
		}
	}
	return joined == want && ready == want && len(nodes.Items) == want,
		fmt.Sprintf("%d joined records, %d of %d worker Nodes Ready, want %d", joined, ready, len(nodes.Items), want)
}

// checkWorkerPool creates a NICo worker pool on the adopted cluster, scales it
// up and down, and deletes it.
func (s *siteUnderTest) checkWorkerPool() {
	s.t.Helper()
	// The worker pool takes its release from a NodePoolRelease. The lane
	// applies only the ClusterRelease.
	var release map[string]any
	if err := json.Unmarshal([]byte(s.kubectl("", "get", "clusterreleases.internal.nvke.nvidia.com", workerRelease, "-o", "json")), &release); err != nil {
		s.t.Fatal(err)
	}
	spec, _ := release["spec"].(map[string]any)
	s.kubectl(mustJSON(s.t, map[string]any{
		"apiVersion": release["apiVersion"], "kind": "NodePoolRelease",
		"metadata": map[string]any{"name": workerRelease},
		"spec":     map[string]any{"lifecycle": spec["lifecycle"], "machineImageRef": spec["machineImageRef"], "machineInit": spec["machineInit"]},
	}), "apply", "-f", "-")
	out := s.expect("create a NICo worker pool", http.StatusCreated, "", http.MethodPost, "/nodePools", map[string]any{
		"clusterID": s.clusterID, "name": "workers", "nodeNamePrefix": "wk", "desiredNodeCount": 1, "systemReservedMemory": "1Gi",
		"nico": map[string]any{
			"instanceTypeID": nicoInstanceTypeID, "subnetIDs": []string{nicoSubnetID}, "sshKeyGroupIDs": []string{nicoSSHKeyGroupID},
			"release": workerRelease, "configProfile": workerConfigProfile, "diskSelectionStrategy": "smallest",
		},
	})
	var pool struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(out, &pool); err != nil || pool.ID == "" {
		s.t.Fatalf("the node pool has no ID: %v: %s", err, out)
	}
	poolPath := "/nodePools/" + pool.ID
	s.eventually("1 worker joined and Ready", 25*time.Minute, func() (bool, string) { return s.workersReady(pool.ID, 1) })

	s.expect("DELETE of the adopted cluster is refused while it has a node pool", http.StatusConflict, "node pools",
		http.MethodDelete, "/clusters/"+s.clusterID, nil)
	if s.cluster().Conditions["deleting"].isTrue() {
		s.t.Fatal("the refused DELETE marked the cluster deleting")
	}

	s.expect("scale the pool to 2", http.StatusOK, "", http.MethodPatch, poolPath, `{"desiredNodeCount":2}`)
	s.eventually("2 workers joined and Ready", 25*time.Minute, func() (bool, string) { return s.workersReady(pool.ID, 2) })
	s.expect("scale the pool to 1", http.StatusOK, "", http.MethodPatch, poolPath, `{"desiredNodeCount":1}`)
	// NVKE never tears down a running worker to meet a lower count, so remove one.
	var worker string
	for _, n := range s.nodes() {
		if n.NodePoolID == pool.ID {
			worker = n.ID
		}
	}
	s.expect("DELETE one worker", http.StatusAccepted, "", http.MethodDelete, "/nodes/"+worker, nil)
	s.eventually("scaled down to 1 worker", 15*time.Minute, func() (bool, string) { return s.workersReady(pool.ID, 1) })

	code, body := s.call(http.MethodDelete, poolPath, nil)
	if code/100 != 2 {
		s.t.Fatalf("DELETE the pool: HTTP %d: %s", code, body)
	}
	s.eventually("the pool is torn down and its record gone", 15*time.Minute, func() (bool, string) {
		ok, detail := s.workersReady(pool.ID, 0)
		code, _ := s.call(http.MethodGet, poolPath, nil)
		return ok && code == http.StatusNotFound, fmt.Sprintf("%s, GET pool HTTP %d", detail, code)
	})
}

// checkRecordsOnlyDelete deletes the adopted cluster and checks only NVKE's
// records went, and the cluster kept running untouched.
func (s *siteUnderTest) checkRecordsOnlyDelete(cpBefore string) {
	s.t.Helper()
	name := s.inv.ClusterName
	if !strings.Contains(s.kubectl("", "get", "nicoclusters", "-A", "-o", "name"), "/"+name) {
		s.t.Fatalf("no NicoCluster %s before the DELETE", name)
	}
	s.expect("DELETE of the adopted cluster with no node pools", http.StatusAccepted, "", http.MethodDelete, "/clusters/"+s.clusterID, nil)
	s.eventually("the cluster record is gone", 15*time.Minute, func() (bool, string) {
		code, body := s.call(http.MethodGet, "/clusters/"+s.clusterID, nil)
		return code == http.StatusNotFound, fmt.Sprintf("HTTP %d: %s", code, body)
	})
	if n := s.nodes(); len(n) != 0 {
		s.t.Fatalf("node records left for the deleted cluster: %+v", n)
	}
	// The garbage collector removes the kubeconfig Secret after its owning Cluster
	// is gone, so it can outlive the record by a moment.
	s.eventually("the Cluster API Cluster, the NicoCluster and the kubeconfig Secret are gone", 3*time.Minute, func() (bool, string) {
		for _, kind := range []string{"clusters.cluster.x-k8s.io", "nicoclusters"} {
			if strings.Contains(s.kubectl("", "get", kind, "-A", "-o", "name"), "/"+name) {
				return false, kind + " " + name + " still exists"
			}
		}
		out := strings.TrimSpace(s.kubectl("", "get", "secret", "-A", "--field-selector", "metadata.name="+name+"-kubeconfig", "-o", "name"))
		return out == "", "the published kubeconfig Secret is still there: " + out
	})
	s.t.Log("PASS: the DELETE removed the records, the Cluster API Cluster, the NicoCluster and the published kubeconfig Secret")
	if got := s.controlPlaneSnapshot(); got != cpBefore {
		s.t.Fatalf("the DELETE changed the control plane:\nbefore:\n%s\nafter:\n%s", cpBefore, got)
	}
	var notReady []string
	for _, n := range s.controlPlaneNodes() {
		ready := slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
			return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
		})
		if !ready {
			notReady = append(notReady, n.Name)
		}
	}
	if len(notReady) > 0 {
		s.t.Fatal(errors.New("control-plane Nodes not Ready after the DELETE: " + strings.Join(notReady, ", ")))
	}
	s.t.Log("PASS: after the DELETE the control plane is unchanged and every control-plane Node is Ready")
	s.expect("the controller still serves the API", http.StatusOK, "", http.MethodGet, "/clusters", nil)
}
