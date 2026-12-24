package media

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type tarPositionDevice struct {
	*tarTestDevice
	base                                 uint64
	bits                                 uint32
	reads, rewinds, spaces, observations int
	locates                              []uint64
	positionErr, locateErr, readErr      error
	readFailure                          int
	unknown                              bool
	reported                             *tape.Position
	cleanup                              int
	// trace lists each motion and the record index of each READ, in order.
	trace []string
}

func (d *tarPositionDevice) Read(ctx context.Context, data []byte) (tape.RecordResult, error) {
	d.reads++
	d.trace = append(d.trace, fmt.Sprintf("READ %d", d.cursor))
	if d.reads == d.readFailure {
		return tape.RecordResult{}, d.readErr
	}
	return d.tarTestDevice.Read(ctx, data)
}
func (d *tarPositionDevice) Rewind(ctx context.Context) error {
	d.rewinds++
	d.trace = append(d.trace, "REWIND")
	return d.tarTestDevice.Rewind(ctx)
}
func (d *tarPositionDevice) Space(ctx context.Context, code byte, count int32) error {
	d.spaces++
	err := d.tarTestDevice.Space(ctx, code, count)
	stop := ""
	if boundary, ok := err.(*tape.SpaceBoundary); ok {
		stop = fmt.Sprintf(" filemark=%t eod=%t residual=%d", boundary.Filemark, boundary.EOD, boundary.Residual)
	}
	d.trace = append(d.trace, fmt.Sprintf("SPACE %d %d%s", code, count, stop))
	return err
}
func (d *tarPositionDevice) AddressBits() uint32 { return d.bits }
func (d *tarPositionDevice) Position(context.Context) (tape.Position, error) {
	// Independent fixture coordinates count physical records and filemarks, not tar bytes.
	d.observations++
	if d.positionErr != nil {
		return tape.Position{}, d.positionErr
	}
	if d.reported != nil {
		return *d.reported, nil
	}
	file := uint64(0)
	for _, record := range d.records[:d.cursor] {
		if record.mark {
			file++
		}
	}
	position := tape.Position{Object: d.base + uint64(d.cursor), ObjectKnown: !d.unknown, File: file, FileKnown: true}
	if d.unknown {
		position.Partition = math.MaxUint32
		position.Object = math.MaxUint64
	}
	return position, nil
}
func (d *tarPositionDevice) Locate(_ context.Context, partition uint32, object uint64) error {
	// An issued rejection leaves the physical cursor unchanged and remains distinguishable from uncertainty.
	d.locates = append(d.locates, object)
	d.trace = append(d.trace, fmt.Sprintf("LOCATE %d", object))
	if d.locateErr != nil {
		return d.locateErr
	}
	if partition != 0 || object < d.base || object-d.base > uint64(len(d.records)) {
		return errors.New("fixture LOCATE outside recorded objects")
	}
	d.cursor = int(object - d.base)
	return nil
}

type tarPositionMember struct {
	name       string
	data       []byte
	attrs      map[string]string
	start, end uint64
}

