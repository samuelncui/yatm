package main

import (
	"context"
	"fmt"
	"strings"

	flags "github.com/jessevdk/go-flags"
	"github.com/samuelncui/yatm/entity"
)

type mediaListCommand struct {
	runtime  *runtime
	Kinds    []string `long:"kind" choice:"tape" choice:"volume" choice:"disc" description:"Media kind; repeatable"`
	Query    string   `long:"query" description:"Literal name, barcode or UUID substring"`
	Limit    *int64   `long:"limit" description:"Maximum results in this page"`
	AfterID  *int64   `long:"after-id" description:"ID-ascending cursor; use 0 for the first page; exclusive with before-id"`
	BeforeID *int64   `long:"before-id" description:"Continue the default newest-first order after this ID"`
}

type mediaGetCommand struct {
	runtime *runtime
	Args    fileIDsArgs `positional-args:"yes"`
}

type mediaPositionsCommand struct {
	runtime   *runtime
	Directory string     `long:"directory" description:"Immediate-child directory path"`
	Health    []string   `long:"health" choice:"healthy" choice:"damaged" choice:"missing" choice:"unreadable" choice:"pending-changed" choice:"pending-vanished" description:"List only file copies with this health, grouped by directory; repeatable; exclusive with --directory"`
	Limit     *int64     `long:"limit" description:"Maximum results in this page"`
	AfterPath *string    `long:"after-path" description:"Stable physical path cursor"`
	Args      fileIDArgs `positional-args:"yes"`
}

type mediaWritesCommand struct {
	runtime *runtime
	Limit   *int64     `long:"limit" description:"Maximum results in this page; 50 by default"`
	Offset  *int64     `long:"offset" description:"Skip this many of the newest writes"`
	Args    fileIDArgs `positional-args:"yes"`
}

type mediaResolveDifferencesCommand struct {
	runtime  *runtime
	Changed  string     `long:"changed" choice:"take-current" choice:"mark-damaged" description:"Pending changed copies: take the content the read found, or mark them damaged"`
	Vanished string     `long:"vanished" choice:"remove" choice:"mark-missing" description:"Pending vanished copies: remove their records, or mark them missing"`
	Args     fileIDArgs `positional-args:"yes"`
}

type mediaInspectTapeCommand struct {
	runtime  *runtime
	Device   string  `long:"device" required:"yes" description:"Server-side Tape device"`
	Identity *string `long:"identity" value-name:"BARCODE" description:"Barcode hint when the device cannot read one"`
}

type mediaInspectDiscCommand struct {
	runtime *runtime
	Device  string `long:"device" required:"yes" description:"Server-side Disc device"`
}

type mediaInspectVolumeCommand struct {
	runtime *runtime
	Device  string `long:"device" required:"yes" description:"Hard disk, as its /dev/disk/by-id path from device list"`
}

type mediaRenameCommand struct {
	runtime *runtime
	Args    struct {
		ID   int64  `positional-arg-name:"ID" required:"yes"`
		Name string `positional-arg-name:"NAME" required:"yes"`
	} `positional-args:"yes"`
}

type mediaDeleteCommand struct {
	runtime *runtime
	DryRun  bool        `long:"dryrun" description:"Report the Media and Positions it would delete and the series members it would mark lost, without changing them"`
	Args    fileIDsArgs `positional-args:"yes"`
}

type deviceListCommand struct {
	runtime *runtime
}

type deviceInspectCommand struct {
	runtime *runtime
	Device  string `long:"device" required:"yes" description:"Configured server-side Tape device; inspect a Disc with media inspect disc"`
}

