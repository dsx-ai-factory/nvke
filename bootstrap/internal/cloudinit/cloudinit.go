// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cloudinit

import (
	"bytes"
	"encoding/json"
	"fmt"

	"go.yaml.in/yaml/v3"

	bootstrapv1 "github.com/dsx-ai-factory/nvke/bootstrap/api/v1alpha1"
)

// Input defines all inputs used to render cloud-init user data.
type Input struct {
	ClusterName  string
	MachineName  string
	WriteFiles   []bootstrapv1.File
	BootCommands []string
	RunCommands  []string
	Users        []bootstrapv1.User
	NTP          bootstrapv1.NTP
	DiskSetup    bootstrapv1.DiskSetup
	Mounts       []bootstrapv1.MountPoints
}

// cloudConfig and its child types mirror cloud-init's snake_case YAML schema
// and omit Kubernetes-only Secret reference fields (ContentFrom, PasswdFrom).
// Field order is preserved by yaml/v3 so write_files precedes runcmd, matching
// cloud-init's execution order and CAPD's document-order cloud-init parser.
type cloudConfig struct {
	BootCmd    []string                  `yaml:"bootcmd,omitempty"`
	WriteFiles []cloudFile               `yaml:"write_files,omitempty"`
	DiskSetup  map[string]cloudDiskSetup `yaml:"disk_setup,omitempty"`
	FSSetup    []cloudFSSetup            `yaml:"fs_setup,omitempty"`
	Mounts     [][]string                `yaml:"mounts,omitempty"`
	Users      []cloudUser               `yaml:"users,omitempty"`
	NTP        cloudNTP                  `yaml:"ntp,omitempty"`
	RunCmd     []string                  `yaml:"runcmd,omitempty"`
}

type cloudFile struct {
	Path        string `yaml:"path"`
	Owner       string `yaml:"owner,omitempty"`
	Permissions string `yaml:"permissions,omitempty"`
	Encoding    string `yaml:"encoding,omitempty"`
	Append      *bool  `yaml:"append,omitempty"`
	Defer       *bool  `yaml:"defer,omitempty"`
	Content     string `yaml:"content"`
}

type cloudNTP struct {
	Enabled *bool    `yaml:"enabled,omitempty"`
	Servers []string `yaml:"servers,omitempty"`
}

type cloudUser struct {
	Name              string   `yaml:"name"`
	Passwd            string   `yaml:"passwd,omitempty"`
	Gecos             string   `yaml:"gecos,omitempty"`
	Groups            string   `yaml:"groups,omitempty"`
	HomeDir           string   `yaml:"homedir,omitempty"`
	Inactive          *bool    `yaml:"inactive,omitempty"`
	LockPassword      *bool    `yaml:"lock_passwd,omitempty"`
	Shell             string   `yaml:"shell,omitempty"`
	PrimaryGroup      string   `yaml:"primary_group,omitempty"`
	Sudo              string   `yaml:"sudo,omitempty"`
	SSHAuthorizedKeys []string `yaml:"ssh_authorized_keys,omitempty"`
}

type cloudDiskSetup struct {
	TableType string `yaml:"table_type,omitempty"`
	Layout    any    `yaml:"layout,omitempty"`
	Overwrite *bool  `yaml:"overwrite,omitempty"`
}

type cloudFSSetup struct {
	Label      string   `yaml:"label,omitempty"`
	Filesystem string   `yaml:"filesystem"`
	Device     string   `yaml:"device"`
	Partition  string   `yaml:"partition,omitempty"`
	Overwrite  *bool    `yaml:"overwrite,omitempty"`
	ReplaceFS  string   `yaml:"replace_fs,omitempty"`
	ExtraOpts  []string `yaml:"extra_opts,omitempty"`
}

// Render generates cloud-config user data, exposing nvke.cluster_name and
// nvke.machine_name in cloud-init's Jinja context.
func Render(in Input) ([]byte, error) {
	nvkeVars, err := json.Marshal(map[string]string{
		"cluster_name": in.ClusterName,
		"machine_name": in.MachineName,
	})
	if err != nil {
		return nil, fmt.Errorf("marshaling nvke Jinja variables: %w", err)
	}

	doc := cloudConfig{
		BootCmd:    in.BootCommands,
		WriteFiles: buildWriteFiles(in.WriteFiles),
		DiskSetup:  buildDiskSetup(in.DiskSetup.Partitions),
		FSSetup:    buildFSSetup(in.DiskSetup.Filesystems),
		Mounts:     buildMounts(in.Mounts),
		Users:      buildUsers(in.Users),
		NTP: cloudNTP{
			Enabled: in.NTP.Enabled,
			Servers: in.NTP.Servers,
		},
		RunCmd: in.RunCommands,
	}

	var body bytes.Buffer
	enc := yaml.NewEncoder(&body)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("marshaling cloud-config YAML: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("closing cloud-config YAML encoder: %w", err)
	}

	header := fmt.Sprintf("## template: jinja\n#cloud-config\n# {%% set nvke = %s %%}\n", nvkeVars)
	out := make([]byte, 0, len(header)+body.Len())
	out = append(out, header...)
	out = append(out, body.Bytes()...)
	return out, nil
}