func tarPositionFixture(t *testing.T, fixed bool, recordBytes int, members []tarPositionMember) (*tarPositionDevice, TarSessionOptions, []tarPositionMember) {
	t.Helper()
	// Serialize independent standard tar framing, recording boundaries only after its actual padding.
	var content bytes.Buffer
	writer := tar.NewWriter(&content)
	for i := range members {
		members[i].start = uint64(content.Len())
		header := &tar.Header{Name: members[i].name, Size: int64(len(members[i].data)), Mode: 0640, ModTime: time.Unix(1000, 0), Format: tar.FormatPAX}
		if members[i].attrs != nil {
			header.PAXRecords = map[string]string{}
			for name, value := range members[i].attrs {
				header.PAXRecords["SCHILY.xattr."+name] = value
			}
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(members[i].data); err != nil {
			t.Fatal(err)
		}
		if err := writer.Flush(); err != nil {
			t.Fatal(err)
		}
		members[i].end = uint64(content.Len())
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	// Tape file 0 is empty, so Tape file 1 starts at byte zero; every record is full.
	d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
	data := content.Bytes()
	for len(data) > 0 {
		record := make([]byte, recordBytes)
		data = data[copy(record, data):]
		d.records = append(d.records, tarTestRecord{data: record})
	}
	d.records = append(d.records, tarTestRecord{mark: true})
	options := tarTestOptions(t, fixed, recordBytes)
	options.Navigator = d
	options.Release = func(context.Context) error { d.cleanup++; return nil }
	return d, options, members
}

func tarPositionRequest(member tarPositionMember) ReadRequest {
	return ReadRequest{Path: member.name, Storage: tarStorage(1, member.start, member.end)}
}

// tarPositionObject is the logical object holding offset of Tape file 1, independently of reader state.
func tarPositionObject(options TarSessionOptions, offset uint64) uint64 {
	return 1 + offset/uint64(options.Mode.MaximumBytes)
}

func readPositionMember(t *testing.T, session ReadSession, request ReadRequest, want []byte) transfer.ContentMetadata {
	t.Helper()
	// The endpoint must validate its header before yielding bytes and its padding at Close.
	source, err := session.Source(request)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := source.Content.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	metadata := tarTestMetadata(t, reader)
	data, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(data, want) || metadata.Info.Size() != int64(len(want)) {
		t.Fatalf("data=%q metadata=%v err=%v", data, metadata.Info, err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	return metadata
}

func TestTarReadPositionRandomOrder(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		t.Run(map[bool]string{false: "variable", true: "fixed"}[fixed], func(t *testing.T) {
			// A long local PAX chain and large payload cross several full records.
			d, options, members := tarPositionFixture(t, fixed, 1024, []tarPositionMember{
				{name: "first", data: []byte("first")},
				{name: strings.Repeat("long/", 35) + "middle", data: bytes.Repeat([]byte("payload"), 600), attrs: map[string]string{"user.empty": "", "user.binary": string([]byte{0, 255, '\n'})}},
				{name: "last", data: []byte("last")},
			})
			session, err := newTarTestReadSession(d, options)
			if err != nil {
				t.Fatal(err)
			}
			if tarCommands(d) != 0 {
				t.Fatal("constructor issued physical operations")
			}

			// Selected reads in nonlogical order locate the objects their offsets name, without a BOT scan.
			for _, index := range []int{2, 0, 1, 2} {
				metadata := readPositionMember(t, session, tarPositionRequest(members[index]), members[index].data)
				for name, value := range members[index].attrs {
					observed, exists := metadata.Xattrs[name]
					if !exists || !bytes.Equal(observed, []byte(value)) {
						t.Fatalf("PAX attribute %q differs: %q", name, observed)
					}
				}
			}
			if d.observations != 0 {
				t.Fatalf("reads queried positions=%d", d.observations)
			}
			if len(d.locates) == 0 || d.rewinds+d.spaces != 0 {
				t.Fatalf("locates=%v rewinds=%d spaces=%d", d.locates, d.rewinds, d.spaces)
			}
			if err := finalizeErr(session.Finalize(context.Background(), nil)); err != nil || d.cleanup != 1 {
				t.Fatalf("cleanup=%d err=%v", d.cleanup, err)
			}
		})
	}
}

func TestTarReadPositionRetainsEarlierSharedHeader(t *testing.T) {
	// All three member headers share Tape file 1's first record; opening an earlier header must not reread or move Tape.
	d, options, members := tarPositionFixture(t, false, 4096, []tarPositionMember{{name: "a", data: []byte("a")}, {name: "b", data: []byte("bb")}, {name: "c", data: []byte("ccc")}})
	session, err := newTarTestReadSession(d, options)
	if err != nil {
		t.Fatal(err)
	}
	for _, index := range []int{1, 0, 2} {
		readPositionMember(t, session, tarPositionRequest(members[index]), members[index].data)
	}
	if d.reads != 1 || len(d.locates) != 0 || d.observations != 0 || d.rewinds+d.spaces != 0 {
		t.Fatalf("reads=%d locates=%v observations=%d", d.reads, d.locates, d.observations)
	}
}

func TestTarReadPositionUsesNextUnreadRecord(t *testing.T) {
	// A completed member ends exactly at the next physical record; the adjacent header needs no motion.
	d, options, members := tarPositionFixture(t, false, 1024, []tarPositionMember{{name: "a", data: []byte("a")}, {name: "b", data: []byte("b")}})
	session, err := newTarTestReadSession(d, options)
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range members {
		readPositionMember(t, session, tarPositionRequest(member), member.data)
	}
	if d.reads != 2 || len(d.locates) != 0 || d.observations != 0 || d.spaces != 0 {
		t.Fatalf("reads=%d locates=%v observations=%d spaces=%d", d.reads, d.locates, d.observations, d.spaces)
	}
}

func TestTarReadPositionLadder(t *testing.T) {
	for _, kind := range []string{"LOCATE", "SPACE without navigator", "SPACE beyond the 32-bit LOCATE range"} {
		t.Run(kind, func(t *testing.T) {
			// Records 1-2 hold a, record 3 holds b and record 4 holds c.
			d, options, members := tarPositionFixture(t, false, 1024, []tarPositionMember{
				{name: "a", data: bytes.Repeat([]byte("a"), 1500)}, {name: "b", data: []byte("saved")}, {name: "c", data: []byte("later")}})
			session, err := newTarTestReadSession(d, options)
			require.NoError(t, err)
			requests := make([]ReadRequest, len(members))
			for index, member := range members {
				requests[index] = tarPositionRequest(member)
			}
			switch kind {
			case "SPACE without navigator":
				options.Navigator = nil
				session, err = newTarTestReadSession(d, options)
				require.NoError(t, err)
			case "SPACE beyond the 32-bit LOCATE range":
				// Tape file 1 starts after MaxUint32 earlier objects, so every member needs LOCATE(16).
				d.bits, d.base = 32, math.MaxUint32
				options.Offset = math.MaxUint32 * 1024
				session, err = newTarReadSession(d, options)
				require.NoError(t, err)
				for index, member := range members {
					requests[index] = ReadRequest{Path: member.name, Storage: tarStorage(1, options.Offset+member.start, options.Offset+member.end)}
				}
			}

			// Forward, backward and forward again inside one Tape file.
			for _, index := range []int{1, 0, 2} {
				readPositionMember(t, session, requests[index], members[index].data)
			}
			require.Zero(t, d.observations+d.rewinds)
			if kind == "LOCATE" {
				require.Equal(t, []uint64{3, 1, 4}, d.locates)
				require.Zero(t, d.spaces)
			} else {
				require.Empty(t, d.locates)
				require.Equal(t, 3, d.spaces)
			}
			require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))
		})
	}
}

// tarTwoTapeFiles writes Tape files 1 and 2 with the real writer after an empty Tape file 0, each
// holding a (three 1024-byte records with its PAX header), b (two records) and the end blocks'
// record: Tape file 0's filemark is object 0, file 1 holds objects 1-6 and its filemark 7, and file 2
// objects 8-13 and its filemark 14.
func tarTwoTapeFiles(t *testing.T) (*tarPositionDevice, []*CompletedFile, [][]byte) {
	t.Helper()
	d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
	var files []*CompletedFile
	for file := uint64(1); file <= 2; file++ {
		options := tarTestOptions(t, false, 1024)
		options.TapeFile = file
		_, options.Offset = d.fileStart(file)
		s, err := newTarTestWriteSession(d.tarTestDevice, options)
		require.NoError(t, err)
		writeTarTestMember(t, s, "a", bytes.Repeat([]byte("a"), 1500), nil)
		writeTarTestMember(t, s, "b", []byte("b"), nil)
		result, err := s.Finalize(context.Background(), nil)
		require.NoError(t, err)
		files = append(files, tarTestCompleted(t, s, result)...)
	}
	require.Len(t, files, 4)
	require.Len(t, d.records, 15)
	require.True(t, d.records[7].mark && d.records[14].mark)
	_, second := d.fileStart(2)
	require.Equal(t, second, files[2].Storage.Metadata.GetTar().OffsetBytes)
	data := [][]byte{bytes.Repeat([]byte("a"), 1500), []byte("b"), bytes.Repeat([]byte("a"), 1500), []byte("b")}
	return d, files, data
}

// tarReadsInside requires every READ traced from index from on to lie in Tape file file's records.
func tarReadsInside(t *testing.T, d *tarPositionDevice, from int, file uint64) {
	t.Helper()
	first, _ := d.fileStart(file)
	end, _ := d.fileStart(file + 1)
	for _, entry := range d.trace[from:] {
		var index int
		if _, err := fmt.Sscanf(entry, "READ %d", &index); err == nil && (index < first || index >= end) {
			t.Fatalf("READ %d lies outside Tape file %d's records [%d, %d)", index, file, first, end)
		}
	}
}

func TestTarReadWithoutLocateSpacesToOtherTapeFiles(t *testing.T) {
	// Without a navigator, SPACE over records reaches a later Tape file, stopping at its filemark, and
	// an earlier one after REWIND from BOT, stopping at Tape file 0's filemark; no record of another Tape file is read.
	d, files, data := tarTwoTapeFiles(t)
	session, err := newTarTestReadSession(d, tarTestOptions(t, false, 1024))
	require.NoError(t, err)
	for _, index := range []int{3, 1, 2} {
		readPositionMember(t, session, ReadRequest{Path: files[index].Path, Storage: files[index].Storage}, data[index])
	}
	require.Equal(t, []string{
		"SPACE 0 10 filemark=true eod=false residual=4", "SPACE 0 3", "READ 11", "READ 12",
		"REWIND", "SPACE 0 4 filemark=true eod=false residual=4", "SPACE 0 3", "READ 4", "READ 5",
		"SPACE 0 2 filemark=true eod=false residual=1", "READ 8", "READ 9", "READ 10",
	}, d.trace)
	require.Zero(t, d.observations)
	state := session.(*tarReadSession).readState()
	require.Equal(t, tarStream(2), state.Stream)
	require.EqualValues(t, 11, state.Position.LogicalObject)
	require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))
}

