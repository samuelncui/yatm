// Package tapetest stands in for a Tape drive and its SCSI transport in tests: an in-memory cartridge of
// records and filemarks that answers the SSC commands the Tape layer issues, with fault injection and
// recorded events for assertions. It never touches host hardware.
package tapetest

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/stretchr/testify/require"
)

// Record is one physical record or filemark on the cartridge; Key is the key it was written under.
type Record struct {
	Data []byte
	Mark bool
	Key  []byte
}

// Drive supplies synthetic SSC observations and physical records, never host hardware.
type Drive struct {
	// Scripts are the Tape Scripts the fixture's executor serves its drive with.
	Scripts                                     devicepkg.TapeScripts
	lock                                        sync.Mutex
	Mode                                        []byte
	Records                                     []Record
	Cursor, Opens, Closes                       int
	Writes, Filemarks, FailMark, Unloads, Loads int
	Synchronizations                            int
	WarningMark                                 int
	Barcode                                     string
	IdentityFile, IdentityCalls                 string
	BarcodeWrites                               int
	BarcodeStored                               *string
	CleanupError, Poison                        error
	CapacityEOD, CapacityEW                     *uint32
	CapacityQueries                             []int
	Reads                                       int
	WriteCompression, SelectedCompression       []bool
	CipherScope, CipherNexus, Encrypt, Decrypt  byte
	CipherAlgorithm                             byte
	AlgorithmIndex                              byte
	CipherCounter                               uint32
	CipherKey                                   []byte
	ScriptKey, ScriptGuard                      string
	HideAlgorithm                               bool
	SecurityEvents                              []string
	Locate10, ShortPosition                     bool
	// NoNavigation models a drive with neither READ POSITION nor LOCATE: support reports deny both,
	// READ POSITION is rejected and an issued LOCATE fails.
	NoNavigation                                bool
	NavigationSupport                           *byte
	PositionUnknown, PositionUnknownUntilMotion bool
	PositionUnsupported                         bool
	PositionBadBOP                              bool
	PositionDelta                               uint64
	PositionError, LocateError                  error
	LocateCommands                              [][]byte
	PositionCommands                            []byte
	RecordSpaces                                int
	// SupportedDensities answers REPORT DENSITY SUPPORT when set; otherwise it is rejected.
	SupportedDensities []byte
	// EjectOnUnload leaves an unloaded cartridge Ejected in the drive until the next LOAD; Empty
	// models a drive without a cartridge. Medium commands then report NOT READY.
	EjectOnUnload, Ejected, Empty bool
	// LoadAttention makes the first TEST UNIT READY after a LOAD report a medium change.
	LoadAttention, Attention bool
	// FailWrite rejects that WRITE with a medium error.
	FailWrite int
	// Vendor replaces the vendor INQUIRY reports.
	Vendor string
	// LogPage answers LOG SENSE by page number, as LogPage encodes it; the drive rejects a page without an
	// answer. LogFailure answers a page with a failed response instead. LogQueries records the pages asked
	// for since the last LOAD.
	LogPage    func(page byte) []byte
	LogFailure map[byte]tape.Response
	LogQueries []byte
}

// LogPage encodes a LOG SENSE reply with its parameters in code order.
func LogPage(page byte, parameters map[uint16][]byte) []byte {
	data := []byte{page, 0, 0, 0}
	for _, code := range slices.Sorted(maps.Keys(parameters)) {
		value := parameters[code]
		data = append(data, byte(code>>8), byte(code), 0x60, byte(len(value)))
		data = append(data, value...)
	}
	binary.BigEndian.PutUint16(data[2:4], uint16(len(data)-4))
	return data
}

