package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	flags "github.com/jessevdk/go-flags"
	"github.com/samuelncui/yatm/entity"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type settingsLibraryCommand struct {
	runtime *runtime
	Include *string `long:"include-files-without-versions" choice:"true" choice:"false" description:"Set whether the default Library view includes files without versions"`
}

type settingsGeneralCommand struct {
	runtime                    *runtime
	ConfirmRemove              *string `long:"confirm-remove" choice:"true" choice:"false" description:"Require browser confirmation before moving entries into Trash; CLI still requires explicit confirmation"`
	SkipAddEntriesConfirmation *string `long:"skip-add-entries-confirmation" choice:"true" choice:"false" description:"Skip the browser confirmation before adding selected inventory entries to Library"`
	SkipAddMediaConfirmation   *string `long:"skip-add-media-confirmation" choice:"true" choice:"false" description:"Skip the browser confirmation before adding a Media's whole inventory to Library"`
}

type settingsCompressionCommand struct {
	runtime            *runtime
	ExcludedExtensions *string `long:"excluded-extensions" description:"Replace the excluded extensions with this comma-separated list; an empty value sets an empty list"`
	OnlyExtensions     *string `long:"only-extensions" description:"Replace the only-compress extensions with this comma-separated list; an empty value sets an empty list"`
	ResetExcluded      bool    `long:"reset-excluded-extensions" description:"Reset the excluded extensions to the built-in list"`
	ResetOnly          bool    `long:"reset-only-extensions" description:"Reset the only-compress extensions to the built-in empty list"`
}

type settingsPreviewCommand struct {
	runtime     *runtime
	PreviewJSON string `long:"preview-json" description:"Read PreviewSettings protobuf JSON from this file"`
}

type settingsJobCommand struct {
	runtime       *runtime
	ExecutionJSON string `long:"execution-json" description:"Read JobExecutionSettings protobuf JSON from this file"`
}

type settingsDeviceCommand struct {
	runtime    *runtime
	DeviceJSON string `long:"device-json" description:"Read DeviceSettings protobuf JSON from this file; saving Device settings performs no hardware operation"`
}

type settingsAccessCommand struct{ runtime *runtime }

type settingsBrowseCommand struct {
	runtime *runtime
	Path    string `long:"path" description:"Authorized absolute path; empty lists the access ranges"`
	Cursor  string `long:"cursor" description:"Directory page cursor"`
	Limit   int32  `long:"limit" default:"100" description:"Maximum directories in this page"`
}

func registerSettingsCommands(root *flags.Command, rt *runtime) error {
	// Expose persisted preferences and administrator-constrained directory browsing.
	group, err := addGroup(root, "settings", "Preferences and authorized directory browsing")
	if err != nil {
		return err
	}
	return addCommands(group,
		commandSpec{name: "general", description: "Read or update the browser confirmation preferences", handler: &settingsGeneralCommand{runtime: rt}},
		commandSpec{name: "compression", description: "Read or update the file types Compression leaves as is", handler: &settingsCompressionCommand{runtime: rt}},
		commandSpec{name: "library", description: "Read or update the default Library view", handler: &settingsLibraryCommand{runtime: rt}},
		commandSpec{name: "preview", description: "Read or update Preview generation preferences", handler: &settingsPreviewCommand{runtime: rt}},
		commandSpec{name: "job", description: "Read or update the Job pipeline preferences", handler: &settingsJobCommand{runtime: rt}},
		commandSpec{name: "devices", description: "Read or replace Device settings without operating hardware", handler: &settingsDeviceCommand{runtime: rt}},
		commandSpec{name: "access", description: "List administrator access ranges and migration results", handler: &settingsAccessCommand{runtime: rt}},
		commandSpec{name: "browse", description: "Browse authorized directories", handler: &settingsBrowseCommand{runtime: rt}},
	)
}

func (c *settingsLibraryCommand) Execute(_ []string) error {
	// Read the effective group before applying optional field updates.
	changing := c.Include != nil
	ctx, cancel := c.runtime.context()
	defer cancel()
	value, err := getSettings(ctx, c.runtime, entity.SettingsGroup_SETTINGS_GROUP_LIBRARY)
	if err != nil {
		return err
	}
	settings := value.GetLibrary()
	if settings == nil {
		return runtimeError("protocol", fmt.Errorf("Library settings reply is missing"))
	}
	if !changing {
		return writeProto(c.runtime.stdout, settings)
	}

	// Publish the explicit value without confusing false with an omitted option.
	if c.Include != nil {
		settings.IncludeFilesWithoutVersions = *c.Include == "true"
	}
	reply, err := updateSettings(ctx, c.runtime, &entity.SettingsValue{Value: &entity.SettingsValue_Library{Library: settings}})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply.GetLibrary())
}

