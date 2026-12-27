package device

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/usertext"
)

// CalibrationUnsupported tells the user that the drive and the Tape do not allow a Calibration.
const CalibrationUnsupported = "YATM cannot calibrate this drive with this Tape. Use a different Tape, or keep the current read parameters."

// CalibrationDrive is a calibration attempt's native session on the loaded cartridge. It moves the
// tape only through LOCATE and never reads records or mounts LTFS. Only writing test data runs a Tape
// script, the identification script, before the drive is opened.
type CalibrationDrive struct {
	// Report is the drive inspection, including its serial number and the recorded density.
	Report *entity.InspectDeviceResponse
	// Endpoints is the wrap endpoint map of the partition being calibrated, the one holding the
	// most wraps; empty when the drive reports no complete map.
	Endpoints []tape.WrapEndpoint

	handle     *Tape
	prepared   *tape.Device
	navigation *tape.Navigation
	partition  uint32
}

// OpenCalibrationDrive loads the cartridge in the leased device on the native path a tar read uses and
// calibrates on whatever it holds. The caller owns Finish of a returned drive; a failure unloads the
// cartridge.
func (t *Tape) OpenCalibrationDrive(ctx context.Context) (drive *CalibrationDrive, returnErr error) {
	prepared, err := t.LoadRaw(ctx)
	if err != nil {
		return nil, errors.Join(err, t.unloadCancelled(ctx, err))
	}
	defer func() {
		if drive == nil {
			returnErr = errors.Join(returnErr, t.Unload(ctx, prepared))
		}
	}()
	// No record is read, so the record policy only has to be one every drive accepts.
	profile := entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096)
	return t.calibrationDrive(ctx, prepared, profile)
}

// unloadCancelled unloads the cartridge when a cancellation ended the load: the LOAD may already have
// completed, and a cancelled Calibration leaves the cartridge unloaded.
func (t *Tape) unloadCancelled(ctx context.Context, cause error) error {
	if ctx.Err() == nil {
		return nil
	}
	return t.UnloadAfterFailure(ctx, cause)
}

// OpenCalibrationTestDrive overwrites the loaded cartridge from the beginning of tape with zero records
// of profile until the drive's wrap report shows wraps 0 and 1 complete, and returns the drive ready to
// calibrate on them. Like FORMAT, it examines nothing on the cartridge and any failure unloads it.
// written is told the bytes written and the reported wrap endpoints after each chunkBytes; it may be nil.
func (t *Tape) OpenCalibrationTestDrive(ctx context.Context, profile *entity.TarFormat, chunkBytes uint64,
	written func(bytes uint64, endpoints int),
) (drive *CalibrationDrive, returnErr error) {
	prepared, err := t.LoadRaw(ctx)
	if err != nil {
		return nil, errors.Join(err, t.unloadCancelled(ctx, err))
	}
	defer func() {
		if drive == nil && prepared != nil {
			returnErr = errors.Join(returnErr, t.Unload(ctx, prepared))
		}
	}()

	// FORMAT's preparation and initialization establish a single partition at the beginning of tape.
	records, err := prepared.Configure(ctx, profile, tape.Format)
	if err != nil {
		return nil, err
	}
	if err := prepared.Initialize(ctx); err != nil {
		return nil, err
	}
	data := make([]byte, profile.GetRecordBytes())
	total := uint64(0)
	for {
		for chunk := uint64(0); chunk < chunkBytes; chunk += uint64(len(data)) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if _, err := records.Write(ctx, data); err != nil {
				return nil, usertext.With(fmt.Errorf("write calibration test data failed, %w", err), "YATM cannot write the test data. Check the write-protect switch, or use a different Tape.")
			}
			total += uint64(len(data))
		}
		if err := records.Filemarks(ctx, 0); err != nil {
			return nil, fmt.Errorf("synchronize calibration test data failed, %w", err)
		}

		// A fresh descriptor reads the drive's current wrap report of the written data.
		err := t.Close(ctx, prepared)
		prepared = nil
		if err != nil {
			return nil, err
		}
		if prepared, err = t.OpenRaw(ctx); err != nil {
			// No descriptor is held between two chunks, so the cartridge is unloaded through a new one.
			return nil, errors.Join(err, t.UnloadAfterFailure(ctx, err))
		}
		opened, err := t.calibrationDrive(ctx, prepared, profile)
		if err != nil {
			return nil, err
		}
		if written != nil {
			written(total, len(opened.Endpoints))
		}

		// The last endpoint is end of data, so a third one means wraps 0 and 1 are complete.
		endpoints := opened.Endpoints
		if len(endpoints) >= 3 {
			return opened, nil
		}
		if len(endpoints) == 0 {
			return nil, usertext.With(errors.New("the drive's current wrap endpoint map is unavailable"), CalibrationUnsupported)
		}
		position, err := opened.Position(ctx)
		if err != nil {
			return nil, err
		}
		if end := endpoints[len(endpoints)-1].Object; position != end {
			return nil, fmt.Errorf("Tape position %d after calibration test data differs from end of data %d", position, end)
		}
		if records, err = prepared.Configure(ctx, profile, tape.Append); err != nil {
			return nil, err
		}
	}
}

