// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package migrations

import (
	"context"
	"fmt"

	"github.com/uptrace/bun"
)

const (
	allowEmptySpireAttestationMethodMigration = "20261217120000_allow_empty_spire_attestation_method"
)

//nolint:gochecknoinits // Bun registers migrations at package initialization.
func init() {
	migrations.MustRegister(upAllowEmptySpireAttestationMethod, downAllowEmptySpireAttestationMethod)
}

// A node that runs no SPIRE agent never attests, so it has no attestation
// method. Both checks have to widen together: the transport one accepts a
// method other than tpm only alongside SPIFFE, so a node with no agent and no
// SPIFFE fails it even once the empty method is in the other.
func upAllowEmptySpireAttestationMethod(ctx context.Context, db *bun.DB) error {
	return replaceSpireAttestationChecks(ctx, db, []string{
		`ALTER TABLE nodes ADD CONSTRAINT nodes_spire_attestation_method_valid
			CHECK (spire_attestation_method IN ('', 'tpm', 'joinToken', 'dsxImds'))`,
		`ALTER TABLE nodes ADD CONSTRAINT nodes_spire_attestation_transport_valid
			CHECK (spire_attestation_method IN ('', 'tpm') OR spiffe_enabled)`,
	})
}

func downAllowEmptySpireAttestationMethod(ctx context.Context, db *bun.DB) error {
	return replaceSpireAttestationChecks(ctx, db, []string{
		`UPDATE nodes SET spire_attestation_method = 'tpm' WHERE spire_attestation_method = ''`,
		`ALTER TABLE nodes ADD CONSTRAINT nodes_spire_attestation_method_valid
			CHECK (spire_attestation_method IN ('tpm', 'joinToken', 'dsxImds'))`,
		`ALTER TABLE nodes ADD CONSTRAINT nodes_spire_attestation_transport_valid
			CHECK (spire_attestation_method = 'tpm' OR spiffe_enabled)`,
	})
}

// replaceSpireAttestationChecks drops both checks and runs the statements that
// put them back, in one transaction so nodes is never without them.
func replaceSpireAttestationChecks(ctx context.Context, db *bun.DB, statements []string) error {
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		drops := []string{
			`ALTER TABLE nodes DROP CONSTRAINT nodes_spire_attestation_method_valid`,
			`ALTER TABLE nodes DROP CONSTRAINT nodes_spire_attestation_transport_valid`,
		}
		for _, statement := range append(drops, statements...) {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("%s: %w", allowEmptySpireAttestationMethodMigration, err)
			}
		}
		return nil
	})
}
