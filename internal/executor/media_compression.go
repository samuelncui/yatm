package executor

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
)

// validateWriteCompression requires an Archive target's concrete Compression choice; nothing defers
// to the device.
func validateWriteCompression(options *entity.CompressionOptions) error {
	if options == nil || options.Enabled == nil || options.Algorithm == nil || options.Level == nil || options.Workers == nil ||
		options.FrameSizeMib == nil {
		return fmt.Errorf("Archive write requires enabled, algorithm, level, workers and frame size for compression")
	}
	return settingspkg.ValidateCompressionOptions(options)
}

// writeCompression freezes one write's Compression from the target's choice, which CheckWriteTarget
// checked: its algorithm, level, workers and frame size with the extension lists of the Compression
// Settings. A choice that is off compresses no file, and a tar write takes its workers and frame size.
func (e *Executor) writeCompression(ctx context.Context, options *entity.CompressionOptions) (*mediapkg.Compression, error) {
	stream := compression.StreamOptions{Algorithm: compression.Zstd, Workers: int(options.GetWorkers()), FrameBytes: int(settingspkg.FrameBytes(options))}
	if !options.GetEnabled() {
		return &mediapkg.Compression{Stream: stream}, nil
	}
	var value *entity.CompressionSettings
	if e.settings != nil {
		var err error
		if value, err = e.settings.Compression.Current(ctx); err != nil {
			return nil, fmt.Errorf("read Compression Settings failed, %w", err)
		}
	}
	stream.Algorithm, _ = compression.ParseAlgorithm(options.GetAlgorithm())
	stream.Level, _ = compression.LevelOf(options.GetLevel())
	excluded, only := settingspkg.EffectiveExtensions(value)
	return &mediapkg.Compression{Rule: compression.NewRule(stream.Algorithm, true, excluded, only), Stream: stream}, nil
}
