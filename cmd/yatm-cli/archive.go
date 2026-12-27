package main

import (
	"context"
	"fmt"
	"strings"

	flags "github.com/jessevdk/go-flags"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
)

type archiveCreateCommand struct {
	runtime *runtime
	selectionOptions
	Priority         int64   `long:"priority" default:"1" description:"Job priority"`
	PreviewPolicy    string  `long:"preview-policy" choice:"none" choice:"missing-only" choice:"regenerate-all" default:"none" description:"Companion Scan Preview generation policy"`
	ForceRehash      bool    `long:"force-rehash" description:"Hash source content without using cached signatures"`
	NoSignatureCache bool    `long:"no-signature-cache" description:"Do not write the signature cache onto files this Job reads"`
	TargetMedia      *uint32 `long:"target-media" value-name:"N" description:"Archive only content held by fewer than N Media"`
	CloseSeries      *int64  `long:"close-series" value-name:"ID" description:"Close this Media series instead of archiving files: the Job writes its remaining parity shards to closing Media. Takes no selection"`
}

type archiveFilesCommand struct {
	runtime  *runtime
	Statuses []string `long:"status" description:"Copy status; repeatable"`
	jobResultPageOptions
	Args fileIDArgs `positional-args:"yes"`
}

type volumeWriteOptions struct {
	Device      string `long:"device" required:"yes" value-name:"DISK" description:"Hard disk, as its /dev/disk/by-id path in the device listing"`
	ScriptGroup string `long:"script-group" description:"Script group that mounts the disk; omitted, the group recommended for the disk's type or the only configured group. FORMAT needs a group that can format"`
	Name        string `long:"name" description:"Name of the Volume's new Library record; empty uses the identification script's valid suggested name, else its identity"`
}

type archiveWriteVolumeAppendCommand struct {
	runtime *runtime
	compressionWriteOptions
	volumeWriteOptions
	ExpectIdentity string     `long:"expect-identity" value-name:"ID" description:"Fail unless the disk's filesystem UUID is ID"`
	Args           fileIDArgs `positional-args:"yes"`
}

// seriesWriteOption is the Media series a new Media joins.
type seriesWriteOption struct {
	Series *int64 `long:"series" value-name:"ID" description:"Open Media series the new Media joins as its next member; omitted, none. A Job that closes a series takes none"`
}

func (c seriesWriteOption) seriesID() (*int64, error) {
	if c.Series == nil {
		return nil, nil
	}
	return c.Series, positiveID("Media series ID", *c.Series)
}

type archiveWriteVolumeFormatCommand struct {
	runtime *runtime
	compressionWriteOptions
	volumeWriteOptions
	seriesWriteOption
	ConfirmFormat string     `long:"confirm-format" required:"yes" value-name:"DISK" description:"Exact device name confirmation; FORMAT erases the whole disk"`
	Args          fileIDArgs `positional-args:"yes"`
}

type archiveWriteDiscCommand struct {
	runtime *runtime
	compressionWriteOptions
	seriesWriteOption
	Device     string     `long:"device" required:"yes" description:"Server-side Disc device holding a blank disc"`
	Name       string     `long:"name" description:"Name of the new Disc; empty uses the identification script's valid suggested label, else its identity"`
	ReadBack   bool       `long:"read-back" description:"Read every burned file back before the Disc is created; with neither flag, the device's setting or on"`
	NoReadBack bool       `long:"no-read-back" description:"Create the Disc without reading the burned files back; with neither flag, the device's setting or on"`
	Args       fileIDArgs `positional-args:"yes"`
}

type archiveWriteTapeAppendCommand struct {
	runtime *runtime
	tapeWriteOptions
	compressionWriteOptions
	Device  string     `long:"device" required:"yes" description:"Server-side Tape device"`
	Barcode string     `long:"barcode" required:"yes" description:"Expected Tape barcode"`
	Args    fileIDArgs `positional-args:"yes"`
}

