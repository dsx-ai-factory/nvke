// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"crypto/sha512"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/controller"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/kube"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/nvke"
)

// The OpenBao the openbao Tilt provider runs (controller/hack/openbao). The
// suite reaches it by exec into its pod, which works whether or not the server
// is sealed (a sealed server fails its readiness probe, so a port-forward to a
// ready pod would not), and lets the bao CLI there use the dev root token from
// the container's environment: the token, which Tilt generates into the Secret
// spire-server/openbao-root-token, never reaches the test process.
const (
	openBaoNamespace   = "spire-server"
	openBaoPodSelector = "app.kubernetes.io/name=openbao"
	openBaoContainer   = "openbao"
	// The dev server's plain-HTTP listener, on the pod's loopback only.
	openBaoLoopbackAddr = "http://127.0.0.1:8202"
)

// externalPKICA is one of the three CAs an external-PKI cluster's first
// control-plane node has the root sign: the kubeadm trust file that holds it,
// and the suffix of its common name, which is the cluster's ID then the suffix.
type externalPKICA struct {
	path   string
	suffix string
}

var externalPKICAs = []externalPKICA{
	{path: "/etc/kubernetes/pki/ca.crt", suffix: "kubernetes-ca"},
	{path: "/etc/kubernetes/pki/etcd/ca.crt", suffix: "etcd-ca"},
	{path: "/etc/kubernetes/pki/front-proxy-ca.crt", suffix: "front-proxy-ca"},
}

// externalPKISettings is the pki section of nvke-controller-config the specs need.
type externalPKISettings struct {
	vaultNamespace string
	jwtAuthMount   string
	pkiMount       string
	rootIssuerID   string
	rootCertSHA384 string
}

// readExternalPKISettings reads the controller's pki settings, and fails when pki is off: every external-PKI spec
// needs the openbao Tilt provider, which turns it on.
func readExternalPKISettings(ctx context.Context, c client.Client) (externalPKISettings, error) {
	var cm corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: controller.Namespace(), Name: nvke.ControllerConfigMap}, &cm); err != nil {
		return externalPKISettings{}, fmt.Errorf("getting ConfigMap %s/%s: %w", controller.Namespace(), nvke.ControllerConfigMap, err)
	}
	enabled, err := nvke.ControllerSetting(cm.Data, "pki.enabled")
	if err != nil {
		return externalPKISettings{}, err
	}
	if enabled != true {
		return externalPKISettings{}, fmt.Errorf("pki.enabled is %v in %s; the external-pki specs need the openbao Tilt provider, which turns it on",
			enabled, nvke.ControllerConfigMap)
	}
	var s externalPKISettings
	for key, dst := range map[string]*string{
		"pki.vault.namespace":    &s.vaultNamespace,
		"pki.vault.jwtAuthMount": &s.jwtAuthMount,
		"pki.vault.pkiMount":     &s.pkiMount,
		"pki.rootIssuerID":       &s.rootIssuerID,
		"pki.rootCertSHA384":     &s.rootCertSHA384,
	} {
		value, err := nvke.ControllerSetting(cm.Data, key)
		if err != nil {
			return externalPKISettings{}, err
		}
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return externalPKISettings{}, fmt.Errorf("%s in %s is %v, not a non-empty string", key, nvke.ControllerConfigMap, value)
		}
		*dst = strings.TrimSpace(text)
	}
	return s, nil
}

// openBao drives the openbao provider's server through its pod.
type openBao struct {
	restConfig *rest.Config
	clientset  kubernetes.Interface
	settings   externalPKISettings
}

func newOpenBao(ctx context.Context, test *tenantTest) (*openBao, error) {
	restConfig, err := kube.RESTConfig(test.mgmt.Kubeconfig, test.mgmt.Context)
	if err != nil {
		return nil, fmt.Errorf("reading kubeconfig: %w", err)
	}
	settings, err := readExternalPKISettings(ctx, test.k8sClient)
	if err != nil {
		return nil, err
	}
	return &openBao{restConfig: restConfig, clientset: test.k8sClientset, settings: settings}, nil
}