func (f *Drive) securityPage(page uint16) ([]byte, error) {
	// Model independent SSC security pages, including the public algorithm descriptor and empty initial scope.
	var data []byte
	switch page {
	case 0:
		data = make([]byte, 14)
		for i, supported := range []uint16{1, 0x10, 0x11, 0x12, 0x20} {
			binary.BigEndian.PutUint16(data[4+2*i:], supported)
		}
	case 1:
		data = []byte{0, 1, 0, 2, 0, 0x10}
	case 0x10:
		data = make([]byte, 44)
		data[4] = 1 // CFG_P: application-managed configuration is permitted.
		data[20], data[23], data[24], data[25] = f.AlgorithmIndex, 20, 0x8a, 0xb0
		data[32] = 0xc0 // Drive-generated nonce and omitted KAD are explicitly supported.
		binary.BigEndian.PutUint16(data[30:32], 32)
		binary.BigEndian.PutUint32(data[40:44], 0x00010014)
		if f.HideAlgorithm {
			binary.BigEndian.PutUint32(data[40:44], 0xffffffff)
		}
	case 0x11:
		data = make([]byte, 5) // Plaintext key format zero.
	case 0x12:
		data = make([]byte, 16)
		data[4], data[7] = 1, 3 // Local locking and Local/Public scope control.
	case 0x20:
		data = make([]byte, 24)
		data[4], data[5], data[6], data[7] = f.CipherNexus<<5|f.CipherScope, f.Encrypt, f.Decrypt, f.CipherAlgorithm
		binary.BigEndian.PutUint32(data[8:12], f.CipherCounter)
		data[12] = 0x10
	default:
		return nil, fmt.Errorf("unexpected fixture security page %04x", page)
	}
	binary.BigEndian.PutUint16(data, page)
	binary.BigEndian.PutUint16(data[2:4], uint16(len(data)-4))
	return data, nil
}

// NewDrive is a drive holding an empty cartridge, barcode ABC001L5, with default controls.
func NewDrive() *Drive {
	// Current controls differ from both offered record modes, exercising actual restore/readback.
	mode := make([]byte, 88)
	binary.BigEndian.PutUint16(mode, 86)
	mode[3], mode[7], mode[14] = 0x10, 8, 2
	mode[16], mode[17], mode[18] = 0x0f, 14, 0x40
	mode[23], mode[27] = 1, 1
	mode[32], mode[33], mode[42] = 0x10, 14, 0x10
	mode[48], mode[49], mode[50], mode[52] = 0x11, 6, 3, 0x24
	mode[56], mode[57] = 0x1d, 30
	return &Drive{Mode: mode, Barcode: "ABC001L5", AlgorithmIndex: 7}
}

func (f *Drive) Resolve(device string) (tape.Identity, error) {
	return tape.Identity{Configured: device, Key: "/sys/tar-fixture", SG: "fixture-sg"}, nil
}

func (f *Drive) CheckOwnership(context.Context, tape.Identity) error { return nil }

func (f *Drive) Inspect(context.Context, tape.Identity) (*entity.InspectDeviceResponse, error) {
	return nil, tape.ErrUnsupported
}