func buildWriteFiles(files []bootstrapv1.File) []cloudFile {
	if len(files) == 0 {
		return nil
	}
	out := make([]cloudFile, 0, len(files))
	for _, f := range files {
		out = append(out, cloudFile{
			Path:        f.Path,
			Owner:       f.Owner,
			Permissions: f.Permissions,
			Encoding:    string(f.Encoding),
			Append:      f.Append,
			Defer:       f.Defer,
			Content:     f.Content,
		})
	}
	return out
}

func buildUsers(users []bootstrapv1.User) []cloudUser {
	if len(users) == 0 {
		return nil
	}
	out := make([]cloudUser, 0, len(users))
	for _, u := range users {
		out = append(out, cloudUser{
			Name:              u.Name,
			Passwd:            u.Passwd,
			Gecos:             u.Gecos,
			Groups:            u.Groups,
			HomeDir:           u.HomeDir,
			Inactive:          u.Inactive,
			LockPassword:      u.LockPassword,
			Shell:             u.Shell,
			PrimaryGroup:      u.PrimaryGroup,
			Sudo:              u.Sudo,
			SSHAuthorizedKeys: u.SSHAuthorizedKeys,
		})
	}
	return out
}

// buildDiskSetup reshapes the CRD's partition slice into cloud-init's device-keyed map
// and collapses the mutually exclusive layout/diskLayout fields into cloud-init's polymorphic layout.
func buildDiskSetup(partitions []bootstrapv1.Partition) map[string]cloudDiskSetup {
	if len(partitions) == 0 {
		return nil
	}
	out := make(map[string]cloudDiskSetup, len(partitions))
	for _, p := range partitions {
		var layout any = p.Layout
		if len(p.DiskLayout) > 0 {
			items := make([]any, 0, len(p.DiskLayout))
			for _, s := range p.DiskLayout {
				if s.PartitionType != "" {
					items = append(items, []any{s.Percentage, cloudInitPartitionType(s.PartitionType)})
				} else {
					items = append(items, s.Percentage)
				}
			}
			layout = items
		}
		out[p.Device] = cloudDiskSetup{
			TableType: p.TableType,
			Layout:    layout,
			Overwrite: p.Overwrite,
		}
	}
	return out
}

func buildFSSetup(filesystems []bootstrapv1.Filesystem) []cloudFSSetup {
	if len(filesystems) == 0 {
		return nil
	}
	out := make([]cloudFSSetup, 0, len(filesystems))
	for _, fs := range filesystems {
		out = append(out, cloudFSSetup{
			Label:      fs.Label,
			Filesystem: fs.Filesystem,
			Device:     fs.Device,
			Partition:  fs.Partition,
			Overwrite:  fs.Overwrite,
			ReplaceFS:  fs.ReplaceFS,
			ExtraOpts:  fs.ExtraOpts,
		})
	}
	return out
}

func buildMounts(mounts []bootstrapv1.MountPoints) [][]string {
	if len(mounts) == 0 {
		return nil
	}
	out := make([][]string, 0, len(mounts))
	for _, m := range mounts {
		out = append(out, []string(m))
	}
	return out
}

func cloudInitPartitionType(partitionType string) string {
	switch partitionType {
	case bootstrapv1.PartitionTypeLinux:
		return "83"
	case bootstrapv1.PartitionTypeLinuxSwap:
		return "82"
	case bootstrapv1.PartitionTypeLinuxRAID:
		return "fd"
	case bootstrapv1.PartitionTypeLVM:
		return "8e"
	case bootstrapv1.PartitionTypeFat32:
		return "0c"
	case bootstrapv1.PartitionTypeNTFS:
		return "07"
	case bootstrapv1.PartitionTypeLinuxExtended:
		return "85"
	default:
		return partitionType
	}
}
