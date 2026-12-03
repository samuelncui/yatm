package tape

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
)

type appendTailFixture struct {
	endObject, endFile uint64
	bits               uint32
	fixed              bool
	commands           [][]byte
	edit               func(int, Command, *Response) error
}

func (f *appendTailFixture) device(t *testing.T) *Device {
	t.Helper()
	// Isolate this tail invariant from Configure's separately covered record/crypto admission.
	mode := RecordMode{MaximumBytes: 512 << 10}
	if f.fixed {
		mode.FixedBytes = mode.MaximumBytes
	}
	transport := newSerializedTransport(func(command Command) (Response, error) {
		step := len(f.commands)
		f.commands = append(f.commands, bytes.Clone(command.CDB))
		response := Response{Completed: true}
		switch step {
		case 0:
			if !bytes.Equal(command.CDB, []byte{0x11, 3, 0, 0, 0, 0}) || command.Direction != NoData {
				t.Fatalf("unexpected EOD motion %x", command.CDB)
			}
		case 1, 3, 7:
			if !bytes.Equal(command.CDB, []byte{0x34, 6, 0, 0, 0, 0, 0, 0, 0, 0}) || len(command.Data) != 32 {
				t.Fatalf("expected exact long position, got %x", command.CDB)
			}
			object, file := f.endObject, f.endFile
			if step == 3 {
				object--
				file--
			}
			binary.BigEndian.PutUint64(command.Data[8:16], object)
			binary.BigEndian.PutUint64(command.Data[16:24], file)
		case 2, 6:
			object := f.endObject
			if step == 2 {
				object--
			}
			opcode := byte(0x92)
			if f.bits == 32 {
				opcode = 0x2b
			}
			want, err := locateCDB(opcode, 0, object)
			if err != nil || !bytes.Equal(command.CDB, want) || command.Direction != NoData {
				t.Fatalf("unexpected LOCATE %x want %x err=%v", command.CDB, want, err)
			}
		case 4, 5:
			want := []byte{8, 0, 8, 0, 0, 0}
			information := int32(mode.MaximumBytes)
			if f.fixed {
				want = []byte{8, 1, 0, 0, 1, 0}
				information = 1
			}
			if !bytes.Equal(command.CDB, want) || len(command.Data) != mode.MaximumBytes {
				t.Fatalf("unexpected tail READ %x bytes=%d", command.CDB, len(command.Data))
			}
			response.Status, response.Residual = 2, int32(len(command.Data))
			if step == 4 {
				response.Sense = fixedSense(0x70, 0, 0, 1, true, 0x80, information)
			} else {
				response.Sense = fixedSense(0x70, 8, 0, 5, true, 0, information)
			}
		default:
			t.Fatalf("extra command after bounded tail: %x", command.CDB)
		}
		if f.edit != nil {
			err := f.edit(step, command, &response)
			return response, err
		}
		return response, nil
	}, func() error { return nil })
	t.Cleanup(func() { _ = transport.Close() })
	records := Records{Transport: transport, Mode: mode, Timeout: 10 * time.Minute}
	opcode := byte(0x92)
	if f.bits == 32 {
		opcode = 0x2b
	}
	device := &Device{transport: transport, operation: Read, records: records,
		report: &entity.InspectDeviceResponse{
			Report: &entity.InspectDeviceResponse_Tape{Tape: &entity.TapeDeviceReport{}},
		},
		navigation: &Navigation{records: records, long: true, bits: f.bits, opcode: opcode}}
	for _, kind := range []entity.DeviceFeatureKind{
		entity.DeviceFeatureKind_DEVICE_FEATURE_KIND_READ_POSITION, entity.DeviceFeatureKind_DEVICE_FEATURE_KIND_LOCATE,
	} {
		device.report.GetTape().Features = append(device.report.GetTape().Features, &entity.DeviceFeature{
			Feature: kind, Support: entity.DeviceFeatureSupport_DEVICE_FEATURE_SUPPORT_SUPPORTED,
		})
	}
	return device
}

