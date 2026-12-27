package executor

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

// OpenCalibrationDrive loads the cartridge in the leased device and calibrates on whatever it holds;
// neither the Library nor the cartridge's contents are consulted. The caller holds the attempt's lease
// and owns Finish of a returned drive; a failure unloads the cartridge. logger is the Calibration's log,
// which receives the warning of a failure cleanup that leaves the cartridge loaded.
func (e *Executor) OpenCalibrationDrive(ctx context.Context, jobID int64, device string, logger *logrus.Logger) (*devicepkg.CalibrationDrive, error) {
	handle, err := e.calibrationTape(jobID, device, logger)
	if err != nil {
		return nil, err
	}
	return handle.OpenCalibrationDrive(ctx)
}

// calibrationTape is the Tape drive the Calibration attempt holds.
func (e *Executor) calibrationTape(jobID int64, device string, logger *logrus.Logger) (*devicepkg.Tape, error) {
	leases, err := e.attemptLeases(jobID)
	if err != nil {
		return nil, err
	}
	return e.tapes.Open(leases, device, logger), nil
}

// calibrationTestDataChunkBytes is how much test data is written between two wrap reports.
const calibrationTestDataChunkBytes = 4 << 30

// OpenCalibrationTestDrive overwrites the loaded cartridge from the beginning of tape with zero
// records until the drive's wrap report shows wraps 0 and 1 complete, and returns the drive ready
// to calibrate on them. Like FORMAT, it identifies the cartridge through the identification script
// and refuses one that is registered Media or cannot be identified, and examines nothing else; that
// refusal leaves the cartridge as it is and any later failure unloads it.
// The caller holds the attempt's lease.
func (e *Executor) OpenCalibrationTestDrive(ctx context.Context, jobID int64, device string, logger *logrus.Logger) (*devicepkg.CalibrationDrive, error) {
	options := entity.TapeDefaultTarFormat()
	profile := entity.NewTarFormat(options.GetRecordMode(), options.GetRecordBytes())
	return e.writeCalibrationTestData(ctx, jobID, device, profile, calibrationTestDataChunkBytes, logger)
}

func (e *Executor) writeCalibrationTestData(ctx context.Context, jobID int64, device string, profile *entity.TarFormat,
	chunkBytes uint64, logger *logrus.Logger,
) (*devicepkg.CalibrationDrive, error) {
	// The only identity guard, run before the drive is opened because the identification script opens
	// it too and loads an ejected cartridge itself: a cartridge registered as Media is never
	// overwritten, and one that cannot be identified is not overwritten either.
	leases, err := e.attemptLeases(jobID)
	if err != nil {
		return nil, err
	}
	identified, err := e.tapes.Identify(ctx, leases, device, logger)
	if err != nil {
		return nil, err
	}
	if identified.Identity != "" {
		stored, err := e.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_TAPE, identified.Identity)
		if err != nil {
			return nil, err
		}
		if stored != nil {
			return nil, usertext.With(fmt.Errorf("the cartridge is Media in the Library and test data would overwrite it; turn off writing test data to calibrate on it, or use another cartridge, barcode=%q", identified.Identity), "The Library has a record of this Tape, and test data would erase it. Turn off Write test data, or use another Tape.")
		}
	}

	handle, err := e.calibrationTape(jobID, device, logger)
	if err != nil {
		return nil, err
	}
	drive, err := handle.OpenCalibrationTestDrive(ctx, profile, chunkBytes, func(written uint64, endpoints int) {
		logger.WithFields(logrus.Fields{"job_id": jobID, "written_bytes": written, "wrap_endpoints": endpoints}).
			Info("Calibration test data written")
	})
	if err != nil {
		return nil, err
	}

	// Test data begins at the beginning of tape. No Media keeps its write record, so only the Job log has it.
	counters, missed := drive.WriteCounters(ctx)
	LogTapeWrite(ctx, logger, identified.Identity, mediapkg.NewTapeWriteReport(jobID, drive.Serial(), counters, counters.RecordedBytes, missed))
	return drive, nil
}
