// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package naming

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// MaxGeneratedNodeNameLength is the Kubernetes limit for Node object names.
	MaxGeneratedNodeNameLength = 63
	// NodeNameSuffixLength is the width of the decimal suffix the controller assigns (%04d).
	NodeNameSuffixLength = 4
	// NodeNameSuffixModulo is the exclusive upper bound for random suffix selection (Intn).
	NodeNameSuffixModulo   = 10000
	nodeNameSeparatorCount = 2

	// GeneratedNodeNameFormat documents the controller node naming contract for error messages.
	GeneratedNodeNameFormat = "<cluster name>-<nodeNamePrefix>-<4-digit-suffix>"
	// formatNodeNameTemplate is the template for FormatNodeName.
	formatNodeNameTemplate = "%s-%s-%0*d"
)

// FormatNodeName formats a node name as {cluster}-{prefix}-{suffix}.
// Example: "mycluster-cp-0123"
func FormatNodeName(clusterName, prefix string, suffix int) string {
	return fmt.Sprintf(formatNodeNameTemplate, clusterName, prefix, NodeNameSuffixLength, suffix)
}

// GenerateNodeName returns a unique node name using a random suffix, retrying on collision.
func GenerateNodeName(existingNames []string, clusterName, prefix string, randIntn func(int) int) string {
	for {
		name := FormatNodeName(clusterName, prefix, randIntn(NodeNameSuffixModulo))
		if !slices.Contains(existingNames, name) {
			return name
		}
	}
}

// MaxNodeNamePrefixLen returns the maximum allowed len(nodeNamePrefix) for a cluster name.
func MaxNodeNamePrefixLen(clusterName string) int {
	return MaxGeneratedNodeNameLength - len(clusterName) - nodeNameSeparatorCount - NodeNameSuffixLength
}

// ValidateClusterNameForNodeNaming rejects cluster names that leave no room for a nodeNamePrefix
// in the generated node name format.
func ValidateClusterNameForNodeNaming(clusterName string) error {
	if MaxNodeNamePrefixLen(clusterName) >= 1 {
		return nil
	}
	return fmt.Errorf(
		"cluster name %q is too long (%d chars): node names use format %q and must fit within %d characters",
		clusterName, len(clusterName), GeneratedNodeNameFormat, MaxGeneratedNodeNameLength,
	)
}

// ValidateNodeNamePrefix rejects prefixes that would produce node names longer than 63 characters
// or that are not valid RFC 1123 subdomains, since FormatNodeName embeds the prefix in a node name.
// The prefix is validated exactly as given, because callers store and format it without trimming.
func ValidateNodeNamePrefix(clusterName, prefix string) error {
	if err := ValidateClusterNameForNodeNaming(clusterName); err != nil {
		return err
	}
	if strings.TrimSpace(prefix) == "" {
		return fmt.Errorf("nodeNamePrefix must not be empty")
	}
	maxLen := MaxNodeNamePrefixLen(clusterName)
	if len(prefix) > maxLen {
		// generate a dummy name to check the length
		result := FormatNodeName(clusterName, prefix, 0)
		return fmt.Errorf(
			"nodeNamePrefix %q is too long for cluster %q: generated node names use format %q; max prefix length is %d, but got %d (resulting name %q would be %d characters; limit is %d)",
			prefix, clusterName, GeneratedNodeNameFormat, maxLen, len(prefix), result, len(result), MaxGeneratedNodeNameLength,
		)
	}
	if problems := validation.IsDNS1123Subdomain(prefix); len(problems) > 0 {
		return fmt.Errorf(
			"nodeNamePrefix %q is invalid: generated node names use format %q and must be RFC 1123 subdomains: %s",
			prefix, GeneratedNodeNameFormat, strings.Join(problems, "; "),
		)
	}
	return nil
}
