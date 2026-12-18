// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/nvke"
)

// clusterCertificates reads the backend's issuance records, including CAs that
// an agent might receive but never install. Trust files alone cannot count them.
func (b *openBao) clusterCertificates(ctx context.Context, clusterID string) (map[string][]*x509.Certificate, error) {
	serials, err := b.list(ctx, "issued certificates", `bao list -format=json "$1/certs"`, b.settings.pkiMount)
	if err != nil {
		return nil, err
	}
	found := map[string][]*x509.Certificate{}
	for _, serial := range serials {
		out, err := b.run(ctx, nil, `bao read -field=certificate "$1/cert/$2"`, b.settings.pkiMount, serial)
		if err != nil {
			return nil, err
		}
		certs, err := parsePEMCertificates([]byte(out))
		if err != nil || len(certs) != 1 {
			return nil, fmt.Errorf("invalid issuance record %s", serial)
		}
		cert := certs[0]
		if strings.HasPrefix(cert.Subject.CommonName, clusterID+"-") {
			found[cert.Subject.CommonName] = append(found[cert.Subject.CommonName], cert)
		}
	}
	return found, nil
}

// agentJWT reads a real node's JWT-SVID without putting it in an argument or log.
func agentJWT(ctx context.Context, nodeName, clusterID, audience string) (string, error) {
	container, err := nodeContainerName(ctx, nodeName)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "docker", "exec", container, "spire-agent", "api", "fetch", "jwt",
		"-socketPath", "/tmp/spire-agent/public/api.sock", "-audience", audience, "-output", "json")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("fetching the node JWT-SVID: %w", err)
	}
	return clusterAgentJWT(out, clusterID)
}

// The SPIRE CLI prints an array containing the SVID response and the bundles.
func clusterAgentJWT(raw []byte, clusterID string) (string, error) {
	var responses []struct {
		SVIDs []struct {
			SVID string `json:"svid"`
		} `json:"svids"`
	}
	if err := json.Unmarshal(raw, &responses); err != nil {
		return "", errors.New("decoding the node JWT-SVID response")
	}
	for _, response := range responses {
		for _, svid := range response.SVIDs {
			parts := strings.Split(svid.SVID, ".")
			if len(parts) != 3 {
				continue
			}
			raw, err := base64.RawURLEncoding.DecodeString(parts[1])
			if err != nil {
				continue
			}
			var claims struct {
				Sub string `json:"sub"`
			}
			if json.Unmarshal(raw, &claims) != nil {
				continue
			}
			subject, err := url.Parse(claims.Sub)
			if err != nil || subject.Scheme != "spiffe" || subject.Host == "" || subject.RawQuery != "" || subject.Fragment != "" {
				continue
			}
			// CAPD uses the native identity, without the TLS-JWT tenant/service prefix.
			path := strings.Split(subject.Path, "/")
			if len(path) == 6 && path[1] == "cp-node-agent" && path[2] == "cluster" && path[3] == clusterID && path[4] == "bm" && path[5] != "" {
				return svid.SVID, nil
			}
		}
	}
	return "", errors.New("the node returned no cluster-scoped control-plane JWT-SVID")
}

// agentToken logs in through the node's own cluster role. Tokens stay in memory
// and travel to the exec process on stdin, never in its URL or failure output.
func (b *openBao) agentToken(ctx context.Context, nodeName, clusterID string) (string, error) {
	jwt, err := agentJWT(ctx, nodeName, clusterID, b.settings.agentAudience)
	if err != nil {
		return "", err
	}
	out, err := b.run(ctx, strings.NewReader(jwt), `bao write -field=token "auth/$1/login" "role=$2" jwt=-`,
		b.settings.jwtAuthMount, externalPKIVaultName(clusterID))
	if err != nil {
		return "", errors.New("logging the node into its own Vault role")
	}
	if strings.TrimSpace(out) == "" {
		return "", errors.New("the node's Vault login returned no token")
	}
	return strings.TrimSpace(out), nil
}

func (b *openBao) signAsAgent(ctx context.Context, token, commonName string) (string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: commonName}}, key)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(map[string]any{
		"csr":         string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})),
		"common_name": commonName, "ttl": b.settings.caTTL, "format": "pem", "max_path_length": "0", "use_csr_values": false,
	})
	if err != nil {
		return "", err
	}
	return b.run(ctx, strings.NewReader(token+"\n"+string(body)),
		`IFS= read -r BAO_TOKEN; export BAO_TOKEN; bao write -format=json "$1/issuer/$2/sign-intermediate" -`,
		b.settings.pkiMount, b.settings.rootIssuerID)
}