func TestVerifyAppendTailBoundedProof(t *testing.T) {
	for _, test := range []struct {
		bits   uint32
		object uint64
		fixed  bool
	}{
		{32, 5, false}, {32, math.MaxUint32, false}, {64, 1<<40 + 9, false}, {64, 12, true},
	} {
		t.Run(fmt.Sprintf("%d/%d/fixed=%t", test.bits, test.object, test.fixed), func(t *testing.T) {
			// Prefix length never changes the two boundary READs or the fresh filemark ordinal.
			fixture := &appendTailFixture{bits: test.bits, endObject: test.object, endFile: 2, fixed: test.fixed}
			end, err := fixture.device(t).VerifyAppendTail(t.Context())
			if err != nil || end.File != 2 || end.Object != test.object || len(fixture.commands) != 8 {
				t.Fatalf("end=%+v calls=%d err=%v", end, len(fixture.commands), err)
			}
		})
	}
}

func TestVerifyAppendTailMissingEvidenceRefusesAppend(t *testing.T) {
	for _, test := range []struct {
		name  string
		calls int
		setup func(*Device)
		edit  func(int, Command, *Response) error
	}{
		{name: "unconfigured", setup: func(d *Device) { d.operation = 0 }},
		{name: "unknown EOD object", calls: 2, edit: func(step int, c Command, _ *Response) error {
			if step == 1 {
				c.Data[0] = 4
			}
			return nil
		}},
		{name: "unknown EOD file", calls: 2, edit: func(step int, c Command, _ *Response) error {
			if step == 1 {
				c.Data[0] = 8
			}
			return nil
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Missing long-form evidence that is not a rejection fails APPEND without a file ordinal, alternate motion or walk from BOT.
			fixture := &appendTailFixture{bits: 64, endObject: 20, endFile: 2, edit: test.edit}
			device := fixture.device(t)
			if test.setup != nil {
				test.setup(device)
			}
			end, err := device.VerifyAppendTail(t.Context())
			if err == nil || end != (Position{}) || len(fixture.commands) != test.calls {
				t.Fatalf("end=%+v calls=%d err=%v", end, len(fixture.commands), err)
			}
		})
	}
}

func TestVerifyAppendTailContradictionsRefuseWrite(t *testing.T) {
	for _, test := range []struct {
		name string
		step int
		edit func(Command, *Response)
	}{
		{"SPACE unknown completion", 0, func(_ Command, r *Response) { *r = Response{} }},
		{"SPACE residual", 0, func(_ Command, r *Response) { r.Residual = 1 }},
		{"medium changed", 1, func(_ Command, r *Response) {
			*r = Response{Completed: true, Status: 2, Sense: fixedSense(0x70, 6, 0x28, 0, false, 0, 0)}
		}},
		{"wrong partition", 1, func(c Command, _ *Response) { c.Data[7] = 1 }},
		{"zero object", 1, func(c Command, _ *Response) { clear(c.Data[8:16]) }},
		{"zero file", 1, func(c Command, _ *Response) { clear(c.Data[16:24]) }},
		{"file greater than object", 1, func(c Command, _ *Response) { binary.BigEndian.PutUint64(c.Data[16:24], 31) }},
		{"maximum object", 1, func(c Command, _ *Response) { binary.BigEndian.PutUint64(c.Data[8:16], math.MaxUint64) }},
		{"both maximum counters", 1, func(c Command, _ *Response) {
			binary.BigEndian.PutUint64(c.Data[8:16], math.MaxUint64)
			binary.BigEndian.PutUint64(c.Data[16:24], math.MaxUint64)
		}},
		{"last-object mismatch", 3, func(c Command, _ *Response) { c.Data[15]-- }},
		{"last-file mismatch", 3, func(c Command, _ *Response) { c.Data[23]++ }},
		{"unknown last-file", 3, func(c Command, _ *Response) { c.Data[0] = 8 }},
		{"data instead of filemark", 4, func(_ Command, r *Response) { *r = Response{Completed: true} }},
		{"EOD instead of filemark", 4, func(_ Command, r *Response) {
			r.Sense = fixedSense(0x70, 8, 0, 5, true, 0, 512<<10)
		}},
		{"filemark payload contradiction", 4, func(_ Command, r *Response) { r.Residual-- }},
		{"filemark instead of EOD", 5, func(_ Command, r *Response) {
			r.Sense = fixedSense(0x70, 0, 0, 1, true, 0x80, 512<<10)
		}},
		{"data instead of EOD", 5, func(_ Command, r *Response) { *r = Response{Completed: true} }},
		{"restore object mismatch", 7, func(c Command, _ *Response) { c.Data[15]++ }},
		{"restore file mismatch", 7, func(c Command, _ *Response) { c.Data[23]-- }},
		{"restore unknown", 7, func(c Command, _ *Response) { c.Data[0] = 4 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			// A changed native fact that is not a rejection stops at its first offending command; no fallback or later WRITE is admitted here.
			fixture := &appendTailFixture{bits: 64, endObject: 30, endFile: 2,
				edit: func(step int, c Command, r *Response) error {
					if step == test.step {
						test.edit(c, r)
					}
					return nil
				}}
			end, err := fixture.device(t).VerifyAppendTail(t.Context())
			if err == nil || end != (Position{}) || len(fixture.commands) != test.step+1 {
				t.Fatalf("end=%+v calls=%d err=%v", end, len(fixture.commands), err)
			}
		})
	}
}

