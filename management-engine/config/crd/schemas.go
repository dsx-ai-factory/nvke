// SPDX-License-Identifier: Apache-2.0

// Package crd embeds datastore schemas used to generate public API documentation.
package crd

import "embed"

// Schemas contains the generated CRDs included in this build.
//
//go:embed bases/*.yaml
var Schemas embed.FS
