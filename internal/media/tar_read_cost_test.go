package media

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/media/readplan"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestTarReadStreamFileRequiresTheCanonicalArchiveName(t *testing.T) {
	// Fixed lowercase hex preserves the exact archive domain without formatting a second string per quote.
	for _, value := range []uint64{0, 1, 15, 16, 0xffffffffffffffff} {
		file, known := tarReadStreamFile(tarStream(value))
		if !known || file != value {
			t.Fatalf("archive %x decoded as %x, known=%v", value, file, known)
		}
	}
	for _, stream := range []string{"", "archives/1", "archives/00000000000000001", "archives/000000000000000A",
		"archives/+000000000000001", "elsewhere0000000000000001", "archives/00000000000000g1"} {
		if _, known := tarReadStreamFile(stream); known {
			t.Fatalf("noncanonical archive %q was accepted", stream)
		}
	}
}

func tarCostRange(file, start, end uint64, offset uint32) readplan.Range {
	return readplan.Range{Start: &entity.TapeBytePosition{LogicalObject: start},
		End: &entity.TapeBytePosition{LogicalObject: end, OffsetBytes: offset}, Stream: tarStream(file)}
}

func TestTarReadModelPricesOnlyCoveredMemberRecords(t *testing.T) {
	// A final partial wrap keeps its actual EOD while its coordinate uses a full-wrap denominator.
	profile, _ := readModelFixture()
	profile.Coefficients.Seek = 10
	profile.Wraps = profile.Wraps[:2]
	profile.Wraps[0].Endpoint = proto.Uint64(100)
	profile.Wraps[1].Endpoint = proto.Uint64(150)
	profile.Wraps[1].Full = false
	profile.Wraps[1].EstimatedSpanObjects = proto.Uint64(100)
	model, err := NewReadCostModel(profile)
	if err != nil {
		t.Fatal(err)
	}
	s := &tarReadSession{options: TarSessionOptions{Mode: tape.RecordMode{MaximumBytes: 4096},
		ReadTiming: tarReadTimingFixture(), ReadModel: model}, navigator: &tarPositionDevice{bits: 64}}
	state := readplan.State{Position: readOrderPosition(150), Stream: tarStream(1)}
	if _, known := model.AccessScore(state.Position, readOrderPosition(149)); !known {
		t.Fatal("EOD must remain a known host-next cursor")
	}

	// The last real record is readable; the cursor and its extrapolated continuation are not data.
	for _, test := range []struct {
		name   string
		target readplan.Range
		known  bool
	}{
		{"last record", tarCostRange(1, 149, 150, 0), true},
		{"cross wrap", tarCostRange(1, 99, 101, 0), true},
		{"starts at EOD", tarCostRange(1, 150, 151, 0), false},
		{"end inside nonexistent record", tarCostRange(1, 149, 150, 1), false},
		{"beyond EOD", tarCostRange(1, 149, 151, 0), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if known := s.modelCoversReadRange(test.target); known != test.known {
				t.Fatalf("coverage=%t want=%t", known, test.known)
			}
			if _, known := s.evaluateRead(state, test.target); known != test.known {
				t.Fatalf("quote=%t want=%t", known, test.known)
			}
		})
	}

	// A declared hole cannot be hidden by individually known beginning/end coordinates.
	model.intervals[0][1].low = 101
	if s.modelCoversReadRange(tarCostRange(1, 99, 102, 0)) {
		t.Fatal("missing interior coverage was priced")
	}
}

