// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/nvke"
)

const (
	// kubeadmCertsSecret is the kube-system Secret that `kubeadm init
	// --upload-certs` writes. A relay cluster never has one.
	kubeadmCertsSecret = "kubeadm-certs"
	// sentinelLength caps a sentinel run, in base64 characters.
	sentinelLength = 32
	// secretRunLength is how many secret key bytes the hex, decimal and raw
	// sentinels carry: 128 bits.
	secretRunLength = 16
	// minSentinelLength is the shortest run that still identifies a key: 96 bits.
	minSentinelLength = 16
	// pemLineLength is the width of a PEM body line.
	pemLineLength = 64
	// controllerLogMargin widens the controller log window past the cluster's
	// creation time, for clock skew between the runner and the controller.
	controllerLogMargin = 10 * time.Minute
)

// sharedPublicFiles are the public halves of the shared material, which every
// control-plane node must hold byte for byte.
var sharedPublicFiles = []string{
	"/etc/kubernetes/pki/ca.crt",
	"/etc/kubernetes/pki/sa.pub",
	"/etc/kubernetes/pki/front-proxy-ca.crt",
	"/etc/kubernetes/pki/etcd/ca.crt",
}

// sharedPrivateKeys are the private halves of the shared material, which the
// relay moves between control-plane nodes.
var sharedPrivateKeys = []string{
	"/etc/kubernetes/pki/ca.key",
	"/etc/kubernetes/pki/sa.key",
	"/etc/kubernetes/pki/front-proxy-ca.key",
	"/etc/kubernetes/pki/etcd/ca.key",
}

// nodeWorkflowTypes are the workflows that provision and join the cluster's
// nodes, and so the ones that run the relay.
var nodeWorkflowTypes = []string{"ProvisionCluster", "ProvisionNode", "JoinNode"}

