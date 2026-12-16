// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/test/e2e/internal/mgmtns"
)

// The controller's names for a Machine's SPIRE agent identity. They must match
// keys.MachineSpireAgentSpiffeIDPath and constants.TPMSpireAgentPath in
// controller/internal/constants, which this module does not import.
const (
	spireAgentIDPathAnnotation = "nvke.nvidia.com/spire-agent-spiffe-id-path"
	// Machines annotated before the nvke.nvidia.com rename carry the legacy key.
	legacySpireAgentIDPathAnnotation = "nke.nvidia.com/spire-agent-spiffe-id-path"
	tpmSpireAgentPath                = "/spire/agent/tpm/"
)

// The CAPI Machines live in the site's management namespace, which
// mgmtns.Namespace resolves -- it is per-site configurable, so it is never
// assumed here.

// validateTPMAttestationPostCreate asserts that every node of the tenant
// joined with an identity its TPM proved.
//
// A Ready node does not show that on its own. The agent could have attested
// another way, and the controller writes a TPM path only once CAPNICo reports
// the machine's EK hash, so the chain this checks is the one a site relies on:
// the hash reached the Machine, and the SPIRE server holds an agent that
// attested as it.
func validateTPMAttestationPostCreate(test *tenantTest) {
	It("attests every node's SPIRE agent by its TPM", func(ctx context.Context) {
		want := clusterNodeCount(test.spec)
		removed := test.replacements.removedEarlyNames()
		var (
			ids     []string
			skipped []string
		)

		By("Reading the SPIRE server's trust domain")
		trustDomain, err := test.tenantClients.ManagementTrustDomain(ctx)
		Expect(err).NotTo(HaveOccurred(), "the agent IDs are built in the SPIRE server's trust domain")

		By("Reading each Machine's SPIRE agent identity")
		Eventually(func(ctx context.Context) error {
			machines := &unstructured.UnstructuredList{}
			machines.SetGroupVersionKind(schema.GroupVersionKind{Group: "cluster.x-k8s.io", Version: "v1beta2", Kind: "MachineList"})
			if err := test.k8sClient.List(ctx, machines, client.InNamespace(mgmtns.Namespace()),
				client.MatchingLabels{"cluster.x-k8s.io/cluster-name": test.cluster.Name}); err != nil {
				return fmt.Errorf("listing CAPI Machines: %w", err)
			}
			var err error
			ids, skipped, err = tpmAgentIDsWithToleratedWorkers(trustDomain, machines.Items, want, test.toleratedUnreadyWorkers, removed)
			return err
		}).WithContext(ctx).WithTimeout(2*time.Minute).WithPolling(5*time.Second).Should(Succeed(),
			"every Machine should carry a TPM agent identity")

		if len(skipped) > 0 {
			test.log.Info("TPM attestation skipped tolerated unready worker Machines",
				"skipped", skipped)
		}

		By("Asking the SPIRE server for each attested agent")
		for _, id := range ids {
			out, err := test.tenantClients.ShowSPIREAgent(ctx, id)
			Expect(err).NotTo(HaveOccurred(), "the SPIRE server should list %s as attested", id)
			test.log.Info("attested SPIRE agent", "spiffeID", id, "server", strings.TrimSpace(out))
		}
	}, Label("readiness", "tpm-attestation"), NodeTimeout(5*time.Minute))
}

// tpmAgentIDs returns the SPIFFE ID each Machine's agent attests as, sorted,
// and an error naming every Machine that has no TPM identity or shares one
// with another Machine. want is the node count the cluster was created with:
// fewer Machines would let a node that never got one go unchecked.
func tpmAgentIDs(trustDomain string, machines []unstructured.Unstructured, want int) ([]string, error) {
	ids, _, err := tpmAgentIDsWithToleratedWorkers(trustDomain, machines, want, nil, nil)
	return ids, err
}

// tpmAgentIDsWithToleratedWorkers exempts only the specific worker Machines
// accepted as unready by the readiness step (plus up to len(tolerated) missing
// Machines when a tolerated worker never created one). Control-plane Machines,
// monitoring nodes, non-tolerated workers, and duplicate identities always fail.
// Machines of workers in removed are left out before counting, since their replacements fill their slots.
func tpmAgentIDsWithToleratedWorkers(trustDomain string, machines []unstructured.Unstructured, want int, tolerated, removed map[string]bool) ([]string, []string, error) {
	if trustDomain == "" {
		return nil, nil, errors.New("no SPIRE trust domain to build the agent IDs in")
	}
	machines = slices.DeleteFunc(slices.Clone(machines), func(m unstructured.Unstructured) bool { return removed[m.GetName()] })
	minRequired := want - len(tolerated)
	if len(machines) < minRequired || (len(tolerated) == 0 && len(machines) != want) {
		return nil, nil, fmt.Errorf("%d CAPI Machines for the cluster; want one per node, %d", len(machines), want)
	}
	var (
		ids      []string
		skipped  []string
		problems []string
		owners   = map[string]string{}
	)
	for _, machine := range machines {
		_, isControlPlane := machine.GetLabels()["cluster.x-k8s.io/control-plane"]
		if !isControlPlane && tolerated[machine.GetName()] {
			skipped = append(skipped, machine.GetName())
			continue
		}
		annotations := machine.GetAnnotations()
		path := cmp.Or(annotations[spireAgentIDPathAnnotation], annotations[legacySpireAgentIDPathAnnotation])
		if !strings.HasPrefix(path, tpmSpireAgentPath) || path == tpmSpireAgentPath {
			problems = append(problems, fmt.Sprintf("Machine %s has agent path %q, not a TPM identity", machine.GetName(), path))
			continue
		}
		if owner, seen := owners[path]; seen {
			problems = append(problems, fmt.Sprintf("Machine %s has the same TPM identity as %s", machine.GetName(), owner))
			continue
		}
		owners[path] = machine.GetName()
		ids = append(ids, "spiffe://"+trustDomain+path)
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		return nil, nil, errors.New(strings.Join(problems, "; "))
	}
	if len(ids) < minRequired {
		slices.Sort(skipped)
		return nil, skipped, fmt.Errorf("%d/%d Machines attested by TPM (need at least %d); skipped: %s",
			len(ids), want, minRequired, strings.Join(skipped, ", "))
	}
	slices.Sort(ids)
	slices.Sort(skipped)
	return ids, skipped, nil
}
