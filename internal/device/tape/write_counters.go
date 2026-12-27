package tape

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// WriteCounters is what a drive reports about the writes since it loaded the cartridge, which clears most
// of them. A nil value is unknown.
type WriteCounters struct {
	// DataBytes is what the drive put on the tape, after its own compression and without error correction.
	DataBytes *uint64
	// RecordedBytes is the native capacity from the beginning of the partition to the end of data.
	RecordedBytes *uint64
	// Data sets are the units a drive writes and checks: written, written again after a failed check, and
	// not written.
	WrittenDataSets, RewrittenDataSets, FailedDataSets *uint64
	// AlertFlags holds the set TapeAlert flags, flag 1 in the lowest bit.
	AlertFlags *uint64
	// CleaningRequired reports that the drive asks for a cleaning.
	CleaningRequired *bool
	// Repositions is how often the tape changed direction per 100 MB written.
	Repositions *uint64
}

// WriteCounterPages names the log pages that hold the write counters of a drive from vendor, in the order
// to read them. The counters of data sets and repositions are vendor-defined: only the HP manuals (LTO
// Ultrium Technical Reference, volume 3, Write Error Counters and Performance Data) define them as read here.
func WriteCounterPages(vendor string) []byte {
	pages := []byte{logSequentialAccess}
	if slices.Contains([]string{"HP", "HPE"}, strings.TrimSpace(vendor)) {
		pages = append(pages, logWriteErrors, logPerformance)
	}
	return append(pages, LogTapeAlert)
}

// Decode takes over the counters of one of the pages WriteCounterPages names.
func (c *WriteCounters) Decode(page byte, data []byte) error {
	parameters, err := decodeLogPage(page, data)
	if err != nil {
		return err
	}
	switch page {
	case logSequentialAccess:
		c.DataBytes = parameters[logDataWritten].number(8)
		if recorded := parameters[logEndOfData].number(4); recorded != nil {
			*recorded *= 1_000_000
			c.RecordedBytes = recorded
		}
		if value := parameters[logCleaningRequested].value; len(value) != 0 {
			required := slices.ContainsFunc(value, func(digit byte) bool { return digit != 0 })
			c.CleaningRequired = &required
		}
	case logWriteErrors:
		// The size tells HP's data set counts from the byte counts other drives keep under the same number.
		if written := parameters[logWrittenDataSets].number(4); written != nil {
			c.WrittenDataSets = written
			c.RewrittenDataSets = parameters[logRewrittenDataSets].number(4)
			c.FailedDataSets = parameters[logFailedDataSets].number(4)
		}
	case logPerformance:
		c.Repositions = parameters[logRepositions].number(2)
	case LogTapeAlert:
		flags := uint64(0)
		for flag := uint16(1); flag <= 64; flag++ {
			if value := parameters[flag].value; len(value) == 1 && value[0]&1 != 0 {
				flags |= 1 << (flag - 1)
			}
		}
		if len(parameters) != 0 {
			c.AlertFlags = &flags
		}
	}
	return nil
}

// WriteCounters reads the write counters before the unload that clears them, once: reading the TapeAlert
// page clears it. The queries are optional, so an error only names the pages without an answer, and a drive
// that did not answer in time is not asked again.
func (d *Device) WriteCounters(ctx context.Context) (WriteCounters, error) {
	var counters WriteCounters
	var missed error
	for _, page := range WriteCounterPages(d.report.GetVendor()) {
		command := logCommand(page)
		response, err := d.transport.Execute(ctx, command)
		if err == nil {
			err = checkCommandResponse(command, response)
		}
		if err == nil {
			err = counters.Decode(page, command.Data[:len(command.Data)-int(response.Residual)])
		}
		if err == nil {
			continue
		}
		missed = errors.Join(missed, fmt.Errorf("read log page %02Xh failed, %w", page, err))
		if !CleanUnsupported(err) && !errors.Is(err, ErrMalformed) || errors.Is(err, ErrUncertain) {
			break
		}
	}
	return counters, missed
}

// tapeAlertNames are the TapeAlert flags SSC and the LTO manuals define for a drive without a library.
var tapeAlertNames = map[int]string{
	1: "Read warning", 2: "Write warning", 3: "Hard error", 4: "Media", 5: "Read failure", 6: "Write failure",
	7: "Media life", 8: "Not data grade", 9: "Write protect", 11: "Cleaning media",
	12: "Unsupported format", 13: "Recoverable mechanical cartridge failure",
	14: "Unrecoverable mechanical cartridge failure", 15: "Memory chip in cartridge failure", 16: "Forced eject",
	17: "Read only format", 18: "Tape directory corrupted", 19: "Nearing media life", 20: "Clean now",
	21: "Clean periodic", 22: "Expired cleaning media", 23: "Invalid cleaning cartridge", 24: "Retension requested",
	25: "Interface error", 26: "Cooling fan failure", 27: "Power supply failure", 28: "Power consumption",
	29: "Drive maintenance", 30: "Hardware A", 31: "Hardware B", 32: "Interface", 33: "Eject media",
	34: "Download fault", 35: "Drive humidity", 36: "Drive temperature", 37: "Drive voltage",
	38: "Predictive failure", 39: "Diagnostics required", 50: "Lost statistics",
	51: "Tape directory invalid at unload", 52: "Tape system area write failure",
	53: "Tape system area read failure", 54: "No start of data", 55: "Loading failure",
	56: "Unrecoverable unload failure", 57: "Automation interface failure", 58: "Firmware failure",
	59: "WORM medium integrity check failed", 60: "WORM medium overwrite attempted",
	61: "Encryption policy violation",
}

// ordinaryAlerts are the flags of states every write can have: the cartridge is locked in the drive, and it
// is formatted with less than its native capacity, as each LTFS cartridge is.
const ordinaryAlerts = 1<<(10-1) | 1<<(49-1)

// AlertNames returns the names of the set TapeAlert flags in flag order, without the ordinary ones.
func AlertNames(flags uint64) []string {
	flags &^= ordinaryAlerts
	var names []string
	for flag := 1; flag <= 64; flag++ {
		if flags&(1<<(flag-1)) == 0 {
			continue
		}
		name, known := tapeAlertNames[flag]
		if !known {
			name = fmt.Sprintf("Flag %d", flag)
		}
		names = append(names, name)
	}
	return names
}
