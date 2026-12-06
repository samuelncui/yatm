package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	flags "github.com/jessevdk/go-flags"
	"github.com/samuelncui/yatm/entity"
)

type previewCreateCommand struct {
	runtime *runtime
	selectionOptions
	Priority         int64  `long:"priority" default:"1" description:"Job priority"`
	ForceRehash      bool   `long:"force-rehash" description:"Hash source content without using cached signatures"`
	PreviewPolicy    string `long:"preview-policy" choice:"none" choice:"missing-only" choice:"regenerate-all" default:"missing-only" description:"Preview generation policy"`
	NoSignatureCache bool   `long:"no-signature-cache" description:"Do not write the signature cache onto files this Job reads"`
}

type scanCreateCommand struct {
	runtime *runtime
	selectionOptions
	Priority         int64    `long:"priority" default:"1" description:"Job priority"`
	LocationID       int64    `long:"location-id" description:"Location to scan; exclusive with selected entries"`
	Paths            []string `long:"path" description:"Relative root within --location-id; repeatable"`
	Signature        string   `long:"signature" choice:"known-only" choice:"fill-missing" choice:"force-read" default:"fill-missing" description:"Content fact policy"`
	Result           string   `long:"result" choice:"report" choice:"originals" default:"report" description:"Result publication policy"`
	PreviewPolicy    string   `long:"preview-policy" choice:"none" choice:"missing-only" choice:"regenerate-all" default:"none" description:"Preview generation policy"`
	ForceRehash      bool     `long:"force-rehash" description:"Use force-read signature policy"`
	NoSignatureCache bool     `long:"no-signature-cache" description:"Do not write the signature cache onto files this Job reads"`
}

type scanMediaCommand struct {
	runtime          *runtime
	Priority         int64  `long:"priority" default:"1" description:"Job priority"`
	Device           string `long:"device" required:"yes" description:"Configured Tape or Disc drive whose loaded medium to read, or a Hard disk's /dev/disk/by-id path"`
	ScriptGroup      string `long:"script-group" description:"Hard disk only: the Script group that mounts the disk; omitted, the group recommended for the disk's type or the only configured group"`
	Signature        string `long:"signature" choice:"known-only" choice:"fill-missing" choice:"force-read" description:"Hard disk only: use signature cache entries (default: fill-missing)"`
	ForceRehash      bool   `long:"force-rehash" description:"Hard disk only: read every file, as --signature force-read"`
	PreviewPolicy    string `long:"preview-policy" choice:"none" choice:"missing-only" choice:"regenerate-all" default:"none" description:"Preview generation policy"`
	NoSignatureCache bool   `long:"no-signature-cache" description:"Do not write the signature cache onto files this Job reads"`
	// A Tape the Library has no record of is read with the values of its Library export's profile.
	Format      *string `long:"format" choice:"ltfs_v1" choice:"tar_pax_v1" description:"Tape drive only: the format of a Tape the Library has no record of"`
	RecordMode  *string `long:"record-mode" choice:"fixed" choice:"variable" description:"Tape drive only: the record mode of a tar Tape the Library has no record of"`
	RecordBytes *uint32 `long:"record-bytes" description:"Tape drive only: the record size in bytes of a tar Tape the Library has no record of"`
	KeyFile     string  `long:"key-file" value-name:"FILE" description:"Tape drive only: read the encryption key of a Tape the Library has no record of from FILE, or - for stdin"`
}

type scanApplyCommand struct {
	runtime       *runtime
	Changed       string     `long:"changed" choice:"take" choice:"damaged" description:"Changed copies on a Volume: take the current content, or mark them damaged"`
	LikelyDamaged string     `long:"likely-damaged" choice:"take" choice:"damaged" description:"Copies whose content changed while size and mtime did not, on a Volume: take the current content, or mark them damaged"`
	Vanished      string     `long:"vanished" choice:"remove" choice:"missing" description:"Copies gone from a Volume: remove their records, or mark them missing"`
	Unread        string     `long:"unread" choice:"keep" choice:"unreadable" description:"Copies an incomplete read did not reach, on any recorded Media: keep their records as they are, or mark them unreadable"`
	Args          fileIDArgs `positional-args:"yes"`
}