// calibrationDrive prepares an opened descriptor for LOCATE and READ POSITION and reads its wrap
// endpoint map. The caller cleans up the descriptor when it fails.
func (t *Tape) calibrationDrive(ctx context.Context, prepared *tape.Device, profile *entity.TarFormat) (*CalibrationDrive, error) {
	if _, err := prepared.Configure(ctx, profile, tape.Navigate); err != nil {
		return nil, err
	}
	navigation, err := prepared.Navigation(ctx)
	if err != nil {
		return nil, err
	}
	if navigation == nil {
		return nil, usertext.With(errors.New("the drive reports no eligible standard READ POSITION/LOCATE pairing"), "This drive does not support a Calibration. Keep the current read parameters, or edit them in Device settings.")
	}

	// The position source is the same wrap endpoint map read planning uses.
	geometry, err := prepared.Geometry(ctx)
	if err != nil {
		return nil, err
	}
	drive := &CalibrationDrive{Report: prepared.Report(), handle: t, prepared: prepared, navigation: navigation}
	if !geometry.Complete() {
		return drive, nil
	}
	endpoints, err := calibrationPartition(geometry.Endpoints)
	if err != nil {
		return nil, err
	}
	drive.Endpoints, drive.partition = endpoints, endpoints[0].Partition

	// The sequence starts at the beginning of the calibrated partition.
	if drive.partition != 0 {
		if err := navigation.Locate(ctx, drive.partition, 0); err != nil {
			return nil, fmt.Errorf("locate the beginning of partition %d failed, %w", drive.partition, err)
		}
	}
	return drive, nil
}

// calibrationPartition returns the endpoints of the partition holding the most wraps: partition
// zero of a tar cartridge, the data partition of an LTFS one. Its wraps must be contiguous and
// begin on a forward wrap, as the calibration sequence assumes.
func calibrationPartition(all []tape.WrapEndpoint) ([]tape.WrapEndpoint, error) {
	var best []tape.WrapEndpoint
	for start := 0; start < len(all); {
		end := start + 1
		for end < len(all) && all[end].Partition == all[start].Partition {
			end++
		}
		if end-start > len(best) {
			best = all[start:end]
		}
		start = end
	}
	if best[0].Wrap%2 != 0 {
		return nil, usertext.With(fmt.Errorf("Calibration needs a partition that begins on a forward wrap, partition=%d wrap=%d; calibrate another cartridge, or a spare one by writing test data", best[0].Partition, best[0].Wrap), "YATM cannot calibrate with this Tape. Use a different Tape, or write test data to a spare Tape.")
	}
	low := uint64(0)
	for index, endpoint := range best {
		if endpoint.Wrap != best[0].Wrap+uint32(index) || endpoint.Object <= low {
			return nil, usertext.With(errors.New("Reported wrap boundaries are not contiguous, or are empty or reversed; calibrate another cartridge, or a spare one by writing test data"), "YATM cannot calibrate with this Tape. Use a different Tape, or write test data to a spare Tape.")
		}
		low = endpoint.Object
	}
	return best, nil
}

// Serial is the drive's reported serial number, or empty when unknown.
func (d *CalibrationDrive) Serial() string { return strings.TrimSpace(d.Report.GetSerialNumber()) }

// Barcode is the barcode in the cartridge memory, or empty when it cannot be read: it only names the
// cartridge in the Job log.
func (d *CalibrationDrive) Barcode(ctx context.Context) string {
	reported, err := d.prepared.Barcode(ctx)
	if err != nil {
		return ""
	}
	barcode, err := normalizeReportedTapeBarcode(reported)
	if err != nil {
		return reported
	}
	return barcode
}

// WriteCounters reads what the drive counted since it loaded the cartridge, such as for test data.
func (d *CalibrationDrive) WriteCounters(ctx context.Context) (tape.WriteCounters, error) {
	return d.prepared.WriteCounters(ctx)
}

// Locate issues one LOCATE to a logical object of the calibrated partition.
func (d *CalibrationDrive) Locate(ctx context.Context, object uint64) error {
	return d.navigation.Locate(ctx, d.partition, object)
}

// Position reads the current logical object in the calibrated partition.
func (d *CalibrationDrive) Position(ctx context.Context) (uint64, error) {
	position, err := d.navigation.Position(ctx)
	if err != nil {
		return 0, err
	}
	if position.Partition != d.partition || !position.ObjectKnown {
		return 0, errors.New("Tape position is unknown or outside the calibrated partition")
	}
	return position.Object, nil
}

// Finish restores the session controls and unloads the cartridge, whether or not the
// Calibration succeeded, as tar work does.
func (d *CalibrationDrive) Finish(ctx context.Context) error {
	return d.handle.Unload(ctx, d.prepared)
}