func validateExternalPKIIsolation(test *tenantTest) {
	It("refuses another cluster's three CA names with each node's own-role token", func(ctx context.Context) {
		if controlPlaneNodeCount(test.spec) != 1 {
			Skip("the single-control-plane row covers this scenario")
		}
		bao := expectSucceed(newOpenBao(ctx, test))
		root := expectSucceed(bao.rootCertificate(ctx))
		peerSpec := capdSpec(test.cfg, clusterNamePrefix+"-pki-peer", clusterShape{
			controlPlaneConfig: &nvke.ControlPlaneConfigSpec{DesiredCount: 1},
			certificateSigner:  api.CertificateAuthoritySignerVault,
		})
		peerSpec.ControlPlane.ControlPlaneVIP = expectSucceed(test.availableControlPlaneVIP(ctx, preferredControlPlaneVIP(peerSpec.Backend)))
		peer := expectSucceed(test.nvke.CreateCluster(ctx, peerSpec))
		DeferCleanup(func(ctx context.Context) {
			Expect(test.nvke.DeleteCluster(ctx, peer.ID)).To(Succeed())
			Expect(test.nvke.WaitForClusterDeleted(ctx, peer.ID)).To(Succeed())
		}, NodeTimeout(10*time.Minute))
		peer = expectSucceed(test.nvke.WaitForClusterReady(ctx, peer.ID))
		for _, pair := range [][2]*api.Cluster{{test.cluster, peer}, {peer, test.cluster}} {
			own, other := pair[0], pair[1]
			nodes := expectSucceed(test.nvke.ListClusterNodesByControlPlane(ctx, own.ID, true))
			Expect(nodes).NotTo(BeEmpty())
			token := expectSucceed(bao.agentToken(ctx, nodes[0].Name, own.ID.String()))
			for _, ca := range externalPKICAs {
				// A positive request proves the credential, endpoint and pinned parameters work.
				raw, err := bao.signAsAgent(ctx, token, own.ID.String()+"-"+ca.suffix)
				Expect(err).NotTo(HaveOccurred())
				var signed struct {
					Data struct {
						Certificate string `json:"certificate"`
					} `json:"data"`
				}
				Expect(json.Unmarshal([]byte(raw), &signed)).To(Succeed())
				certs := expectSucceed(parsePEMCertificates([]byte(signed.Data.Certificate)))
				Expect(certs).To(HaveLen(1))
				Expect(checkClusterCA(certs[0], root, own.ID.String(), ca.suffix)).To(Succeed())
				_, err = bao.signAsAgent(ctx, token, other.ID.String()+"-"+ca.suffix)
				Expect(err).To(HaveOccurred(), "a foreign CA name was authorized")
				Expect(err.Error()).To(ContainSubstring("Code: 403"))
				Expect(err.Error()).To(ContainSubstring("permission denied"))
			}
		}
	}, Label("external-pki"), NodeTimeout(30*time.Minute))
}

func validateDefaultPKIPostCreate(test *tenantTest) {
	It("keeps self-signed CAs and creates no Vault objects without the option", func(ctx context.Context) {
		nodes := expectSucceed(test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true))
		Expect(nodes).NotTo(BeEmpty())
		for _, ca := range externalPKICAs {
			raw := expectSucceed(capdNodeFile(ctx, nodes[0].Name, ca.path))
			certs := expectSucceed(parsePEMCertificates(raw))
			Expect(certs).To(HaveLen(1))
			Expect(certs[0].IsCA).To(BeTrue())
			Expect(certs[0].CheckSignatureFrom(certs[0])).To(Succeed())
		}
		bao := expectSucceed(newOpenBao(ctx, test))
		role, policy, err := bao.clusterAccess(ctx, test.cluster.ID.String())
		Expect(err).NotTo(HaveOccurred())
		Expect(role).To(BeFalse())
		Expect(policy).To(BeFalse())
		Expect(expectSucceed(bao.clusterCertificates(ctx, test.cluster.ID.String()))).To(BeEmpty())
	}, Label("external-pki"), NodeTimeout(3*time.Minute))
}