type archiveWriteTapeFormatCommand struct {
	runtime *runtime
	tapeWriteOptions
	compressionWriteOptions
	seriesWriteOption
	Device        string     `long:"device" required:"yes" description:"Server-side Tape device"`
	Barcode       string     `long:"barcode" required:"yes" description:"Tape barcode; supplied when the cartridge memory barcode is empty"`
	Name          string     `long:"name" description:"Library display name; empty uses the identification script's valid suggested name, else the barcode"`
	ConfirmFormat string     `long:"confirm-format" required:"yes" value-name:"BARCODE" description:"Exact Tape barcode confirmation"`
	Args          fileIDArgs `positional-args:"yes"`
}

type tapeWriteOptions struct {
	Format      *string `long:"format" choice:"ltfs_v1" choice:"tar_pax_v1" description:"FORMAT format; omitted, the device's default format or tar_pax_v1. APPEND must match the registered profile"`
	RecordMode  *string `long:"record-mode" choice:"fixed" choice:"variable" description:"Tar record policy; omitted on FORMAT, the device's setting or variable. Immutable on APPEND"`
	RecordBytes *uint32 `long:"record-bytes" description:"Tar record size in bytes, aligned to 512, at most 4194304 (4 MiB); omitted on FORMAT, the device's setting or 524288 (512 KiB)"`
}

func (c tapeWriteOptions) options() (*entity.TarFormat, error) {
	// An omitted option must remain absent.
	if c.RecordMode == nil && c.RecordBytes == nil {
		return nil, nil
	}
	options := &entity.TarFormat{RecordBytes: c.RecordBytes}
	if c.RecordMode != nil {
		mode := entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED
		if *c.RecordMode == "variable" {
			mode = entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE
		}
		options.RecordMode = &mode
	}

	// Reject malformed relationships before device access without changing explicit choices.
	if err := entity.ValidateTarFormat(options); err != nil {
		return nil, usageError(err)
	}
	return options, nil
}

// compressionWriteOptions are the Compression choice of one Archive write. Every target stores a
// concrete choice, so an omitted flag takes the value the Archive Media step would copy.
type compressionWriteOptions struct {
	Compression          *string `long:"compression" choice:"on" choice:"off" description:"Compress files in this write; omitted on Tape, the device's setting or off, and on a Volume or Disc off"`
	CompressionAlgorithm *string `long:"compression-algorithm" choice:"zstd" choice:"lz4" description:"Compression algorithm; omitted, the device's setting (Tape only) or zstd"`
	CompressionLevel     *string `long:"compression-level" choice:"fastest" choice:"default" choice:"better" choice:"best" description:"Compression level; omitted, the device's setting (Tape only) or default"`
	CompressionWorkers   *uint32 `long:"compression-workers" value-name:"N" description:"Compressing goroutines, 1 to 256; omitted, the device's setting (Tape only) or the built-in count"`
	CompressionFrameSize *uint32 `long:"compression-frame-size" value-name:"MIB" description:"Most content in one frame, 1 to 128 whole MiB; omitted, the device's setting (Tape only) or 16. A tar write uses it also with Compression off; compressing holds up to (workers + 3) x 2 x this size in memory"`
}

// flagged returns only the values the flags set.
func (c compressionWriteOptions) flagged() (*entity.CompressionOptions, error) {
	flagged := &entity.CompressionOptions{}
	if c.CompressionWorkers != nil {
		if *c.CompressionWorkers < 1 || *c.CompressionWorkers > entity.MaxCompressionWorkers {
			return nil, usageError(fmt.Errorf("compression-workers must be between 1 and %d", entity.MaxCompressionWorkers))
		}
		flagged.Workers = c.CompressionWorkers
	}
	if c.CompressionFrameSize != nil {
		if *c.CompressionFrameSize < 1 || *c.CompressionFrameSize > entity.MaxCompressionFrameMiB {
			return nil, usageError(fmt.Errorf("compression-frame-size must be between 1 and %d", entity.MaxCompressionFrameMiB))
		}
		flagged.FrameSizeMib = c.CompressionFrameSize
	}
	if c.Compression != nil {
		flagged.Enabled = proto.Bool(*c.Compression == "on")
	}
	flagged.Algorithm = c.CompressionAlgorithm
	if c.CompressionLevel != nil {
		level := map[string]entity.CompressionLevel{
			"fastest": entity.CompressionLevel_COMPRESSION_LEVEL_FASTEST,
			"default": entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT,
			"better":  entity.CompressionLevel_COMPRESSION_LEVEL_BETTER,
			"best":    entity.CompressionLevel_COMPRESSION_LEVEL_BEST,
		}[*c.CompressionLevel]
		flagged.Level = &level
	}
	return flagged, nil
}