type scanProgressCommand struct {
	runtime *runtime
	Args    fileIDArgs `positional-args:"yes"`
}

type scanResultsCommand struct {
	runtime *runtime
	jobResultPageOptions
	Args fileIDArgs `positional-args:"yes"`
}

type libraryExportCommand struct {
	runtime *runtime
	Output  string `long:"output" value-name:"FILE" required:"yes" description:"Local destination or - for stdout"`
}

type libraryImportCommand struct {
	runtime *runtime
	Input   string `long:"input" value-name:"FILE" required:"yes" description:"Local source or - for stdin"`
	DryRun  bool   `long:"dryrun" description:"Validate the snapshot and roll the import back"`
}

type libraryTrimCommand struct {
	runtime   *runtime
	Positions bool `long:"positions" description:"Trim invalid Positions"`
	Files     bool `long:"files" description:"Trim Files without originals or version history"`
	DryRun    bool `long:"dryrun" description:"Report the rows that would be trimmed without trimming them"`
}

func registerPreviewCommands(root *flags.Command, commandRuntime *runtime) error {
	group, err := addGroup(root, "preview", "Generate Previews")
	if err != nil {
		return err
	}
	return addCommands(
		group,
		commandSpec{name: "get", description: "Read existing Preview metadata without generation", handler: &previewGetCommand{runtime: commandRuntime}},
		commandSpec{name: "capabilities", description: "Inspect the optional Preview helper", handler: &previewCapabilitiesCommand{runtime: commandRuntime}},
		commandSpec{name: "create", description: "Create a Scan with previews", handler: &previewCreateCommand{runtime: commandRuntime}},
	)
}

func registerScanCommands(root *flags.Command, commandRuntime *runtime) error {
	group, err := addGroup(root, "scan", "Scan originals or Media using one content pipeline")
	if err != nil {
		return err
	}
	return addCommands(
		group,
		commandSpec{name: "create", description: "Scan a Location or Library selections with explicit content and result policies", handler: &scanCreateCommand{runtime: commandRuntime}},
		commandSpec{name: "media", description: "Read the medium a device holds; its result waits for scan apply", handler: &scanMediaCommand{runtime: commandRuntime}},
		commandSpec{name: "apply", description: "Apply a READY Media Scan's result to the Library", handler: &scanApplyCommand{runtime: commandRuntime}},
		commandSpec{name: "progress", description: "Get Scan progress and counts", handler: &scanProgressCommand{runtime: commandRuntime}},
		commandSpec{name: "results", description: "List one Location or Media scan result page", handler: &scanResultsCommand{runtime: commandRuntime}},
	)
}

func registerLibraryCommands(root *flags.Command, commandRuntime *runtime) error {
	group, err := addGroup(root, "library", "Transfer and trim Library metadata")
	if err != nil {
		return err
	}
	return addCommands(
		group,
		commandSpec{name: "export", description: "Export a JSON Lines Library snapshot", handler: &libraryExportCommand{runtime: commandRuntime}},
		commandSpec{name: "import", description: "Import a Library snapshot", handler: &libraryImportCommand{runtime: commandRuntime}},
		commandSpec{name: "trim", description: "Trim invalid Library metadata", handler: &libraryTrimCommand{runtime: commandRuntime}},
	)
}

