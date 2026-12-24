package main

import (
	"fmt"
	"strings"

	flags "github.com/jessevdk/go-flags"
	"github.com/samuelncui/yatm/entity"
)

type restoreCreateCommand struct {
	runtime *runtime
	selectionOptions
	restorePolicyOptions
	Priority               int64  `long:"priority" default:"1" description:"Job priority"`
	TargetLocation         int64  `long:"target-location" required:"yes" description:"Confirmed destination Location ID"`
	Directory              string `long:"directory" description:"Destination subdirectory relative to the Location root"`
	AllowDamagedCopies     bool   `long:"allow-damaged-copies" description:"Permit damaged copies and retain completely read mismatched output without linking"`
	NoSourceSignatureCache bool   `long:"no-source-signature-cache" description:"Do not write the signature cache onto the Volume files this Job reads; a Restore never changes a Tape or Disc"`
	NoTargetSignatureCache bool   `long:"no-target-signature-cache" description:"Do not write the signature cache onto restored files"`
	Args                   struct {
		IDs []int64 `positional-arg-name:"VERSION_ID"`
	} `positional-args:"yes"`
}

type restoreMediaCommand struct {
	runtime  *runtime
	Statuses []string `long:"status" description:"Copy status; repeatable"`
	jobResultPageOptions
	Args fileIDArgs `positional-args:"yes"`
}

type restoreFilesCommand struct {
	runtime  *runtime
	MediaID  *int64   `long:"media-id" description:"Limit results to one Media ID"`
	Statuses []string `long:"status" description:"Copy status; repeatable"`
	jobResultPageOptions
	Args fileIDArgs `positional-args:"yes"`
}

type restoreRunVolumeCommand struct {
	runtime     *runtime
	Device      string     `long:"device" required:"yes" value-name:"DISK" description:"Hard disk, as its /dev/disk/by-id path in the device listing; the server identifies its filesystem"`
	ScriptGroup string     `long:"script-group" description:"Script group that mounts the disk; omitted, the group recommended for the disk's type or the only configured group"`
	Args        fileIDArgs `positional-args:"yes"`
}

type restoreRunTapeCommand struct {
	runtime *runtime
	Device  string     `long:"device" required:"yes" description:"Server-side Tape device; the server identifies the loaded Tape"`
	Args    fileIDArgs `positional-args:"yes"`
}

type restoreRunDiscCommand struct {
	runtime *runtime
	Device  string     `long:"device" required:"yes" description:"Server-side Disc device"`
	Args    fileIDArgs `positional-args:"yes"`
}

type restoreRunWithoutMediaCommand struct {
	runtime *runtime
	Args    fileIDArgs `positional-args:"yes"`
}

func registerRestoreCommands(root *flags.Command, commandRuntime *runtime) error {
	group, err := addGroup(root, "restore", "Create and run Restore Jobs")
	if err != nil {
		return err
	}
	if err := addCommands(
		group,
		commandSpec{name: "estimate", description: "Estimate Restore selections and version policy", handler: &inspectSelectionCommand{runtime: commandRuntime, Restore: true}},
		commandSpec{name: "create", description: "Restore latest or dated file selections, with explicit version overrides", handler: &restoreCreateCommand{runtime: commandRuntime}},
		commandSpec{name: "media", description: "List one Restore Media page", handler: &restoreMediaCommand{runtime: commandRuntime}},
		commandSpec{name: "files", description: "List one Restore file page", handler: &restoreFilesCommand{runtime: commandRuntime}},
	); err != nil {
		return err
	}
	run, err := addGroup(group, "run", "Restore pending files from Media")
	if err != nil {
		return err
	}
	return addCommands(
		run,
		commandSpec{name: "volume", description: "Restore from a Hard disk", handler: &restoreRunVolumeCommand{runtime: commandRuntime}},
		commandSpec{name: "tape", description: "Restore from a Tape device", handler: &restoreRunTapeCommand{runtime: commandRuntime}},
		commandSpec{name: "disc", description: "Restore from a Disc device", handler: &restoreRunDiscCommand{runtime: commandRuntime}},
		commandSpec{name: "without-media", description: "Try again the pending files that need no Media, only the scratch directories", handler: &restoreRunWithoutMediaCommand{runtime: commandRuntime}},
	)
}