func compressionComplete(value *entity.CompressionOptions) bool {
	return value.Enabled != nil && value.Algorithm != nil && value.Level != nil && value.Workers != nil && value.FrameSizeMib != nil
}

// resolveCompression layers the flags over the device's saved choice (a Volume or a Disc has none
// and starts off) over the built-in values. A nil settings means the flags are complete.
func resolveCompression(flagged *entity.CompressionOptions, settings *entity.DeviceSettings, device string, startsOff bool) *entity.CompressionOptions {
	saved := entity.TapeDefaults(settings, device).GetCompression()
	if startsOff {
		saved = &entity.CompressionOptions{Enabled: proto.Bool(false)}
	}
	return entity.MergeCompressionOptions(settings.GetBuiltinCompression(), saved, flagged)
}

// readDeviceSettings reads the Device settings group.
func readDeviceSettings(ctx context.Context, rt *runtime) (*entity.DeviceSettings, error) {
	value, err := getSettings(ctx, rt, entity.SettingsGroup_SETTINGS_GROUP_DEVICE)
	if err != nil {
		return nil, err
	}
	if value.GetDevice() == nil {
		return nil, runtimeError("protocol", fmt.Errorf("Device settings reply is missing"))
	}
	return value.GetDevice(), nil
}

// tapeCompression returns an APPEND's concrete Compression choice, reading the Device settings only
// when a flag leaves a value open.
func tapeCompression(ctx context.Context, rt *runtime, device string, flagged *entity.CompressionOptions) (*entity.CompressionOptions, error) {
	if compressionComplete(flagged) {
		return flagged, nil
	}
	settings, err := readDeviceSettings(ctx, rt)
	if err != nil {
		return nil, err
	}
	return resolveCompression(flagged, settings, device, false), nil
}

// resolveTapeFormatTarget returns the concrete FORMAT format, for tar the record policy, and the
// Compression choice: the flags, else the device's saved values, else the built-in ones. The Device
// settings are read once, and only when a flag leaves a value open.
func resolveTapeFormatTarget(ctx context.Context, rt *runtime, device string, format *string, flagged *entity.TarFormat, flaggedCompression *entity.CompressionOptions) (string, *entity.TarFormat, *entity.CompressionOptions, error) {
	var settings *entity.DeviceSettings
	complete := flagged.GetRecordMode() != entity.TapeRecordMode_TAPE_RECORD_MODE_UNSPECIFIED && flagged.RecordBytes != nil
	if format == nil || (*format == entity.TapeFormatTarPAXV1 && !complete) || !compressionComplete(flaggedCompression) {
		var err error
		if settings, err = readDeviceSettings(ctx, rt); err != nil {
			return "", nil, nil, err
		}
	}
	defaults := entity.TapeDefaults(settings, device)
	compression := resolveCompression(flaggedCompression, settings, device, false)
	resolved := entity.TapeDefaultFormat(defaults)
	if format != nil {
		resolved = *format
	}
	if resolved != entity.TapeFormatTarPAXV1 {
		return resolved, flagged, compression, nil
	}
	options := entity.MergeTarFormat(defaults.GetTarFormat(), flagged)
	if err := entity.ValidateTarFormat(options); err != nil {
		return "", nil, nil, usageError(err)
	}
	return resolved, options, compression, nil
}