func TestTarReadMediumErrorRelocatesAcrossTapeFilesBySpace(t *testing.T) {
	// A medium error inside a in Tape file 1 ends only that member; b in Tape file 2 is then reached from
	// BOT, the drive stopping at Tape file 0's filemark and Tape file 1's before the records of file 2.
	d, files, data := tarTwoTapeFiles(t)
	d.readFailure, d.readErr = 3, tarCommandError(tape.Sense{Key: 3, ASC: 0x11})
	session, err := newTarTestReadSession(d, tarTestOptions(t, false, 1024))
	require.NoError(t, err)
	source, err := session.Source(ReadRequest{Path: files[0].Path, Storage: files[0].Storage})
	require.NoError(t, err)
	reader, err := source.Content.Open(context.Background())
	require.NoError(t, err)
	_, err = io.ReadAll(reader)
	require.True(t, tape.IsMediumError(err))
	require.ErrorIs(t, reader.Close(), transfer.ErrMemberSettled)

	traced := len(d.trace)
	readPositionMember(t, session, ReadRequest{Path: files[3].Path, Storage: files[3].Storage}, data[3])
	require.Equal(t, []string{"REWIND", "SPACE 0 10 filemark=true eod=false residual=10",
		"SPACE 0 10 filemark=true eod=false residual=4", "SPACE 0 3", "READ 11", "READ 12"}, d.trace[traced:])
	require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))
}