func registerMediaCommands(root *flags.Command, commandRuntime *runtime) error {
	group, err := addGroup(root, "media", "Inspect and manage Library Media")
	if err != nil {
		return err
	}
	if err := addCommands(
		group,
		commandSpec{name: "list", description: "List one page of Media", handler: &mediaListCommand{runtime: commandRuntime}},
		commandSpec{name: "get", description: "Get Media by ID", handler: &mediaGetCommand{runtime: commandRuntime}},
		commandSpec{name: "positions", description: "List physical Positions", handler: &mediaPositionsCommand{runtime: commandRuntime}},
		commandSpec{name: "writes", description: "List what the drives reported at the end of the writes to a Tape, newest first", handler: &mediaWritesCommand{runtime: commandRuntime}},
		commandSpec{name: "resolve-differences", description: "Resolve a Media's pending differences, one choice per kind", handler: &mediaResolveDifferencesCommand{runtime: commandRuntime}},
		commandSpec{name: "rename", description: "Rename a Media in the Library", handler: &mediaRenameCommand{runtime: commandRuntime}},
		commandSpec{name: "delete", description: "Delete Media and Position metadata; a Media series member is kept and marked lost unless every member is selected", handler: &mediaDeleteCommand{runtime: commandRuntime}},
	); err != nil {
		return err
	}
	if err := registerMediaSeriesCommands(group, commandRuntime); err != nil {
		return err
	}
	inspect, err := addGroup(group, "inspect", "Inspect a physical Media target")
	if err != nil {
		return err
	}
	return addCommands(
		inspect,
		commandSpec{name: "tape", description: "Inspect a Tape device", handler: &mediaInspectTapeCommand{runtime: commandRuntime}},
		commandSpec{name: "disc", description: "Inspect the disc in a Disc device", handler: &mediaInspectDiscCommand{runtime: commandRuntime}},
		commandSpec{name: "volume", description: "Identify the medium on a Hard disk without mounting it", handler: &mediaInspectVolumeCommand{runtime: commandRuntime}},
	)
}

func registerDeviceCommands(root *flags.Command, commandRuntime *runtime) error {
	group, err := addGroup(root, "device", "Inspect configured Tape and Disc devices and list Hard disks")
	if err != nil {
		return err
	}

	// Expose configuration-only listing and explicitly requested passive diagnostics.
	return addCommands(group,
		commandSpec{
			name: "list", description: "List configured Tape and Disc devices, Hard disks and Script groups",
			handler: &deviceListCommand{runtime: commandRuntime},
		},
		commandSpec{
			name: "inspect", description: "Inspect a configured Tape device without moving or writing Media",
			handler: &deviceInspectCommand{runtime: commandRuntime},
		},
	)
}