func (c *settingsGeneralCommand) Execute(_ []string) error {
	// Read the effective group before applying optional field updates.
	changing := c.ConfirmRemove != nil || c.SkipAddEntriesConfirmation != nil || c.SkipAddMediaConfirmation != nil
	ctx, cancel := c.runtime.context()
	defer cancel()
	value, err := getSettings(ctx, c.runtime, entity.SettingsGroup_SETTINGS_GROUP_GENERAL)
	if err != nil {
		return err
	}
	settings := value.GetGeneral()
	if settings == nil {
		return runtimeError("protocol", fmt.Errorf("General settings reply is missing"))
	}
	if !changing {
		return writeProto(c.runtime.stdout, settings)
	}

	// Publish the explicit values without confusing false with an omitted option.
	if c.ConfirmRemove != nil {
		settings.ConfirmRemove = *c.ConfirmRemove == "true"
	}
	if c.SkipAddEntriesConfirmation != nil {
		settings.SkipAddEntriesConfirmation = *c.SkipAddEntriesConfirmation == "true"
	}
	if c.SkipAddMediaConfirmation != nil {
		settings.SkipAddMediaConfirmation = *c.SkipAddMediaConfirmation == "true"
	}
	reply, err := updateSettings(ctx, c.runtime, &entity.SettingsValue{Value: &entity.SettingsValue_General{General: settings}})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply.GetGeneral())
}

func (c *settingsCompressionCommand) Execute(_ []string) error {
	// Read the effective group before applying only the named lists.
	if (c.ExcludedExtensions != nil && c.ResetExcluded) || (c.OnlyExtensions != nil && c.ResetOnly) {
		return usageError(fmt.Errorf("a list is either set or reset to built-in, not both"))
	}
	changing := c.ExcludedExtensions != nil || c.OnlyExtensions != nil || c.ResetExcluded || c.ResetOnly
	ctx, cancel := c.runtime.context()
	defer cancel()
	value, err := getSettings(ctx, c.runtime, entity.SettingsGroup_SETTINGS_GROUP_COMPRESSION)
	if err != nil {
		return err
	}
	settings := value.GetCompression()
	if settings == nil {
		return runtimeError("protocol", fmt.Errorf("Compression settings reply is missing"))
	}
	if !changing {
		return writeProto(c.runtime.stdout, settings)
	}

	// An absent list uses its built-in value; an empty value sets an explicit empty list.
	if c.ResetExcluded {
		settings.ExcludedExtensions = nil
	}
	if c.ResetOnly {
		settings.OnlyExtensions = nil
	}
	if c.ExcludedExtensions != nil {
		settings.ExcludedExtensions = extensionList(*c.ExcludedExtensions)
	}
	if c.OnlyExtensions != nil {
		settings.OnlyExtensions = extensionList(*c.OnlyExtensions)
	}
	reply, err := updateSettings(ctx, c.runtime, &entity.SettingsValue{Value: &entity.SettingsValue_Compression{Compression: settings}})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply.GetCompression())
}

func extensionList(value string) *entity.ExtensionList {
	list := &entity.ExtensionList{}
	if value == "" {
		return list
	}
	for _, extension := range strings.Split(value, ",") {
		list.Extensions = append(list.Extensions, strings.TrimSpace(extension))
	}
	return list
}

func (c *settingsPreviewCommand) Execute(_ []string) error {
	// Display the effective group; a replacement file carries the whole typed value.
	ctx, cancel := c.runtime.context()
	defer cancel()
	if c.PreviewJSON == "" {
		value, err := getSettings(ctx, c.runtime, entity.SettingsGroup_SETTINGS_GROUP_PREVIEW)
		if err != nil {
			return err
		}
		if value.GetPreview() == nil {
			return runtimeError("protocol", fmt.Errorf("Preview settings reply is missing"))
		}
		return writeProto(c.runtime.stdout, value.GetPreview())
	}

	// Replace the complete Preview group from the bounded input file.
	settings := &entity.PreviewSettings{}
	if err := readSettingsJSON(c.PreviewJSON, "Preview", settings); err != nil {
		return err
	}
	reply, err := updateSettings(ctx, c.runtime, &entity.SettingsValue{Value: &entity.SettingsValue_Preview{Preview: settings}})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply.GetPreview())
}