func TestTarReadSpaceDisagreementStopsLane(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*tarPositionDevice)
		trace []string
	}{
		{"end of data", func(d *tarPositionDevice) { d.records = d.records[:8] },
			[]string{"SPACE 0 10 filemark=true eod=false residual=4", "SPACE 0 3 filemark=false eod=true residual=3"}},
		{"no filemark where expected", func(d *tarPositionDevice) {
			d.records = slices.Insert(d.records, 7, make([]tarTestRecord, 4)...)
		}, []string{"SPACE 0 10"}},
		{"unexpected filemark", func(d *tarPositionDevice) {
			d.records = slices.Insert(d.records, 8, tarTestRecord{mark: true})
		}, []string{"SPACE 0 10 filemark=true eod=false residual=4", "SPACE 0 3 filemark=true eod=false residual=3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A filemark count, end of data or residual that does not fit the locator stops the lane before any READ.
			d, files, _ := tarTwoTapeFiles(t)
			tc.edit(d)
			session, err := newTarTestReadSession(d, tarTestOptions(t, false, 1024))
			require.NoError(t, err)
			source, err := session.Source(ReadRequest{Path: files[3].Path, Storage: files[3].Storage})
			require.NoError(t, err)
			reader, err := source.Content.Open(context.Background())
			require.Nil(t, reader)
			require.ErrorIs(t, err, ErrReadUnavailable)
			require.NotErrorIs(t, err, transfer.ErrMemberSettled)
			require.ErrorContains(t, err, "member locator")
			require.Equal(t, tc.trace, d.trace)

			// The stopped lane issues no further command.
			next, err := session.Source(ReadRequest{Path: files[0].Path, Storage: files[0].Storage})
			require.NoError(t, err)
			_, err = next.Content.Open(context.Background())
			require.ErrorIs(t, err, ErrReadUnavailable)
			require.Equal(t, tc.trace, d.trace)
			require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))
		})
	}
}

func TestTarOffsetsCountEarlierTapeFilesFromBOT(t *testing.T) {
	// A two-record Tape file 0 shifts every later offset by its bytes and every object by its records.
	d, options, members := tarPositionFixture(t, false, 1024, []tarPositionMember{{name: "a", data: []byte("a")}, {name: "b", data: bytes.Repeat([]byte("b"), 1500)}})
	d.records = append([]tarTestRecord{{data: make([]byte, 1024)}, {data: make([]byte, 1024)}}, d.records...)
	session, err := newTarTestReadSession(d, options)
	require.NoError(t, err)
	var entries []*InventoryEntry
	require.NoError(t, session.WalkInventory(context.Background(), func(entry *InventoryEntry) error { entries = append(entries, entry); return nil }))
	require.Len(t, entries, 2)
	for index, entry := range entries {
		require.True(t, proto.Equal(tarStorage(1, 2048+members[index].start, 2048+members[index].end), entry.Storage))
	}

	// The second member's record is the fourth after Tape file 0's two records and filemark.
	readPositionMember(t, session, ReadRequest{Path: entries[1].Path, Storage: entries[1].Storage}, members[1].data)
	require.Equal(t, []uint64{4}, d.locates)
	require.Zero(t, d.observations)
}

