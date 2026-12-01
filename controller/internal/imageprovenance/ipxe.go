// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imageprovenance

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// bootScript is what the verifier reads from a MachineImage's iPXE script.
// imageURL is not checked: imageSHA binds the bytes wherever they come from.
type bootScript struct {
	imagerURL string
	imageURL  string
	imageSHA  string
}

const (
	imageSHAArg     = "image_sha"
	imageURLArg     = "image_url"
	diskStrategyArg = "disk_strategy"

	// cloudInitArg is the one argument that may use an iPXE variable, as
	// NVKR's renderer writes it; NICo sets cloudinit-url at boot.
	cloudInitArg = "ds=nocloud-net;s=${cloudinit-url}"

	// maxChainLine leaves room in the kernel command line (2048 bytes on
	// x86 and arm64, cut at a word by the EFI stub) for the console argument
	// NICo adds and for cloudinit-url's value.
	maxChainLine = 1024
)

var (
	// strategyAction is the only template action CreateMachine fills in, with
	// a closed set of values. It may only be the whole value of disk_strategy,
	// so rendering cannot change any other argument.
	strategyAction = regexp.MustCompile(`\{\{ ?\.DiskSelectionStrategy ?\}\}`)

	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
	word      = regexp.MustCompile(`^[A-Za-z]*$`)
)

// parseScript accepts only a #!ipxe header, comments, one chain to the imager
// carrying image_url and image_sha, and an optional bare boot. Anything else
// could change what boots after the check, so it is refused.
func parseScript(script string) (bootScript, error) {
	if err := checkStrategyActions(script); err != nil {
		return bootScript{}, err
	}
	// The longest value CreateMachine renders, so the length check holds for all.
	text := strategyAction.ReplaceAllLiteralString(script, string(db.DiskSelectionStrategySmallest))
	if strings.Contains(text, "{{") || strings.Contains(text, "}}") {
		return bootScript{}, errors.New("the script uses a template action other than {{ .DiskSelectionStrategy }}")
	}
	lines := strings.Split(text, "\n")
	if strings.TrimSuffix(lines[0], "\r") != "#!ipxe" {
		return bootScript{}, errors.New("the script does not begin with a #!ipxe line")
	}

	var boot bootScript
	chained := false
	for i, raw := range lines[1:] {
		lineNo := i + 2
		raw = strings.TrimSuffix(raw, "\r")
		if err := checkCharacters(raw); err != nil {
			return bootScript{}, fmt.Errorf("line %d: %w", lineNo, err)
		}
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if err := checkTerminators(fields[1:]); err != nil {
			return bootScript{}, fmt.Errorf("line %d: %w", lineNo, err)
		}
		switch fields[0] {
		case "chain":
			if chained {
				return bootScript{}, fmt.Errorf("line %d: the script chains more than once", lineNo)
			}
			if len(line) > maxChainLine {
				return bootScript{}, fmt.Errorf("line %d: the chain command is %d bytes, more than %d", lineNo, len(line), maxChainLine)
			}
			parsed, err := parseChain(fields[1:])
			if err != nil {
				return bootScript{}, fmt.Errorf("line %d: %w", lineNo, err)
			}
			boot = parsed
			chained = true
		case "boot":
			if !chained || len(fields) != 1 {
				return bootScript{}, fmt.Errorf("line %d: boot is allowed only on its own, after the chain command", lineNo)
			}
		default:
			return bootScript{}, fmt.Errorf("line %d: command %q is not allowed; a verified script only chains the imager", lineNo, fields[0])
		}
	}
	if !chained {
		return bootScript{}, errors.New("the script never chains an imager")
	}
	return boot, nil
}

// checkStrategyActions requires every strategy action to be the whole value
// of a disk_strategy argument.
func checkStrategyActions(script string) error {
	for _, loc := range strategyAction.FindAllStringIndex(script, -1) {
		before, after := script[:loc[0]], script[loc[1]:]
		prefix := " " + diskStrategyArg + "="
		if !strings.HasSuffix(strings.ReplaceAll(before, "\t", " "), prefix) ||
			(after != "" && !strings.ContainsAny(after[:1], " \t\r\n")) {
			return fmt.Errorf("{{ .DiskSelectionStrategy }} may only be the whole value of %s", diskStrategyArg)
		}
	}
	return nil
}

// checkCharacters refuses what iPXE reads differently from a whitespace
// split: control characters, non-ASCII (Go also splits on Unicode spaces),
// quotes and backslashes (line continuation).
func checkCharacters(line string) error {
	for _, r := range line {
		if (r < 0x20 && r != '\t') || r == 0x7f {
			return fmt.Errorf("control character %U is not allowed", r)
		}
		if r > 0x7f {
			return fmt.Errorf("character %U is not allowed; the script must be ASCII", r)
		}
	}
	if strings.ContainsAny(line, "\"'`\\") {
		return errors.New("quotes and backslashes are not allowed")
	}
	return nil
}