// pod returns the running OpenBao pod, ready or not.
func (b *openBao) pod(ctx context.Context) (*corev1.Pod, error) {
	pods, err := b.clientset.CoreV1().Pods(openBaoNamespace).List(ctx, metav1.ListOptions{LabelSelector: openBaoPodSelector})
	if err != nil {
		return nil, fmt.Errorf("listing OpenBao pods in %s: %w", openBaoNamespace, err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning {
			return pod, nil
		}
	}
	return nil, fmt.Errorf("no running OpenBao pod matches %s in %s; enable the openbao Tilt provider", openBaoPodSelector, openBaoNamespace)
}

// run runs script with sh in the OpenBao container, with the bao CLI pointed at the loopback listener, the dev root
// token and the controller's Vault namespace, and with args as $1, $2, and so on. stdin may be nil.
func (b *openBao) run(ctx context.Context, stdin io.Reader, script string, args ...string) (string, error) {
	pod, err := b.pod(ctx)
	if err != nil {
		return "", err
	}
	prelude := `export BAO_ADDR="$1" BAO_TOKEN="${BAO_DEV_ROOT_TOKEN_ID:?}" BAO_NAMESPACE="$2"; shift 2` + "\n"
	command := append([]string{"sh", "-c", prelude + script, "sh", openBaoLoopbackAddr, b.settings.vaultNamespace}, args...)
	request := b.clientset.CoreV1().RESTClient().Post().
		Namespace(pod.Namespace).
		Resource("pods").
		Name(pod.Name).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: openBaoContainer,
			Command:   command,
			Stdin:     stdin != nil,
			Stdout:    true,
			Stderr:    true,
		}, clientgoscheme.ParameterCodec)
	executor, err := remotecommand.NewSPDYExecutor(b.restConfig, http.MethodPost, request.URL())
	if err != nil {
		return "", fmt.Errorf("building the OpenBao pod executor: %w", err)
	}
	var stdout, stderr bytes.Buffer
	if err := executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: &stdout, Stderr: &stderr}); err != nil {
		return "", fmt.Errorf("running bao in %s/%s: %w: %s", pod.Namespace, pod.Name, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// rootCertificate returns the root issuer the controller's configuration pins, by its ID, and checks it is the
// certificate the pinned SHA-384 names.
func (b *openBao) rootCertificate(ctx context.Context) (*x509.Certificate, error) {
	out, err := b.run(ctx, nil, `bao read -format=json "$1/issuer/$2"`, b.settings.pkiMount, b.settings.rootIssuerID)
	if err != nil {
		return nil, fmt.Errorf("reading the root issuer %s: %w", b.settings.rootIssuerID, err)
	}
	var issuer struct {
		Data struct {
			Certificate string `json:"certificate"`
		} `json:"data"`
	}
	if err = json.Unmarshal([]byte(out), &issuer); err != nil {
		return nil, fmt.Errorf("decoding the root issuer %s: %w", b.settings.rootIssuerID, err)
	}
	certs, err := parsePEMCertificates([]byte(issuer.Data.Certificate))
	if err != nil {
		return nil, fmt.Errorf("parsing the root issuer %s: %w", b.settings.rootIssuerID, err)
	}
	if len(certs) != 1 {
		return nil, fmt.Errorf("the root issuer %s holds %d certificates, want 1", b.settings.rootIssuerID, len(certs))
	}
	if got := sha384Hex(certs[0].Raw); !strings.EqualFold(got, b.settings.rootCertSHA384) {
		return nil, fmt.Errorf("the root issuer %s has SHA-384 %s, and pki.rootCertSHA384 pins %s", b.settings.rootIssuerID, got, b.settings.rootCertSHA384)
	}
	return certs[0], nil
}

// list returns the keys a bao list command prints as JSON; a path with no keys is an empty list, not an error.
func (b *openBao) list(ctx context.Context, what, command string, args ...string) ([]string, error) {
	script := `err="$(mktemp)" || exit 1
trap 'rm -f "$err"' EXIT
if out="$(` + command + ` 2>"$err")"; then printf '%s' "$out"; exit 0; fi
if grep -q 'No value found' "$err"; then printf '[]'; exit 0; fi
cat "$err" >&2
exit 1`
	out, err := b.run(ctx, nil, script, args...)
	if err != nil {
		return nil, fmt.Errorf("listing %s: %w", what, err)
	}
	var keys []string
	if err := json.Unmarshal([]byte(out), &keys); err != nil {
		return nil, fmt.Errorf("decoding the list of %s: %w", what, err)
	}
	return keys, nil
}

// clusterAccess reports whether the cluster's login role and its ACL policy exist.
func (b *openBao) clusterAccess(ctx context.Context, clusterID string) (bool, bool, error) {
	name := externalPKIVaultName(clusterID)
	roles, err := b.list(ctx, "JWT login roles", `bao list -format=json "auth/$1/role"`, b.settings.jwtAuthMount)
	if err != nil {
		return false, false, err
	}
	policies, err := b.list(ctx, "ACL policies", `bao policy list -format=json`)
	if err != nil {
		return false, false, err
	}
	return slices.Contains(roles, name), slices.Contains(policies, name), nil
}

// sealed reports whether the server is sealed. bao status exits 2 when it is. Seal status, seal and unseal are
// root-namespace operations, so these three clear BAO_NAMESPACE.
func (b *openBao) sealed(ctx context.Context) (bool, error) {
	out, err := b.run(ctx, nil, `unset BAO_NAMESPACE; bao status -format=json || [ "$?" -eq 2 ]`)
	if err != nil {
		return false, err
	}
	var status struct {
		Sealed bool `json:"sealed"`
	}
	if err := json.Unmarshal([]byte(out), &status); err != nil {
		return false, fmt.Errorf("decoding bao status: %w", err)
	}
	return status.Sealed, nil
}

func (b *openBao) seal(ctx context.Context) error {
	if _, err := b.run(ctx, nil, `unset BAO_NAMESPACE; bao operator seal >/dev/null`); err != nil {
		return fmt.Errorf("sealing OpenBao: %w", err)
	}
	return nil
}

// unseal unseals the server with the key the dev server printed when it started. The key travels on stdin, so it is
// not in the exec request's URL; it is briefly in bao's arguments inside the container, which matters little because
// the same key is in the server's log.
func (b *openBao) unseal(ctx context.Context) error {
	pod, err := b.pod(ctx)
	if err != nil {
		return err
	}
	logs, err := b.clientset.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: openBaoContainer}).DoRaw(ctx)
	if err != nil {
		return fmt.Errorf("reading the OpenBao log for its unseal key: %w", err)
	}
	key, err := devUnsealKey(logs)
	if err != nil {
		return err
	}
	if _, err := b.run(ctx, strings.NewReader(key+"\n"), `unset BAO_NAMESPACE; IFS= read -r key && bao operator unseal "$key" >/dev/null`); err != nil {
		return fmt.Errorf("unsealing OpenBao: %w", err)
	}
	return nil
}

