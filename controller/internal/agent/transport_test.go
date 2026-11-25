// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// A node with no IP address has nothing to dial: Dial returns ErrNoAddress for
// every authentication profile, before any credential setup runs.
func TestUnit_DialRejectsNodeWithNoIP(t *testing.T) {
	t.Parallel()
	tests := map[string]db.Node{
		"insecure node":      {},
		"SPIFFE node":        {SpiffeEnabled: true},
		"external mTLS node": {NodeAgentExternalMTLSEnabled: true},
	}
	for name, node := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			transport := &Transport{cfg: config.Config{
				NodeAgent: config.NodeAgentConfig{Port: "15005"},
			}}
			conn, cleanup, err := transport.Dial(t.Context(), node)
			require.Nil(t, conn)
			require.Nil(t, cleanup)
			require.ErrorIs(t, err, ErrNoAddress)
		})
	}
}

// A pool whose nodes the controller cannot route to publishes the address on
// the Machine, so Dial reads it there instead of using the node's own IP.
func TestUnit_DialHostReadsThePublishedMachineAnnotation(t *testing.T) {
	t.Parallel()
	const dialKey = "nvke.nvidia.com/agent-dial-address"

	annotationNode := db.Node{Name: "worker-0", IP: "10.0.0.10", NodeAgent: &db.NodeAgentSettings{
		DialAddress: &db.NodeAgentDialAddress{
			MachineAnnotation: &db.NodeAgentMachineAnnotationDial{Key: dialKey},
		},
	}}

	type parameters struct {
		node        db.Node
		annotations map[string]string
		wantHost    string
		wantErr     error
	}
	tests := map[string]parameters{
		"the published address wins over the node's own IP": {
			node:        annotationNode,
			annotations: map[string]string{dialKey: "10.90.0.42"},
			wantHost:    "10.90.0.42",
		},
		"an unpublished address has nothing to dial yet": {
			node:    annotationNode,
			wantErr: ErrNoAddress,
		},
		// Without the policy the node's own IP is the address, and the Machine
		// is never read, so this must not depend on the annotation at all.
		"a node-IP pool dials the node": {
			node:        db.Node{Name: "worker-0", IP: "10.0.0.10"},
			annotations: map[string]string{dialKey: "10.90.0.42"},
			wantHost:    "10.0.0.10",
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			scheme := runtime.NewScheme()
			require.NoError(t, clusterv1.AddToScheme(scheme))
			machine := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{
				Name: "worker-0", Namespace: "nke-system", Annotations: params.annotations,
			}}
			transport := &Transport{
				cfg:      config.Config{ManagementNamespace: "nke-system"},
				machines: fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine).Build(),
			}

			host, err := transport.dialHost(t.Context(), params.node)
			if params.wantErr != nil {
				require.ErrorIs(t, err, params.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, params.wantHost, host)
		})
	}
}