func (c *previewCreateCommand) Execute(_ []string) error {
	preview := previewPolicy(c.PreviewPolicy)
	ctx, cancel := c.runtime.context()
	defer cancel()
	selections, err := c.selections()
	if err != nil {
		return err
	}
	if len(selections) == 0 {
		return usageError(fmt.Errorf("at least one file-id or location selection is required"))
	}

	// Preview is one stage in the common Scan, not another Job kind.
	policy := entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING
	if c.ForceRehash {
		policy = entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ
	}
	reply, err := callRPC[entity.CreateScanJobRequest, entity.CreateScanJobResponse](
		ctx,
		c.runtime,
		entity.ScanJobService_Create_FullMethodName,
		&entity.CreateScanJobRequest{
			Priority: c.Priority,
			Spec: &entity.ScanJobSpec{
				Selections:          selections,
				SignaturePolicy:     policy,
				ResultPolicy:        entity.ScanResultPolicy_SCAN_RESULT_POLICY_PUBLISH_ORIGINALS,
				PreviewPolicy:       preview,
				WriteSignatureCache: signatureCacheChoice(c.NoSignatureCache),
			},
		},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *scanCreateCommand) Execute(_ []string) error {
	// Require one explicit source; a content policy never silently adds other sources.
	selections, err := c.selections()
	if err != nil {
		return err
	}
	if (c.LocationID != 0) == (len(selections) > 0) || c.LocationID < 0 {
		return usageError(fmt.Errorf("choose one Location or set of file selections; scan media reads a device"))
	}
	if len(c.Paths) > 0 && c.LocationID == 0 {
		return usageError(fmt.Errorf("path requires location-id"))
	}
	if c.LocationID > 0 {
		selections = locationSelections(c.LocationID, c.Paths)
	}
	preview := previewPolicy(c.PreviewPolicy)

	results := map[string]entity.ScanResultPolicy{"report": entity.ScanResultPolicy_SCAN_RESULT_POLICY_REPORT_ONLY, "originals": entity.ScanResultPolicy_SCAN_RESULT_POLICY_PUBLISH_ORIGINALS}
	policy := scanSignaturePolicies[c.Signature]
	if c.ForceRehash {
		policy = entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ
	}
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.CreateScanJobRequest, entity.CreateScanJobResponse](ctx, c.runtime, entity.ScanJobService_Create_FullMethodName,
		&entity.CreateScanJobRequest{Priority: c.Priority, Spec: &entity.ScanJobSpec{Selections: selections, SignaturePolicy: policy, ResultPolicy: results[c.Result], PreviewPolicy: preview,
			WriteSignatureCache: signatureCacheChoice(c.NoSignatureCache)}})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

var scanSignaturePolicies = map[string]entity.ScanSignaturePolicy{
	"known-only":   entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY,
	"fill-missing": entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING,
	"force-read":   entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ,
}

func (c *scanMediaCommand) Execute(_ []string) error {
	// Name one device; Tapes and Discs are read completely, so only a Hard disk takes a policy.
	device := strings.TrimSpace(c.Device)
	if device == "" {
		return usageError(fmt.Errorf("Media device is empty"))
	}
	policy := scanSignaturePolicies[c.Signature]
	if c.ForceRehash {
		policy = entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ
	}
	unrecorded, err := c.unrecordedTape()
	if err != nil {
		return err
	}
	spec := &entity.ScanJobSpec{SignaturePolicy: policy, PreviewPolicy: previewPolicy(c.PreviewPolicy), WriteSignatureCache: signatureCacheChoice(c.NoSignatureCache)}
	ctx, cancel := c.runtime.context()
	defer cancel()

	// The device listing tells a Tape drive from a Disc drive and a Hard disk.
	devices, err := callRPC[entity.ListDevicesRequest, entity.ListDevicesResponse](ctx, c.runtime, entity.MediaService_ListDevices_FullMethodName, &entity.ListDevicesRequest{})
	if err != nil {
		return err
	}
	var names []string
	for _, configured := range devices.Devices {
		names = append(names, configured.Device)
		if configured.Device != device {
			continue
		}
		kind := map[entity.DeviceKind]entity.MediaKind{
			entity.DeviceKind_DEVICE_KIND_TAPE:   entity.MediaKind_MEDIA_KIND_TAPE,
			entity.DeviceKind_DEVICE_KIND_DISC:   entity.MediaKind_MEDIA_KIND_DISC,
			entity.DeviceKind_DEVICE_KIND_VOLUME: entity.MediaKind_MEDIA_KIND_VOLUME,
		}[configured.Kind]
		if kind != entity.MediaKind_MEDIA_KIND_TAPE && unrecorded != nil {
			return usageError(fmt.Errorf("--format, --record-mode, --record-bytes and --key-file apply only to a Tape drive"))
		}
		if kind != entity.MediaKind_MEDIA_KIND_VOLUME && (policy != entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_UNSPECIFIED || c.ScriptGroup != "") {
			return usageError(fmt.Errorf("a Tape or Disc is read completely; --signature and --force-rehash apply only to a Hard disk, and --script-group too"))
		}
		target := &entity.ReadMediaTarget{Kind: kind, Device: device, ScriptGroup: strings.TrimSpace(c.ScriptGroup), Profile: unrecorded}
		if kind == entity.MediaKind_MEDIA_KIND_TAPE && spec.PreviewPolicy != entity.PreviewPolicy_PREVIEW_POLICY_NONE {
			// A Tape reads sequentially and cannot generate Previews.
			return usageError(fmt.Errorf("a Tape cannot generate Previews; --preview-policy must be none for Tape drive %q", device))
		}
		spec.Target = target
	}
	if spec.Target == nil {
		return usageError(fmt.Errorf("device %q is not configured; configured devices: %s", device, strings.Join(names, ", ")))
	}
	reply, err := callRPC[entity.CreateScanJobRequest, entity.CreateScanJobResponse](ctx, c.runtime, entity.ScanJobService_Create_FullMethodName,
		&entity.CreateScanJobRequest{Priority: c.Priority, Spec: spec})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

// unrecordedTape reads the values a Tape without a Library record is scanned with, or nil when none
// is given. A tar Tape needs both record values; the key is read from a file or stdin and never
// printed.
func (c *scanMediaCommand) unrecordedTape() (*entity.MediaProfile, error) {
	keyFile := strings.TrimSpace(c.KeyFile)
	if c.Format == nil {
		if c.RecordMode != nil || c.RecordBytes != nil || keyFile != "" {
			return nil, usageError(fmt.Errorf("--record-mode, --record-bytes and --key-file need --format"))
		}
		return nil, nil
	}
	var tar *entity.TarFormat
	switch {
	case *c.Format == entity.TapeFormatTarPAXV1 && (c.RecordMode == nil || c.RecordBytes == nil):
		return nil, usageError(fmt.Errorf("a tar Tape needs both --record-mode and --record-bytes from its Library export"))
	case *c.Format == entity.TapeFormatTarPAXV1:
		options, err := (tapeWriteOptions{RecordMode: c.RecordMode, RecordBytes: c.RecordBytes}).options()
		if err != nil {
			return nil, err
		}
		tar = options
	case c.RecordMode != nil || c.RecordBytes != nil:
		return nil, usageError(fmt.Errorf("an LTFS Tape takes no --record-mode or --record-bytes"))
	}
	var key string
	if keyFile != "" {
		var data []byte
		var err error
		if keyFile == "-" {
			data, err = io.ReadAll(c.runtime.stdin)
		} else {
			data, err = os.ReadFile(keyFile)
		}
		if err != nil {
			return nil, runtimeError("io", fmt.Errorf("read the Tape encryption key failed, %w", err))
		}
		if key = strings.TrimRight(string(data), "\r\n"); key == "" {
			return nil, usageError(fmt.Errorf("the --key-file holds no key"))
		}
	}
	return entity.NewTapeProfile(tar, key), nil
}

func (c *scanApplyCommand) Execute(_ []string) error {
	if err := positiveID("Job ID", c.Args.ID); err != nil {
		return err
	}
	content := map[string]entity.ScanContentChoice{"take": entity.ScanContentChoice_SCAN_CONTENT_CHOICE_TAKE_CURRENT, "damaged": entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED}
	vanished := map[string]entity.ScanVanishedChoice{"remove": entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE, "missing": entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_MARK_MISSING}
	unread := map[string]entity.ScanUnreadChoice{"keep": entity.ScanUnreadChoice_SCAN_UNREAD_CHOICE_KEEP, "unreadable": entity.ScanUnreadChoice_SCAN_UNREAD_CHOICE_MARK_UNREADABLE}

	// The server checks the choices against the result: each kind the result holds on a Volume needs
	// one, and recorded copies an incomplete read did not reach need the unread choice on any recorded medium.
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.ApplyScanJobRequest, entity.ApplyScanJobResponse](ctx, c.runtime, entity.ScanJobService_Apply_FullMethodName,
		&entity.ApplyScanJobRequest{Id: c.Args.ID, Changed: content[c.Changed], LikelyDamaged: content[c.LikelyDamaged], Vanished: vanished[c.Vanished],
			Unread: unread[c.Unread]})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *scanProgressCommand) Execute(args []string) error {
	return (&jobProgressCommand{runtime: c.runtime, Args: c.Args}).Execute(args)
}

// signatureCacheChoice maps --no-signature-cache; omission keeps the server default, which writes.
func signatureCacheChoice(skip bool) *bool {
	if !skip {
		return nil
	}
	skipped := false
	return &skipped
}

// previewPolicy maps --preview-policy, which the flag parser restricts to its three choices.
func previewPolicy(value string) entity.PreviewPolicy {
	switch value {
	case "missing-only":
		return entity.PreviewPolicy_PREVIEW_POLICY_MISSING_ONLY
	case "regenerate-all":
		return entity.PreviewPolicy_PREVIEW_POLICY_REGENERATE_ALL
	default:
		return entity.PreviewPolicy_PREVIEW_POLICY_NONE
	}
}

func (c *scanResultsCommand) Execute(_ []string) error {
	// Validate page controls before selecting the typed result service.
	if err := positiveID("Job ID", c.Args.ID); err != nil {
		return err
	}
	if err := c.jobResultPageOptions.validate(); err != nil {
		return err
	}
	ctx, cancel := c.runtime.context()
	defer cancel()
	job, err := getJob(ctx, c.runtime, c.Args.ID)
	if err != nil {
		return err
	}
	if job.Job == nil {
		return runtimeError("internal", fmt.Errorf("Job lookup returned no Job"))
	}

	if job.Job.Kind != entity.JobKind_JOB_KIND_SCAN {
		return usageError(fmt.Errorf("Job is not a Location or Media scan"))
	}
	return c.writeScanEntries(ctx, c.runtime, c.Args.ID)
}

func (c *libraryExportCommand) Execute(_ []string) error {
	// Apply one request deadline to either supported export destination.
	ctx, cancel := c.runtime.context()
	defer cancel()
	if c.Output != "-" {
		return c.runtime.saveLibraryExport(ctx, c.Output)
	}

	// Preserve the server's bounded JSON Lines stream on stdout.
	response, err := c.runtime.request(ctx, http.MethodGet, "/library/_export", nil)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(c.runtime.stdout, response.Body)
	closeErr := response.Body.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return runtimeError("io", fmt.Errorf("stream Library export failed, %w", err))
	}
	return nil
}