func TestVerifyAppendTailFailuresAndCancellation(t *testing.T) {
	for _, step := range []int{0, 1, 2, 3, 4, 5, 6, 7} {
		t.Run(fmt.Sprint(step), func(t *testing.T) {
			// Every completed boundary must propagate transport failures rather than silently choose another route.
			failure := errors.New("injected append transport failure")
			fixture := &appendTailFixture{bits: 64, endObject: 30, endFile: 2,
				edit: func(at int, _ Command, _ *Response) error {
					if at == step {
						return failure
					}
					return nil
				}}
			end, err := fixture.device(t).VerifyAppendTail(t.Context())
			if !errors.Is(err, failure) || end != (Position{}) || len(fixture.commands) != step+1 {
				t.Fatalf("end=%+v calls=%d err=%v", end, len(fixture.commands), err)
			}
		})
	}

	// Cancellation before admission or after successful SPACE cannot issue another physical command.
	for _, afterSpace := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		fixture := &appendTailFixture{bits: 64, endObject: 30, endFile: 2}
		if afterSpace {
			fixture.edit = func(step int, _ Command, _ *Response) error {
				if step == 0 {
					cancel()
				}
				return nil
			}
		} else {
			cancel()
		}
		_, err := fixture.device(t).VerifyAppendTail(ctx)
		cancel()
		wantCalls := 0
		if afterSpace {
			wantCalls = 1
		}
		if !errors.Is(err, context.Canceled) || len(fixture.commands) != wantCalls {
			t.Fatalf("cancel afterSpace=%t calls=%d err=%v", afterSpace, len(fixture.commands), err)
		}
	}

	// Long READ POSITION cannot make a LOCATE(10) target wider than its native field.
	fixture := &appendTailFixture{bits: 32, endObject: math.MaxUint32 + 1, endFile: 2}
	_, err := fixture.device(t).VerifyAppendTail(t.Context())
	if err == nil || len(fixture.commands) != 2 {
		t.Fatalf("32-bit range check calls=%d err=%v", len(fixture.commands), err)
	}
}

// appendTapeModel records logical objects (true for a filemark) and answers REWIND, SPACE with SSC
// stops and residuals, variable-record READ, short READ POSITION and LOCATE(10) at its cursor.
type appendTapeModel struct {
	objects  []bool
	cursor   int
	commands [][]byte
	edit     func(int, Command, *Response) error
	// long gives the drive the long READ POSITION/LOCATE(16) pair; reject answers the commands it
	// matches with ILLEGAL REQUEST, invalid field in CDB.
	long   bool
	reject func([]byte) bool
}

// newAppendTapeModel lays out a two-record label and Tape files of the given record counts, each
// ended by its filemark.
func newAppendTapeModel(records ...int) *appendTapeModel {
	m := &appendTapeModel{}
	for _, count := range append([]int{2}, records...) {
		m.objects = append(m.objects, make([]bool, count)...)
		m.objects = append(m.objects, true)
	}
	return m
}

func (m *appendTapeModel) device(t *testing.T, short bool) *Device {
	t.Helper()
	transport := newSerializedTransport(func(command Command) (Response, error) {
		step := len(m.commands)
		m.commands = append(m.commands, bytes.Clone(command.CDB))
		response := m.respond(command)
		if m.edit != nil {
			err := m.edit(step, command, &response)
			return response, err
		}
		return response, nil
	}, func() error { return nil })
	t.Cleanup(func() { _ = transport.Close() })
	records := Records{Transport: transport, Mode: RecordMode{MaximumBytes: 4096}, Timeout: 10 * time.Minute}
	device := &Device{transport: transport, operation: Read, records: records,
		report: &entity.InspectDeviceResponse{Report: &entity.InspectDeviceResponse_Tape{Tape: &entity.TapeDeviceReport{}}}}
	if short || m.long {
		device.navigation = &Navigation{records: records, bits: 32, opcode: 0x2b}
		if m.long {
			device.navigation = &Navigation{records: records, bits: 64, long: true, opcode: 0x92}
		}
		for _, kind := range []entity.DeviceFeatureKind{
			entity.DeviceFeatureKind_DEVICE_FEATURE_KIND_READ_POSITION, entity.DeviceFeatureKind_DEVICE_FEATURE_KIND_LOCATE,
		} {
			device.report.GetTape().Features = append(device.report.GetTape().Features, &entity.DeviceFeature{
				Feature: kind, Support: entity.DeviceFeatureSupport_DEVICE_FEATURE_SUPPORT_SUPPORTED,
			})
		}
	}
	return device
}