func TestTarReadActionsPriceCompleteRecordsAndFilemarks(t *testing.T) {
	tests := []struct {
		name                  string
		state                 readplan.State
		target                readplan.Range
		method                readplan.Method
		estimate, uncertainty time.Duration
		next, cache           uint64
	}{
		{"same file gap", readplan.State{Position: readOrderPosition(101), Stream: tarStream(1)}, tarCostRange(1, 103, 104, 512), readplan.MethodContinue, 4 * time.Second, 1010 * time.Millisecond, 105, 104},
		{"two append boundaries", readplan.State{Position: readOrderPosition(101), Stream: tarStream(1)}, tarCostRange(3, 110, 111, 512), readplan.MethodContinue, 9500 * time.Millisecond, 3010 * time.Millisecond, 112, 111},
		{"cached header and unread tail", readplan.State{Position: readOrderPosition(102), Cache: readOrderPosition(101), Stream: tarStream(1)}, tarCostRange(1, 101, 103, 512), readplan.MethodCache, 2 * time.Second, 1010 * time.Millisecond, 104, 103},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// The quote includes skipped records, while each FILEMARK consumes an object and no data bytes.
			// Reading through a gap competes with a known LOCATE, so the lane has one.
			s := &tarReadSession{options: TarSessionOptions{Mode: tape.RecordMode{MaximumBytes: 4096}, ReadTiming: tarReadTimingFixture(),
				ReadModel: tarReadModelFixture(t, nil)}, navigator: &tarPositionDevice{bits: 64}}
			transition, known := s.evaluateRead(test.state, test.target)
			if !known || transition.Method != test.method || transition.Cost != test.estimate ||
				transition.Next.Position.LogicalObject != test.next || transition.Next.Cache.LogicalObject != test.cache || transition.Next.Stream != test.target.Stream {
				t.Fatalf("transition=%+v known=%t", transition, known)
			}
			if s.records != nil {
				t.Fatal("pure evaluation changed the reader")
			}
		})
	}
}

func TestTarReadActionsCacheOnlyNeedsNoTiming(t *testing.T) {
	// A cache hit preserves the physical cursor even for duplicate and backwards same-record members.
	s := &tarReadSession{options: TarSessionOptions{Mode: tape.RecordMode{MaximumBytes: 4096}}}
	state := readplan.State{Position: readOrderPosition(102), Cache: readOrderPosition(101), Stream: tarStream(1)}
	target := tarCostRange(1, 101, 101, 2048)
	transition, known := s.evaluateRead(state, target)
	if !known || transition.Method != readplan.MethodCache || transition.Cost != 0 || !sameTarReadState(state, transition.Next) {
		t.Fatalf("transition=%v known=%t", transition, known)
	}
	transition.Next.Position.LogicalObject++
	if state.Position.LogicalObject != 102 {
		t.Fatal("prediction mutated caller state")
	}

	// Object equality alone cannot prove cache ownership in another physical file.
	target.Stream = tarStream(2)
	if _, known := s.evaluateRead(state, target); known {
		t.Fatal("different stream reused cached bytes")
	}
}

func TestTarReadActionsMissingInputsAffectOnlyTheirMethod(t *testing.T) {
	// Without a positioning quote only a zero gap continues: the reader spaces over a gap instead of
	// reading it. Cache needs no READ input.
	s := &tarReadSession{options: TarSessionOptions{Mode: tape.RecordMode{MaximumBytes: 4096}, ReadTiming: tarReadTimingFixture()}}
	state := readplan.State{Position: readOrderPosition(101), Stream: tarStream(1)}
	if transition, known := s.evaluateRead(state, tarCostRange(1, 101, 102, 0)); !known || transition.Method != readplan.MethodContinue {
		t.Fatalf("zero-gap continue=%v known=%t", transition, known)
	}
	if _, known := s.evaluateRead(state, tarCostRange(1, 102, 103, 0)); known {
		t.Fatal("a gap without a positioning quote was priced as read-through")
	}

	// With a known LOCATE quote, missing FILEMARK timing disables only crossing a filemark.
	s.options.ReadModel, s.navigator = tarReadModelFixture(t, nil), &tarPositionDevice{bits: 64}
	s.options.ReadTiming.FilemarkOverheadSeconds = nil
	if transition, known := s.evaluateRead(state, tarCostRange(2, 102, 103, 0)); known && transition.Method == readplan.MethodContinue {
		t.Fatal("missing FILEMARK timing priced crossing")
	}
	if _, known := s.evaluateRead(state, tarCostRange(1, 102, 103, 0)); !known {
		t.Fatal("missing FILEMARK timing disabled same-file read")
	}
	state.Cache, state.Position = readOrderPosition(101), readOrderPosition(102)
	if transition, known := s.evaluateRead(state, tarCostRange(1, 101, 101, 1024)); !known || transition.Method != readplan.MethodCache {
		t.Fatalf("cache=%v known=%t", transition, known)
	}
}

