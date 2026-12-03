// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package container

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"

	"github.com/mohae/deepcopy"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/runsc/cgroup"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/specutils"
)

// forkMountSpec keeps workspace eligibility in the trusted seed spec.
func forkMountSpec(seed *specs.Spec, mounts []specs.Mount) (*specs.Spec, error) {
	spec := deepcopy.Copy(seed).(*specs.Spec)
	seen := make(map[string]bool)
	for _, mount := range mounts {
		if mount.Type != "bind" || !filepath.IsAbs(mount.Source) || !path.IsAbs(mount.Destination) || path.Clean(mount.Destination) != mount.Destination || mount.Destination == "/" {
			return nil, fmt.Errorf("fork workspace requires an absolute host bind and canonical non-root target")
		}
		if seen[mount.Destination] {
			return nil, fmt.Errorf("duplicate fork workspace %q", mount.Destination)
		}
		seen[mount.Destination] = true
		info, err := os.Stat(mount.Source)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("fork workspace source %q must be an existing directory", mount.Source)
		}
		for _, option := range mount.Options {
			switch option {
			case "bind", "rbind", "ro", "rw", "nosuid", "nodev", "noexec", "noatime":
			default:
				return nil, fmt.Errorf("unsupported fork workspace option %q", option)
			}
		}
		if slices.Contains(mount.Options, "ro") && slices.Contains(mount.Options, "rw") {
			return nil, fmt.Errorf("conflicting access modes for %q", mount.Destination)
		}
		found := false
		for i, slot := range spec.Mounts {
			if slot.Destination == mount.Destination && slot.Type == "tmpfs" {
				spec.Mounts[i] = mount
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("fork workspace %q is not a seed tmpfs slot", mount.Destination)
		}
	}
	return spec, nil
}

// mountForkWorkspaces runs while guest tasks are paused. It uses the normal
// isolated gofer and existing per-container cleanup, never a shared file server.
func (c *Container) mountForkWorkspaces(conf *config.Config, mounts []specs.Mount) error {
	overlay := conf.GetOverlay2()
	if overlay.SubMountOverlayMedium() != config.NoOverlay {
		return fmt.Errorf("fork host workspaces require submount overlays disabled")
	}
	var files, filestores []*os.File
	var dev, resolved *os.File
	err := cgroup.RunInCgroup(c.Sandbox.CgroupJSON.Cgroup, func(cgroupFD *os.File) error {
		var err error
		files, filestores, dev, resolved, err = c.createGoferProcess(conf, c.Sandbox.MountHints, false, cgroupFD)
		return err
	})
	defer func() {
		for _, file := range append(files, filestores...) {
			file.Close()
		}
		if dev != nil {
			dev.Close()
		}
		if resolved != nil {
			resolved.Close()
		}
	}()
	if err != nil {
		return fmt.Errorf("starting fork workspace gofer: %w", err)
	}
	if resolved != nil {
		if _, err := specutils.ReadMounts(resolved); err != nil {
			return fmt.Errorf("resolving fork workspace mounts: %w", err)
		}
	}
	// The first donated FD backs the inherited EROFS root. Remaining FDs
	// follow the mount-config order in the child OCI spec.
	index := 1
	for _, mount := range c.Spec.Mounts {
		if !specutils.HasMountConfig(mount) {
			continue
		}
		connection := files[index]
		index++
		if !slices.ContainsFunc(mounts, func(m specs.Mount) bool { return m.Destination == mount.Destination }) {
			continue
		}
		flags := uint64(0)
		for _, option := range mount.Options {
			switch option {
			case "ro":
				flags |= linux.MS_RDONLY
			case "nosuid":
				flags |= linux.MS_NOSUID
			case "nodev":
				flags |= linux.MS_NODEV
			case "noexec":
				flags |= linux.MS_NOEXEC
			case "noatime":
				flags |= linux.MS_NOATIME
			}
		}
		if err := c.Sandbox.MountGofer(c.ID, mount.Source, mount.Destination, flags, connection); err != nil {
			return fmt.Errorf("mounting fork workspace %q: %w", mount.Destination, err)
		}
	}
	return nil
}
