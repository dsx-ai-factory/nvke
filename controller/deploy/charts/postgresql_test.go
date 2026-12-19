// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package charts

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPostgreSQLCredentials(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm required for render checks")
	}
	chart := filepath.Join(t.TempDir(), "postgresql")
	if err := Extract(Postgresql, chart); err != nil {
		t.Fatal(err)
	}

	const password = "example-password"
	for _, test := range []struct {
		name      string
		values    string
		secret    string
		wantOwned bool
	}{
		{name: "chart-owned", values: "auth.username=example-user,auth.password=" + password, secret: "postgres-postgresql", wantOwned: true},
		{name: "chart-owned with blank existing Secret name", values: "auth.existingSecret=   ,auth.username=example-user,auth.password=" + password, secret: "postgres-postgresql", wantOwned: true},
		{name: "existing", values: "auth.existingSecret=operator-postgres", secret: "operator-postgres"},
		{name: "existing with surrounding whitespace", values: "auth.existingSecret=  operator-postgres  ", secret: "operator-postgres"},
		{name: "existing with numeric name", values: "auth.existingSecret=123", secret: "123"},
		{name: "existing with unused inline values", values: "auth.existingSecret=operator-postgres,auth.username=example-user,auth.password=" + password, secret: "operator-postgres"},
	} {
		t.Run(test.name, func(t *testing.T) {
			output, err := exec.CommandContext(t.Context(), helm, "template", "test", chart, "--set-string", test.values).CombinedOutput()
			if err != nil {
				t.Fatalf("helm template: %v\n%s", err, output)
			}
			rendered := string(output)
			if strings.Contains(rendered, "kind: Secret\n") != test.wantOwned {
				t.Fatal("unexpected chart-owned Secret presence")
			}
			if test.wantOwned && !strings.Contains(rendered, "kind: Secret\nmetadata:\n  name: "+test.secret+"\n  namespace: postgres\n") {
				t.Error("chart-owned Secret name or namespace changed")
			}
			if strings.Contains(rendered, "example-user") != test.wantOwned || strings.Contains(rendered, password) != test.wantOwned {
				t.Error("unexpected inline credential presence")
			}
			for _, ref := range []struct{ env, key string }{
				{env: "POSTGRES_USER", key: "username"},
				{env: "POSTGRES_PASSWORD", key: "password"},
			} {
				want := fmt.Sprintf("- name: %s\n              valueFrom:\n                secretKeyRef:\n                  name: %q\n                  key: %s\n", ref.env, test.secret, ref.key)
				if !strings.Contains(rendered, want) {
					t.Errorf("%s must reference %s in Secret %s", ref.env, ref.key, test.secret)
				}
			}
		})
	}

	t.Run("chart-owned requires a password", func(t *testing.T) {
		output, err := exec.CommandContext(t.Context(), helm, "template", "test", chart).CombinedOutput()
		if err == nil || !strings.Contains(string(output), "postgresql.auth.password is required") {
			t.Fatalf("helm template without credentials: %v\n%s", err, output)
		}
	})

	t.Run("existing Secret cannot reuse the chart-owned name", func(t *testing.T) {
		output, err := exec.CommandContext(t.Context(), helm, "template", "test", chart, "--is-upgrade",
			"--set-string", "auth.existingSecret=postgres-postgresql").CombinedOutput()
		if err == nil || !strings.Contains(string(output), "postgresql.auth.existingSecret must differ from the chart-owned Secret name") {
			t.Fatalf("helm template upgrades with the chart-owned Secret configured as external: %v\n%s", err, output)
		}
	})
}

func TestPostgreSQLDataDirectory(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm required for render checks")
	}
	chart := filepath.Join(t.TempDir(), "postgresql")
	if err := Extract(Postgresql, chart); err != nil {
		t.Fatal(err)
	}

	const (
		mountPath = "/var/lib/postgresql/data"
		pgdata    = "/var/lib/postgresql/data/pgdata"
	)
	for _, test := range []struct {
		name    string
		extra   []string
		wantPVC bool
	}{
		{name: "emptyDir"},
		{name: "persistentVolumeClaim", extra: []string{"--set", "persistence.enabled=true"}, wantPVC: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := append([]string{"template", "test", chart, "--set-string", "auth.password=example-password"}, test.extra...)
			output, err := exec.CommandContext(t.Context(), helm, args...).CombinedOutput()
			if err != nil {
				t.Fatalf("helm template: %v\n%s", err, output)
			}
			rendered := string(output)
			wantPGDATA := fmt.Sprintf("- name: PGDATA\n              value: %s\n", pgdata)
			if !strings.Contains(rendered, wantPGDATA) {
				t.Errorf("PGDATA must be %s", pgdata)
			}
			wantMount := fmt.Sprintf("volumeMounts:\n            - name: data\n              mountPath: %s\n", mountPath)
			if !strings.Contains(rendered, wantMount) {
				t.Errorf("data volume must be mounted at %s", mountPath)
			}
			if strings.Contains(rendered, "persistentVolumeClaim:") != test.wantPVC {
				t.Errorf("unexpected persistentVolumeClaim presence (want %v)", test.wantPVC)
			}
			if strings.Contains(rendered, "emptyDir:") == test.wantPVC {
				t.Errorf("unexpected emptyDir presence (want persistentVolumeClaim=%v)", test.wantPVC)
			}
		})
	}
}