func TestTarReadActionsRejectUnknownAndOverflow(t *testing.T) {
	tests := []struct {
		name   string
		state  readplan.State
		target readplan.Range
		change func(*tarReadSession)
	}{
		{name: "unknown stream", state: readplan.State{Position: readOrderPosition(101)}, target: tarCostRange(1, 102, 103, 0)},
		{name: "backward beyond cache", state: readplan.State{Position: readOrderPosition(103), Stream: tarStream(1)}, target: tarCostRange(1, 101, 102, 0)},
		{name: "more marks than objects", state: readplan.State{Position: readOrderPosition(101), Stream: tarStream(1)}, target: tarCostRange(3, 102, 103, 0)},
		{name: "byte overflow", state: readplan.State{Position: readOrderPosition(0), Stream: tarStream(1)}, target: tarCostRange(1, math.MaxUint64-1, math.MaxUint64, 0)},
		{name: "host-next overflow", state: readplan.State{Position: readOrderPosition(101), Stream: tarStream(1)}, target: tarCostRange(1, 102, math.MaxUint64, 1)},
		{name: "invalid offset", state: readplan.State{Position: readOrderPosition(101), Stream: tarStream(1)}, target: tarCostRange(1, 102, 103, 4096)},
		{name: "infinite rate", state: readplan.State{Position: readOrderPosition(101), Stream: tarStream(1)}, target: tarCostRange(1, 102, 103, 0), change: func(s *tarReadSession) { s.options.ReadTiming.BytesPerSecond = proto.Float64(math.Inf(1)) }},
		{name: "duration overflow", state: readplan.State{Position: readOrderPosition(101), Stream: tarStream(1)}, target: tarCostRange(1, 102, 103, 0), change: func(s *tarReadSession) {
			s.options.ReadTiming.BytesPerSecond = proto.Float64(math.SmallestNonzeroFloat64)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := &tarReadSession{options: TarSessionOptions{Mode: tape.RecordMode{MaximumBytes: 4096}, ReadTiming: tarReadTimingFixture()}}
			if test.change != nil {
				test.change(s)
			}
			if transition, known := s.evaluateRead(test.state, test.target); known {
				t.Fatalf("unqualified transition=%v", transition)
			}
		})
	}
}

func TestTarReadActionsChargePositioningOnce(t *testing.T) {
	// A complete seek into the other half includes positioning and containing-record bytes.
	s := &tarReadSession{options: TarSessionOptions{Mode: tape.RecordMode{MaximumBytes: 4096}, ReadTiming: tarReadTimingFixture(), ReadModel: tarReadModelFixture(t, nil)}, navigator: &tarPositionDevice{bits: 64}}
	from := readplan.State{Position: readOrderPosition(101), Stream: tarStream(1)}
	transition, known := s.evaluateRead(from, tarCostRange(1, 6000, 6001, 0))
	if !known || transition.Method != readplan.MethodSeek || transition.Cost != 11*time.Second {
		t.Fatalf("seek=%v known=%t", transition, known)
	}

	// A subsequent file does not itself imply a new seek.
	next, known := s.evaluateRead(transition.Next, tarCostRange(2, 6002, 6003, 0))
	if !known || next.Method != readplan.MethodContinue || next.Cost != 1250*time.Millisecond {
		t.Fatalf("next=%v known=%t", next, known)
	}
}

func TestTarReadTransfersPayWrapTurns(t *testing.T) {
	// Wrap 0 ends at record 200; continuing through the turn into wrap 1 pays one 3-second reversal.
	model, err := NewReadCostModel(ReadModelProfile{ID: "software-only tar turn fixture", SnapshotValid: func() bool { return true },
		BOT: map[uint32]uint64{0: 0}, ReadObjectSeconds: 1,
		Coefficients: ReadModelCoefficients{Base: 100, ApproachReversal: 3},
		Wraps: []ReadModelWrap{{Partition: 0, Wrap: 0, Direction: ReadWrapForward, Full: true, Endpoint: proto.Uint64(200)},
			{Partition: 0, Wrap: 1, Direction: ReadWrapReverse, Full: true, Endpoint: proto.Uint64(400)}}})
	if err != nil {
		t.Fatal(err)
	}
	s := &tarReadSession{options: TarSessionOptions{Mode: tape.RecordMode{MaximumBytes: 4096}, ReadTiming: tarReadTimingFixture(),
		ReadModel: model}, navigator: &tarPositionDevice{bits: 64}}
	for _, test := range []struct {
		name       string
		start, end uint64
		cost       time.Duration
	}{{"within one wrap", 190, 196, 6 * time.Second}, {"across the turn", 195, 203, 11 * time.Second}} {
		state := readplan.State{Position: readOrderPosition(test.start), Stream: tarStream(1)}
		transition, known := s.evaluateRead(state, tarCostRange(1, test.start, test.end, 0))
		if !known || transition.Method != readplan.MethodContinue || transition.Cost != test.cost {
			t.Fatalf("%s: transition=%v known=%t", test.name, transition, known)
		}
	}

	// A member ending with wrap 0's last record and its successor from host-next 200 pay the turn
	// exactly once, like the single continuous read across it.
	first, known := s.evaluateRead(readplan.State{Position: readOrderPosition(195), Stream: tarStream(1)}, tarCostRange(1, 195, 200, 0))
	if !known {
		t.Fatal("first member is unpriced")
	}
	second, known := s.evaluateRead(first.Next, tarCostRange(1, 200, 203, 0))
	if !known || second.Method != readplan.MethodContinue || first.Cost+second.Cost != 11*time.Second {
		t.Fatalf("first=%v second=%v known=%t", first, second, known)
	}
}

