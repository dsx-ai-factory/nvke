// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

const testCommand = "echo test-command"

func TestRunPreKubeadmCommands(t *testing.T) {
	tests := []struct {
		name         string
		commands     []string
		failOn       string
		failOutput   string
		wantCommands []string
		wantErr      string
	}{
		{
			name: "nil does nothing",
		},
		{
			name:         "commands run in order",
			commands:     []string{"first", "second", "third"},
			wantCommands: []string{"first", "second", "third"},
		},
		{
			name:         "the first failing command stops the run",
			commands:     []string{"first", "fail", "never"},
			failOn:       "fail",
			failOutput:   "it broke",
			wantCommands: []string{"first", "fail"},
			wantErr:      "host customization command 2 (fail) failed: exit status 1: it broke",
		},
		{
			name:     "an empty command is refused before any command runs",
			commands: []string{"first", "   "},
			wantErr:  "host customization command 2 is empty",
		},
		{
			name:         "the error includes the command text",
			commands:     []string{testCommand},
			failOn:       testCommand,
			failOutput:   "failed",
			wantCommands: []string{testCommand},
			wantErr:      "host customization command 1 (" + testCommand + ") failed",
		},
		{
			name:         "long output in the error is cut",
			commands:     []string{"fail"},
			failOn:       "fail",
			failOutput:   strings.Repeat("x", hostCustomizationStatusOutputLimit+100),
			wantCommands: []string{"fail"},
			wantErr:      "host customization command 1 (fail) failed: exit status 1: " + strings.Repeat("x", hostCustomizationStatusOutputLimit) + "...",
		},
		{
			name:         "the cut does not split a multi-byte character",
			commands:     []string{"fail"},
			failOn:       "fail",
			failOutput:   "a" + strings.Repeat("é", hostCustomizationStatusOutputLimit),
			wantCommands: []string{"fail"},
			wantErr: "host customization command 1 (fail) failed: exit status 1: a" +
				strings.Repeat("é", hostCustomizationStatusOutputLimit/2-1) + "...",
		},
		{
			name:         "invalid UTF-8 in the output is replaced",
			commands:     []string{"fail"},
			failOn:       "fail",
			failOutput:   " ab\xffcd\n",
			wantCommands: []string{"fail"},
			wantErr:      "host customization command 1 (fail) failed: exit status 1: ab" + string(utf8.RuneError) + "cd",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := newKubeadmFileTestServer(t)
			var ran []string
			server.Runner = hostCustomizationRunner(t, &ran, tc.failOn, tc.failOutput)

			err := server.runPreKubeadmCommands(tc.commands)

			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			}
			assert.Equal(t, tc.wantCommands, ran)
		})
	}
}

func TestProcessKubeadmInit_WritesFilesBeforeRunningCommands(t *testing.T) {
	server := newKubeadmFileTestServer(t)
	server.NodeStatus = &NodeStatus{Status: PendingStatus, Phase: InitPhase, Role: ControlPlaneRole}
	path := filepath.Join(server.RootPath, "etc", "seen.conf")
	var sawFile bool
	server.Runner = &MockRunner{
		Runners: []runner{
			func(name string, _ []string, _ *nvkeutils.CommandOptions) (bool, []byte, error) {
				switch name {
				case hostCustomizationShell:
					_, err := os.Stat(path)
					sawFile = err == nil
					return true, nil, nil
				case "kubeadm":
					return true, []byte(initOutput), nil
				}
				return false, nil, nil
			},
		},
	}

	server.processKubeadmInit([]string{"init", "--upload-certs"}, &pb.KubeadmInitRequest{
		NoCniInstall:       true,
		Files:              []*pb.File{hostCustomizationFile("/etc/seen.conf", "x")},
		PreKubeadmCommands: []string{"check"},
	})

	assert.Equal(t, ReadyStatus, server.NodeStatus.Status)
	assert.True(t, sawFile, "files are written before the first command runs")
}

func hostCustomizationFile(path, content string) *pb.File {
	return &pb.File{Path: path, Content: []byte(content), Mode: 0o644, Owner: "root:root"}
}

func hostCustomizationRunner(t *testing.T, commands *[]string, failOn, failOutput string) *MockRunner {
	t.Helper()
	return &MockRunner{
		Runners: []runner{
			func(name string, args []string, _ *nvkeutils.CommandOptions) (bool, []byte, error) {
				switch name {
				case hostCustomizationShell:
					require.Len(t, args, 2)
					require.Equal(t, hostCustomizationShellFlag, args[0])
					*commands = append(*commands, args[1])
					if failOn != "" && args[1] == failOn {
						return true, []byte(failOutput), errors.New("exit status 1")
					}
					return true, []byte("ok"), nil
				case "kubeadm":
					*commands = append(*commands, args[0])
					return true, []byte(initOutput), nil
				}
				return false, nil, nil
			},
		},
	}
}
