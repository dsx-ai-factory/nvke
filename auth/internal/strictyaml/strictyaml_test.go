// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package strictyaml_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/auth/internal/strictyaml"
)

type config struct {
	Kind         string   `json:"kind"`
	PathPrefixes []string `json:"pathPrefixes"`
}

func TestDecode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		raw     string
		want    config
		wantErr string
	}{
		{name: "one document", raw: "kind: K\npathPrefixes: [/a]\n", want: config{Kind: "K", PathPrefixes: []string{"/a"}}},
		{name: "an empty file", raw: "", wantErr: "test.yaml is empty"},
		{name: "only a comment", raw: "# nothing\n", wantErr: "test.yaml is empty"},
		{name: "two documents", raw: "kind: A\n---\nkind: B\n", wantErr: "test.yaml contains more than one YAML document"},
		{name: "malformed YAML", raw: "kind: [", wantErr: "parse test.yaml: yaml:"},
		{name: "an unknown key", raw: "kind: K\nmode: x\n", wantErr: `parse test.yaml: unknown field "mode"`},
		{
			name:    "a case-mismatched key",
			raw:     "kind: K\npathPrefixes: [/a]\npathprefixes: []\n",
			wantErr: `parse test.yaml: unknown field "pathprefixes"`,
		},
		{
			name:    "a duplicate key",
			raw:     "kind: A\nkind: B\n",
			wantErr: `parse test.yaml: line 2: duplicate key "kind"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var got config
			err := strictyaml.Decode("test.yaml", []byte(tt.raw), &got)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDecodeCollidingKeyTypes(t *testing.T) {
	t.Parallel()

	type mapConfig struct {
		Anchor bool              `json:"anchor,omitempty"`
		Items  map[string]string `json:"items"`
	}

	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{name: "bool and quoted string", raw: "items:\n  true: a\n  \"true\": b\n", wantErr: `line 3: duplicate key "true"`},
		{name: "int and quoted string", raw: "items:\n  1: a\n  \"1\": b\n", wantErr: `line 3: duplicate key "1"`},
		{name: "octal 0o10 and quoted string", raw: "items:\n  0o10: a\n  \"8\": b\n", wantErr: `line 3: duplicate key "8"`},
		{name: "octal 010 and quoted string", raw: "items:\n  010: a\n  \"8\": b\n", wantErr: `line 3: duplicate key "8"`},
		{name: "hex and quoted string", raw: "items:\n  0x10: a\n  \"16\": b\n", wantErr: `line 3: duplicate key "16"`},
		{name: "float and int", raw: "items:\n  1.0: a\n  1: b\n", wantErr: `line 3: duplicate key "1"`},
		{name: "float and quoted string", raw: "items:\n  1.0: a\n  \"1\": b\n", wantErr: `line 3: duplicate key "1"`},
		{name: "null and quoted string", raw: "items:\n  null: a\n  \"null\": b\n", wantErr: `line 3: duplicate key "null"`},
		{name: "aliased colliding key", raw: "anchor: &k true\nitems:\n  *k: a\n  \"true\": b\n", wantErr: `line 4: duplicate key "true"`},
		{name: "non-scalar key", raw: "items:\n  [a]: b\n", wantErr: "line 2: non-scalar map key"},
		{name: "duplicate merge key", raw: "items:\n  <<: &a {x: \"1\"}\n  <<: *a\n", wantErr: `line 3: duplicate key "<<"`},
		{name: "invalid merge key target", raw: "items:\n  <<: not-a-map\n", wantErr: "line 2: merge key requires a mapping or sequence of mappings"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var got mapConfig
			err := strictyaml.Decode("collision.yaml", []byte(tt.raw), &got)
			assert.ErrorContains(t, err, "parse collision.yaml: "+tt.wantErr)
		})
	}
}

func TestDecodeYAMLFeatures(t *testing.T) {
	t.Parallel()

	type mapConfig struct {
		Base  map[string]string `json:"base,omitempty"`
		Items map[string]string `json:"items"`
	}

	t.Run("keeps YAML 1.1 boolean words as strings", func(t *testing.T) {
		t.Parallel()

		var got mapConfig
		err := strictyaml.Decode("test.yaml", []byte("items:\n  yes: a\n  no: b\n  on: c\n  off: d\n  \"true\": e\n"), &got)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"yes":  "a",
			"no":   "b",
			"on":   "c",
			"off":  "d",
			"true": "e",
		}, got.Items)
	})

	t.Run("supports anchors and merge keys with override", func(t *testing.T) {
		t.Parallel()

		raw := "base: &b\n  a: \"1\"\n  b: \"2\"\nitems:\n  <<: *b\n  b: \"3\"\n  c: \"4\"\n"
		var got mapConfig
		err := strictyaml.Decode("test.yaml", []byte(raw), &got)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"a": "1", "b": "3", "c": "4"}, got.Items)
	})

	t.Run("allows DAG alias reuse", func(t *testing.T) {
		t.Parallel()

		var got config
		err := strictyaml.Decode("test.yaml", []byte("kind: &k K\npathPrefixes: [*k, *k]\n"), &got)
		require.NoError(t, err)
		assert.Equal(t, config{Kind: "K", PathPrefixes: []string{"K", "K"}}, got)
	})

	t.Run("rejects cyclic alias", func(t *testing.T) {
		t.Parallel()

		var got any
		err := strictyaml.Decode("test.yaml", []byte("&a [*a]\n"), &got)
		assert.ErrorContains(t, err, "parse test.yaml: line 1: cyclic YAML alias")
	})
}