func TestTarReadPositionFailureStopsUnstartedSources(t *testing.T) {
	for _, kind := range []string{"LOCATE rejection", "read error"} {
		t.Run(kind, func(t *testing.T) {
			// Rejected motion is Session-wide unavailability, not fabricated uncertainty or file corruption.
			d, options, members := tarPositionFixture(t, false, 512, []tarPositionMember{
				{name: "before", data: bytes.Repeat([]byte("p"), 1200)}, {name: "file", data: bytes.Repeat([]byte("x"), 1200)}})
			cause := errors.New("injected reader failure")
			switch kind {
			case "LOCATE rejection":
				cause = tape.ErrUnsupported
				d.locateErr = cause
			case "read error":
				d.readFailure = 2
				d.readErr = cause
			}
			session, err := newTarTestReadSession(d, options)
			if err != nil {
				t.Fatal(err)
			}
			source, err := session.Source(tarPositionRequest(members[1]))
			if err != nil {
				t.Fatal(err)
			}
			reader, err := source.Content.Open(context.Background())
			if kind == "read error" {
				if err != nil {
					t.Fatal(err)
				}
				_, err = io.ReadAll(reader)
				if closeErr := reader.Close(); !errors.Is(closeErr, cause) {
					t.Fatalf("Close error=%v", closeErr)
				}
			}
			if !errors.Is(err, cause) || errors.Is(err, tape.ErrUncertain) || errors.Is(err, transfer.ErrMemberSettled) {
				t.Fatalf("first failure=%v", err)
			}
			if kind == "LOCATE rejection" && !errors.Is(err, ErrReadUnavailable) {
				t.Fatalf("LOCATE failure is not Session-wide: %v", err)
			}

			// Reopening an unstarted source preserves the cause and emits no query, motion or data command.
			commands := tarCommands(d)
			_, nextErr := source.Content.Open(context.Background())
			if !errors.Is(nextErr, ErrReadUnavailable) || !errors.Is(nextErr, cause) || errors.Is(nextErr, transfer.ErrMemberSettled) ||
				tarCommands(d) != commands {
				t.Fatalf("next error=%v", nextErr)
			}
			if err := finalizeErr(session.Finalize(context.Background(), nil)); err != nil || d.cleanup != 1 {
				t.Fatalf("known cleanup error=%v", err)
			}
		})
	}
}

func TestTarReadPositionCommandFailureScope(t *testing.T) {
	for _, test := range []struct {
		name        string
		sense       tape.Sense
		unavailable bool
	}{
		{name: "no medium", sense: tape.Sense{Key: 2, ASC: 0x3a}, unavailable: true},
		{name: "not ready", sense: tape.Sense{Key: 2, ASC: 4}, unavailable: true},
		{name: "hardware error", sense: tape.Sense{Key: 4, ASC: 0x44}, unavailable: true},
		{name: "medium error", sense: tape.Sense{Key: 3, ASC: 0x11}},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Device-wide rejection stops the lane; a medium fault in the header record ends only that member.
			d, options, members := tarPositionFixture(t, false, 512, []tarPositionMember{{name: "file", data: []byte("saved")}})
			cause := tarCommandError(test.sense)
			d.readFailure, d.readErr = 1, cause
			session, err := newTarTestReadSession(d, options)
			if err != nil {
				t.Fatal(err)
			}
			source, err := session.Source(tarPositionRequest(members[0]))
			if err != nil {
				t.Fatal(err)
			}
			reader, err := source.Content.Open(context.Background())
			// Only the member-only medium error lets the engine keep admitting later members.
			if reader != nil || !errors.Is(err, cause) || errors.Is(err, ErrReadUnavailable) != test.unavailable || errors.Is(err, tape.ErrUncertain) ||
				errors.Is(err, transfer.ErrMemberSettled) == test.unavailable || tape.IsMediumError(err) == test.unavailable {
				t.Fatalf("first READ failure=%v reader=%v", err, reader)
			}

			// A stopped lane issues no further command; after a medium error the next Open locates the member.
			commands := tarCommands(d)
			if test.unavailable {
				_, err = source.Content.Open(context.Background())
				if !errors.Is(err, ErrReadUnavailable) || !errors.Is(err, cause) || errors.Is(err, transfer.ErrMemberSettled) ||
					tarCommands(d) != commands {
					t.Fatalf("stopped lane issued a command: %v", err)
				}
			} else {
				readPositionMember(t, session, tarPositionRequest(members[0]), members[0].data)
				if len(d.locates) != 1 || d.locates[0] != 1 || d.rewinds+d.spaces != 0 {
					t.Fatalf("medium error retry locates=%v rewinds=%d spaces=%d", d.locates, d.rewinds, d.spaces)
				}
			}
			if err := finalizeErr(session.Finalize(context.Background(), nil)); err != nil || d.cleanup != 1 {
				t.Fatalf("known cleanup error=%v", err)
			}
		})
	}
}

