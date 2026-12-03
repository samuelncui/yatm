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
	if options == nil || options.Enabled == nil || options.Algorithm == nil || options.Level == nil || options.Workers == nil {
		return fmt.Errorf("Archive write requires enabled, algorithm, level and workers for compression")
	}
	return settingspkg.ValidateCompressionOptions(options)
}

// writeCompression freezes one write's Compression: nil when the target turns it off, otherwise the
// target's algorithm, level and workers (already checked by CheckWriteTarget) with the extension lists of the Compression Settings.
func (e *Executor) writeCompression(ctx context.Context, options *entity.CompressionOptions) (*mediapkg.Compression, error) {
	if !options.GetEnabled() {
		return nil, nil
	}
	var value *entity.CompressionSettings
	if e.settings != nil {
		var err error
		if value, err = e.settings.Compression.Current(ctx); err != nil {
			return nil, fmt.Errorf("read Compression Settings failed, %w", err)
		}
	}
	algorithm, _ := compression.ParseAlgorithm(options.GetAlgorithm())
	level, _ := compression.LevelOf(options.GetLevel())
	excluded, only := settingspkg.EffectiveExtensions(value)
	return &mediapkg.Compression{
		Rule:   compression.NewRule(algorithm, true, excluded, only),
		Stream: compression.StreamOptions{Algorithm: algorithm, Level: level, Workers: int(options.GetWorkers())},
	}, nil
}