func (c *settingsJobCommand) Execute(_ []string) error {
	changing := c.ExecutionJSON != ""
	ctx, cancel := c.runtime.context()
	defer cancel()
	value, err := getSettings(ctx, c.runtime, entity.SettingsGroup_SETTINGS_GROUP_JOB)
	if err != nil {
		return err
	}
	settings := value.GetJob()
	if settings == nil {
		return runtimeError("protocol", fmt.Errorf("Job settings reply is missing"))
	}
	if !changing {
		return writeProto(c.runtime.stdout, settings)
	}

	// Replace the execution limits while retaining the typed Job group.
	if settings.Execution == nil {
		settings.Execution = &entity.JobExecutionSettings{}
	}
	if err := readSettingsJSON(c.ExecutionJSON, "Job execution", settings.Execution); err != nil {
		return err
	}
	reply, err := updateSettings(ctx, c.runtime, &entity.SettingsValue{Value: &entity.SettingsValue_Job{Job: settings}})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply.GetJob())
}

func (c *settingsDeviceCommand) Execute(_ []string) error {
	// Read the complete typed group without querying physical devices.
	ctx, cancel := c.runtime.context()
	defer cancel()
	if c.DeviceJSON == "" {
		value, err := getSettings(ctx, c.runtime, entity.SettingsGroup_SETTINGS_GROUP_DEVICE)
		if err != nil {
			return err
		}
		if value.GetDevice() == nil {
			return runtimeError("protocol", fmt.Errorf("Device settings reply is missing"))
		}
		return writeProto(c.runtime.stdout, value.GetDevice())
	}

	// Replace only the Device settings; admission validates hardware later.
	settings := &entity.DeviceSettings{}
	if err := readSettingsJSON(c.DeviceJSON, "Device", settings); err != nil {
		return err
	}
	reply, err := updateSettings(ctx, c.runtime, &entity.SettingsValue{Value: &entity.SettingsValue_Device{Device: settings}})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply.GetDevice())
}

func getSettings(ctx context.Context, rt *runtime, group entity.SettingsGroup) (*entity.SettingsValue, error) {
	reply, err := callRPC[entity.GetSettingsRequest, entity.GetSettingsResponse](ctx, rt, entity.SettingsService_Get_FullMethodName,
		&entity.GetSettingsRequest{Group: group})
	if err != nil {
		return nil, err
	}
	return reply.GetValue(), nil
}

func updateSettings(ctx context.Context, rt *runtime, value *entity.SettingsValue) (*entity.SettingsValue, error) {
	reply, err := callRPC[entity.UpdateSettingsRequest, entity.UpdateSettingsResponse](ctx, rt, entity.SettingsService_Update_FullMethodName,
		&entity.UpdateSettingsRequest{Value: value})
	if err != nil {
		return nil, err
	}
	return reply.GetValue(), nil
}

// readSettingsJSON decodes one bounded settings file into a settings group.
func readSettingsJSON(path, label string, value proto.Message) error {
	file, err := os.Open(path)
	if err != nil {
		return runtimeError("io", err)
	}
	defer file.Close()
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return runtimeError("io", err)
	}
	if len(data) > limit {
		return usageError(fmt.Errorf("%s settings exceed 1 MiB", label))
	}
	if err := protojson.Unmarshal(data, value); err != nil {
		return usageError(fmt.Errorf("invalid %s settings: %w", label, err))
	}
	return nil
}

func (c *settingsAccessCommand) Execute(_ []string) error {
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.GetLocationAccessRequest, entity.GetLocationAccessResponse](ctx, c.runtime, entity.LocationService_GetAccess_FullMethodName, &entity.GetLocationAccessRequest{})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}

func (c *settingsBrowseCommand) Execute(_ []string) error {
	// Reject invalid page controls before directory access.
	if c.Limit < 1 || c.Limit > 500 {
		return usageError(fmt.Errorf("directory limit must be between 1 and 500"))
	}

	// Browse only server-authorized directories within the requested page.
	ctx, cancel := c.runtime.context()
	defer cancel()
	reply, err := callRPC[entity.BrowsePathsRequest, entity.BrowsePathsResponse](ctx, c.runtime, entity.LocationService_BrowsePaths_FullMethodName, &entity.BrowsePathsRequest{Path: c.Path, Cursor: c.Cursor, Limit: c.Limit})
	if err != nil {
		return err
	}
	return writeProto(c.runtime.stdout, reply)
}