// tarCommandError returns what tape.Records reports for a failed READ with this current sense:
// a MEDIUM ERROR is the qualified known failure, and every other sense stays a command error.
func tarCommandError(sense tape.Sense) error {
	err := error(&tape.CommandError{Response: tape.Response{Completed: true, Status: 2}, Sense: sense})
	if sense.Key == 3 {
		return fmt.Errorf("%w, %w", tape.ErrMediumError, err)
	}
	return err
}

func tarCommands(d *tarPositionDevice) int {
	return d.reads + d.rewinds + d.spaces + d.observations + len(d.locates)
}

func TestTarReadMediumErrorEndsOnlyItsMember(t *testing.T) {
	for _, test := range []struct {
		name    string
		sense   tape.Sense
		stopped bool
	}{
		// READ one holds the header; the third READ is inside the payload.
		{name: "payload medium error", sense: tape.Sense{Key: 3, ASC: 0x11}},
		{name: "payload hardware error", sense: tape.Sense{Key: 4, ASC: 0x44}, stopped: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			// A medium error is the member's own failure; a hardware error still stops the lane.
			d, options, members := tarPositionFixture(t, false, 512, []tarPositionMember{
				{name: "a", data: bytes.Repeat([]byte("a"), 1200)}, {name: "b", data: []byte("bb")}, {name: "c", data: []byte("ccc")}})
			cause := tarCommandError(test.sense)
			d.readFailure, d.readErr = 3, cause
			session, err := newTarTestReadSession(d, options)
			require.NoError(t, err)
			source, err := session.Source(tarPositionRequest(members[0]))
			require.NoError(t, err)
			reader, err := source.Content.Open(context.Background())
			require.NoError(t, err)
			_, readErr := io.ReadAll(reader)
			closeErr := reader.Close()
			require.ErrorIs(t, readErr, cause)
			require.ErrorIs(t, closeErr, cause)
			require.Equal(t, test.stopped, errors.Is(closeErr, ErrReadUnavailable))
			s := session.(*tarReadSession)
			require.Equal(t, !test.stopped, errors.Is(closeErr, transfer.ErrMemberSettled))
			require.Equal(t, !test.stopped, errors.Is(readErr, transfer.ErrMemberSettled))
			require.Equal(t, !test.stopped, tape.IsMediumError(readErr))

			if test.stopped {
				require.ErrorIs(t, readErr, ErrReadUnavailable)
				require.ErrorIs(t, s.failed, cause)
				commands := tarCommands(d)
				next, err := session.Source(tarPositionRequest(members[1]))
				require.NoError(t, err)
				_, err = next.Content.Open(context.Background())
				require.ErrorIs(t, err, ErrReadUnavailable)
				require.NotErrorIs(t, err, transfer.ErrMemberSettled)
				require.Equal(t, commands, tarCommands(d))
			} else {
				// The next member is reached only by LOCATE to the object its offset names; the third follows it.
				require.True(t, tape.IsMediumError(closeErr))
				require.NoError(t, s.failed)
				require.True(t, s.readOrderDisabled)
				locates := len(d.locates)
				readPositionMember(t, session, tarPositionRequest(members[1]), members[1].data)
				require.Equal(t, []uint64{tarPositionObject(options, members[1].start)}, d.locates[locates:])
				readPositionMember(t, session, tarPositionRequest(members[2]), members[2].data)
				require.Zero(t, d.rewinds+d.spaces)
			}
			require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))
			require.Equal(t, 1, d.cleanup)
		})
	}
}