// validateSharedMaterial asserts the cluster's control-plane nodes got the
// shared material through the sealed relay.
// The node checks read files and journals with docker exec, so they run only
// on a Docker-backed backend. sourceDown adds validateSharedMaterialSourceDown
// before the comparison and leak checks, so they cover the node it joins.
func validateSharedMaterial(test *tenantTest, sourceDown bool) {
	It("reports the sealed shared-material mode", func(ctx context.Context) {
		skipOnReusedCluster(test)
		cluster := expectSucceed(test.nvke.GetCluster(ctx, test.cluster.ID))
		Expect(cluster.SharedMaterialMode).To(Equal(api.SharedMaterialModeSealed))
	}, Label("lifecycle", "shared-material"), NodeTimeout(time.Minute))

	It("has no kubeadm-certs Secret", func(ctx context.Context) {
		skipOnReusedCluster(test)
		tenantClient := expectSucceed(test.tenantClients.GetAdminClient(ctx, test.cluster.Name))
		err := tenantClient.Get(ctx, client.ObjectKey{Namespace: metav1.NamespaceSystem, Name: kubeadmCertsSecret}, &corev1.Secret{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(),
			"%s/%s should not exist on a relay cluster; the get returned %v", metav1.NamespaceSystem, kubeadmCertsSecret, err)
	}, Label("lifecycle", "shared-material"), NodeTimeout(2*time.Minute))

	if sourceDown {
		validateSharedMaterialSourceDown(test)
	}

	It("has the same shared material on every control-plane node", func(ctx context.Context) {
		requireNodeContainers(test.spec)
		expectSameSharedMaterial(ctx, expectSucceed(test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true)))
	}, Label("lifecycle", "shared-material"), NodeTimeout(5*time.Minute))

	It("keeps the shared private keys out of logs, Temporal history and the controller database", func(ctx context.Context) {
		requireNodeContainers(test.spec)
		controlPlane := expectSucceed(test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true))
		Expect(controlPlane).NotTo(BeEmpty(), "the cluster should have control-plane nodes")

		By("Taking sentinels from the shared private keys on control-plane node " + controlPlane[0].Name)
		keyContainer := expectSucceed(nodeContainerName(ctx, controlPlane[0].Name))
		keys := make([]keySentinels, 0, len(sharedPrivateKeys))
		for _, path := range sharedPrivateKeys {
			keyPEM, err := nodeOutput(ctx, keyContainer, "cat", path)
			Expect(err).NotTo(HaveOccurred(), "reading %s", path)
			sentinels, err := privateKeySentinels(keyPEM)
			Expect(err).NotTo(HaveOccurred(), "taking sentinels from %s", path)
			keys = append(keys, keySentinels{path: path, sentinels: sentinels})
		}
		// The failure names the key a sentinel came from, never the sentinel.
		expectNoKey := func(source string, haystacks ...[]byte) {
			GinkgoHelper()
			Expect(leakedKey(keys, haystacks...)).To(BeEmpty(), "a sentinel from this key appears in %s", source)
		}

		By("Searching the controller logs since the cluster was created")
		sinceCreate := test.cluster.CreatedAt.Add(-controllerLogMargin)
		controllerLogs := expectSucceed(controllerPodLogs(ctx, test.k8sClientset, int64(time.Since(sinceCreate).Seconds())))
		for _, podLog := range controllerLogs {
			expectNoKey(podLog.source, podLog.logs)
		}
		for _, podLog := range controllerLogs {
			Expect(podLog.truncated).To(BeFalse(),
				"%s reached %d bytes, so the lines after it were not searched", podLog.source, controllerLogLimit)
		}

		nodes := expectSucceed(test.nvke.ListClusterNodes(ctx, test.cluster.ID))
		for _, node := range nodes {
			By("Searching the node agent journal and audit log on node " + node.Name)
			container := expectSucceed(nodeContainerName(ctx, node.Name))
			journal := expectSucceed(nodeOutput(ctx, container, "journalctl", "--quiet", "-u", "nvke-agent", "--no-pager", "-o", "cat"))
			Expect(journal).NotTo(BeEmpty(), "the nvke-agent journal on node %s is empty", node.Name)
			expectNoKey("the nvke-agent journal on node "+node.Name, journal)
			audit := expectSucceed(nodeOutput(ctx, container, "cat", agentAuditLogPath))
			expectNoKey(agentAuditLogPath+" on node "+node.Name, audit)
		}

		By("Searching the Temporal histories of the node workflows started since the cluster was created")
		histories := expectSucceed(nodeWorkflowHistories(ctx, test, sinceCreate))
		expectNoKey("the node workflow histories", append([][]byte{histories}, expectSucceed(decodedStrings(histories))...)...)

		By("Searching the controller database rows of the cluster, its node pools and nodes, and the workflow outbox")
		rows := expectSucceed(controllerDBRows(ctx, test, sinceCreate))
		expectNoKey("the controller database rows", append([][]byte{rows}, expectSucceed(decodedStrings(rows))...)...)
	}, Label("lifecycle", "shared-material"), NodeTimeout(10*time.Minute))
}

// The create-time refusal needs no cluster, so it runs once rather than per
// table entry. It builds a CAPD request, so the rest of the body is valid and
// the 400 can only be about the mode.
var _ = Describe("NVKE shared-material mode on create", Label("capd", "shared-material"), func() {
	It("rejects sharedMaterialMode legacy with 400", func(ctx context.Context) {
		test := expectSucceed(setupTenantTest(ctx, expectSucceed(configuredManagement()),
			nvke.Options{Provision: 10 * time.Minute, Delete: 5 * time.Minute, Poll: 5 * time.Second}))
		spec := capdSpec(test.cfg, clusterNamePrefix+"-legacy", clusterShape{
			controlPlaneConfig: &nvke.ControlPlaneConfigSpec{DesiredCount: 1},
		})
		spec.SharedMaterialMode = api.CreateClusterRequestSharedMaterialMode(api.SharedMaterialModeLegacy)
		req := expectSucceed(nvke.BuildCreateRequest(spec))

		resp := expectSucceed(test.nvke.API().CreateClusterWithResponse(ctx, req))
		if resp.JSON201 != nil {
			id := resp.JSON201.ID
			DeferCleanup(func(ctx context.Context) {
				Expect(test.nvke.DeleteCluster(ctx, id)).To(Succeed())
			}, NodeTimeout(time.Minute))
		}
		Expect(resp.StatusCode()).To(Equal(http.StatusBadRequest), string(resp.Body))
		Expect(string(resp.Body)).To(ContainSubstring("sharedMaterialMode"))
	}, NodeTimeout(2*time.Minute))
})

