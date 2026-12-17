// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import "reflect"

// CloudConfigFormat is the bootstrap data Secret format value for cloud-init user data.
const CloudConfigFormat = "cloud-config"

// Encoding specifies the cloud-init file encoding.
// +kubebuilder:validation:Enum=base64;gzip;gzip+base64
type Encoding string

const (
	// Base64 implies the contents of the file are encoded as base64.
	Base64 Encoding = "base64"
	// Gzip implies the contents of the file are encoded with gzip.
	Gzip Encoding = "gzip"
	// GzipBase64 implies the contents of the file are first gzipped and then base64 encoded.
	GzipBase64 Encoding = "gzip+base64"
)

// File defines the input for generating write_files in cloud-init.
// +kubebuilder:validation:XValidation:rule="!(has(self.content) && has(self.contentFrom))",message="only one of content or contentFrom may be specified for a single file"
type File struct {
	// path specifies the full path on disk where to store the file.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Path string `json:"path,omitempty"`

	// owner specifies the ownership of the file, e.g. "root:root".
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Owner string `json:"owner,omitempty"`

	// permissions specifies the permissions to assign to the file, e.g. "0640".
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=16
	Permissions string `json:"permissions,omitempty"`

	// encoding specifies the encoding of the file contents.
	// +optional
	Encoding Encoding `json:"encoding,omitempty"`

	// append specifies whether to append Content to existing file if Path exists.
	// +optional
	Append *bool `json:"append,omitempty"`

	// defer determines whether writing the file is deferred until the cloud-init final stage,
	// after users are created and packages are installed.
	// +optional
	Defer *bool `json:"defer,omitempty"`

	// content is the actual content of the file.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=65536
	Content string `json:"content,omitempty"`

	// contentFrom is a referenced source of content to populate the file.
	// +optional
	ContentFrom FileSource `json:"contentFrom,omitempty,omitzero"`
}

// FileSource is a union of external source types for file data.
type FileSource struct {
	// secret represents a Secret that should populate this file.
	// +required
	Secret SecretFileSource `json:"secret,omitempty,omitzero"`
}

// IsDefined returns true if the FileSource is defined.
func (r *FileSource) IsDefined() bool {
	return !reflect.DeepEqual(r, &FileSource{})
}

// SecretFileSource adapts a Secret into a FileSource.
type SecretFileSource struct {
	// name of the Secret in the NVKEConfig's namespace to use.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name,omitempty"`

	// key is the key in the Secret's data map for this value.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Key string `json:"key,omitempty"`
}

// PasswdSource is a union of external source types for user password data.
type PasswdSource struct {
	// secret represents a Secret that should populate this password.
	// +required
	Secret SecretPasswdSource `json:"secret,omitempty,omitzero"`
}

// IsDefined returns true if the PasswdSource is defined.
func (r *PasswdSource) IsDefined() bool {
	return !reflect.DeepEqual(r, &PasswdSource{})
}

// SecretPasswdSource adapts a Secret into a PasswdSource.
type SecretPasswdSource struct {
	// name of the Secret in the NVKEConfig's namespace to use.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name,omitempty"`

	// key is the key in the Secret's data map for this value.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Key string `json:"key,omitempty"`
}

// User defines the input for a generated user in cloud-init.
// +kubebuilder:validation:XValidation:rule="!(has(self.passwd) && has(self.passwdFrom))",message="only one of passwd or passwdFrom may be specified for a single user"
type User struct {
	// name specifies the user name.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Name string `json:"name,omitempty"`

	// gecos specifies the gecos to use for the user.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Gecos string `json:"gecos,omitempty"`

	// groups specifies the additional groups for the user.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Groups string `json:"groups,omitempty"`

	// homeDir specifies the home directory to use for the user.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	HomeDir string `json:"homeDir,omitempty"`

	// inactive specifies whether to mark the user as inactive.
	// +optional
	Inactive *bool `json:"inactive,omitempty"`

	// shell specifies the user's shell.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Shell string `json:"shell,omitempty"`

	// passwd specifies a hashed password for the user.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Passwd string `json:"passwd,omitempty"`

	// passwdFrom is a referenced source of passwd to populate the passwd.
	// +optional
	PasswdFrom PasswdSource `json:"passwdFrom,omitempty,omitzero"`

	// primaryGroup specifies the primary group for the user.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	PrimaryGroup string `json:"primaryGroup,omitempty"`

	// lockPassword specifies if password login should be disabled.
	// +optional
	LockPassword *bool `json:"lockPassword,omitempty"`

	// sudo specifies a sudo role for the user.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Sudo string `json:"sudo,omitempty"`

	// sshAuthorizedKeys specifies a list of ssh authorized keys for the user.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=2048
	SSHAuthorizedKeys []string `json:"sshAuthorizedKeys,omitempty"`
}

// NTP defines input for generated ntp in cloud-init.
// +kubebuilder:validation:MinProperties=1
type NTP struct {
	// servers specifies which NTP servers to use.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=512
	Servers []string `json:"servers,omitempty"`

	// enabled specifies whether NTP should be enabled.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
}

// IsDefined returns true if the NTP config is defined.
func (r *NTP) IsDefined() bool {
	return !reflect.DeepEqual(r, &NTP{})
}