func TestTarLogicalReadContinuesAndCachesWithoutModel(t *testing.T) {
	// The counted position permits LOGICAL execution to read ahead without a geometry model.
	d, options, members := tarPositionFixture(t, false, 4096, []tarPositionMember{
		{name: "first", data: []byte("one")}, {name: "second", data: []byte("two")}})
	options.ReadTiming = tarReadTimingFixture()
	session, _ := newTarTestReadSession(d, options)
	readPositionMember(t, session, tarPositionRequest(members[1]), members[1].data)
	readPositionMember(t, session, tarPositionRequest(members[0]), members[0].data)
	if d.reads != 1 || len(d.locates) != 0 || d.rewinds != 0 || d.spaces != 0 || d.observations != 0 {
		t.Fatalf("reads=%d locates=%v rewind=%d space=%d observations=%d", d.reads, d.locates, d.rewinds, d.spaces, d.observations)
	}
}

func TestTarReadRuntimeChoosesContinueAndThenRealSeek(t *testing.T) {
	// Each member occupies one full record, followed by the padded trailer record.
	members := []tarPositionMember{{name: "first", data: bytes.Repeat([]byte("a"), 3584)},
		{name: "second", data: bytes.Repeat([]byte("b"), 3584)}, {name: "third", data: bytes.Repeat([]byte("c"), 3584)},
		{name: "fourth", data: bytes.Repeat([]byte("d"), 3584)}}
	d, options, members := tarPositionFixture(t, false, 4096, members)
	// The wrap midpoint at object 4 puts the fourth member in the other half from the first.
	model, err := NewReadCostModel(ReadModelProfile{ID: "software-only tar midpoint fixture", SnapshotValid: func() bool { return true },
		BOT: map[uint32]uint64{0: 0}, ReadObjectSeconds: 1,
		Wraps:        []ReadModelWrap{{Partition: 0, Wrap: 7, Band: 2, Direction: ReadWrapForward, Full: true, Endpoint: proto.Uint64(8)}},
		Coefficients: ReadModelCoefficients{Base: 0.01}})
	if err != nil {
		t.Fatal(err)
	}
	options.ReadTiming, options.ReadModel = tarReadTimingFixture(), model
	session, _ := newTarTestReadSession(d, options)
	readPositionMember(t, session, tarPositionRequest(members[0]), members[0].data)
	if d.reads != 1 || len(d.locates) != 0 {
		t.Fatalf("first reads=%d locates=%v", d.reads, d.locates)
	}
	readPositionMember(t, session, tarPositionRequest(members[3]), members[3].data)
	if d.reads != 2 || len(d.locates) != 1 || d.locates[0] != 4 {
		t.Fatalf("selected reads=%d locates=%v", d.reads, d.locates)
	}
	if session.(*tarReadSession).readOrderDisabled {
		t.Fatal("exact supported record consumption withdrew model")
	}
}