func (m *appendTapeModel) respond(command Command) Response {
	stop := func(key, flags, ascq byte, information int) Response {
		return Response{Completed: true, Status: 2, Sense: fixedSense(0x70, key, 0, ascq, true, flags, int32(information))}
	}
	if m.reject != nil && m.reject(command.CDB) {
		return Response{Completed: true, Status: 2, Sense: fixedSense(0x70, 5, 0x24, 0, false, 0, 0)}
	}
	switch command.CDB[0] {
	case 1:
		m.cursor = 0
	case 0x2b:
		m.cursor = int(binary.BigEndian.Uint32(command.CDB[3:7]))
	case 0x92:
		m.cursor = int(binary.BigEndian.Uint64(command.CDB[4:12]))
	case 0x34:
		clear(command.Data)
		if m.cursor == 0 {
			command.Data[0] = 0x80
		}
		if command.CDB[1] == 6 {
			files := 0
			for _, mark := range m.objects[:m.cursor] {
				if mark {
					files++
				}
			}
			binary.BigEndian.PutUint64(command.Data[8:16], uint64(m.cursor))
			binary.BigEndian.PutUint64(command.Data[16:24], uint64(files))
			break
		}
		binary.BigEndian.PutUint32(command.Data[4:8], uint32(m.cursor))
	case 8:
		if m.cursor == len(m.objects) {
			response := stop(8, 0, 5, len(command.Data))
			response.Residual = int32(len(command.Data))
			return response
		}
		m.cursor++
		if m.objects[m.cursor-1] {
			response := stop(0, 0x80, 1, len(command.Data))
			response.Residual = int32(len(command.Data))
			return response
		}
	case 0x11:
		count, step := int(command.CDB[2])<<16|int(command.CDB[3])<<8|int(command.CDB[4]), 1
		if count&0x800000 != 0 {
			count, step = 1<<24-count, -1
		}
		if command.CDB[1] == 3 {
			m.cursor = len(m.objects)
			break
		}
		for spaced := 0; spaced < count; {
			if step > 0 && m.cursor == len(m.objects) {
				return stop(8, 0, 5, count-spaced)
			}
			if step < 0 && m.cursor == 0 {
				return stop(0, 0x40, 4, count-spaced)
			}
			index := m.cursor
			if step < 0 {
				index--
			}
			m.cursor += step
			if m.objects[index] && command.CDB[1] == 0 {
				return stop(0, 0x80, 1, count-spaced)
			}
			if m.objects[index] == (command.CDB[1] == 1) {
				spaced++
			}
		}
	}
	return Response{Completed: true}
}