func TestTarReadMediumErrorRelocation(t *testing.T) {
	for _, kind := range []string{"SPACE from BOT without LOCATE", "LOCATE rejection"} {
		t.Run(kind, func(t *testing.T) {
			// After a medium error the cursor is untrusted: the next member is reached by LOCATE when the
			// drive offers it, otherwise by REWIND and SPACE from BOT. A failed LOCATE stops the lane.
			d, options, members := tarPositionFixture(t, false, 512, []tarPositionMember{
				{name: "a", data: bytes.Repeat([]byte("a"), 1200)}, {name: "b", data: []byte("bb")}})
			medium := tarCommandError(tape.Sense{Key: 3, ASC: 0x11})
			d.readFailure, d.readErr = 3, medium
			if kind != "LOCATE rejection" {
				options.Navigator = nil
			}
			session, err := newTarTestReadSession(d, options)
			require.NoError(t, err)
			source, err := session.Source(tarPositionRequest(members[0]))
			require.NoError(t, err)
			reader, err := source.Content.Open(context.Background())
			require.NoError(t, err)
			_, err = io.ReadAll(reader)
			require.ErrorIs(t, err, medium)
			require.ErrorIs(t, err, transfer.ErrMemberSettled)
			closeErr := reader.Close()
			require.ErrorIs(t, closeErr, medium)
			require.ErrorIs(t, closeErr, transfer.ErrMemberSettled)
			require.True(t, tape.IsMediumError(closeErr))

			traced := len(d.trace)
			if kind != "LOCATE rejection" {
				// b's header record is object 5: the label filemark stops the first SPACE, four records follow.
				readPositionMember(t, session, tarPositionRequest(members[1]), members[1].data)
				require.Equal(t, []string{"REWIND", "SPACE 0 5 filemark=true eod=false residual=5", "SPACE 0 4", "READ 5", "READ 6"},
					d.trace[traced:])
				require.NoError(t, session.(*tarReadSession).failed)
				require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))
				return
			}
			d.locateErr = tape.ErrUnsupported
			next, err := session.Source(tarPositionRequest(members[1]))
			require.NoError(t, err)
			file, err := next.Content.Open(context.Background())
			require.Nil(t, file)
			require.ErrorIs(t, err, ErrReadUnavailable)
			require.NotErrorIs(t, err, transfer.ErrMemberSettled)
			require.Equal(t, []string{"LOCATE 5"}, d.trace[traced:], "a failed LOCATE never falls back to SPACE")

			// The failed attempt stops the lane without another command.
			commands := tarCommands(d)
			_, err = next.Content.Open(context.Background())
			require.ErrorIs(t, err, ErrReadUnavailable)
			require.Equal(t, commands, tarCommands(d))
			require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))
		})
	}
}

func TestTarReadMediumErrorWhileSkippingLocatesSelectedMember(t *testing.T) {
	for _, rejected := range []bool{false, true} {
		t.Run(map[bool]string{false: "located", true: "LOCATE rejection"}[rejected], func(t *testing.T) {
			// Complete quotes choose reading through the gap; its medium error is not the selected member's.
			d, options, members := tarPositionFixture(t, false, 4096, []tarPositionMember{
				{name: "first", data: bytes.Repeat([]byte("a"), 3584)}, {name: "gap", data: bytes.Repeat([]byte("b"), 3584)},
				{name: "selected", data: bytes.Repeat([]byte("c"), 3584)}})
			options.ReadTiming, options.ReadModel = tarReadTimingFixture(), tarReadModelFixture(t, nil)
			medium := tarCommandError(tape.Sense{Key: 3, ASC: 0x11})
			d.readFailure, d.readErr = 2, medium
			if rejected {
				d.locateErr = tape.ErrUnsupported
			}
			session, err := newTarTestReadSession(d, options)
			require.NoError(t, err)
			request := tarPositionRequest(members[2])
			if !rejected {
				readPositionMember(t, session, request, members[2].data)
				require.Equal(t, []uint64{3}, d.locates)
				require.Equal(t, 3, d.reads)
				require.NoError(t, session.(*tarReadSession).failed)
				require.True(t, session.(*tarReadSession).readOrderDisabled)
				return
			}

			// Without LOCATE the selected member stays unread and the lane stops.
			source, err := session.Source(request)
			require.NoError(t, err)
			_, err = source.Content.Open(context.Background())
			require.ErrorIs(t, err, ErrReadUnavailable)
			require.NotErrorIs(t, err, transfer.ErrMemberSettled)
			require.Equal(t, []uint64{3}, d.locates)
			require.Equal(t, 2, d.reads)
			commands := tarCommands(d)
			_, err = source.Content.Open(context.Background())
			require.ErrorIs(t, err, ErrReadUnavailable)
			require.Equal(t, commands, tarCommands(d))
		})
	}
}

