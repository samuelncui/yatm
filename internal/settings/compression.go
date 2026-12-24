package settings

import (
	"fmt"
	"runtime"
	"strings"
	"unicode"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"google.golang.org/protobuf/proto"
)

const maxExtensionBytes = 255

// stripCompression removes the server-owned list and lowercases the stored extensions.
func stripCompression(value *entity.CompressionSettings) {
	value.BuiltinExcludedExtensions = nil
	for _, list := range []*entity.ExtensionList{value.GetExcludedExtensions(), value.GetOnlyExtensions()} {
		for index, extension := range list.GetExtensions() {
			list.Extensions[index] = strings.ToLower(extension)
		}
	}
}

func attachCompression(value *entity.CompressionSettings) {
	value.BuiltinExcludedExtensions = compression.BuiltinExclusions()
}

// ValidateCompression validates both extension lists; an extension may appear in both lists.
func ValidateCompression(value *entity.CompressionSettings) error {
	for _, list := range []struct {
		name  string
		value *entity.ExtensionList
	}{{"excluded", value.GetExcludedExtensions()}, {"only-compress", value.GetOnlyExtensions()}} {
		seen := make(map[string]struct{}, len(list.value.GetExtensions()))
		for _, extension := range list.value.GetExtensions() {
			if err := validateExtension(extension); err != nil {
				return fmt.Errorf("%s extension %q is invalid, %w", list.name, extension, err)
			}
			key := strings.ToLower(extension)
			if _, ok := seen[key]; ok {
				return fmt.Errorf("%s extension %q is duplicated", list.name, extension)
			}
			seen[key] = struct{}{}
		}
	}
	return nil
}

func validateExtension(extension string) error {
	if extension == "" {
		return fmt.Errorf("it is empty")
	}
	if len(extension) > maxExtensionBytes {
		return fmt.Errorf("it exceeds %d bytes", maxExtensionBytes)
	}
	for _, r := range extension {
		if r == '.' || r == '/' || r == 0 || unicode.IsSpace(r) {
			return fmt.Errorf("it contains a dot, slash, NUL or whitespace")
		}
	}
	return nil
}

const maxCompressionWorkers = 256

// BuiltinCompression returns the built-in Compression values of a Tape device: off, Zstandard, the
// default level, one worker per available CPU and frames of 16 MiB.
func BuiltinCompression() *entity.CompressionOptions {
	return &entity.CompressionOptions{
		Enabled:      proto.Bool(false),
		Algorithm:    proto.String("zstd"),
		Level:        entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(),
		Workers:      proto.Uint32(uint32(min(max(runtime.GOMAXPROCS(0), 1), maxCompressionWorkers))),
		FrameSizeMib: proto.Uint32(compression.ChunkBytes / compression.MinFrameBytes),
	}
}

// ValidateCompressionOptions checks the fields a device sets; an absent field uses the built-in value.
func ValidateCompressionOptions(value *entity.CompressionOptions) error {
	if value == nil {
		return nil
	}
	if value.Algorithm != nil {
		if _, ok := compression.ParseAlgorithm(value.GetAlgorithm()); !ok {
			return fmt.Errorf("algorithm must be zstd or lz4")
		}
	}
	if value.Level != nil {
		if _, ok := compression.LevelOf(value.GetLevel()); !ok {
			return fmt.Errorf("level must be FASTEST, DEFAULT, BETTER or BEST")
		}
	}
	if value.Workers != nil && (value.GetWorkers() < 1 || value.GetWorkers() > maxCompressionWorkers) {
		return fmt.Errorf("workers must be between 1 and %d", maxCompressionWorkers)
	}
	if value.FrameSizeMib != nil {
		return compression.CheckFrameBytes(FrameBytes(value))
	}
	return nil
}

// FrameBytes returns the bytes of a Compression choice's frame size.
func FrameBytes(value *entity.CompressionOptions) int64 {
	return int64(value.GetFrameSizeMib()) * compression.MinFrameBytes
}

// EffectiveExtensions returns the excluded and only-compress lists a frozen Compression value
// selects: an absent list resolves to its built-in value, which is empty for the only list.
func EffectiveExtensions(value *entity.CompressionSettings) (excluded, only []string) {
	excluded = compression.BuiltinExclusions()
	if list := value.GetExcludedExtensions(); list != nil {
		excluded = append([]string(nil), list.Extensions...)
	}
	return excluded, append([]string(nil), value.GetOnlyExtensions().GetExtensions()...)
}