func (f *Drive) Open(tape.Identity) (tape.Transport, error) {
	// The external script writes this test-only handoff; no native command may load a key.
	f.lock.Lock()
	defer f.lock.Unlock()
	if f.ScriptKey != "" {
		data, err := os.ReadFile(f.ScriptKey)
		if err == nil {
			if f.Opens != f.Closes {
				return nil, errors.New("Encrypt script overlapped a raw descriptor")
			}
			key, err := hex.DecodeString(string(data))
			if err != nil {
				return nil, err
			}
			f.CipherKey = key
			f.CipherScope, f.CipherNexus, f.Encrypt, f.Decrypt = 2, 2, 2, 2
			f.CipherAlgorithm = f.AlgorithmIndex
			f.Cursor = 0 // Existing adapters may LOAD, invalidating the previous cursor.
			f.SecurityEvents = append(f.SecurityEvents, "script")
			if err := os.Remove(f.ScriptKey); err != nil {
				return nil, err
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}

	// Register raw ownership so the external adapter can reject overlapping access.
	if f.ScriptGuard != "" {
		if err := os.WriteFile(f.ScriptGuard, nil, 0600); err != nil {
			return nil, err
		}
	}
	f.Opens++
	return &tarFixtureHandle{fixture: f}, nil
}

type tarFixtureHandle struct {
	fixture       *Drive
	closed        bool
	positionReady bool
}

// Sense builds fixed-format sense data.
func Sense(key, flags, ascq byte, information int32) []byte {
	sense := make([]byte, 18)
	sense[0], sense[2], sense[7], sense[13] = 0xf0, key|flags, 10, ascq
	binary.BigEndian.PutUint32(sense[3:7], uint32(information))
	return sense
}

func (h *tarFixtureHandle) Execute(ctx context.Context, command tape.Command) (tape.Response, error) {
	// One lane owns this fixture; canceled or closed handles cannot touch its recorded state.
	f := h.fixture
	f.lock.Lock()
	defer f.lock.Unlock()
	if err := ctx.Err(); err != nil {
		return tape.Response{}, err
	}
	if h.closed {
		return tape.Response{}, errors.New("fixture handle closed")
	}
	if f.Poison != nil {
		return tape.Response{}, f.Poison
	}

	// Without a threaded cartridge only drive commands and LOAD complete.
	if (f.Empty || f.Ejected) && command.CDB[0] != 0x12 && command.CDB[0] != 0x44 && command.CDB[0] != 0x1b {
		sense := Sense(2, 0, 2, 0)
		sense[12] = 4
		if f.Empty {
			sense[12], sense[13] = 0x3a, 0
		}
		return tape.Response{Completed: true, Status: 2, Residual: int32(len(command.Data)), Sense: sense}, nil
	}

	// Decode only the bounded commands consumed by the real prepared factory path.
	var data []byte
	switch command.CDB[0] {
	case 0:
		if f.Attention {
			f.Attention = false
			sense := Sense(6, 0, 0, 0)
			sense[12] = 0x28
			return tape.Response{Completed: true, Status: 2, Sense: sense}, nil
		}
	case 0x1b:
		if bytes.Equal(command.CDB, []byte{0x1b, 0, 0, 0, 1, 0}) && command.Direction == tape.NoData {
			f.Loads++
			f.SecurityEvents = append(f.SecurityEvents, "load")
			f.LogQueries = nil
			if f.Empty {
				sense := Sense(2, 0, 0, 0)
				sense[12] = 0x3a
				return tape.Response{Completed: true, Status: 2, Sense: sense}, nil
			}
			f.Ejected, f.Attention, f.Cursor = false, f.LoadAttention, 0
			break
		}
		if !bytes.Equal(command.CDB, []byte{0x1b, 0, 0, 0, 0, 0}) || command.Direction != tape.NoData || f.Ejected || f.Empty {
			return tape.Response{}, fmt.Errorf("invalid fixture unload command")
		}
		f.Ejected = f.EjectOnUnload
		f.Unloads++
		f.Cursor = 0
		clear(f.CipherKey)
		f.CipherKey = nil
		f.CipherScope, f.CipherNexus, f.Encrypt, f.Decrypt = 0, 0, 0, 0
		f.SecurityEvents = append(f.SecurityEvents, "unload")
	case 0x12:
		if command.CDB[1] == 1 {
			data = []byte{1, 0x80, 0, 3, 'S', 'N', '1'}
		} else {
			data = make([]byte, 96)
			data[0], data[2], data[3], data[4] = 1, 5, 2, 91
			copy(data[8:16], fmt.Sprintf("%-8s", cmp.Or(f.Vendor, "FIXTURE")))
			copy(data[16:32], "SSC RECORDS     ")
			copy(data[32:36], "0001")
		}
	case 5:
		data = []byte{0, 0, 0x20, 0, 0, 0}
	case 0x44:
		if f.SupportedDensities == nil {
			return tape.Response{}, fmt.Errorf("unexpected fixture command %02x", command.CDB[0])
		}
		data = make([]byte, 4+52*len(f.SupportedDensities))
		binary.BigEndian.PutUint16(data, uint16(len(data)-2))
		for i, code := range f.SupportedDensities {
			data[4+52*i] = code
		}
	case 0x5a:
		data = append([]byte(nil), f.Mode...)
		if command.CDB[2] == 0x7f || command.CDB[2] == 0x4f {
			data[18], data[19] = 0x80, 0x80
			data[46] = 0xff
		}
	case 0xa2:
		if command.CDB[1] == 0 {
			data = []byte{0, 0, 0, 0, 0, 0, 0, 1, 0x20}
		} else {
			var err error
			data, err = f.securityPage(binary.BigEndian.Uint16(command.CDB[2:4]))
			if err != nil {
				return tape.Response{}, err
			}
		}
	case 0xb5:
		return tape.Response{}, errors.New("native key command must not be issued")
	case 0xa3:
		if f.NoNavigation && (command.CDB[3] == 0x34 || command.CDB[3] == 0x92 || command.CDB[3] == 0x2b) {
			data = []byte{0, 1}
			break
		}
		if command.CDB[3] == 0x92 || command.CDB[3] == 0x2b {
			if f.NavigationSupport != nil {
				data = []byte{0, *f.NavigationSupport}
				break
			}
			if f.Locate10 && command.CDB[3] == 0x92 {
				data = []byte{0, 1}
				break
			}
		}
		length := 6
		if command.CDB[3] == 0x55 || command.CDB[3] == 0x34 || command.CDB[3] == 0x2b {
			length = 10
		}
		if command.CDB[3] == 0x92 {
			length = 16
		}
		if command.CDB[3] == 0xa2 || command.CDB[3] == 0xb5 {
			length = 12
		}
		data = make([]byte, 4+length)
		data[1], data[3], data[4] = 3, byte(length), command.CDB[3]
		for i := 5; i < len(data); i++ {
			data[i] = 0xff
		}
		if command.CDB[3] == 0x34 {
			data[5] = command.CDB[5]
		}
	case 0x8c:
		if command.CDB[1] == 3 {
			data = []byte{0, 2, 0, 1}
		} else {
			data = make([]byte, 9+len(f.Barcode))
			binary.BigEndian.PutUint32(data, uint32(5+len(f.Barcode)))
			data[4], data[5], data[6] = 8, 6, 1
			binary.BigEndian.PutUint16(data[7:9], uint16(len(f.Barcode)))
			copy(data[9:], f.Barcode)
		}
	case 0x8d:
		// WRITE ATTRIBUTE carries one padded ASCII BARCODE; barcodeStored can model a divergent cartridge memory.
		f.SecurityEvents = append(f.SecurityEvents, "attribute")
		f.BarcodeWrites++
		if len(command.Data) != 41 || binary.BigEndian.Uint32(command.Data[:4]) != 37 || binary.BigEndian.Uint16(command.Data[4:6]) != 0x0806 ||
			command.Data[6] != 1 || binary.BigEndian.Uint16(command.Data[7:9]) != 32 || command.Direction != tape.ToDevice {
			return tape.Response{}, errors.New("fixture unsupported attribute write")
		}
		f.Barcode = string(bytes.TrimRight(command.Data[9:], " "))
		if f.BarcodeStored != nil {
			f.Barcode = *f.BarcodeStored
		}
	case 0x34:
		f.PositionCommands = append(f.PositionCommands, command.CDB[1])
		if f.PositionError != nil {
			return tape.Response{}, f.PositionError
		}
		if f.PositionUnsupported || f.NoNavigation || f.ShortPosition && command.CDB[1] == 6 {
			sense := Sense(5, 0, 0, 0)
			sense[12] = 0x24
			return tape.Response{Completed: true, Status: 2, Residual: int32(len(command.Data)), Sense: sense}, nil
		}
		data = make([]byte, len(command.Data))
		if f.Cursor == 0 {
			data[0] = 0x80
		}
		if f.PositionBadBOP {
			data[0] |= 0x80
		}
		if len(data) == 32 {
			binary.BigEndian.PutUint64(data[8:16], uint64(f.Cursor)+f.PositionDelta)
			var file uint64
			for _, record := range f.Records[:f.Cursor] {
				if record.Mark {
					file++
				}
			}
			binary.BigEndian.PutUint64(data[16:24], file)
		} else {
			binary.BigEndian.PutUint32(data[4:8], uint32(uint64(f.Cursor)+f.PositionDelta))
		}
		if f.PositionUnknown || f.PositionUnknownUntilMotion && !h.positionReady {
			data[0] |= 4 // LONU/LOLU invalidate only the logical-object value, not the independently known file.
		}
	case 0x4d:
		page := command.CDB[2] & 0x3f
		f.LogQueries = append(f.LogQueries, page)
		if failure, failed := f.LogFailure[page]; failed {
			return failure, nil
		}
		if f.LogPage != nil {
			if data = f.LogPage(page); data != nil {
				break
			}
		}
		if page != 0x0c {
			sense := Sense(5, 0, 0, 0)
			sense[12] = 0x24
			return tape.Response{Completed: true, Status: 2, Residual: int32(len(command.Data)), Sense: sense}, nil
		}
		f.CapacityQueries = append(f.CapacityQueries, f.Filemarks)
		if f.CapacityEOD == nil || f.CapacityEW == nil {
			sense := Sense(5, 0, 0, 0)
			sense[12] = 0x20
			return tape.Response{Completed: true, Status: 2, Residual: int32(len(command.Data)), Sense: sense}, nil
		}
		data = make([]byte, 20)
		data[0], data[3] = 0x0c, 16
		for i, value := range []uint32{*f.CapacityEOD, *f.CapacityEW} {
			offset := 4 + 8*i
			binary.BigEndian.PutUint16(data[offset:], uint16(4+i))
			data[offset+2], data[offset+3] = 0x60, 4
			binary.BigEndian.PutUint32(data[offset+4:], value)
		}
	case 0x55:
		f.SecurityEvents = append(f.SecurityEvents, "mode")
		if command.CDB[1] != 0x10 || command.Data[0] != 0 || command.Data[1] != 0 {
			return tape.Response{}, errors.New("fixture saved mode selection")
		}
		copy(f.Mode[13:16], command.Data[13:16])
		for offset := 16; offset < len(command.Data); {
			if len(command.Data)-offset < 2 {
				return tape.Response{}, errors.New("fixture truncated mode page")
			}
			end := offset + 2 + int(command.Data[offset+1])
			if end > len(command.Data) {
				return tape.Response{}, errors.New("fixture incomplete mode page")
			}
			switch command.Data[offset] & 0x3f {
			case 0x0f:
				f.SelectedCompression = append(f.SelectedCompression, command.Data[offset+2]&0x80 != 0)
				copy(f.Mode[16:32], command.Data[offset:end])
			case 0x10:
				copy(f.Mode[32:48], command.Data[offset:end])
			default:
				return tape.Response{}, errors.New("fixture unsupported mode page")
			}
			offset = end
		}
	case 1:
		f.SecurityEvents = append(f.SecurityEvents, "rewind")
		f.Cursor = 0
		h.positionReady = true
	case 0x2b, 0x92:
		f.LocateCommands = append(f.LocateCommands, append([]byte(nil), command.CDB...))
		if f.NoNavigation {
			return tape.Response{}, errors.New("fixture drive has no LOCATE")
		}
		if f.LocateError != nil {
			return tape.Response{}, f.LocateError
		}
		expected := make([]byte, len(command.CDB))
		expected[0], expected[1] = command.CDB[0], 2 // Partition zero, CP=1, IMMED=0 and standard object addressing.
		var object uint64
		if command.CDB[0] == 0x2b && len(command.CDB) == 10 {
			object = uint64(binary.BigEndian.Uint32(command.CDB[3:7]))
			binary.BigEndian.PutUint32(expected[3:7], uint32(object))
		} else if command.CDB[0] == 0x92 && len(command.CDB) == 16 {
			object = binary.BigEndian.Uint64(command.CDB[4:12])
			binary.BigEndian.PutUint64(expected[4:12], object)
		} else {
			return tape.Response{}, errors.New("fixture invalid LOCATE form")
		}
		if !bytes.Equal(command.CDB, expected) || object > uint64(len(f.Records)) {
			return tape.Response{}, errors.New("fixture unsupported LOCATE address or fields")
		}
		f.Cursor = int(object)
		h.positionReady = true
	case 0x11:
		h.positionReady = true
		if bytes.Equal(command.CDB, []byte{0x11, 3, 0, 0, 0, 0}) {
			f.Cursor = len(f.Records)
			break
		}
		code := command.CDB[1]
		if code != 0 && code != 1 || command.CDB[5] != 0 {
			return tape.Response{}, fmt.Errorf("fixture only supports SPACE over records, filemarks or to EOD")
		}
		if code == 0 {
			f.RecordSpaces++
		}
		return f.space(code, int(command.CDB[2])<<16|int(command.CDB[3])<<8|int(command.CDB[4])), nil
	case 0x0a:
		f.SecurityEvents = append(f.SecurityEvents, "write")
		f.Writes++
		if f.Writes == f.FailWrite {
			sense := Sense(3, 0, 0, 0)
			sense[12] = 0x0c
			return tape.Response{Completed: true, Status: 2, Residual: int32(len(command.Data)), Sense: sense}, nil
		}
		f.WriteCompression = append(f.WriteCompression, f.Mode[18]&0x80 != 0 || f.Mode[46] != 0)
		record := Record{Data: append([]byte(nil), command.Data...)}
		if f.Encrypt == 2 {
			record.Key = append([]byte(nil), f.CipherKey...)
		}
		f.Records = append(f.Records[:f.Cursor], record)
		f.Cursor++
	case 0x10:
		count := int(command.CDB[2])<<16 | int(command.CDB[3])<<8 | int(command.CDB[4])
		if count == 0 {
			f.Synchronizations++
			break
		}
		if count != 1 {
			return tape.Response{}, errors.New("fixture expects one completing filemark")
		}
		f.Filemarks++
		if f.FailMark == f.Filemarks {
			f.Poison = &tape.UncertainError{Cause: errors.New("fixture filemark completion unknown")}
			return tape.Response{}, f.Poison
		}
		f.Records = append(f.Records[:f.Cursor], Record{Mark: true})
		f.Cursor++
		if f.WarningMark == f.Filemarks {
			return tape.Response{Completed: true, Status: 2, Sense: Sense(0, 0x40, 2, 0)}, nil
		}
	case 8:
		f.SecurityEvents = append(f.SecurityEvents, "read")
		f.Reads++
		remaining := int32(len(command.Data))
		if command.CDB[1]&1 != 0 {
			remaining = 1
		}
		if f.Cursor == len(f.Records) {
			return tape.Response{Completed: true, Status: 2, Residual: int32(len(command.Data)), Sense: Sense(8, 0, 5, remaining)}, nil
		}
		record := f.Records[f.Cursor]
		f.Cursor++
		if record.Key != nil && (f.Decrypt != 2 || !bytes.Equal(record.Key, f.CipherKey)) {
			sense := Sense(7, 0, 0, 0)
			sense[12] = 0x74
			return tape.Response{Completed: true, Status: 2, Residual: int32(len(command.Data)), Sense: sense}, nil
		}
		if record.Mark {
			return tape.Response{Completed: true, Status: 2, Residual: int32(len(command.Data)), Sense: Sense(0, 0x80, 1, remaining)}, nil
		}
		if len(record.Data) > len(command.Data) {
			copy(command.Data, record.Data)
			return tape.Response{Completed: true, Status: 2, Sense: Sense(0, 0x20, 0, int32(len(command.Data)-len(record.Data)))}, nil
		}
		copy(command.Data, record.Data)
		if len(record.Data) != len(command.Data) {
			residual := int32(len(command.Data) - len(record.Data))
			return tape.Response{Completed: true, Status: 2, Residual: residual, Sense: Sense(0, 0x20, 0, residual)}, nil
		}
		return tape.Response{Completed: true}, nil
	default:
		return tape.Response{}, fmt.Errorf("unexpected fixture command %02x", command.CDB[0])
	}
	copy(command.Data, data)
	residual := int32(0)
	if command.Direction == tape.FromDevice {
		residual = int32(len(command.Data) - len(data))
	}
	return tape.Response{Completed: true, Residual: residual}, nil
}

// space models SSC SPACE over records (code 0) or filemarks (code 1) by a signed 24-bit count: spacing
// over records stops after a filemark it meets, past it forward and before it backward; forward motion
// stops at end of data and backward motion at the beginning of the partition. Each stop reports the
// objects not spaced over.
func (f *Drive) space(code byte, count int) tape.Response {
	step := 1
	if count&0x800000 != 0 {
		count, step = 1<<24-count, -1
	}
	stop := func(key, flags, ascq byte, residual int) tape.Response {
		return tape.Response{Completed: true, Status: 2, Sense: Sense(key, flags, ascq, int32(residual))}
	}
	for spaced := 0; spaced < count; {
		switch {
		case step > 0 && f.Cursor == len(f.Records):
			return stop(8, 0, 5, count-spaced)
		case step < 0 && f.Cursor == 0:
			return stop(0, 0x40, 4, count-spaced)
		}
		index := f.Cursor
		if step < 0 {
			index--
		}
		f.Cursor += step
		mark := f.Records[index].Mark
		if mark && code == 0 {
			return stop(0, 0x80, 1, count-spaced)
		}
		if mark == (code == 1) {
			spaced++
		}
	}
	return tape.Response{Completed: true}
}

// FileOffset counts the recorded bytes before Tape file n, independently of the codec.
func (f *Drive) FileOffset(n int) uint64 {
	offset := uint64(0)
	for _, record := range f.Records {
		if n == 0 {
			break
		}
		if record.Mark {
			n--
		}
		offset += uint64(len(record.Data))
	}
	return offset
}

func (h *tarFixtureHandle) Close() error {
	// Release the overlap guard together with this synthetic descriptor.
	h.fixture.lock.Lock()
	defer h.fixture.lock.Unlock()
	if !h.closed {
		h.fixture.Closes++
		h.closed = true
		if h.fixture.ScriptGuard != "" {
			if err := os.Remove(h.fixture.ScriptGuard); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return errors.Join(h.fixture.Poison, h.fixture.CleanupError)
}

// SetBarcode sets the cartridge memory barcode the drive reports and the identification script reports.
func (f *Drive) SetBarcode(t *testing.T, barcode string) {
	t.Helper()
	f.Barcode = barcode
	require.NoError(t, os.WriteFile(f.IdentityFile, []byte(fmt.Sprintf(`{"barcode":%q}`, barcode)), 0o600))
}

// Identifications counts the runs of the identification script.
func (f *Drive) Identifications() int {
	data, _ := os.ReadFile(f.IdentityCalls)
	return strings.Count(string(data), "run")
}