func validateExternalPKIOfflineRenewal(test *tenantTest) {
	It("renews component certificates while Vault is sealed and keeps all three CAs", func(ctx context.Context) {
		if controlPlaneNodeCount(test.spec) != 1 {
			Skip("the single-control-plane row covers this scenario")
		}
		requireExternalPKIOutage()
		bao := expectSucceed(newOpenBao(ctx, test))
		root := expectSucceed(bao.rootCertificate(ctx))
		nodes := expectSucceed(test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true))
		Expect(nodes).NotTo(BeEmpty())
		node := nodes[0].Name
		beforeCAs := expectSucceed(checkNodeCAs(ctx, node, root, test.cluster.ID.String()))
		paths := []string{
			"/etc/kubernetes/pki/apiserver.crt", "/etc/kubernetes/pki/apiserver-kubelet-client.crt",
			"/etc/kubernetes/pki/front-proxy-client.crt", "/etc/kubernetes/pki/etcd/server.crt",
			"/etc/kubernetes/pki/etcd/peer.crt", "/etc/kubernetes/pki/etcd/healthcheck-client.crt",
			"/etc/kubernetes/pki/apiserver-etcd-client.crt",
		}
		before := map[string]*x509.Certificate{}
		for _, path := range paths {
			certs := expectSucceed(parsePEMCertificates(expectSucceed(capdNodeFile(ctx, node, path))))
			Expect(certs).To(HaveLen(1))
			before[path] = certs[0]
		}
		// Register recovery before the seal because a failed response can still seal it.
		DeferCleanup(func(ctx context.Context) { Expect(bao.unseal(ctx)).To(Succeed()) }, NodeTimeout(2*time.Minute))
		Expect(bao.seal(ctx)).To(Succeed())
		Expect(bao.sealed(ctx)).To(BeTrue())
		tenantClient := expectSucceed(test.tenantClients.GetClient(ctx, test.cluster.Name))
		beforeIDs := expectSucceed(staticControlPlaneContainerIDs(ctx, tenantClient, controlPlaneNodeCount(test.spec)))
		// Execute the production renewal workflow while the shared backend stays sealed.
		input := fmt.Sprintf(`{"clusterID":%q,"thresholdDays":30,"force":true}`, test.cluster.ID)
		Expect(runTemporalWorkflow(ctx, test.k8sClient, renewK8sCertsWorkflowType,
			fmt.Sprintf("e2e-pki-offline-renew-%s-%d", test.cluster.ID, time.Now().UnixNano()), []string{input}, 20*time.Minute)).To(Succeed())
		Expect(bao.sealed(ctx)).To(BeTrue())
		for _, path := range paths {
			certs := expectSucceed(parsePEMCertificates(expectSucceed(capdNodeFile(ctx, node, path))))
			Expect(certs).To(HaveLen(1))
			Expect(certs[0].SerialNumber.Cmp(before[path].SerialNumber)).NotTo(BeZero(), path)
			issuer := beforeCAs["/etc/kubernetes/pki/ca.crt"]
			if strings.Contains(path, "/etcd/") || strings.HasSuffix(path, "/apiserver-etcd-client.crt") {
				issuer = beforeCAs["/etc/kubernetes/pki/etcd/ca.crt"]
			} else if strings.HasSuffix(path, "/front-proxy-client.crt") {
				issuer = beforeCAs["/etc/kubernetes/pki/front-proxy-ca.crt"]
			}
			Expect(certs[0].CheckSignatureFrom(issuer)).To(Succeed(), path)
		}
		afterCAs := expectSucceed(checkNodeCAs(ctx, node, root, test.cluster.ID.String()))
		for path, cert := range beforeCAs {
			Expect(afterCAs[path].Raw).To(Equal(cert.Raw), path)
		}
		Expect(test.assertDesiredNodesReady(ctx)).To(Succeed())
		Eventually(func(ctx context.Context) error {
			afterIDs, err := staticControlPlaneContainerIDs(ctx, tenantClient, controlPlaneNodeCount(test.spec))
			if err != nil {
				return err
			}
			return checkExternalPKIRestarts(beforeIDs, afterIDs)
		}).WithContext(ctx).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
	}, Label("external-pki"), NodeTimeout(25*time.Minute))
}

func checkExternalPKIRestarts(before, after map[string]string) error {
	for component, id := range before {
		current, ok := after[component]
		if !ok || current == "" {
			return fmt.Errorf("component %s has no running container after renewal", component)
		}
		if current == id {
			return fmt.Errorf("component %s did not restart", component)
		}
	}
	return nil
}