// requireNodeContainers fails the spec unless spec's nodes are Docker
// containers, which the node reads below need.
func requireNodeContainers(spec nvke.ClusterSpec) {
	GinkgoHelper()
	if spec.Backend != nvke.BackendCAPD && spec.Backend != nvke.BackendNicoContainers {
		Fail(fmt.Sprintf("this check reads nodes with docker exec; backend %s has no node containers", spec.Backend))
	}
}

// expectSameSharedMaterial asserts every one of nodes holds the same public
// shared material, byte for byte.
func expectSameSharedMaterial(ctx context.Context, nodes []api.Node) {
	GinkgoHelper()
	Expect(len(nodes)).To(BeNumerically(">=", 2), "comparing shared material needs at least two control-plane nodes")

	for _, path := range sharedPublicFiles {
		By("Comparing " + path + " across the control-plane nodes")
		fingerprints := make(map[string]string, len(nodes))
		for _, node := range nodes {
			container := expectSucceed(nodeContainerName(ctx, node.Name))
			content := expectSucceed(nodeOutput(ctx, container, "cat", path))
			Expect(content).NotTo(BeEmpty(), "%s on node %s is empty", path, node.Name)
			fingerprints[node.Name] = fmt.Sprintf("%x", sha256.Sum256(content))
		}
		for _, node := range nodes {
			Expect(fingerprints[node.Name]).To(Equal(fingerprints[nodes[0].Name]),
				"%s differs across control-plane nodes; SHA-256 by node: %v", path, fingerprints)
		}
	}
}

// skipOnReusedCluster skips a check that depends on how this run created the
// cluster. A reused cluster keeps the mode and Secrets it was created with.
func skipOnReusedCluster(test *tenantTest) {
	if test.cfg.Lifecycle.ReuseCluster != "" {
		Skip("the cluster was reused, so this run did not set its shared-material mode")
	}
}

// nodeOutput runs command in a node's container and returns its standard
// output unchanged. The error carries standard error only, so a file the
// command reads never reaches a failure message.
func nodeOutput(ctx context.Context, container string, command ...string) ([]byte, error) {
	args := append([]string{"exec", container}, command...)
	output, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("running docker %s: %w: %s", strings.Join(args, " "), err, bytes.TrimSpace(exitErr.Stderr))
		}
		return nil, fmt.Errorf("running docker %s: %w", strings.Join(args, " "), err)
	}
	return output, nil
}

// privateKeySentinels returns byte strings that identify keyPEM's private key
// in a log, a workflow history or a database row. Each encodes only secret key
// bytes, never public ones, so a logged certificate or public key cannot
// match. They cover the encodings a key is written in:
//
//   - a run of the PEM body, inside one PEM line. It matches the PEM text,
//     the PEM text with its newlines escaped, and the base64 of the DER key.
//   - the base64 of that run's PEM text, at each of the three byte alignments.
//     One of them matches the base64 of any buffer that holds the PEM text,
//     which is how a JSON or protojson log writes a bytes field.
//   - the hex, in both cases, of that run's PEM text and of the first
//     secretRunLength secret bytes, which %x and %X write.
//   - those secret bytes as %v writes a byte slice, and the bytes themselves,
//     which a decoded base64 string holds.
func privateKeySentinels(keyPEM []byte) ([][]byte, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("the key file holds no PEM block")
	}
	secret, err := privateKeySecret(block)
	if err != nil {
		return nil, err
	}
	offset := bytes.Index(block.Bytes, secret)
	if offset < 0 {
		return nil, errors.New("the key's secret bytes are not in its DER encoding")
	}

	// The base64 characters of the DER key that encode secret bytes alone:
	// every 4-character group whose 3 bytes all lie in the secret.
	encoded := base64.StdEncoding.EncodeToString(block.Bytes)
	first := (offset + 2) / 3 * 4
	last := (offset + len(secret)) / 3 * 4
	run := longestLineRun(encoded, first, last)
	if len(run) < minSentinelLength {
		return nil, fmt.Errorf("the key's secret bytes give a run of %d base64 characters within one PEM line, want at least %d", len(run), minSentinelLength)
	}

	at := bytes.Index(keyPEM, []byte(run))
	if at < 0 {
		return nil, fmt.Errorf("the key's PEM body is not in %d-character lines", pemLineLength)
	}
	sentinels := [][]byte{[]byte(run)}
	for shift := range 3 {
		chunk := keyPEM[at+shift : at+len(run)]
		chunk = chunk[:len(chunk)/3*3]
		sentinels = append(sentinels, []byte(base64.StdEncoding.EncodeToString(chunk)))
	}
	secretRun := secret[:min(len(secret), secretRunLength)]
	for _, raw := range [][]byte{[]byte(run), secretRun} {
		lower := hex.EncodeToString(raw)
		sentinels = append(sentinels, []byte(lower), []byte(strings.ToUpper(lower)))
	}
	sentinels = append(sentinels, []byte(strings.Trim(fmt.Sprintf("%d", secretRun), "[]")), secretRun)
	return sentinels, nil
}