var devUnsealKeyPattern = regexp.MustCompile(`(?m)^\s*Unseal Key:\s*(\S+)\s*$`)

// devUnsealKey finds the unseal key in a dev server's log.
func devUnsealKey(logs []byte) (string, error) {
	match := devUnsealKeyPattern.FindSubmatch(logs)
	if match == nil {
		return "", errors.New("the OpenBao log prints no unseal key; is it a dev-mode server?")
	}
	return string(match[1]), nil
}

// externalPKIVaultName is the name of a cluster's Vault login role and of the ACL policy it grants.
func externalPKIVaultName(clusterID string) string {
	return "nvke-cluster-" + clusterID
}

func sha384Hex(der []byte) string {
	sum := sha512.Sum384(der)
	return hex.EncodeToString(sum[:])
}

// parsePEMCertificates returns every certificate in data, which must hold nothing but CERTIFICATE blocks.
func parsePEMCertificates(data []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	remaining := data
	for {
		// pem.Decode skips anything before a block, so check that the next non-space bytes start one.
		remaining = bytes.TrimSpace(remaining)
		if len(remaining) == 0 {
			break
		}
		if !bytes.HasPrefix(remaining, []byte("-----BEGIN ")) {
			return nil, errors.New("found data that is not PEM")
		}
		// pem.Decode also skips a malformed block to reach a later good one, so the block it returns must be the only
		// BEGIN line it consumed.
		block, after := pem.Decode(remaining)
		if block == nil || bytes.Count(remaining[:len(remaining)-len(after)], []byte("-----BEGIN ")) != 1 {
			return nil, errors.New("found data that is not PEM")
		}
		remaining = after
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("found a %s PEM block where only certificates belong", block.Type)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parsing certificate %d: %w", len(certs)+1, err)
		}
		certs = append(certs, cert)
	}
	return certs, nil
}

// checkClusterCA checks that cert is the cluster CA named clusterID-suffix that root signed directly: a CA that can
// sign leaves but no other CA, and not root itself or any other self-signed certificate.
func checkClusterCA(cert, root *x509.Certificate, clusterID, suffix string) error {
	if want := clusterID + "-" + suffix; cert.Subject.CommonName != want {
		return fmt.Errorf("common name is %q, want %q", cert.Subject.CommonName, want)
	}
	if bytes.Equal(cert.Raw, root.Raw) {
		return errors.New("is the root itself")
	}
	if !cert.BasicConstraintsValid || !cert.IsCA {
		return errors.New("is not a CA")
	}
	if cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return errors.New("has no certificate-signing key usage")
	}
	if cert.CheckSignatureFrom(cert) == nil {
		return errors.New("is self-signed")
	}
	if cert.MaxPathLen != 0 || !cert.MaxPathLenZero {
		return fmt.Errorf("allows a path length of %d below it, want 0", cert.MaxPathLen)
	}
	if !bytes.Equal(cert.RawIssuer, root.RawSubject) {
		return fmt.Errorf("is issued by %q, not the root %q", cert.Issuer, root.Subject)
	}
	if err := cert.CheckSignatureFrom(root); err != nil {
		return fmt.Errorf("is not signed by the root: %w", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return fmt.Errorf("does not chain to the root: %w", err)
	}
	return nil
}