func (c *restoreCreateCommand) Execute(_ []string) error {
	// Validate and normalize the complete Restore manifest before creating a Job.
	selections, err := c.selections()
	if err != nil {
		return err
	}
	for _, id := range c.Args.IDs {
		if err := positiveID("FileVersion ID", id); err != nil {
			return err
		}
	}
	if err := positiveID("target Location ID", c.TargetLocation); err != nil {
		return err
	}
	if len(c.Args.IDs)+len(selections) == 0 {
		return usageError(fmt.Errorf("at least one version or file selection is required"))
	}
	policy, err := c.policy(true)
	if err != nil {
		return err
	}

	// Create one Restore Job from explicitly selected archived versions.
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.CreateRestoreJobRequest, entity.CreateRestoreJobResponse](
		ctx,
		c.runtime,
		entity.RestoreJobService_Create_FullMethodName,
		&entity.CreateRestoreJobRequest{
			Priority: c.Priority, Spec: &entity.RestoreJobSpec{
				FileVersionIds: c.Args.IDs, Selections: selections,
				AllowDamagedCopies: c.AllowDamagedCopies,
				VersionPolicy:      policy, SkipUnmatchedVersions: c.SkipUnmatchedVersions,
				Destination:               &entity.RestoreDestination{LocationId: c.TargetLocation, Path: c.Directory},
				WriteSourceSignatureCache: signatureCacheChoice(c.NoSourceSignatureCache),
				WriteTargetSignatureCache: signatureCacheChoice(c.NoTargetSignatureCache),
			},
		},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *restoreMediaCommand) Execute(_ []string) error {
	// Validate and normalize one bounded Media page request.
	if err := positiveID("Job ID", c.Args.ID); err != nil {
		return err
	}
	if err := c.jobResultPageOptions.validate(); err != nil {
		return err
	}
	statuses, err := parseCopyStatuses(c.Statuses)
	if err != nil {
		return err
	}

	// Fetch exactly one Restore Media page.
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.ListRestoreJobMediaRequest, entity.ListRestoreJobMediaResponse](
		ctx,
		c.runtime,
		entity.RestoreJobService_ListMedia_FullMethodName,
		&entity.ListRestoreJobMediaRequest{
			Id: c.Args.ID, Limit: c.pageLimit(), Cursor: c.Cursor, Order: c.order(), Offset: c.Offset,
			IncludeTotal: c.IncludeTotal, FilterStatus: statuses,
		},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *restoreFilesCommand) Execute(_ []string) error {
	// Validate and normalize one bounded File page request.
	if err := positiveID("Job ID", c.Args.ID); err != nil {
		return err
	}
	if c.MediaID != nil {
		if err := positiveID("Media ID", *c.MediaID); err != nil {
			return err
		}
	}
	if err := c.jobResultPageOptions.validate(); err != nil {
		return err
	}
	statuses, err := parseCopyStatuses(c.Statuses)
	if err != nil {
		return err
	}

	// Fetch exactly one Restore File page across the requested Media.
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.ListRestoreJobFilesRequest, entity.ListRestoreJobFilesResponse](
		ctx,
		c.runtime,
		entity.RestoreJobService_ListFiles_FullMethodName,
		&entity.ListRestoreJobFilesRequest{
			Id: c.Args.ID, MediaId: c.MediaID, Limit: c.pageLimit(), Cursor: c.Cursor, Order: c.order(),
			Offset: c.Offset, IncludeTotal: c.IncludeTotal, FilterStatus: statuses,
		},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *restoreRunVolumeCommand) Execute(_ []string) error {
	// Resolve the Job and the Hard disk before starting a Restore attempt.
	if err := positiveID("Job ID", c.Args.ID); err != nil {
		return err
	}
	device := strings.TrimSpace(c.Device)
	if device == "" {
		return usageError(fmt.Errorf("Volume disk device is empty"))
	}

	// Start one Restore attempt from the selected disk.
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.RestoreMediaRequest, entity.RestoreMediaResponse](
		ctx,
		c.runtime,
		entity.RestoreJobService_RestoreMedia_FullMethodName,
		&entity.RestoreMediaRequest{
			Id: c.Args.ID, Target: &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: device, ScriptGroup: strings.TrimSpace(c.ScriptGroup)},
		},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *restoreRunTapeCommand) Execute(_ []string) error {
	// Resolve the Job and server-side Tape device before starting a Restore attempt.
	if err := positiveID("Job ID", c.Args.ID); err != nil {
		return err
	}
	device := strings.TrimSpace(c.Device)
	if device == "" {
		return usageError(fmt.Errorf("Tape device is empty"))
	}

	// Start one Restore attempt from the selected Tape device.
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.RestoreMediaRequest, entity.RestoreMediaResponse](
		ctx,
		c.runtime,
		entity.RestoreJobService_RestoreMedia_FullMethodName,
		&entity.RestoreMediaRequest{
			Id: c.Args.ID, Target: &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: device},
		},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *restoreRunDiscCommand) Execute(_ []string) error {
	// The loaded disc's facts select the pending Disc; only the device is named.
	if err := positiveID("Job ID", c.Args.ID); err != nil {
		return err
	}
	device := strings.TrimSpace(c.Device)
	if device == "" {
		return usageError(fmt.Errorf("Disc device is empty"))
	}
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.RestoreMediaRequest, entity.RestoreMediaResponse](
		ctx,
		c.runtime,
		entity.RestoreJobService_RestoreMedia_FullMethodName,
		&entity.RestoreMediaRequest{Id: c.Args.ID, Target: &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: device}},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *restoreRunWithoutMediaCommand) Execute(_ []string) error {
	if err := positiveID("Job ID", c.Args.ID); err != nil {
		return err
	}
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.RestoreMediaRequest, entity.RestoreMediaResponse](
		ctx,
		c.runtime,
		entity.RestoreJobService_RestoreMedia_FullMethodName,
		&entity.RestoreMediaRequest{Id: c.Args.ID, WithoutMedia: true},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}