func TestTarReadPositionRejectsShortRecordsAndLocatorMismatches(t *testing.T) {
	for _, kind := range []string{"short record", "wrong path", "wrong end"} {
		t.Run(kind, func(t *testing.T) {
			// Records are full, and a frozen locator must match the local header path and exclusive end.
			d, options, members := tarPositionFixture(t, false, 1024, []tarPositionMember{{name: "a", data: []byte("a")}, {name: "b", data: []byte("b")}})
			request := tarPositionRequest(members[1])
			locator := request.Storage.Metadata.GetTar()
			switch kind {
			case "short record":
				d.records[2].data = d.records[2].data[:512]
			case "wrong path":
				locator.OffsetBytes, locator.EndOffsetBytes = members[0].start, members[0].end
				request.Storage.Order = entity.TarStorageOrder(locator)
			case "wrong end":
				locator.EndOffsetBytes += 512
			}
			session, err := newTarTestReadSession(d, options)
			require.NoError(t, err)
			source, err := session.Source(request)
			require.NoError(t, err)
			reader, err := source.Content.Open(context.Background())
			require.Nil(t, reader)
			require.Error(t, err)
			if kind == "short record" {
				require.ErrorIs(t, err, ErrReadUnavailable)
			}
			commands := tarCommands(d)
			_, err = source.Content.Open(context.Background())
			require.ErrorIs(t, err, ErrReadUnavailable)
			require.Equal(t, commands, tarCommands(d))
		})
	}
}

func TestTarReadPositionInventoryCountsOffsets(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		t.Run(map[bool]string{false: "variable", true: "fixed"}[fixed], func(t *testing.T) {
			// Inventory counts bytes from BOT; it records the same locators without any position query.
			d, options, members := tarPositionFixture(t, fixed, 512, []tarPositionMember{{name: "a", data: []byte("a")}, {name: "b", data: bytes.Repeat([]byte("b"), 800)}})
			session, err := newTarTestReadSession(d, options)
			require.NoError(t, err)
			var entries []*InventoryEntry
			require.NoError(t, session.WalkInventory(context.Background(), func(entry *InventoryEntry) error { entries = append(entries, entry); return nil }))
			require.Len(t, entries, len(members))
			for index, entry := range entries {
				require.NoError(t, entity.ValidateTarMetadata(entry.Storage.Metadata.GetTar()))
				require.True(t, proto.Equal(tarPositionRequest(members[index]).Storage, entry.Storage))
			}
			require.Zero(t, d.observations)
			require.Equal(t, 1, d.rewinds)
		})
	}
}

func TestTarTapeFilesNumberFromZeroAtBOT(t *testing.T) {
	// The first Tape file starts at BOT with no label before it: it is Tape file 0 at byte 0, object
	// 0, and the next one follows its filemark.
	d := &tarPositionDevice{tarTestDevice: &tarTestDevice{}, bits: 64}
	var files []*CompletedFile
	for file := uint64(0); file < 2; file++ {
		options := tarTestOptions(t, false, 1024)
		options.TapeFile = file
		_, options.Offset = d.fileStart(file)
		s, err := newTarTestWriteSession(d.tarTestDevice, options)
		require.NoError(t, err)
		writeTarTestMember(t, s, fmt.Sprintf("m%d", file), bytes.Repeat([]byte{byte('a' + file)}, 1500), nil)
		result, err := s.Finalize(context.Background(), nil)
		require.NoError(t, err)
		files = append(files, tarTestCompleted(t, s, result)...)
	}
	require.Len(t, files, 2)
	first, second := files[0].Storage.Metadata.GetTar(), files[1].Storage.Metadata.GetTar()
	require.Zero(t, first.TapeFile)
	require.Zero(t, first.OffsetBytes)
	require.EqualValues(t, 1, second.TapeFile)
	_, secondStart := d.fileStart(1)
	require.Equal(t, secondStart, second.OffsetBytes)

	// A fresh inventory rewinds to BOT and reports both Tape files; a selected read of Tape file 0
	// needs no label before it.
	session, err := newTarTestReadSession(d, tarTestOptions(t, false, 1024))
	require.NoError(t, err)
	var entries []*InventoryEntry
	require.NoError(t, session.WalkInventory(context.Background(), func(entry *InventoryEntry) error { entries = append(entries, entry); return nil }))
	require.Len(t, entries, 2)
	for index, entry := range entries {
		require.True(t, proto.Equal(files[index].Storage, entry.Storage))
	}
	readPositionMember(t, session, ReadRequest{Path: files[1].Path, Storage: files[1].Storage}, bytes.Repeat([]byte{'b'}, 1500))
	readPositionMember(t, session, ReadRequest{Path: files[0].Path, Storage: files[0].Storage}, bytes.Repeat([]byte{'a'}, 1500))
	require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))
}