func registerArchiveCommands(root *flags.Command, commandRuntime *runtime) error {
	group, err := addGroup(root, "archive", "Create and run Archive Jobs")
	if err != nil {
		return err
	}
	if err := addCommands(
		group,
		commandSpec{name: "estimate", description: "Estimate Archive selections", handler: &inspectSelectionCommand{runtime: commandRuntime}},
		commandSpec{name: "create", description: "Create an Archive Job", handler: &archiveCreateCommand{runtime: commandRuntime}},
		commandSpec{name: "files", description: "List one Archive manifest page", handler: &archiveFilesCommand{runtime: commandRuntime}},
	); err != nil {
		return err
	}
	write, err := addGroup(group, "write", "Write pending Archive files to Media")
	if err != nil {
		return err
	}
	if err := addCommands(write,
		commandSpec{name: "disc", description: "Burn a new Disc in a Disc device", handler: &archiveWriteDiscCommand{runtime: commandRuntime}},
	); err != nil {
		return err
	}
	volume, err := addGroup(write, "volume", "Write to a Volume on a Hard disk")
	if err != nil {
		return err
	}
	if err := addCommands(
		volume,
		commandSpec{name: "append", description: "Append to a Hard disk that has a filesystem", handler: &archiveWriteVolumeAppendCommand{runtime: commandRuntime}},
		commandSpec{name: "format", description: "Erase a Hard disk, give it a new filesystem and write to it", handler: &archiveWriteVolumeFormatCommand{runtime: commandRuntime}},
	); err != nil {
		return err
	}
	tape, err := addGroup(write, "tape", "Write to a Tape device")
	if err != nil {
		return err
	}
	return addCommands(
		tape,
		commandSpec{name: "append", description: "Append to a compatible Tape", handler: &archiveWriteTapeAppendCommand{runtime: commandRuntime}},
		commandSpec{name: "format", description: "Format and write a new Tape", handler: &archiveWriteTapeFormatCommand{runtime: commandRuntime}},
	)
}