// checkTerminators refuses the words that end an iPXE command early (iPXE's
// command_terminator): one starting with # begins a comment, and ||, && and ;
// start another command.
func checkTerminators(words []string) error {
	for _, word := range words {
		if word == "||" || word == "&&" || word == ";" {
			return fmt.Errorf("operator %q is not allowed", word)
		}
		if strings.HasPrefix(word, "#") {
			return fmt.Errorf("%q starts an iPXE comment, which hides the words after it", word)
		}
	}
	return nil
}

func parseChain(args []string) (bootScript, error) {
	if len(args) == 0 {
		return bootScript{}, errors.New("chain names no imager")
	}
	if strings.HasPrefix(args[0], "-") {
		return bootScript{}, fmt.Errorf("chain option %q is not allowed", args[0])
	}
	if strings.Contains(args[0], "${") {
		return bootScript{}, errors.New("the imager URL must be literal, not an iPXE variable")
	}

	boot := bootScript{imagerURL: args[0]}
	counts := map[string]int{}
	for _, arg := range args[1:] {
		if arg == cloudInitArg {
			counts[cloudInitArg]++
			continue
		}
		key, value, err := chainArg(arg)
		if err != nil {
			return bootScript{}, err
		}
		counts[key]++
		switch key {
		case imageSHAArg, imageURLArg:
			if counts[cloudInitArg] > 0 {
				// cloudinit-url's length is unknown until boot, and the kernel
				// drops the words after its command-line limit.
				return bootScript{}, fmt.Errorf("%s must come before %s", key, cloudInitArg)
			}
			if key == imageSHAArg {
				boot.imageSHA = value
			} else {
				boot.imageURL = value
			}
		case diskStrategyArg:
			if !word.MatchString(value) {
				return bootScript{}, fmt.Errorf("%s %q is not a strategy name", diskStrategyArg, value)
			}
		}
	}
	switch {
	case counts[imageSHAArg] != 1:
		return bootScript{}, fmt.Errorf("chain carries %s %d times, want exactly once", imageSHAArg, counts[imageSHAArg])
	case counts[imageURLArg] != 1 || boot.imageURL == "":
		return bootScript{}, fmt.Errorf("chain must carry one non-empty %s", imageURLArg)
	case counts[diskStrategyArg] > 1 || counts[cloudInitArg] > 1:
		return bootScript{}, fmt.Errorf("chain carries %s or %s more than once", diskStrategyArg, cloudInitArg)
	case !sha256Hex.MatchString(boot.imageSHA):
		return bootScript{}, fmt.Errorf("%s must be 64 lowercase hex characters", imageSHAArg)
	}
	return boot, nil
}

// isChainArg reports whether a verified chain may pass the imager key: the
// kernel arguments and imager settings NVKR's renderer emits
// (dsx-ai-factory/nvkr inputs/catalogs/nvke/machineimage).
func isChainArg(key string) bool {
	switch key {
	case "console", "pci", "reboot", "loglevel", "iommu", "intel_iommu", "iommu.passthrough",
		imageURLArg, imageSHAArg, diskStrategyArg, "update_grub_template", "update_grub_cfg":
		return true
	default:
		return false
	}
}

// imagerNames are the names the qualified imager looks for in each word of
// its command line, by substring; the last match wins. Some replace the disk
// (image_distro_name) or the cloud-init source.
func imagerNames() []string {
	return []string{
		"bootfs_uuid", "console", "disk_strategy", "ds=nocloud-net;s", "efifs_uuid",
		"image_auth_token", "image_auth_type", "image_disk", "image_distro_name",
		"image_distro_release", "image_distro_version", "image_sha", "image_url",
		"nvme", "rootfs_label", "rootfs_uuid", "update_grub_cfg", "update_grub_template",
	}
}

// chainArg splits an allow-listed key=value argument, refusing one the imager
// would also read as another setting.
func chainArg(arg string) (string, string, error) {
	if strings.Contains(arg, "${") {
		return "", "", fmt.Errorf("argument %q uses an iPXE variable; only %s may", arg, cloudInitArg)
	}
	key, value, found := strings.Cut(arg, "=")
	if !found || !isChainArg(key) {
		return "", "", fmt.Errorf("argument %q is not one a verified script may pass", arg)
	}
	for _, name := range imagerNames() {
		if name != key && strings.Contains(arg, name) {
			return "", "", fmt.Errorf("argument %q contains %q, which the imager would also read", arg, name)
		}
	}
	return key, value, nil
}