func (c *libraryImportCommand) Execute(_ []string) error {
	// Open the local input before checking the remote mutation target.
	input := io.Reader(c.runtime.stdin)
	var file *os.File
	if c.Input != "-" {
		var err error
		file, err = os.Open(c.Input)
		if err != nil {
			return runtimeError("io", fmt.Errorf("open Library import failed, path=%q, %w", c.Input, err))
		}
		defer file.Close()
		input = file
	}
	// The import replaces the Catalog in one transaction that stops with this command, so it waits
	// until the server answers unless --timeout is set.
	ctx, cancel := c.runtime.waitContext()
	defer cancel()
	if err := c.runtime.checkStatus(ctx); err != nil {
		return err
	}

	// Stream the confirmed snapshot into the server once; a dry run rolls it back server-side.
	target := "/library/_import"
	if c.DryRun {
		target += "?dryrun=true"
	}
	response, err := c.runtime.request(ctx, http.MethodPost, target, input)
	if err != nil {
		return err
	}
	var result struct {
		Result string `json:"result"`
	}
	decodeErr := json.NewDecoder(response.Body).Decode(&result)
	closeErr := response.Body.Close()
	if err := errors.Join(decodeErr, closeErr); err != nil {
		return runtimeError("http", fmt.Errorf("read Library import response failed, %w", err))
	}
	return writeJSON(c.runtime.stdout, result)
}

func (c *libraryTrimCommand) Execute(_ []string) error {
	// Resolve the trim scope before any remote checks.
	if !c.Positions && !c.Files {
		return usageError(fmt.Errorf("library trim requires --positions or --files"))
	}

	// Verify both server paths before changing Library metadata.
	ctx, cancel := c.runtime.context()
	defer cancel()
	if err := c.runtime.checkStatus(ctx); err != nil {
		return err
	}

	// Apply the selected trims in one RPC.
	reply, err := callRPC[entity.TrimLibraryRequest, entity.TrimLibraryResponse](
		ctx,
		c.runtime,
		entity.LibraryService_Trim_FullMethodName,
		&entity.TrimLibraryRequest{TrimPosition: c.Positions, TrimFile: c.Files, Dryrun: c.DryRun},
	)
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}
