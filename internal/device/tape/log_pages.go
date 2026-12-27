package tape

import (
	"bytes"
	"encoding/binary"
	"slices"
	"time"
)

// The log pages of the drive's own counters. SSC defines the sequential-access and TapeAlert pages; the
// other two are read only from the vendor whose manual defines them as WriteCounters does.
const (
	logWriteErrors      byte = 0x02
	logSequentialAccess byte = 0x0c
	logPerformance      byte = 0x34
	// LogTapeAlert is cleared by reading it, so whoever owns the drive reads it.
	LogTapeAlert byte = 0x2e
)

// Parameters of the sequential-access page.
const (
	logDataWritten       uint16 = 0x0001
	logEndOfData         uint16 = 0x0004
	logEarlyWarning      uint16 = 0x0005
	logCleaningRequested uint16 = 0x0100
)

// Parameters of the write error page as the HP LTO manuals define them. IBM numbers the same page but
// counts kibibytes in the parameter that holds the written data sets here, in six bytes instead of four.
const (
	logRewrittenDataSets uint16 = 0x0003
	logWrittenDataSets   uint16 = 0x0005
	logFailedDataSets    uint16 = 0x0006
)

// logRepositions is the performance page's count of direction changes per 100 MB written.
const logRepositions uint16 = 0x0000

// logCommand reads the current cumulative values of one page.
func logCommand(page byte) Command {
	return Command{CDB: []byte{0x4d, 0, 0x40 | page, 0, 0, 0, 0, MaxQueryBytes >> 8, 0, 0}, Direction: FromDevice,
		Data: make([]byte, MaxQueryBytes), Timeout: capacityObservationTimeout}
}

// optionalLogCommand recognizes the exact forms of logCommand. They move no tape and change no data, so a
// settled failure of one never makes the outcome of a write unknown.
func optionalLogCommand(command Command) bool {
	if command.Direction != FromDevice || len(command.Data) != MaxQueryBytes || len(command.CDB) != 10 ||
		command.Timeout < time.Millisecond || command.Timeout > capacityObservationTimeout {
		return false
	}
	page := command.CDB[2] &^ 0x40
	return slices.Contains([]byte{logWriteErrors, logSequentialAccess, LogTapeAlert, logPerformance}, page) &&
		bytes.Equal(command.CDB, logCommand(page).CDB)
}

// logParameter is one counter of a log page.
type logParameter struct {
	control byte
	value   []byte
}

// number returns a counter of size bytes, or nil when it is absent, has another size or is all ones, the
// value that marks a counter the drive cannot give.
func (p logParameter) number(size int) *uint64 {
	if len(p.value) != size || size == 0 || size > 8 {
		return nil
	}
	value, unknown := uint64(0), true
	for _, digit := range p.value {
		value, unknown = value<<8|uint64(digit), unknown && digit == 0xff
	}
	if unknown {
		return nil
	}
	return &value
}

// decodeLogPage splits a LOG SENSE reply into its parameters by code.
func decodeLogPage(page byte, data []byte) (map[uint16]logParameter, error) {
	if len(data) < 4 || data[0]&0x7f != page || data[1] != 0 {
		return nil, ErrMalformed
	}
	end := 4 + int(binary.BigEndian.Uint16(data[2:4]))
	if end > len(data) {
		return nil, ErrMalformed
	}
	parameters := make(map[uint16]logParameter)
	for offset := 4; offset < end; {
		if end-offset < 4 {
			return nil, ErrMalformed
		}
		code, size := binary.BigEndian.Uint16(data[offset:offset+2]), int(data[offset+3])
		if _, repeated := parameters[code]; repeated || offset+4+size > end {
			return nil, ErrMalformed
		}
		parameters[code] = logParameter{control: data[offset+2], value: data[offset+4 : offset+4+size]}
		offset += 4 + size
	}
	return parameters, nil
}