func TestTarReadInitialFactsAreCountedAndCopied(t *testing.T) {
	d, options, _ := tarPositionFixture(t, false, 4096, []tarPositionMember{{name: "first", data: []byte("x")}})
	options.ReadTiming = tarReadTimingFixture()
	options.Offset = 3 * 4096
	session, err := newTarReadSession(d, options)
	require.NoError(t, err)
	s := session.(*tarReadSession)
	if state := s.readState(); state.Stream != tarStream(1) || state.Position.LogicalObject != 4 || state.Cache != nil {
		t.Fatalf("initial=%v", state)
	}
	options.ReadTiming.BytesPerSecond = proto.Float64(1)
	if s.options.ReadTiming.GetBytesPerSecond() != 4096 {
		t.Fatal("caller mutated session timing")
	}

	// A Tape file starts at a record boundary; Tape file 0 starts at BOT.
	options.Offset = 512
	_, err = newTarReadSession(d, options)
	require.Error(t, err)
	options.Offset, options.TapeFile = 0, 0
	_, err = newTarReadSession(d, options)
	require.NoError(t, err)
}

func TestTarReadThroughFailureStopsLaneAndStillCleansUp(t *testing.T) {
	// The chosen Continue action must preserve the existing physical read failure and cleanup lifecycle.
	d, options, members := tarPositionFixture(t, false, 4096, []tarPositionMember{{name: "first", data: bytes.Repeat([]byte("a"), 8192)}})
	d.readFailure, d.readErr = 2, tape.ErrUncertain
	options.ReadTiming = tarReadTimingFixture()
	session, _ := newTarTestReadSession(d, options)
	source, _ := session.Source(tarPositionRequest(members[0]))
	reader, err := source.Content.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.Copy(io.Discard, reader); !errors.Is(err, tape.ErrUncertain) {
		t.Fatalf("read error=%v", err)
	}
	if err = reader.Close(); !errors.Is(err, tape.ErrUncertain) {
		t.Fatalf("close error=%v", err)
	}
	reads := d.reads
	if _, err = source.Content.Open(context.Background()); !errors.Is(err, ErrReadUnavailable) || d.reads != reads {
		t.Fatalf("next error=%v reads=%d/%d", err, d.reads, reads)
	}
	if err = finalizeErr(session.Finalize(context.Background(), nil)); err != nil || d.cleanup != 1 {
		t.Fatalf("finalize=%v cleanup=%d", err, d.cleanup)
	}
}

func tarReadAppendFixture(t *testing.T) (*tarPositionDevice, TarSessionOptions, []tarPositionMember, ReadRequest) {
	t.Helper()
	// Build two independently terminated archives separated by a real APPEND filemark.
	d, options, members := tarPositionFixture(t, false, 4096, []tarPositionMember{{name: "first", data: bytes.Repeat([]byte("a"), 3584)}})
	var content bytes.Buffer
	writer := tar.NewWriter(&content)
	name := "next"
	if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0640, Size: 3, Format: tar.FormatPAX}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("two")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	end := uint64(content.Len())
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	record := make([]byte, 4096)
	copy(record, content.Bytes())
	d.records = append(d.records, tarTestRecord{data: record}, tarTestRecord{mark: true})
	options.ReadTiming = tarReadTimingFixture()
	options.Navigator = nil
	_, start := d.fileStart(2)
	request := ReadRequest{Path: name, Storage: tarStorage(2, start, start+end)}
	return d, options, members, request
}

func TestTarReadAcrossAppendWithoutLocateSpacesOverTheFilemark(t *testing.T) {
	// Without LOCATE the reader spaces over the first file's end-blocks record and stops after its
	// filemark; the corrupt end blocks are never read, and byte offsets continue from BOT.
	d, options, members, next := tarReadAppendFixture(t)
	d.records[2].data[1000] = 1
	session, _ := newTarTestReadSession(d, options)
	readPositionMember(t, session, tarPositionRequest(members[0]), members[0].data)
	readPositionMember(t, session, next, []byte("two"))
	state := session.(*tarReadSession)
	require.Equal(t, []string{"READ 1", "SPACE 0 2 filemark=true eod=false residual=1", "READ 4"}, d.trace)
	if state.records.file != 2 || state.records.offset != 8192+1024 || state.readOrderDisabled {
		t.Fatalf("file=%d offset=%d disabled=%t", state.records.file, state.records.offset, state.readOrderDisabled)
	}
	if current := state.readState(); current.Stream != tarStream(2) || current.Position.LogicalObject != 5 || current.Cache.LogicalObject != 4 {
		t.Fatalf("current=%v", current)
	}
}