// checkTrustFile checks a kubeadm trust file holds the cluster CA and nothing else, and returns it.
func checkTrustFile(data []byte, root *x509.Certificate, clusterID string, ca externalPKICA) (*x509.Certificate, error) {
	certs, err := parsePEMCertificates(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ca.path, err)
	}
	if len(certs) != 1 {
		return nil, fmt.Errorf("%s holds %d certificates, want only the cluster's %s", ca.path, len(certs), ca.suffix)
	}
	if err := checkClusterCA(certs[0], root, clusterID, ca.suffix); err != nil {
		return nil, fmt.Errorf("%s %w", ca.path, err)
	}
	return certs[0], nil
}

// capdNodeFile reads path on a CAPD node, through the Docker container that is the node. A path that does not
// exist there is an error that wraps fs.ErrNotExist.
func capdNodeFile(ctx context.Context, nodeName, path string) ([]byte, error) {
	container, err := nodeContainerName(ctx, nodeName)
	if err != nil {
		return nil, err
	}
	command := exec.CommandContext(ctx, "docker", "exec", container, "sh", "-c", `if [ -e "$1" ]; then exec cat "$1"; fi; exit 3`, "sh", path)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 3 {
			return nil, fmt.Errorf("%s on %s: %w", path, nodeName, fs.ErrNotExist)
		}
		return nil, commandError(command, err, stderr.Bytes())
	}
	return stdout.Bytes(), nil
}

// checkNodeCAs checks every trust file on one control-plane node and returns its certificates by path.
func checkNodeCAs(ctx context.Context, nodeName string, root *x509.Certificate, clusterID string) (map[string]*x509.Certificate, error) {
	found := make(map[string]*x509.Certificate, len(externalPKICAs))
	for _, ca := range externalPKICAs {
		data, err := capdNodeFile(ctx, nodeName, ca.path)
		if err != nil {
			return nil, err
		}
		cert, err := checkTrustFile(data, root, clusterID, ca)
		if err != nil {
			return nil, fmt.Errorf("on %s: %w", nodeName, err)
		}
		found[ca.path] = cert
	}
	return found, nil
}

// checkControlPlaneCAs checks the trust files on every control-plane node, and that every node holds the same CAs:
// a joining node takes the first node's through kubeadm's upload-certs rather than having its own signed.
func checkControlPlaneCAs(ctx context.Context, test *tenantTest, root *x509.Certificate) error {
	nodes, err := test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true)
	if err != nil {
		return err
	}
	if len(nodes) == 0 {
		return fmt.Errorf("cluster %s lists no control-plane nodes", test.cluster.ID)
	}
	if cfg := test.spec.ControlPlane.Config; cfg != nil && len(nodes) != cfg.DesiredCount {
		return fmt.Errorf("cluster %s lists %d control-plane nodes, want %d", test.cluster.ID, len(nodes), cfg.DesiredCount)
	}
	clusterID := test.cluster.ID.String()
	var first map[string]*x509.Certificate
	var firstNode string
	for _, node := range nodes {
		certs, err := checkNodeCAs(ctx, node.Name, root, clusterID)
		if err != nil {
			return err
		}
		if first == nil {
			first, firstNode = certs, node.Name
			continue
		}
		for path, cert := range certs {
			if !bytes.Equal(cert.Raw, first[path].Raw) {
				return fmt.Errorf("%s on %s is not the CA %s holds (serial %s, want %s)", path, node.Name, firstNode, cert.SerialNumber, first[path].SerialNumber)
			}
		}
	}
	return nil
}

var opensslVerifyCodePattern = regexp.MustCompile(`(?m)^\s*Verify return code:\s*(\d+)`)

// opensslVerifyCode returns the code in the "Verify return code: N (...)" line openssl s_client prints.
func opensslVerifyCode(output string) (int, error) {
	match := opensslVerifyCodePattern.FindStringSubmatch(output)
	if match == nil {
		return 0, errors.New("openssl s_client printed no verify return code")
	}
	return strconv.Atoi(match[1])
}

// opensslVerify runs openssl s_client in the CAPD node container, connecting to address and trusting only caFile, a
// path on that node. It returns the verify code, or -1 when the output has none, and an error when openssl could not
// run or exited nonzero, which it does when the handshake failed even if it printed a code.
func opensslVerify(ctx context.Context, container, address, caFile string, partialChain bool) (int, string, error) {
	args := []string{"exec", "-i", container, "openssl", "s_client", "-connect", address, "-CAfile", caFile}
	if partialChain {
		args = append(args, "-partial_chain")
	}
	command := exec.CommandContext(ctx, "docker", args...)
	command.Stdin = strings.NewReader("")
	output, err := command.CombinedOutput()
	if err != nil {
		err = commandError(command, err, output)
	}
	code, parseErr := opensslVerifyCode(string(output))
	if parseErr != nil {
		if err == nil {
			err = fmt.Errorf("%w: %s", parseErr, strings.TrimSpace(string(output)))
		}
		return -1, string(output), err
	}
	return code, string(output), err
}