// privateKeySecret returns the bytes of block's key that nothing public
// carries: the RSA private exponent, the ECDSA private scalar, or the Ed25519
// seed.
func privateKeySecret(block *pem.Block) ([]byte, error) {
	var key any
	var err error
	switch block.Type {
	case "RSA PRIVATE KEY":
		key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		key, err = x509.ParseECPrivateKey(block.Bytes)
	case "PRIVATE KEY":
		key, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	default:
		return nil, fmt.Errorf("unsupported PEM block type %q", block.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("parsing the %s block: %w", block.Type, err)
	}
	switch k := key.(type) {
	case *rsa.PrivateKey:
		return k.D.Bytes(), nil
	case *ecdsa.PrivateKey:
		return k.Bytes()
	case ed25519.PrivateKey:
		return k.Seed(), nil
	default:
		return nil, fmt.Errorf("unsupported private key type %T", key)
	}
}

// longestLineRun returns the longest part of encoded[first:last] that lies
// within one PEM line, cut to sentinelLength.
func longestLineRun(encoded string, first, last int) string {
	var best string
	for start := first; start < last; {
		end := min((start/pemLineLength+1)*pemLineLength, last)
		if end-start > len(best) {
			best = encoded[start:end]
		}
		start = end
	}
	if len(best) > sentinelLength {
		best = best[:sentinelLength]
	}
	return best
}

// keySentinels are the sentinels taken from the private key at path.
type keySentinels struct {
	path      string
	sentinels [][]byte
}

// leakedKey returns the path of the first key in keys with a sentinel in any of
// haystacks, or "" when none has one.
func leakedKey(keys []keySentinels, haystacks ...[]byte) string {
	for _, key := range keys {
		for _, haystack := range haystacks {
			if containsAny(haystack, key.sentinels) {
				return key.path
			}
		}
	}
	return ""
}

// decodedStrings returns the decoded value of every string in the JSON
// documents in doc that is standard base64, and of the strings inside a decoded
// value that is JSON. Temporal and protojson write a bytes value as base64, so
// a key inside a payload shows only once decoded.
func decodedStrings(doc []byte) ([][]byte, error) {
	var decoded [][]byte
	var walk func(value any)
	walk = func(value any) {
		switch value := value.(type) {
		case string:
			raw, err := base64.StdEncoding.DecodeString(value)
			if err != nil || len(raw) == 0 {
				return
			}
			decoded = append(decoded, raw)
			if json.Valid(raw) {
				nested, _ := decodedStrings(raw)
				decoded = append(decoded, nested...)
			}
		case []any:
			for _, item := range value {
				walk(item)
			}
		case map[string]any:
			for _, item := range value {
				walk(item)
			}
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(doc))
	for {
		var value any
		err := decoder.Decode(&value)
		if errors.Is(err, io.EOF) {
			return decoded, nil
		}
		if err != nil {
			return nil, fmt.Errorf("decoding the JSON document at byte %d: %w", decoder.InputOffset(), err)
		}
		walk(value)
	}
}

// containsAny reports whether haystack contains any of needles.
func containsAny(haystack []byte, needles [][]byte) bool {
	for _, needle := range needles {
		if bytes.Contains(haystack, needle) {
			return true
		}
	}
	return false
}