func TestTarReadAcrossAppendWithoutLocateStopsAtEndOfDataOrFailure(t *testing.T) {
	for _, mode := range []string{"missing filemark", "read failure"} {
		t.Run(mode, func(t *testing.T) {
			// End of data where the locator expects a filemark, or a failed READ, stops the lane.
			d, options, members, next := tarReadAppendFixture(t)
			switch mode {
			case "missing filemark":
				d.records = d.records[:3]
			case "read failure":
				d.readFailure, d.readErr = 2, tape.ErrUncertain
			}
			session, _ := newTarTestReadSession(d, options)
			readPositionMember(t, session, tarPositionRequest(members[0]), members[0].data)
			source, _ := session.Source(next)
			if reader, err := source.Content.Open(context.Background()); !errors.Is(err, ErrReadUnavailable) || reader != nil {
				t.Fatalf("open reader=%v err=%v", reader, err)
			}
			commands := tarCommands(d)
			if _, err := source.Content.Open(context.Background()); !errors.Is(err, ErrReadUnavailable) || tarCommands(d) != commands {
				t.Fatalf("next error=%v commands=%d/%d", err, tarCommands(d), commands)
			}
			if len(d.locates) != 0 || d.rewinds != 0 {
				t.Fatalf("failed positioning retried: locates=%v rewinds=%d", d.locates, d.rewinds)
			}
			if err := finalizeErr(session.Finalize(context.Background(), nil)); err != nil || d.cleanup != 1 {
				t.Fatalf("cleanup=%d err=%v", d.cleanup, err)
			}
		})
	}
}

func TestTarReadPlannedContinueAcrossAppendReadsRecordsUnparsed(t *testing.T) {
	for _, mode := range []string{"continued", "medium error"} {
		t.Run(mode, func(t *testing.T) {
			// With LOCATE quoted at ten seconds, reading two records and a filemark is the cheaper planned
			// action. It reads the end blocks without parsing them; a medium error there belongs to no
			// selected member and positions at it by LOCATE instead.
			d, options, members, next := tarReadAppendFixture(t)
			options.Navigator, options.ReadModel = d, tarReadModelFixture(t, nil)
			d.records[2].data[1000] = 1
			want := []string{"READ 1", "READ 2", "READ 3", "READ 4"}
			if mode == "medium error" {
				d.readFailure, d.readErr = 2, tarCommandError(tape.Sense{Key: 3, ASC: 0x11})
				want = []string{"READ 1", "READ 2", "LOCATE 4", "READ 4"}
			}
			session, _ := newTarTestReadSession(d, options)
			readPositionMember(t, session, tarPositionRequest(members[0]), members[0].data)
			readPositionMember(t, session, next, []byte("two"))
			require.Equal(t, want, d.trace)
			require.NoError(t, session.(*tarReadSession).failed)
			require.Equal(t, mode == "medium error", session.(*tarReadSession).readOrderDisabled)
		})
	}
}

func TestTarReadContinueChecksPhysicalHeaderAndEnd(t *testing.T) {
	for _, mode := range []string{"header", "end"} {
		t.Run(mode, func(t *testing.T) {
			// Cost selection cannot override the parsed target header or its exact closing byte offset.
			d, options, members := tarPositionFixture(t, false, 4096, []tarPositionMember{{name: "first", data: []byte("x")}})
			options.ReadTiming, options.ReadModel = tarReadTimingFixture(), tarReadModelFixture(t, nil)
			request := tarPositionRequest(members[0])
			locator := request.Storage.Metadata.GetTar()
			if mode == "header" {
				locator.OffsetBytes += 4096
				locator.EndOffsetBytes += 4096
			} else {
				locator.EndOffsetBytes += 512
			}
			request.Storage.Order = entity.TarStorageOrder(locator)
			session, _ := newTarTestReadSession(d, options)
			source, err := session.Source(request)
			if err != nil {
				t.Fatal(err)
			}
			if reader, err := source.Content.Open(context.Background()); err == nil || reader != nil {
				t.Fatalf("%s accepted reader=%v err=%v", mode, reader, err)
			}
			if session.(*tarReadSession).failed == nil || len(d.locates) != 0 {
				t.Fatalf("failure=%v locates=%v", session.(*tarReadSession).failed, d.locates)
			}
		})
	}
}