func TestVerifyAppendTailShortPositionCountsFilemarksBySpace(t *testing.T) {
	// The short form reports the EOD object; SPACE over filemarks from BOT stops at EOD with the
	// filemarks it did not space over, and LOCATE with READ POSITION checks the boundary READs.
	m := newAppendTapeModel(3, 1)
	end, err := m.device(t, true).VerifyAppendTail(t.Context())
	if err != nil || end != (Position{Object: 9, File: 3, ObjectKnown: true, FileKnown: true}) || m.cursor != 9 {
		t.Fatalf("end=%+v cursor=%d err=%v", end, m.cursor, err)
	}
	locate := func(object uint64) []byte { cdb, _ := locateCDB(0x2b, 0, object); return cdb }
	position := []byte{0x34, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	want := [][]byte{{1, 0, 0, 0, 0, 0}, {0x11, 1, 0x7f, 0xff, 0xff, 0}, position, locate(8), position,
		{8, 0, 0, 0x10, 0, 0}, {8, 0, 0, 0x10, 0, 0}, locate(9), position}
	if !reflect.DeepEqual(m.commands, want) {
		t.Fatalf("commands=%x want=%x", m.commands, want)
	}

	// The short form cannot report the filemark count, so the boundary READ refuses a trailing record.
	m = newAppendTapeModel(3, 1)
	m.objects = append(m.objects, false)
	if _, err := m.device(t, true).VerifyAppendTail(t.Context()); err == nil {
		t.Fatal("trailing record authorized APPEND")
	}
	if last := m.commands[len(m.commands)-1]; last[0] != 8 || len(m.commands) != 6 {
		t.Fatalf("refusal commands=%x", m.commands)
	}

	// An unknown EOD object refuses APPEND before any boundary motion.
	m = newAppendTapeModel(3)
	m.edit = func(step int, c Command, _ *Response) error {
		if step == 2 {
			c.Data[0] |= 4
		}
		return nil
	}
	if _, err := m.device(t, true).VerifyAppendTail(t.Context()); err == nil || len(m.commands) != 3 {
		t.Fatalf("unknown object calls=%d err=%v", len(m.commands), err)
	}
}

func TestVerifyAppendTailWithoutPositionCountsRecordsBySpace(t *testing.T) {
	// SPACE over records from BOT stops after each filemark and at EOD; the residuals count the records,
	// SPACE back over the final filemark and two boundary READs prove the tail, and the READ that
	// meets EOD leaves the device at the write position.
	m := newAppendTapeModel(3, 1)
	end, err := m.device(t, false).VerifyAppendTail(t.Context())
	if err != nil || end != (Position{Object: 9, File: 3, ObjectKnown: true, FileKnown: true}) || m.cursor != 9 {
		t.Fatalf("end=%+v cursor=%d err=%v", end, m.cursor, err)
	}
	records := []byte{0x11, 0, 0x7f, 0xff, 0xff, 0}
	read := []byte{8, 0, 0, 0x10, 0, 0}
	want := [][]byte{{1, 0, 0, 0, 0, 0}, records, records, records, records, {0x11, 1, 0xff, 0xff, 0xff, 0}, read, read}
	if !reflect.DeepEqual(m.commands, want) {
		t.Fatalf("commands=%x want=%x", m.commands, want)
	}
}

func TestVerifyAppendTailWithoutPositionRefusesBadTails(t *testing.T) {
	for _, test := range []struct {
		name    string
		records []int
		extra   []bool
		calls   int
		edit    func(int, Command, *Response) error
		want    error
	}{
		{name: "unterminated trailing record", records: []int{3}, extra: []bool{false}, calls: 4, want: errUnterminatedTail},
		{name: "blank cartridge", calls: 2, want: ErrMalformed},
		{name: "unknown SPACE stop", records: []int{3}, calls: 3, want: ErrUncertain, edit: func(step int, _ Command, r *Response) error {
			if step == 2 {
				*r = Response{Completed: true, Status: 2, Sense: fixedSense(0x70, 3, 0x11, 0, true, 0, 4)}
			}
			return nil
		}},
		{name: "residual beyond the count", records: []int{3}, calls: 2, want: ErrUncertain, edit: func(step int, _ Command, r *Response) error {
			if step == 1 {
				r.Sense = fixedSense(0x70, 0, 0, 1, true, 0x80, 0x800000)
			}
			return nil
		}},
		{name: "rejected reverse SPACE", records: []int{3}, calls: 5, edit: func(step int, _ Command, r *Response) error {
			if step == 4 {
				*r = Response{Completed: true, Status: 2, Sense: fixedSense(0x70, 5, 0x24, 0, false, 0, 0)}
			}
			return nil
		}},
		{name: "data instead of filemark", records: []int{3}, calls: 6, want: ErrMalformed, edit: func(step int, _ Command, r *Response) error {
			if step == 5 {
				*r = Response{Completed: true}
			}
			return nil
		}},
		{name: "filemark instead of EOD", records: []int{3}, calls: 7, want: ErrMalformed, edit: func(step int, _ Command, r *Response) error {
			if step == 6 {
				r.Sense = fixedSense(0x70, 0, 0, 1, true, 0x80, 4096)
			}
			return nil
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			// A contradictory, unterminated or unresolved tail refuses APPEND at its first offending command.
			m := &appendTapeModel{edit: test.edit}
			if test.records != nil {
				m = newAppendTapeModel(test.records...)
				m.edit = test.edit
			}
			m.objects = append(m.objects, test.extra...)
			end, err := m.device(t, false).VerifyAppendTail(t.Context())
			if err == nil || end != (Position{}) || len(m.commands) != test.calls || test.want != nil && !errors.Is(err, test.want) {
				t.Fatalf("end=%+v calls=%d err=%v", end, len(m.commands), err)
			}
		})
	}
}

func TestVerifyAppendTailFallsBackWhenACommandIsRejected(t *testing.T) {
	shortPosition := func(cdb []byte) bool { return cdb[0] == 0x34 && cdb[1] == 0 }
	for _, test := range []struct {
		name   string
		long   bool
		short  bool
		reject func([]byte) bool
		// first and last name the opcodes of the first command and of the last one that ran.
		first, last byte
		commands    int
	}{
		{name: "long pair works", long: true, reject: func([]byte) bool { return false }, first: 0x11, last: 0x34, commands: 8},
		{name: "SPACE to EOD rejected", long: true, reject: func(c []byte) bool { return c[0] == 0x11 && c[1] == 3 }, first: 0x11, last: 0x34, commands: 10},
		{name: "long READ POSITION rejected", long: true, reject: func(c []byte) bool { return c[0] == 0x34 && c[1] == 6 }, first: 0x11, last: 0x34, commands: 11},
		{name: "LOCATE(16) rejected", long: true, reject: func(c []byte) bool { return c[0] == 0x92 }, first: 0x11, last: 0x34, commands: 12},
		{name: "long and short READ POSITION rejected", long: true, reject: func(c []byte) bool { return c[0] == 0x34 }, first: 0x11, last: 8, commands: 13},
		{name: "short READ POSITION rejected", short: true, reject: shortPosition, first: 1, last: 8, commands: 11},
		{name: "LOCATE(10) rejected", short: true, reject: func(c []byte) bool { return c[0] == 0x2b }, first: 1, last: 8, commands: 12},
		{name: "SPACE over filemarks rejected", short: true, reject: func(c []byte) bool { return c[0] == 0x11 && c[1] == 1 && c[2] == 0x7f }, first: 1, last: 8, commands: 10},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The proof falls back to the next slower method and reaches the same recorded end.
			m := newAppendTapeModel(3, 1)
			m.long, m.reject = test.long, test.reject
			end, err := m.device(t, test.short).VerifyAppendTail(t.Context())
			if err != nil || end != (Position{Object: 9, File: 3, ObjectKnown: true, FileKnown: true}) || m.cursor != 9 {
				t.Fatalf("end=%+v cursor=%d err=%v", end, m.cursor, err)
			}
			if m.commands[0][0] != test.first || m.commands[len(m.commands)-1][0] != test.last || len(m.commands) != test.commands {
				t.Fatalf("commands=%x", m.commands)
			}
		})
	}
}

