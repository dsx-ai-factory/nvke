// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

const (
	hostCustomizationShell             = "/bin/sh"
	hostCustomizationShellFlag         = "-c"
	hostCustomizationStatusOutputLimit = 16 * 1024
)

// runPreKubeadmCommands executes commands as root, in order. A command that fails
// stops the run. Commands must be idempotent because they may be re-executed during
// provisioning retries.
func (s *NodeAgentServer) runPreKubeadmCommands(commands []string) error {
	for i, command := range commands {
		if strings.TrimSpace(command) == "" {
			return fmt.Errorf("host customization command %d is empty", i+1)
		}
	}

	for i, command := range commands {
		slog.Info("running host customization command", "command_number", i+1, "command_count", len(commands))
		output, err := s.Runner.Run(hostCustomizationShell, []string{hostCustomizationShellFlag, command},
			&nvkeutils.CommandOptions{})
		// Invalid bytes are replaced because a failed command's output goes in the node
		// status, which the controller reads over gRPC, and proto3 strings must be valid
		// UTF-8. Output from successful commands is only logged.
		text := strings.TrimSpace(strings.ToValidUTF8(string(output), string(utf8.RuneError)))
		if err != nil {
			slog.Error("host customization command failed", "command_number", i+1, "err", err, "output", text)
			shown := text
			if len(shown) > hostCustomizationStatusOutputLimit {
				cut := hostCustomizationStatusOutputLimit
				for cut > 0 && !utf8.RuneStart(shown[cut]) {
					cut--
				}
				shown = shown[:cut] + "..."
			}
			return fmt.Errorf("host customization command %d (%s) failed: %w: %s", i+1, command, err, shown)
		}
		slog.Info("host customization command succeeded", "command_number", i+1, "output", text)
	}
	return nil
}