// DiskSetup defines input for generated disk_setup and fs_setup in cloud-init.
// +kubebuilder:validation:MinProperties=1
type DiskSetup struct {
	// partitions specifies the list of the partitions to setup.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	Partitions []Partition `json:"partitions,omitempty"`

	// filesystems specifies the list of file systems to setup.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	Filesystems []Filesystem `json:"filesystems,omitempty"`
}

// IsDefined returns true if the DiskSetup is defined.
func (r *DiskSetup) IsDefined() bool {
	return !reflect.DeepEqual(r, &DiskSetup{})
}

// Partition defines how to create and layout a partition.
// +kubebuilder:validation:ExactlyOneOf=layout;diskLayout
type Partition struct {
	// device is the name of the device.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Device string `json:"device,omitempty"`

	// layout specifies the device layout.
	// If true, a single partition is created for the entire device.
	// If false, do not partition or ignore existing partitioning.
	// Mutually exclusive with diskLayout.
	// +optional
	Layout *bool `json:"layout,omitempty"`

	// overwrite describes whether to skip checks and create the partition if a partition or filesystem is found on the device.
	// Default is false.
	// +optional
	Overwrite *bool `json:"overwrite,omitempty"`

	// tableType specifies the type of partition table: mbr or gpt.
	// +optional
	// +kubebuilder:validation:Enum=mbr;gpt
	TableType string `json:"tableType,omitempty"`

	// diskLayout specifies an ordered list of partitions, where each item defines the
	// percentage of disk space and optional partition type for that partition.
	// The sum of all partition percentages must not be greater than 100.
	// Mutually exclusive with layout.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:XValidation:rule="self.map(p, p.percentage).sum() <= 100",message="the sum of all partition percentages must not be greater than 100"
	DiskLayout []PartitionSpec `json:"diskLayout,omitempty"`
}

// PartitionSpec defines the size and optional type for a partition.
type PartitionSpec struct {
	// percentage of disk that the partition takes (1-100).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +required
	Percentage int32 `json:"percentage,omitempty"`

	// partitionType is the optional partition type (Linux, LinuxSwap, LinuxRAID,
	// LVM, Fat32, NTFS, LinuxExtended, or a full GPT partition GUID).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	// +kubebuilder:validation:XValidation:rule="self.matches('^(Linux|LinuxSwap|LinuxRAID|LVM|Fat32|NTFS|LinuxExtended|[0-9A-Fa-f]{8}(-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12})$')",message="partitionType must be one of Linux, LinuxSwap, LinuxRAID, LVM, Fat32, NTFS, LinuxExtended or a full GPT partition GUID"
	PartitionType string `json:"partitionType,omitempty"`
}

const (
	// PartitionTypeLinux maps to the cloud-init/Linux partition type code 83.
	PartitionTypeLinux = "Linux"
	// PartitionTypeLinuxSwap maps to the cloud-init/Linux swap partition type code 82.
	PartitionTypeLinuxSwap = "LinuxSwap"
	// PartitionTypeLinuxRAID maps to the cloud-init/Linux RAID partition type code fd.
	PartitionTypeLinuxRAID = "LinuxRAID"
	// PartitionTypeLVM maps to the cloud-init/Linux LVM partition type code 8e.
	PartitionTypeLVM = "LVM"
	// PartitionTypeFat32 maps to the cloud-init/FAT32 partition type code 0c.
	PartitionTypeFat32 = "Fat32"
	// PartitionTypeNTFS maps to the cloud-init/NTFS partition type code 07.
	PartitionTypeNTFS = "NTFS"
	// PartitionTypeLinuxExtended maps to the cloud-init/Linux extended partition type code 85.
	PartitionTypeLinuxExtended = "LinuxExtended"
)

// Filesystem defines a file system to be created via cloud-init fs_setup.
type Filesystem struct {
	// device specifies the device name.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Device string `json:"device,omitempty"`

	// filesystem specifies the file system type.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Filesystem string `json:"filesystem,omitempty"`

	// label specifies the file system label to be used.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Label string `json:"label,omitempty"`

	// partition specifies the partition to use ("auto|any", "auto", "any", "none", or a partition number).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Partition string `json:"partition,omitempty"`

	// overwrite defines whether to overwrite any existing filesystem.
	// +optional
	Overwrite *bool `json:"overwrite,omitempty"`

	// replaceFS instructs cloud-init to replace a file system of the given type.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	ReplaceFS string `json:"replaceFS,omitempty"`

	// extraOpts defines extra options to pass when creating the file system.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	ExtraOpts []string `json:"extraOpts,omitempty"`
}

// MountPoints defines input for generated mounts in cloud-init.
// +kubebuilder:validation:MinItems=1
// +kubebuilder:validation:MaxItems=100
// +kubebuilder:validation:items:MinLength=1
// +kubebuilder:validation:items:MaxLength=512
type MountPoints []string

// Arg represents a command-line argument with a name and a value.
type Arg struct {
	// name is the flag name without leading dashes.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`
	Name string `json:"name,omitempty"`

	// value is the flag value.
	// +required
	// +kubebuilder:validation:MinLength=0
	// +kubebuilder:validation:MaxLength=1024
	Value *string `json:"value,omitempty"`
}