func (c *mediaListCommand) Execute(_ []string) error {
	// Reject ambiguous pagination before making a request.
	if err := validateLimit("Media limit", c.Limit); err != nil {
		return err
	}
	if err := validateOffset("Media after ID", c.AfterID); err != nil {
		return err
	}
	if err := validateLimit("Media before ID", c.BeforeID); err != nil {
		return err
	}
	if c.BeforeID != nil && c.AfterID != nil {
		return usageError(fmt.Errorf("Media after ID and before ID are mutually exclusive"))
	}
	kinds := mediaKinds(c.Kinds)

	// Keep search and cursor constraints on the server-side catalog page.
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.ListMediaRequest, entity.ListMediaResponse](
		ctx,
		c.runtime,
		entity.MediaService_List_FullMethodName,
		(&entity.MediaFilter{Kinds: kinds, Query: c.Query, Limit: c.Limit, AfterId: c.AfterID, BeforeId: c.BeforeID}).Pack(),
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *mediaGetCommand) Execute(_ []string) error {
	ids, err := positiveIDs("Media ID", c.Args.IDs)
	if err != nil {
		return err
	}
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := getMedia(ctx, c.runtime, ids)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func getMedia(ctx context.Context, commandRuntime *runtime, ids []int64) (*entity.ListMediaResponse, error) {
	return callRPC[entity.ListMediaRequest, entity.ListMediaResponse](
		ctx,
		commandRuntime,
		entity.MediaService_List_FullMethodName,
		(&entity.MediaIds{Ids: ids}).Pack(),
	)
}

func (c *mediaPositionsCommand) Execute(_ []string) error {
	if err := positiveID("Media ID", c.Args.ID); err != nil {
		return err
	}
	if err := validateLimit("Media Position limit", c.Limit); err != nil {
		return err
	}
	health := positionHealths(c.Health)
	if len(health) > 0 && c.Directory != "" {
		return usageError(fmt.Errorf("--health lists file copies across the Media; it cannot be combined with --directory"))
	}
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.ListMediaPositionsRequest, entity.ListMediaPositionsResponse](
		ctx,
		c.runtime,
		entity.MediaService_ListPositions_FullMethodName,
		&entity.ListMediaPositionsRequest{
			Id: c.Args.ID, Directory: c.Directory, Health: health, Limit: c.Limit, AfterPath: c.AfterPath,
		},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

// positionHealths maps --health values, which the flag parser restricts to its choices.
func positionHealths(values []string) []entity.PositionHealth {
	choices := map[string]entity.PositionHealth{
		"healthy":          entity.PositionHealth_POSITION_HEALTH_HEALTHY,
		"damaged":          entity.PositionHealth_POSITION_HEALTH_DAMAGED,
		"missing":          entity.PositionHealth_POSITION_HEALTH_MISSING,
		"unreadable":       entity.PositionHealth_POSITION_HEALTH_UNREADABLE,
		"pending-changed":  entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED,
		"pending-vanished": entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED,
	}
	result := make([]entity.PositionHealth, 0, len(values))
	for _, value := range values {
		result = append(result, choices[value])
	}
	return result
}

func (c *mediaWritesCommand) Execute(_ []string) error {
	if err := positiveID("Media ID", c.Args.ID); err != nil {
		return err
	}
	if err := validateLimit("Tape write limit", c.Limit); err != nil {
		return err
	}
	if err := validateOffset("Tape write offset", c.Offset); err != nil {
		return err
	}

	ctx, cancel := c.runtime.context()
	defer cancel()
	request := &entity.ListTapeWritesRequest{Id: c.Args.ID, Limit: c.Limit, Offset: c.Offset}
	reply, err := callRPC[entity.ListTapeWritesRequest, entity.ListTapeWritesResponse](ctx, c.runtime, entity.MediaService_ListTapeWrites_FullMethodName, request)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *mediaResolveDifferencesCommand) Execute(_ []string) error {
	if err := positiveID("Media ID", c.Args.ID); err != nil {
		return err
	}
	if c.Changed == "" && c.Vanished == "" {
		return usageError(fmt.Errorf("give --changed, --vanished or both; a kind without a choice stays pending"))
	}
	changed := map[string]entity.ScanContentChoice{
		"take-current": entity.ScanContentChoice_SCAN_CONTENT_CHOICE_TAKE_CURRENT,
		"mark-damaged": entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED,
	}
	vanished := map[string]entity.ScanVanishedChoice{
		"remove":       entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE,
		"mark-missing": entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_MARK_MISSING,
	}

	// Each choice applies to every pending copy of its kind on this Media.
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.ResolveDifferencesRequest, entity.ResolveDifferencesResponse](ctx, c.runtime, entity.MediaService_ResolveDifferences_FullMethodName,
		&entity.ResolveDifferencesRequest{Id: c.Args.ID, Changed: changed[c.Changed], Vanished: vanished[c.Vanished]})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *mediaInspectTapeCommand) Execute(_ []string) error {
	ctx, cancel := c.runtime.deviceContext()
	defer cancel()
	reply, err := inspectTape(ctx, c.runtime, c.Device, c.Identity)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func inspectTape(
	ctx context.Context,
	commandRuntime *runtime,
	device string,
	identity *string,
) (*entity.InspectMediaResponse, error) {
	device = strings.TrimSpace(device)
	if device == "" {
		return nil, usageError(fmt.Errorf("Tape device is empty"))
	}
	if identity != nil {
		value := strings.TrimSpace(*identity)
		if value == "" {
			return nil, usageError(fmt.Errorf("Tape identity is empty"))
		}
		identity = &value
	}
	return inspectMedia(ctx, commandRuntime, &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: device, Identity: identity})
}

func inspectMedia(ctx context.Context, commandRuntime *runtime, request *entity.InspectMediaRequest) (*entity.InspectMediaResponse, error) {
	return callRPC[entity.InspectMediaRequest, entity.InspectMediaResponse](
		ctx,
		commandRuntime,
		entity.MediaService_Inspect_FullMethodName,
		request,
	)
}

func (c *mediaInspectDiscCommand) Execute(_ []string) error {
	device := strings.TrimSpace(c.Device)
	if device == "" {
		return usageError(fmt.Errorf("Disc device is empty"))
	}
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := inspectMedia(ctx, c.runtime, &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: device})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *mediaInspectVolumeCommand) Execute(_ []string) error {
	device := strings.TrimSpace(c.Device)
	if device == "" {
		return usageError(fmt.Errorf("Hard disk device is empty"))
	}
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := inspectMedia(ctx, c.runtime, &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: device})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *mediaRenameCommand) Execute(_ []string) error {
	if err := positiveID("Media ID", c.Args.ID); err != nil {
		return err
	}
	name := strings.TrimSpace(c.Args.Name)
	if name == "" {
		return usageError(fmt.Errorf("Media name is empty"))
	}
	ctx, cancel := c.runtime.context()
	defer cancel()

	// Rename changes only the Library record, so it needs no dry run.
	reply, err := callRPC[entity.RenameMediaRequest, entity.RenameMediaResponse](
		ctx,
		c.runtime,
		entity.MediaService_Rename_FullMethodName,
		&entity.RenameMediaRequest{Id: c.Args.ID, Name: name},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *mediaDeleteCommand) Execute(_ []string) error {
	// Validate the target set before any remote reads.
	ids, err := positiveIDs("Media ID", c.Args.IDs)
	if err != nil {
		return err
	}
	ctx, cancel := c.runtime.context()
	defer cancel()

	// Resolve the complete Media set immediately before deleting its metadata.
	resolved, err := getMedia(ctx, c.runtime, ids)
	if err != nil {
		return err
	}
	found := make(map[int64]struct{}, len(resolved.Media))
	for _, media := range resolved.Media {
		if media == nil {
			continue
		}
		found[media.Id] = struct{}{}
	}
	for _, id := range ids {
		if _, ok := found[id]; !ok {
			return runtimeError("not_found", fmt.Errorf("Media does not exist, id=%d", id))
		}
	}

	// Delete the exact validated identifier set once.
	reply, err := callRPC[entity.DeleteMediaRequest, entity.DeleteMediaResponse](
		ctx,
		c.runtime,
		entity.MediaService_Delete_FullMethodName,
		&entity.DeleteMediaRequest{Ids: ids, Dryrun: c.DryRun},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *deviceListCommand) Execute(_ []string) error {
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.ListDevicesRequest, entity.ListDevicesResponse](
		ctx,
		c.runtime,
		entity.MediaService_ListDevices_FullMethodName,
		&entity.ListDevicesRequest{},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *deviceInspectCommand) Execute(_ []string) error {
	// Validate the configured selector before requesting passive hardware diagnostics.
	device := strings.TrimSpace(c.Device)
	if device == "" {
		return usageError(fmt.Errorf("device is empty"))
	}

	// Preserve absent observations and independent feature states in protobuf JSON.
	ctx, cancel := c.runtime.deviceContext()
	defer cancel()
	reply, err := callRPC[entity.InspectDeviceRequest, entity.InspectDeviceResponse](
		ctx, c.runtime, entity.MediaService_InspectDevice_FullMethodName, &entity.InspectDeviceRequest{Device: device},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

// findTapeMedia compares exact identity within the existing bounded catalog search.
func findTapeMedia(ctx context.Context, rt *runtime, barcode string) (*entity.Media, error) {
	if barcode == "" {
		return nil, usageError(fmt.Errorf("Tape barcode is empty"))
	}

	// Advance the stable ID cursor without treating a fuzzy name match as cartridge identity.
	after := int64(0)
	limit := int64(100)
	for {
		previous := after
		reply, err := callRPC[entity.ListMediaRequest, entity.ListMediaResponse](ctx, rt, entity.MediaService_List_FullMethodName,
			(&entity.MediaFilter{Kinds: []entity.MediaKind{entity.MediaKind_MEDIA_KIND_TAPE}, Query: barcode, Limit: &limit, AfterId: &after}).Pack())
		if err != nil {
			return nil, err
		}
		for _, value := range reply.Media {
			if value.GetIdentity() == barcode && value.GetKind() == entity.MediaKind_MEDIA_KIND_TAPE {
				return value, nil
			}
			if value.GetId() > after {
				after = value.GetId()
			}
		}
		if !reply.HasMore {
			return nil, nil
		}
		if after <= previous {
			return nil, runtimeError("protocol", fmt.Errorf("Tape Media page did not advance"))
		}
	}
}

// checkTarWrite asks the server's passive device inspection whether this tar write can be submitted,
// without invoking the LTFS cartridge adapter.
func checkTarWrite(ctx context.Context, rt *runtime, target *entity.ArchiveMediaTarget) error {
	// Inspect once; the leased write attempt owns authoritative protocol qualification.
	reply, err := callRPC[entity.InspectDeviceRequest, entity.InspectDeviceResponse](ctx, rt, entity.MediaService_InspectDevice_FullMethodName,
		&entity.InspectDeviceRequest{Device: target.Device, WriteTarget: target})
	if err != nil {
		return err
	}
	if !reply.Writable {
		return safetyError(fmt.Errorf("%s", reply.WriteDetail))
	}
	return nil
}