func (c *archiveCreateCommand) Execute(_ []string) error {
	// Validate Preview policy combinations before resolving any server paths.
	preview := previewPolicy(c.PreviewPolicy)
	if preview == entity.PreviewPolicy_PREVIEW_POLICY_NONE && c.ForceRehash {
		return usageError(fmt.Errorf("force-rehash requires a Preview generation policy"))
	}
	if err := validateTargetMedia(c.TargetMedia); err != nil {
		return err
	}
	if c.CloseSeries != nil {
		if err := positiveID("Media series ID", *c.CloseSeries); err != nil {
			return err
		}
	}

	// Send explicit selection roots; the server freezes their scope and content.
	ctx, cancel := c.runtime.context()
	defer cancel()
	selections, err := c.selections()
	if err != nil {
		return err
	}
	spec := &entity.ArchiveJobSpec{
		Selections: selections, WriteSignatureCache: signatureCacheChoice(c.NoSignatureCache), TargetMediaCount: c.TargetMedia,
	}
	switch {
	case c.CloseSeries == nil && len(selections) == 0:
		return usageError(fmt.Errorf("at least one file-id or location selection is required"))
	case c.CloseSeries != nil && (len(selections) > 0 || c.TargetMedia != nil || c.NoSignatureCache || preview != entity.PreviewPolicy_PREVIEW_POLICY_NONE):
		return usageError(fmt.Errorf("close-series archives no files and takes no selection or file option"))
	case c.CloseSeries != nil:
		spec = &entity.ArchiveJobSpec{CloseSeriesId: c.CloseSeries}
	}

	// Create one Archive Job from the selected roots, or to close the series.
	reply, err := callRPC[entity.CreateArchiveJobRequest, entity.CreateArchiveJobResponse](
		ctx,
		c.runtime,
		entity.ArchiveJobService_Create_FullMethodName,
		&entity.CreateArchiveJobRequest{
			Priority:      c.Priority,
			Spec:          spec,
			PreviewPolicy: preview,
			ForceRehash:   c.ForceRehash,
		},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

// validateTargetMedia accepts an omitted target Media count or one of at least one.
func validateTargetMedia(target *uint32) error {
	if target != nil && *target == 0 {
		return usageError(fmt.Errorf("target-media must be at least 1"))
	}
	return nil
}

func (c *archiveFilesCommand) Execute(_ []string) error {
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
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.ListArchiveJobFilesRequest, entity.ListArchiveJobFilesResponse](
		ctx,
		c.runtime,
		entity.ArchiveJobService_ListFiles_FullMethodName,
		&entity.ListArchiveJobFilesRequest{
			Id: c.Args.ID, Limit: c.pageLimit(), Cursor: c.Cursor, Order: c.order(), Offset: c.Offset,
			IncludeTotal: c.IncludeTotal, FilterStatus: statuses,
		},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *archiveWriteVolumeAppendCommand) Execute(_ []string) error {
	return writeArchiveVolume(c.runtime, c.Args.ID, c.compressionWriteOptions, c.volumeWriteOptions, &entity.ArchiveMediaTarget{
		Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, Identity: strings.TrimSpace(c.ExpectIdentity),
	})
}

func (c *archiveWriteVolumeFormatCommand) Execute(_ []string) error {
	// Confirm the destructive FORMAT before any request.
	if device := strings.TrimSpace(c.Device); strings.TrimSpace(c.ConfirmFormat) != device {
		return safetyError(usertext.With(fmt.Errorf("confirm-format must exactly match the Hard disk device, device=%q", device), "The value of --confirm-format is not the device. Give the same device to --device and --confirm-format."))
	}
	series, err := c.seriesID()
	if err != nil {
		return err
	}
	return writeArchiveVolume(c.runtime, c.Args.ID, c.compressionWriteOptions, c.volumeWriteOptions, &entity.ArchiveMediaTarget{
		Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, SeriesId: series,
	})
}

// writeArchiveVolume completes target, which holds what the mode adds, from the options both modes share.
func writeArchiveVolume(
	commandRuntime *runtime, jobID int64, compression compressionWriteOptions, options volumeWriteOptions, target *entity.ArchiveMediaTarget,
) error {
	if err := positiveID("Job ID", jobID); err != nil {
		return err
	}
	device := strings.TrimSpace(options.Device)
	if device == "" {
		return usageError(fmt.Errorf("Volume disk device is empty"))
	}
	flagged, err := compression.flagged()
	if err != nil {
		return err
	}
	ctx, cancel := commandRuntime.context()
	defer cancel()

	// A Volume starts off with the built-in values; the Device settings are read only for them.
	var settings *entity.DeviceSettings
	if !compressionComplete(flagged) {
		if settings, err = readDeviceSettings(ctx, commandRuntime); err != nil {
			return err
		}
	}
	target.Kind, target.Device = entity.MediaKind_MEDIA_KIND_VOLUME, device
	target.Name, target.ScriptGroup = strings.TrimSpace(options.Name), strings.TrimSpace(options.ScriptGroup)
	target.Compression = resolveCompression(flagged, settings, "", true)
	reply, err := callRPC[entity.WriteArchiveMediaRequest, entity.WriteArchiveMediaResponse](
		ctx,
		commandRuntime,
		entity.ArchiveJobService_WriteMedia_FullMethodName,
		&entity.WriteArchiveMediaRequest{Id: jobID, Target: target},
	)
	if err != nil {
		return err
	}
	return writeProto(commandRuntime.stdout, reply)
}

func (c *archiveWriteDiscCommand) Execute(_ []string) error {
	if err := positiveID("Job ID", c.Args.ID); err != nil {
		return err
	}
	device, name := strings.TrimSpace(c.Device), strings.TrimSpace(c.Name)
	if device == "" {
		return usageError(fmt.Errorf("Disc device is empty"))
	}
	if c.ReadBack && c.NoReadBack {
		return usageError(fmt.Errorf("provide at most one of --read-back and --no-read-back"))
	}
	series, err := c.seriesID()
	if err != nil {
		return err
	}
	flagged, err := c.flagged()
	if err != nil {
		return err
	}
	ctx, cancel := c.runtime.context()
	defer cancel()

	// Omitting both read-back flags copies the Disc device's setting; a Disc starts with compression
	// off and the built-in values, which the Device settings supply.
	target := &entity.ArchiveMediaTarget{
		Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: device, Name: name, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT,
		ReadBack: proto.Bool(c.ReadBack), SeriesId: series,
	}
	var settings *entity.DeviceSettings
	if (!c.ReadBack && !c.NoReadBack) || !compressionComplete(flagged) {
		if settings, err = readDeviceSettings(ctx, c.runtime); err != nil {
			return err
		}
	}
	if !c.ReadBack && !c.NoReadBack {
		target.ReadBack = proto.Bool(entity.DiscReadBack(settings, device))
	}
	target.Compression = resolveCompression(flagged, settings, device, true)
	reply, err := callRPC[entity.WriteArchiveMediaRequest, entity.WriteArchiveMediaResponse](
		ctx,
		c.runtime,
		entity.ArchiveJobService_WriteMedia_FullMethodName,
		&entity.WriteArchiveMediaRequest{Id: c.Args.ID, Target: target},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *archiveWriteTapeAppendCommand) Execute(_ []string) error {
	// Resolve the registered format before choosing a physical adapter.
	if err := positiveID("Job ID", c.Args.ID); err != nil {
		return err
	}
	options, err := c.options()
	if err != nil {
		return err
	}
	flaggedCompression, err := c.flagged()
	if err != nil {
		return err
	}
	ctx, cancel := c.runtime.deviceContext()
	defer cancel()
	device := strings.TrimSpace(c.Device)
	if device == "" {
		return usageError(fmt.Errorf("Tape device is empty"))
	}
	compression, err := tapeCompression(ctx, c.runtime, device, flaggedCompression)
	if err != nil {
		return err
	}
	barcode := entity.NormalizeMediaIdentity(entity.MediaKind_MEDIA_KIND_TAPE, c.Barcode)
	registered, err := findTapeMedia(ctx, c.runtime, barcode)
	if err != nil {
		return err
	}
	if registered == nil {
		return runtimeError("not_found", usertext.With(fmt.Errorf("Tape is not registered in the Library, barcode=%q", barcode), "The Library has no Tape with this barcode. Check the barcode, or format the Tape first."))
	}
	format := registered.GetProfile().GetTape().FormatName()
	if c.Format != nil && *c.Format != format {
		return safetyError(fmt.Errorf("format conflicts with registered Tape profile, format=%q", format))
	}
	if format == entity.TapeFormatLTFSV1 && options != nil {
		return usageError(fmt.Errorf("tar options are not accepted for LTFS"))
	}

	// Only explicitly supplied APPEND options are checked against the immutable stored profile.
	target := &entity.ArchiveMediaTarget{
		Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: device, Identity: barcode, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND,
		Profile: tapeTargetProfile(format, options), Compression: compression,
	}

	// LTFS retains its identity adapter; raw APPEND verifies the recorded tail under the lease.
	switch format {
	case entity.TapeFormatLTFSV1:
		inspected, err := inspectExpectedTape(ctx, c.runtime, device, barcode)
		if err != nil {
			return err
		}
		if inspected.Media == nil || inspected.Media.Id != registered.Id {
			return safetyError(usertext.With(fmt.Errorf("inspected Tape does not match its registered Media"), "The loaded cartridge does not match its Library record. Load the correct cartridge."))
		}
	case entity.TapeFormatTarPAXV1:
		if err := checkTarWrite(ctx, c.runtime, target); err != nil {
			return err
		}
	default:
		return safetyError(usertext.With(fmt.Errorf("Tape does not support append, format=%q", format), "You cannot add files to this Tape. Select another Tape."))
	}
	return writeArchiveTape(ctx, c.runtime, c.Args.ID, target)
}

func (c *archiveWriteTapeFormatCommand) Execute(_ []string) error {
	// Validate the explicit FORMAT inputs before inspecting the Tape.
	if err := positiveID("Job ID", c.Args.ID); err != nil {
		return err
	}
	barcode, err := entity.NormalizeTapeBarcode(c.Barcode)
	if err != nil {
		return usageError(err)
	}

	// Confirm destructive initialization before format resolution or physical inspection.
	if c.ConfirmFormat != barcode {
		return safetyError(usertext.With(fmt.Errorf("confirm-format must exactly match the Tape barcode, barcode=%q", barcode), "The value of --confirm-format is not the Tape barcode. Give %q to --confirm-format.", barcode))
	}
	series, err := c.seriesID()
	if err != nil {
		return err
	}
	options, err := c.options()
	if err != nil {
		return err
	}
	flaggedCompression, err := c.flagged()
	if err != nil {
		return err
	}

	// Resolve the selected device's FORMAT preference before selecting its physical adapter.
	ctx, cancel := c.runtime.deviceContext()
	defer cancel()
	device := strings.TrimSpace(c.Device)
	if device == "" {
		return usageError(fmt.Errorf("Tape device is empty"))
	}
	format, options, compression, err := resolveTapeFormatTarget(ctx, c.runtime, device, c.Format, options, flaggedCompression)
	if err != nil {
		return err
	}
	target := &entity.ArchiveMediaTarget{
		Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: device, Identity: barcode, Name: strings.TrimSpace(c.Name),
		Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Profile: tapeTargetProfile(format, options), Compression: compression,
		SeriesId: series,
	}
	switch format {
	case entity.TapeFormatLTFSV1:
		if options != nil {
			return usageError(fmt.Errorf("tar options are not accepted for LTFS"))
		}
		inspected, err := inspectTape(ctx, c.runtime, device, &barcode)
		if err != nil {
			return err
		}
		if inspected.Identity != "" && inspected.Identity != barcode {
			return safetyError(usertext.With(fmt.Errorf("Tape barcode does not match the inspected identity, requested=%q inspected=%q", barcode, inspected.Identity), "The loaded cartridge has another barcode. Load the correct cartridge, or change --barcode."))
		}
		if inspected.Media != nil {
			return safetyError(usertext.With(fmt.Errorf("Tape already exists in the Library; delete its Media metadata explicitly before formatting, barcode=%q", barcode), "This Tape is already in the Library. Delete its Media metadata before you format it."))
		}
	case entity.TapeFormatTarPAXV1:
		if err := checkTarWrite(ctx, c.runtime, target); err != nil {
			return err
		}
	default:
		return usageError(fmt.Errorf("unsupported device default format %q; choose --format ltfs_v1 or tar_pax_v1", format))
	}

	// Start one FORMAT using the confirmed barcode, including when MAM reports none.
	return writeArchiveTape(ctx, c.runtime, c.Args.ID, target)
}

func inspectExpectedTape(
	ctx context.Context,
	commandRuntime *runtime,
	device, barcode string,
) (*entity.InspectMediaResponse, error) {
	device = strings.TrimSpace(device)
	barcode = strings.TrimSpace(barcode)
	if device == "" {
		return nil, usageError(fmt.Errorf("Tape device is empty"))
	}
	if barcode == "" {
		return nil, usageError(fmt.Errorf("Tape barcode is empty"))
	}
	inspected, err := inspectTape(ctx, commandRuntime, device, &barcode)
	if err != nil {
		return nil, err
	}
	if inspected.Identity != barcode {
		return nil, safetyError(fmt.Errorf(
			"Tape barcode does not match the inspected identity, requested=%q inspected=%q",
			barcode,
			inspected.Identity,
		))
	}
	return inspected, nil
}

func writeArchiveTape(
	ctx context.Context,
	commandRuntime *runtime,
	id int64,
	target *entity.ArchiveMediaTarget,
) error {
	reply, err := callRPC[entity.WriteArchiveMediaRequest, entity.WriteArchiveMediaResponse](
		ctx,
		commandRuntime,
		entity.ArchiveJobService_WriteMedia_FullMethodName,
		&entity.WriteArchiveMediaRequest{Id: id, Target: target},
	)
	if err != nil {
		return err
	}
	return writeProto(commandRuntime.stdout, reply)
}

// tapeTargetProfile is the profile a Tape write names: LTFS, or tar with the record options given, which
// an APPEND may leave empty to take the registered ones.
func tapeTargetProfile(format string, options *entity.TarFormat) *entity.MediaProfile {
	if format != entity.TapeFormatTarPAXV1 {
		return entity.NewTapeProfile(nil, "")
	}
	if options == nil {
		options = &entity.TarFormat{}
	}
	return entity.NewTapeProfile(options, "")
}
