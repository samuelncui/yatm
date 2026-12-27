package media

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer/framedtar"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

// prepareTarCapacity observes the prepared Device's remaining capacity and derives the optional
// polling policy for interval. It returns nil when no remaining-space value is available and none can
// be polled.
func prepareTarCapacity(ctx context.Context, logger *logrus.Logger, prepared *tape.Device, interval time.Duration) (*TarCapacityOptions, error) {
	// Obtain the real preparation observation before deriving the optional polling policy.
	provider, err := prepared.Capacity(ctx)
	if err != nil {
		return nil, err
	}

	// A missed optional preparation sample must not prevent later capacity samples. Only a confirmed
	// unsupported query disables recurrence; the prepared Device still owns fatal failures.
	unsupported := tape.CleanUnsupported(provider.Miss)
	sample := provider.Initial
	options := &TarCapacityOptions{Initial: sample}

	// Logging belongs to the optional observer, after native settlement and outside WRITE locks.
	// Its failure count has the same single-worker lifetime as the observer itself.
	failures := uint64(0)
	logObservation := func(ctx context.Context, sample *tape.CapacitySample, err error) {
		if ctx.Err() != nil {
			return
		}
		if err == nil && (sample == nil || sample.RemainingBytes == nil || sample.Quality == tape.CapacityUnknown) {
			err = errors.New("capacity sample returned no remaining-space value")
		}
		if err != nil {
			failures++
			logger.WithContext(ctx).WithField("consecutive_failures", failures).WithError(err).
				Warn("tar capacity sample failed")
			return
		}
		if failures != 0 {
			logger.WithContext(ctx).WithField("consecutive_failures", failures).
				Info("tar capacity sample recovered")
			failures = 0
		}
	}
	if interval > 0 && !unsupported {
		options.Interval = interval
		options.Observe = func(ctx context.Context) (*tape.CapacitySample, error) {
			sample, err := provider.Observe(ctx)
			logObservation(ctx, sample, err)
			return sample, err
		}
	}
	if !unsupported && (sample == nil || sample.RemainingBytes == nil || sample.Quality == tape.CapacityUnknown) {
		logObservation(ctx, sample, provider.Miss)
	}
	if (sample == nil || sample.RemainingBytes == nil) && options.Observe == nil {
		logger.WithContext(ctx).Info("tar capacity unknown; continuing with EW/error handling")
		return nil, nil
	}

	// Report estimates and cadence without claiming bounded native cost, error, lag or latency.
	remaining := "unknown"
	if sample != nil && sample.RemainingBytes != nil {
		remaining = fmt.Sprintf("%d", *sample.RemainingBytes)
	}
	logger.WithContext(ctx).Infof(
		"tar capacity estimate, remaining_native_bytes=%s poll_interval=%s",
		remaining, options.Interval,
	)
	return options, nil
}

// verifyTarFirstRecord rewinds and reads the first record of Tape file 0. The drive must decrypt it
// with the loaded key and read it with the record policy: a filemark or recorded EOD at BOT (no data)
// or a full record of the saved size that starts a tar member proves it, and anything else refuses the
// APPEND.
func verifyTarFirstRecord(ctx context.Context, records tape.Records) error {
	if err := records.Rewind(ctx); err != nil {
		return err
	}
	source := newRecordAhead(records, nil, records.Mode.MaximumBytes, 0)
	defer source.stop()
	record, res, err := source.next(ctx)
	if err != nil {
		return usertext.With(fmt.Errorf("APPEND cannot read the first record of Tape file 0 with the saved key and record policy, %w", err), "YATM cannot read the start of this Tape with its saved key. Use a different Tape.")
	}
	if res.Filemark || res.EOD {
		return nil
	}
	if res.Bytes != records.Mode.MaximumBytes {
		return usertext.With(fmt.Errorf("APPEND finds the first record of Tape file 0 is %d bytes, not the saved record size of %d", res.Bytes, records.Mode.MaximumBytes), "The record size on this Tape differs from the Library. Use the correct Tape.")
	}

	// Only the member's header is read, from this record and, for a long header chain, the next ones.
	start := &tarRecordReader{source: source, ctx: ctx, recordBytes: len(record), record: record, pending: record, next: uint64(len(record))}
	if _, err := framedtar.OpenMember(start, math.MaxInt64); err != nil {
		return fmt.Errorf("APPEND finds no tar member at the start of Tape file 0, %w", err)
	}
	return nil
}

// prepareTarNavigator returns the prepared Device's member seek, or nil when no eligible standard SSC
// pair is available and the Session navigates sequentially.
func prepareTarNavigator(ctx context.Context, logger *logrus.Logger, prepared *tape.Device) (tarNavigator, error) {
	// The prepared provider owns protocol eligibility independently of empirical physical qualification.
	navigator, err := prepared.Navigation(ctx)
	if err != nil {
		return nil, err
	}
	if navigator == nil {
		logger.WithContext(ctx).Info("tar member seek unavailable; using sequential navigation because an eligible standard SSC pair is unavailable")
		return nil, nil
	}
	logger.WithContext(ctx).Info("tar member seek uses standard SSC logical objects; physical validation is reported separately")
	return navigator, nil
}

// logTarPolicy logs the public recovery facts of the tar profile a Session prepares; encoded keys and
// full profiles never enter diagnostics.
func logTarPolicy(ctx context.Context, logger *logrus.Logger, device, action string, profile *entity.TapeProfile) {
	value := profile.GetTar()
	logger.WithContext(ctx).Infof(
		"prepare tar Tape, device=%q format=%q action=%s record_mode=%s record_bytes=%d",
		device, profile.FormatName(), action, value.GetRecordMode(), value.GetRecordBytes(),
	)
}

// assignTarBarcode gives a FORMAT cartridge without a barcode the requested identity, as mkltfs does:
// the identification reported none, so it writes the requested barcode and reads it back. A reported
// barcode matched the request already and is never rewritten; failure precedes any data write.
func assignTarBarcode(ctx context.Context, prepared *tape.Device, expected string, identified *device.Identification) error {
	barcode, err := entity.NormalizeTapeBarcode(expected)
	if err != nil {
		return err
	}
	if identified.Identity != "" {
		return nil
	}
	if err := prepared.WriteBarcode(ctx, barcode); err != nil {
		return fmt.Errorf("write tar Tape barcode failed, %w", err)
	}
	value, err := prepared.Barcode(ctx)
	if err != nil {
		return fmt.Errorf("read back tar Tape barcode failed, %w", err)
	}
	if value != barcode {
		return fmt.Errorf("tar Tape barcode readback differs, requested=%q device=%q", barcode, value)
	}
	return nil
}