// hostPort is the host:port of a Kubernetes API URL.
func hostPort(server string) (string, error) {
	u, err := url.Parse(server)
	if err != nil {
		return "", fmt.Errorf("parsing API server URL %q: %w", server, err)
	}
	if u.Port() != "" {
		return u.Host, nil
	}
	return net.JoinHostPort(u.Hostname(), "443"), nil
}

// The OpenSSL codes for a chain that stops at a CA that is trusted but not self-signed: 2 when the CA came from the
// trust store, 20 when it did not.
const (
	opensslUnableToGetIssuerCert        = 2
	opensslUnableToGetIssuerCertLocally = 20
)

func validateExternalPKIPostCreate(test *tenantTest) {
	var (
		bao  *openBao
		root *x509.Certificate
	)

	It("reports the cluster's certificate authorities as signed by Vault", func(ctx context.Context) {
		cluster, err := test.nvke.GetCluster(ctx, test.cluster.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(cluster.CertificateAuthorities).NotTo(BeNil(), "the cluster should report certificateAuthorities")
		Expect(cluster.CertificateAuthorities.Signer).To(Equal(api.CertificateAuthoritySignerVault))
	}, Label("external-pki"), NodeTimeout(2*time.Minute))

	It("reads the root the controller pins from OpenBao", func(ctx context.Context) {
		bao = expectSucceed(newOpenBao(ctx, test))
		root = expectSucceed(bao.rootCertificate(ctx))
		test.log.Info("OpenBao root", "subject", root.Subject.String(), "sha384", sha384Hex(root.Raw))
	}, Label("external-pki"), NodeTimeout(2*time.Minute))

	It("gives every control-plane node the cluster's intermediates and only them", func(ctx context.Context) {
		if root == nil {
			Skip("the OpenBao root could not be read")
		}
		Expect(checkControlPlaneCAs(ctx, test, root)).To(Succeed())
	}, Label("external-pki"), NodeTimeout(5*time.Minute))

	It("keeps the root out of the published kubeconfig", func(ctx context.Context) {
		if root == nil {
			Skip("the OpenBao root could not be read")
		}
		raw := expectSucceed(test.tenantClients.PublishedKubeconfig(ctx, test.cluster.Name))
		kubeconfig := expectSucceed(clientcmd.Load(raw))
		bundles := 0
		for name, cluster := range kubeconfig.Clusters {
			if len(cluster.CertificateAuthorityData) == 0 {
				continue
			}
			certs, err := parsePEMCertificates(cluster.CertificateAuthorityData)
			Expect(err).NotTo(HaveOccurred(), "kubeconfig cluster %s", name)
			Expect(certs).NotTo(BeEmpty(), "kubeconfig cluster %s has certificate-authority-data without a certificate", name)
			bundles++
			for _, cert := range certs {
				Expect(cert.Raw).NotTo(Equal(root.Raw), "kubeconfig cluster %s trusts the root itself", name)
			}
		}
		Expect(bundles).To(BeNumerically(">", 0), "the published kubeconfig carries no certificate-authority-data")
	}, Label("external-pki"), NodeTimeout(2*time.Minute))

	// The trust file holds only the cluster's intermediate, which is not
	// self-signed. Go, which every NVKE component and kubectl use, treats any
	// certificate in its root pool as a trust anchor. OpenSSL does not: without
	// -partial_chain it insists on reaching a self-signed root and fails. That
	// is the accepted risk #2566 documents for OpenSSL clients, so this spec
	// asserts both behaviors: success with -partial_chain, and the
	// missing-issuer failure without it, so a change to either is noticed.
	It("is verified by OpenSSL against the intermediate-only trust file only with partial-chain trust", func(ctx context.Context) {
		// openssl runs on the control-plane node, which has it, against the node's own trust file: the client a
		// host-side tool on the cluster would be. The e2e runner image has no openssl.
		nodes := expectSucceed(test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true))
		Expect(nodes).NotTo(BeEmpty())
		container := expectSucceed(nodeContainerName(ctx, nodes[0].Name))
		caFile := externalPKICAs[0].path

		restConfig := expectSucceed(test.tenantClients.AdminRESTConfig(ctx, test.cluster.Name))
		address := expectSucceed(hostPort(restConfig.Host))

		code, output, err := opensslVerify(ctx, container, address, caFile, true)
		Expect(err).NotTo(HaveOccurred())
		// OpenSSL reports code 0 also when the handshake failed before any certificate arrived, so code 0 proves the
		// intermediate verifies only with the server's certificate in the output.
		Expect(output).To(ContainSubstring("Server certificate"), "openssl s_client -partial_chain against %s got no server certificate:\n%s", address, output)
		Expect(code).To(Equal(0), "openssl s_client -partial_chain against %s should verify:\n%s", address, output)

		// Only the verify code matters here: the exit status of a handshake that fails verification is not asserted.
		code, output, err = opensslVerify(ctx, container, address, caFile, false)
		Expect(code).To(BeElementOf(opensslUnableToGetIssuerCert, opensslUnableToGetIssuerCertLocally),
			"openssl s_client without -partial_chain should fail for want of the root, not for another reason (%v):\n%s", err, output)
	}, Label("external-pki", "openssl"), NodeTimeout(3*time.Minute))

	It("has a Vault login role and policy for the cluster", func(ctx context.Context) {
		if bao == nil {
			Skip("OpenBao could not be reached")
		}
		role, policy, err := bao.clusterAccess(ctx, test.cluster.ID.String())
		Expect(err).NotTo(HaveOccurred())
		Expect(role).To(BeTrue(), "login role %s on %s", externalPKIVaultName(test.cluster.ID.String()), bao.settings.jwtAuthMount)
		Expect(policy).To(BeTrue(), "ACL policy %s", externalPKIVaultName(test.cluster.ID.String()))
	}, Label("external-pki"), NodeTimeout(2*time.Minute))
}