func TestTarReadActionCountsThePaddedFinalRecord(t *testing.T) {
	// The writer pads its last record, so host-next and exact member bytes match the prediction.
	d, options, members := tarPositionFixture(t, false, 4096, []tarPositionMember{{name: "first", data: bytes.Repeat([]byte("a"), 6000)}})
	options.ReadTiming = tarReadTimingFixture()
	session, _ := newTarTestReadSession(d, options)
	readPositionMember(t, session, tarPositionRequest(members[0]), members[0].data)
	state := session.(*tarReadSession)
	if d.reads != 2 || len(d.records[2].data) != 4096 || state.readState().Position.LogicalObject != 3 || state.readOrderDisabled {
		t.Fatalf("reads=%d final record=%d state=%v disabled=%t", d.reads, len(d.records[2].data), state.readState(), state.readOrderDisabled)
	}
}

func TestTarReadOrderScoresContainingRecordWithoutChangingAnchors(t *testing.T) {
	// Exact member offsets do not prevent coordinate ranking or indexed candidate construction.
	d, options, members := tarPositionFixture(t, false, 4096, []tarPositionMember{{name: "first", data: []byte("one")}, {name: "next", data: []byte("two")}})
	options.ReadModel = tarReadModelFixture(t, nil)
	session, _ := newTarTestReadSession(d, options)
	provider, _, _ := session.ReadOrder(context.Background())
	intervals, known := provider.Ranges(tarPositionRequest(members[1]))
	if !known || intervals[0].Start.OffsetBytes == 0 {
		t.Fatalf("nonzero target offset missing: %v", intervals)
	}
	before := proto.Clone(intervals[0].Start)
	if _, known := provider.(*tarReadOrderProvider).ReadIndex(intervals[0].Start); !known {
		t.Fatal("exact offset disabled index")
	}
	if !proto.Equal(before, intervals[0].Start) {
		t.Fatal("ranking mutated exact member anchor")
	}
}

func TestTarReadTimingAloneDoesNotReplaceEligibleSeekWithGapReads(t *testing.T) {
	// READ-rate evidence alone cannot prove that discarding a forward gap beats an available LOCATE.
	d, options, members := tarPositionFixture(t, false, 4096, []tarPositionMember{
		{name: "first", data: bytes.Repeat([]byte("a"), 3584)}, {name: "gap", data: bytes.Repeat([]byte("b"), 3584)},
		{name: "selected", data: bytes.Repeat([]byte("c"), 3584)}})
	options.ReadTiming = tarReadTimingFixture()
	session, _ := newTarTestReadSession(d, options)
	readPositionMember(t, session, tarPositionRequest(members[2]), members[2].data)
	if d.reads != 1 || len(d.locates) != 1 || d.locates[0] != 3 {
		t.Fatalf("reads=%d locates=%v", d.reads, d.locates)
	}
}

func TestTarReadTimingAloneDoesNotReplaceEligibleSeekAcrossAppend(t *testing.T) {
	// A missing positioning quote also cannot justify reading the prior trailer and FILEMARK.
	d, options, members, next := tarReadAppendFixture(t)
	options.Navigator = d
	session, _ := newTarTestReadSession(d, options)
	readPositionMember(t, session, tarPositionRequest(members[0]), members[0].data)
	readPositionMember(t, session, next, []byte("two"))
	if d.reads != 2 || len(d.locates) != 1 || d.locates[0] != 4 {
		t.Fatalf("reads=%d locates=%v", d.reads, d.locates)
	}
}

func TestTarReadCompleteQuotesCanSelectReadThroughGap(t *testing.T) {
	// With both complete quotes, reading a small gap is cheaper than the qualified ten-second seek.
	d, options, members := tarPositionFixture(t, false, 4096, []tarPositionMember{
		{name: "first", data: bytes.Repeat([]byte("a"), 3584)}, {name: "gap", data: bytes.Repeat([]byte("b"), 3584)},
		{name: "selected", data: bytes.Repeat([]byte("c"), 3584)}})
	options.ReadTiming, options.ReadModel = tarReadTimingFixture(), tarReadModelFixture(t, nil)
	session, _ := newTarTestReadSession(d, options)
	readPositionMember(t, session, tarPositionRequest(members[2]), members[2].data)
	if d.reads != 3 || len(d.locates) != 0 {
		t.Fatalf("reads=%d locates=%v", d.reads, d.locates)
	}
}
