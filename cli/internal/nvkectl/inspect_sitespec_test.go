// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkectl

import (
	"strings"
	"testing"
)

func TestInspectSiteSpec(t *testing.T) {
	spec := siteSpecWithTrustDomain(t)
	stdout, stderr, err := runGenerate(t, "inspect", "sitespec", spec)
	if err != nil {
		t.Fatal(err)
	}
	if stderr != "" {
		t.Errorf("a spec that sets spire.trustDomain warns: %s", stderr)
	}
	want := "SITE_NAME='my-tier0-site'\nSITE_VIP='10.10.50.10'\nSITE_TRUST_DOMAIN='my-tier0-site.nke.local'\n"
	if stdout != want {
		t.Errorf("got:\n%s\nwant:\n%s", stdout, want)
	}
	stdout, stderr, err = runGenerate(t, "inspect", "sitespec", generatedSiteSpec(t))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "SITE_TRUST_DOMAIN='my-tier0-site.nvke.local'") || !strings.Contains(stderr, "spire.trustDomain is not set; using my-tier0-site.nvke.local") {
		t.Errorf("default trust domain: stdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if _, _, err := runGenerate(t, "inspect", "sitespec", "/nonexistent/sitespec.yaml"); err == nil || !strings.Contains(err.Error(), "nonexistent") {
		t.Errorf("missing file: %v", err)
	}
}