func TestVerifyAppendTailOtherFailuresDoNotFallBack(t *testing.T) {
	// A medium error, an unterminated tail and a contradiction are not a rejected command.
	mediumError := func(step int, c Command, r *Response) error {
		if c.CDB[0] == 0x11 && c.CDB[1] == 3 {
			*r = Response{Completed: true, Status: 2, Sense: fixedSense(0x70, 3, 0x11, 0, false, 0, 0)}
		}
		return nil
	}
	m := newAppendTapeModel(3, 1)
	m.long, m.edit = true, mediumError
	if _, err := m.device(t, false).VerifyAppendTail(t.Context()); err == nil || len(m.commands) != 1 {
		t.Fatalf("medium error calls=%d err=%v", len(m.commands), err)
	}

	m = newAppendTapeModel(3, 1)
	m.objects = append(m.objects, false)
	m.long = true
	if _, err := m.device(t, false).VerifyAppendTail(t.Context()); !errors.Is(err, errUnterminatedTail) {
		t.Fatalf("trailing record calls=%x err=%v", m.commands, err)
	}
	for _, command := range m.commands {
		if command[0] == 1 {
			t.Fatalf("a failed proof fell back to counting: %x", m.commands)
		}
	}

	// When every method is rejected the last rejection is the error.
	m = newAppendTapeModel(3, 1)
	m.long, m.reject = true, func(c []byte) bool { return c[0] == 0x11 || c[0] == 0x34 }
	if _, err := m.device(t, false).VerifyAppendTail(t.Context()); !CleanUnsupported(err) {
		t.Fatalf("err=%v", err)
	}
}
