package device

import (
	"fmt"
	"slices"
)

// HardDiskScripts are the user-owned scripts that identify, mount and format a Hard disk: Info
// identifies a disk first, and a Script group mounts it.
type HardDiskScripts struct {
	Info   string
	Groups []ScriptGroup
}

// ScriptGroup is one configured Script group; Types are the Info types it is recommended for.
type ScriptGroup struct {
	Name   string
	Types  []string
	Mount  string
	Umount string
	Format string
}

var errNoScriptGroup = fmt.Errorf("Volume disks are not usable, no Script group is configured (scripts.volume.groups)")

// recommendedGroup is the index of the first group that lists volumeType, or -1.
func recommendedGroup(groups []ScriptGroup, volumeType string) int {
	if volumeType == "" {
		return -1
	}
	return slices.IndexFunc(groups, func(group ScriptGroup) bool { return slices.Contains(group.Types, volumeType) })
}

// selectGroup picks the Script group of a disk of volumeType. A named group wins; otherwise the
// group recommended for the type, and then the only configured group. FORMAT erases the disk, so it
// never falls back: its group must recommend the disk's type and have a format script.
func selectGroup(groups []ScriptGroup, requested, volumeType string, format bool) (ScriptGroup, error) {
	if len(groups) == 0 {
		return ScriptGroup{}, errNoScriptGroup
	}

	// Find the group by name, or else by the type it is recommended for.
	index := -1
	switch {
	case requested != "":
		index = slices.IndexFunc(groups, func(group ScriptGroup) bool { return group.Name == requested })
		if index < 0 {
			return ScriptGroup{}, fmt.Errorf("Script group is not configured, group=%q", requested)
		}
	case volumeType != "":
		index = recommendedGroup(groups, volumeType)
	}
	if index < 0 && !format && len(groups) == 1 {
		index = 0
	}
	if index < 0 {
		if format {
			return ScriptGroup{}, fmt.Errorf("no Script group is recommended for the disk type to format, type=%q", volumeType)
		}
		return ScriptGroup{}, fmt.Errorf("several Script groups are configured and none is recommended for the disk type; name one, type=%q", volumeType)
	}

	group := groups[index]
	if !format {
		return group, nil
	}
	if !slices.Contains(group.Types, volumeType) {
		return ScriptGroup{}, fmt.Errorf("Script group does not list the disk type, so it cannot format the disk, group=%q type=%q", group.Name, volumeType)
	}
	if group.Format == "" {
		return ScriptGroup{}, fmt.Errorf("Script group has no format script, group=%q", group.Name)
	}
	return group, nil
}