func validateExternalPKIPostDelete(test *tenantTest) {
	It("deletes the cluster's Vault login role and policy", func(ctx context.Context) {
		bao := expectSucceed(newOpenBao(ctx, test))
		name := externalPKIVaultName(test.cluster.ID.String())
		Eventually(func(ctx context.Context) error {
			role, policy, err := bao.clusterAccess(ctx, test.cluster.ID.String())
			if err != nil {
				return err
			}
			if role || policy {
				return fmt.Errorf("after the delete, login role %s exists: %t, ACL policy %s exists: %t", name, role, name, policy)
			}
			return nil
		}).WithContext(ctx).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	}, Label("external-pki"), NodeTimeout(3*time.Minute))
}

// externalPKIOutageEnv must be true for the outage scenario to run.
const externalPKIOutageEnv = "NVKE_E2E_EXTERNAL_PKI_OUTAGE"

// The outage scenario: OpenBao is sealed after the controller has written the
// cluster's role and policy, before the first control-plane node can have its
// CAs signed, and unsealed only after a hold. A sealed server answers 503 and
// fails its readiness probe, which is what an unavailable Vault looks like to
// the agent; scaling the dev server to zero would not do, because dev mode keeps
// everything in memory and a new pod has no root.
//
// It races the controller's provisioning and seals the shared OpenBao, so it
// runs only when externalPKIOutageEnv is true, and carries only the
// external-pki-outage label, which no CI lane selects: run it with that
// variable set and --label-filter=external-pki-outage against a stack with the
// openbao provider.
var _ = Describe("External PKI with OpenBao sealed before the first control-plane node initializes", Ordered, ContinueOnFailure, Serial,
	Label("external-pki-outage"), func() {
		const hold = 5 * time.Minute
		timeouts := nvke.Options{Provision: 20 * time.Minute, Delete: 5 * time.Minute, Poll: 5 * time.Second}

		var (
			test     tenantTest
			bao      *openBao
			root     *x509.Certificate
			sealed   bool
			sealedAt time.Time
			deleted  bool
		)

		BeforeAll(func(ctx context.Context) {
			if os.Getenv(externalPKIOutageEnv) != "true" {
				Skip(fmt.Sprintf("%s is not true", externalPKIOutageEnv))
			}
			test = expectSucceed(setupTenantTest(ctx, expectSucceed(configuredManagement()), timeouts))
			bao = expectSucceed(newOpenBao(ctx, &test))
			Expect(bao.sealed(ctx)).To(BeFalse(), "OpenBao should start unsealed")
			root = expectSucceed(bao.rootCertificate(ctx))
		})

		AfterAll(func(ctx context.Context) {
			// Unseal first: every later spec in the run needs OpenBao. Ask OpenBao rather than trust sealed, because a
			// seal call that returned an error may still have sealed it.
			// An unseal failure is reported after the delete, so it does not leave the cluster behind.
			var unsealErr error
			if bao != nil {
				if isSealed, err := bao.sealed(ctx); err != nil || isSealed {
					unsealErr = bao.unseal(ctx)
				}
				sealed = false
			}
			if test.cluster != nil && !deleted {
				Expect(test.nvke.DeleteCluster(ctx, test.cluster.ID)).To(Succeed())
				Expect(test.nvke.WaitForClusterDeleted(ctx, test.cluster.ID)).To(Succeed())
			}
			Expect(unsealErr).NotTo(HaveOccurred(), "unsealing OpenBao")
		}, NodeTimeout(10*time.Minute))

		It("seals OpenBao once the controller has written the cluster's Vault role and policy", func(ctx context.Context) {
			spec := capdSpec(test.cfg, clusterNamePrefix+"-pki-outage", clusterShape{
				controlPlaneConfig: &nvke.ControlPlaneConfigSpec{DesiredCount: 1},
				certificateSigner:  api.CertificateAuthoritySignerVault,
			})
			spec.Name = fmt.Sprintf("%s-%s", spec.Name, spec.Backend)
			spec.ControlPlane.ControlPlaneVIP = expectSucceed(test.availableControlPlaneVIP(ctx, preferredControlPlaneVIP(spec.Backend)))
			test.spec = spec

			By("Creating a single-control-plane cluster whose CAs Vault signs")
			test.cluster = expectSucceed(test.nvke.CreateCluster(ctx, spec))
			test.log.Info("Created cluster", "name", test.cluster.Name, "id", test.cluster.ID)

			By("Waiting for the cluster's Vault role and policy")
			Eventually(func(ctx context.Context) error {
				role, policy, err := bao.clusterAccess(ctx, test.cluster.ID.String())
				if err != nil {
					return err
				}
				if !role || !policy {
					return fmt.Errorf("login role exists: %t, ACL policy exists: %t", role, policy)
				}
				return nil
			}).WithContext(ctx).WithTimeout(3 * time.Minute).WithPolling(time.Second).Should(Succeed())

			By("Sealing OpenBao")
			Expect(bao.seal(ctx)).To(Succeed())
			sealed = true
			Expect(bao.sealed(ctx)).To(BeTrue())
			// Count only records from after OpenBao reported itself sealed. journalctl --since has one-second
			// resolution, so start at the next whole second.
			sealedAt = time.Now().Truncate(time.Second).Add(time.Second)

			By("Checking no control-plane node had its CAs signed before the seal")
			Expect(assertNoClusterCAsYet(ctx, &test)).To(Succeed(),
				"the first control-plane node got its CAs before OpenBao was sealed, so this run cannot show the outage")
		}, NodeTimeout(10*time.Minute))

		It("neither provisions nor falls back to self-signed CAs while OpenBao is sealed", func(ctx context.Context) {
			if !sealed {
				Skip("OpenBao was not sealed")
			}
			By("Waiting for a control-plane node agent to be refused by the sealed OpenBao")
			Eventually(func(ctx context.Context) error {
				return sealedVaultRefusal(ctx, &test, sealedAt)
			}).WithContext(ctx).WithTimeout(10 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

			By(fmt.Sprintf("Holding OpenBao sealed for %s", hold))
			Consistently(func(ctx context.Context) error {
				isSealed, err := bao.sealed(ctx)
				if err != nil {
					return err
				}
				if !isSealed {
					return errors.New("OpenBao was unsealed during the hold")
				}
				cluster, err := test.nvke.GetCluster(ctx, test.cluster.ID)
				if err != nil {
					return err
				}
				if cluster.Conditions.Provisioned.Status == api.ConditionStatusTrue {
					return errors.New("the cluster is provisioned although Vault cannot sign its CAs")
				}
				return assertNoSelfSignedCAs(ctx, &test, root)
			}).WithContext(ctx).WithTimeout(hold).WithPolling(15 * time.Second).Should(Succeed())
		}, NodeTimeout(hold+15*time.Minute))

		It("provisions with the cluster's intermediates once OpenBao is unsealed", func(ctx context.Context) {
			if test.cluster == nil {
				Skip("the cluster was not created")
			}
			if sealed {
				By("Unsealing OpenBao")
				Expect(bao.unseal(ctx)).To(Succeed())
				sealed = false
			}
			By("Waiting for the cluster to be provisioned")
			ready, err := test.nvke.WaitForClusterReady(ctx, test.cluster.ID)
			if err != nil {
				test.collectDiagnostics(context.WithoutCancel(ctx), test.cluster.ID)
			}
			Expect(err).NotTo(HaveOccurred())
			test.cluster = ready
			Expect(checkControlPlaneCAs(ctx, &test, root)).To(Succeed())
		}, NodeTimeout(30*time.Minute))

		It("deletes the cluster and its Vault role and policy", func(ctx context.Context) {
			if test.cluster == nil {
				Skip("the cluster was not created")
			}
			Expect(test.nvke.DeleteCluster(ctx, test.cluster.ID)).To(Succeed())
			Expect(test.nvke.WaitForClusterDeleted(ctx, test.cluster.ID)).To(Succeed())
			deleted = true
			role, policy, err := bao.clusterAccess(ctx, test.cluster.ID.String())
			Expect(err).NotTo(HaveOccurred())
			Expect(role).To(BeFalse(), "login role after the delete")
			Expect(policy).To(BeFalse(), "ACL policy after the delete")
		}, NodeTimeout(10*time.Minute))
	})

// assertNoClusterCAsYet fails when any control-plane node already holds a kubeadm CA, or its node agent has logged
// that Vault signed them: the files alone cannot tell an unsent request from a signed one not yet written.
func assertNoClusterCAsYet(ctx context.Context, test *tenantTest) error {
	nodes, err := test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true)
	if err != nil {
		return err
	}
	for _, node := range nodes {
		container, err := nodeContainerName(ctx, node.Name)
		if errors.Is(err, errNoNodeContainer) {
			continue // no container yet, so no CAs either
		} else if err != nil {
			return err
		}
		records, err := externalPKIAgentRecords(ctx, container, test.cluster.ID.String(), time.Time{})
		if err != nil {
			return err
		}
		if slices.ContainsFunc(records, func(r agentLogRecord) bool { return r.Msg == agentCAsSignedMsg }) {
			return fmt.Errorf("the node agent on %s already had the CAs signed", node.Name)
		}
		for _, ca := range externalPKICAs {
			_, err := capdNodeFile(ctx, node.Name, ca.path)
			if err == nil {
				return fmt.Errorf("%s already exists on %s", ca.path, node.Name)
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// The node agent's log messages for an external-PKI attempt, in agent/internal/externalpki and agent/internal/agent.
const (
	agentVaultNotReadyMsg = "vault is not ready, retrying"
	agentCAsSignedMsg     = "cluster CAs signed by vault"
)

// agentLogRecord is the part of a node agent's JSON log record the outage spec reads.
type agentLogRecord struct {
	Msg         string `json:"msg"`
	ClusterUUID string `json:"cluster_uuid"`
	Err         string `json:"err"`
}

// externalPKIAgentRecords returns the records about clusterID in the nvke-agent journal of a CAPD node container,
// only those logged at or after since unless it is zero.
func externalPKIAgentRecords(ctx context.Context, container, clusterID string, since time.Time) ([]agentLogRecord, error) {
	args := []string{"exec", container, "journalctl", "-u", "nvke-agent", "--no-pager", "-o", "cat"}
	if !since.IsZero() {
		args = append(args, "--since", fmt.Sprintf("@%d", since.Unix()))
	}
	command := exec.CommandContext(ctx, "docker", args...)
	output, err := command.Output()
	if err != nil {
		return nil, commandError(command, err, output)
	}
	return agentRecordsFor(output, clusterID), nil
}

// agentRecordsFor returns the JSON records about clusterID in a node agent's log, skipping lines that are not JSON.
func agentRecordsFor(log []byte, clusterID string) []agentLogRecord {
	var records []agentLogRecord
	for _, line := range bytes.Split(log, []byte("\n")) {
		var record agentLogRecord
		if json.Unmarshal(line, &record) == nil && record.ClusterUUID == clusterID {
			records = append(records, record)
		}
	}
	return records
}

// sealedVaultRefusal reports whether a control-plane node's agent logged, at or after sealedAt, that its external-PKI
// attempt failed for want of Vault: a 503, the answer of a sealed server, or no answer, once the Service has stopped
// routing to the server that fails its readiness probe. The texts are agent/pkg/vault's.
func sealedVaultRefusal(ctx context.Context, test *tenantTest, sealedAt time.Time) error {
	nodes, err := test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true)
	if err != nil {
		return err
	}
	for _, node := range nodes {
		container, err := nodeContainerName(ctx, node.Name)
		if errors.Is(err, errNoNodeContainer) {
			continue
		} else if err != nil {
			return err
		}
		records, err := externalPKIAgentRecords(ctx, container, test.cluster.ID.String(), sealedAt)
		if err != nil {
			return err
		}
		for _, record := range records {
			if record.Msg == agentVaultNotReadyMsg && vaultUnavailable(record.Err) {
				return nil
			}
		}
	}
	return errors.New("no control-plane node agent has been refused by the sealed OpenBao yet")
}

// vaultUnavailable reports whether a node agent's error says Vault answered 503 or could not be reached, as opposed
// to, for example, its JWT source not being ready.
func vaultUnavailable(agentErr string) bool {
	return strings.Contains(agentErr, "vault returned http 503") ||
		strings.Contains(agentErr, "calling vault: ") ||
		strings.Contains(agentErr, "reading vault response: ")
}

// assertNoSelfSignedCAs fails when a control-plane node holds a kubeadm CA that is not the cluster's intermediate,
// which is what a fallback to kubeadm's self-signed CAs would leave. A CA that is not there yet is fine.
func assertNoSelfSignedCAs(ctx context.Context, test *tenantTest, root *x509.Certificate) error {
	nodes, err := test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true)
	if err != nil {
		return err
	}
	for _, node := range nodes {
		if _, err := nodeContainerName(ctx, node.Name); errors.Is(err, errNoNodeContainer) {
			continue
		} else if err != nil {
			return err
		}
		for _, ca := range externalPKICAs {
			data, err := capdNodeFile(ctx, node.Name, ca.path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if _, err := checkTrustFile(data, root, test.cluster.ID.String(), ca); err != nil {
				return fmt.Errorf("on %s while OpenBao is sealed: %w", node.Name, err)
			}
		}
	}
	return nil
}
