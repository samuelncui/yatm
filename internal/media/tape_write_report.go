package media

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape"
	"google.golang.org/protobuf/proto"
)

// TapeWriteReport is what a drive reported at the end of one Tape write.
type TapeWriteReport struct {
	Write *entity.TapeWrite
	// Repositions is how often the tape changed direction per 100 MB written; nil when the drive does not tell.
	Repositions *uint64
	// Missed names what the drive was asked and did not answer.
	Missed error
}

// NewTapeWriteReport builds the report of a write by the drive with this serial number, empty when unknown.
func NewTapeWriteReport(jobID int64, serial string, counters tape.WriteCounters, used *uint64, missed error) *TapeWriteReport {
	return &TapeWriteReport{
		Write: &entity.TapeWrite{
			WrittenAtNs: time.Now().UnixNano(), JobId: jobID, DriveSerial: strings.TrimSpace(serial),
			DataBytes: counters.DataBytes, UsedBytes: used,
			WrittenDataSets: counters.WrittenDataSets, RewrittenDataSets: counters.RewrittenDataSets, FailedDataSets: counters.FailedDataSets,
			AlertFlags: counters.AlertFlags, CleaningRequired: counters.CleaningRequired,
		},
		Repositions: counters.Repositions, Missed: missed,
	}
}

// difference returns how far a value rose, or nil when one is unknown or it fell.
func difference(from, to *uint64) *uint64 {
	if from == nil || to == nil || *to < *from {
		return nil
	}
	return proto.Uint64(*to - *from)
}

// reportTarWrite asks the prepared drive about the write that ends now. before is the native capacity up to the
// end of data when the write began.
func reportTarWrite(ctx context.Context, a *Attempt, prepared *tape.Device, before *uint64) {
	if a.TapeWritten == nil || prepared == nil {
		return
	}
	counters, missed := prepared.WriteCounters(ctx)
	a.TapeWritten(NewTapeWriteReport(a.JobID, prepared.Report().GetSerialNumber(), counters, difference(before, counters.RecordedBytes), missed))
}

// ltfsLogPageBytes holds any log page. LTFS hands out the whole page for one read, whatever the size of the
// caller's buffer.
const ltfsLogPageBytes = 64 << 10

// ltfsSlowAnswer separates a drive that does not answer from an attribute that LTFS does not have. LTFS gives
// the same I/O error for both, but only waits, for a minute, for the drive.
const ltfsSlowAnswer = 10 * time.Second

// ltfsWriteReporter asks a mounted LTFS about a write. LTFS owns the drive while it is mounted, so its
// attributes are the only way to the drive's counters.
type ltfsWriteReporter struct {
	attempt        *Attempt
	vendor, serial string
	read           func(name string, limit int) ([]byte, error)
	now            func() time.Time
	// available is the space of the data partition when the write began.
	available *uint64
}

func newLTFSWriteReporter(a *Attempt, handle *device.Tape, root string) *ltfsWriteReporter {
	r := &ltfsWriteReporter{attempt: a, now: time.Now, read: func(name string, limit int) ([]byte, error) {
		return mountedLTFSAttribute(root, name, limit)
	}}
	if a.TapeWritten != nil {
		r.vendor, r.serial = handle.Drive()
		r.available, _ = r.availableBytes()
	}
	return r
}

// availableBytes reads the attribute the LTFS format defines, in MiB.
func (r *ltfsWriteReporter) availableBytes() (*uint64, error) {
	value, err := r.number("ltfs.mediaDataPartitionAvailableSpace", 10)
	if err != nil {
		return nil, err
	}
	*value <<= 20
	return value, nil
}

func (r *ltfsWriteReporter) number(name string, base int) (*uint64, error) {
	data, err := r.read(name, 64)
	if err != nil {
		return nil, err
	}
	value, err := strconv.ParseUint(strings.TrimSpace(strings.TrimRight(string(data), "\x00")), base, 64)
	if err != nil {
		return nil, fmt.Errorf("LTFS attribute is not a number, name=%q value=%q", name, data)
	}
	return &value, nil
}

// report reads the counters of the write that ends now. It runs before the unmount, so what LTFS still holds
// back and the Index that the unmount writes are not in them.
func (r *ltfsWriteReporter) report() {
	if r == nil || r.attempt.TapeWritten == nil {
		return
	}
	var counters tape.WriteCounters
	var available *uint64
	queries := []func() error{func() (err error) { available, err = r.availableBytes(); return err }}
	for _, page := range tape.WriteCounterPages(r.vendor) {
		queries = append(queries, func() (err error) {
			// LTFS keeps the TapeAlert flags itself, and a read of their page would take them from it.
			if page == tape.LogTapeAlert {
				counters.AlertFlags, err = r.number("ltfs.mediaStorageAlert", 0)
				return err
			}
			data, err := r.read(fmt.Sprintf("ltfs.vendor.IBM.logPage.%02X.00", page), ltfsLogPageBytes)
			if err != nil {
				return err
			}
			return counters.Decode(page, data)
		})
	}

	// A drive that does not answer is not asked again.
	var missed error
	for _, query := range queries {
		started := r.now()
		err := query()
		missed = errors.Join(missed, err)
		if err != nil && r.now().Sub(started) > ltfsSlowAnswer {
			break
		}
	}
	r.attempt.TapeWritten(NewTapeWriteReport(r.attempt.JobID, r.serial, counters, difference(available, r.available), missed))
}
