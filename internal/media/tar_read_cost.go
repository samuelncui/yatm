package media

import (
	"math"
	"math/bits"
	"strconv"
	"strings"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/media/readplan"
	"google.golang.org/protobuf/proto"
)

func tarReadStreamFile(stream string) (uint64, bool) {
	if len(stream) != len("tapefile/")+16 || !strings.HasPrefix(stream, "tapefile/") {
		return 0, false
	}
	hex := stream[len("tapefile/"):]
	for _, digit := range hex {
		if !(digit >= '0' && digit <= '9' || digit >= 'a' && digit <= 'f') {
			return 0, false
		}
	}
	file, err := strconv.ParseUint(hex, 16, 64)
	return file, err == nil
}

func cloneTarReadState(state readplan.State) readplan.State {
	if state.Position != nil {
		state.Position = proto.Clone(state.Position).(*entity.TapeBytePosition)
	}
	if state.Cache != nil {
		state.Cache = proto.Clone(state.Cache).(*entity.TapeBytePosition)
	}
	return state
}

func (s *tarReadSession) readRange(locator *entity.TarMetadata) (readplan.Range, bool) {
	// Exact byte positions follow from the stored offsets; whole-record rounding belongs to action accounting.
	recordBytes := uint32(s.options.Mode.MaximumBytes)
	start, startWithin, startKnown := entity.TarObject(locator.TapeFile, locator.OffsetBytes, recordBytes)
	end, endWithin, endKnown := entity.TarObject(locator.TapeFile, locator.EndOffsetBytes, recordBytes)
	if !startKnown || !endKnown {
		return readplan.Range{}, false
	}
	interval := readplan.Range{Stream: tarStream(locator.TapeFile),
		Start: &entity.TapeBytePosition{LogicalObject: start, OffsetBytes: startWithin},
		End:   &entity.TapeBytePosition{LogicalObject: end, OffsetBytes: endWithin}}
	if !s.validReadRange(interval) {
		return readplan.Range{}, false
	}
	return interval, true
}

func (s *tarReadSession) validReadRange(interval readplan.Range) bool {
	if interval.Start == nil || interval.End == nil || interval.Start.Partition != 0 || interval.End.Partition != 0 ||
		uint64(interval.Start.OffsetBytes) >= uint64(s.options.Mode.MaximumBytes) ||
		uint64(interval.End.OffsetBytes) >= uint64(s.options.Mode.MaximumBytes) || entity.CompareTapeBytePosition(interval.Start, interval.End) >= 0 {
		return false
	}
	if _, ok := tarReadStreamFile(interval.Stream); !ok {
		return false
	}
	width := uint32(64)
	if s.navigator != nil {
		width = s.navigator.AddressBits()
	}
	_, known := tarReadRecordEnd(interval.End, width)
	return known && (width != 32 || interval.Start.LogicalObject <= math.MaxUint32)
}

func (s *tarReadSession) evaluateRead(state readplan.State, interval readplan.Range) (readplan.Transition, bool) {
	// An actual cached containing record is usable without any measured timing or position model.
	if s.readOrderDisabled || !s.validReadRange(interval) {
		return readplan.Transition{}, false
	}
	if s.options.ReadModel.Valid() && !s.modelCoversReadRange(interval) {
		return readplan.Transition{}, false
	}
	end, _ := tarReadRecordEnd(interval.End, 64)
	start := interval.Start.LogicalObject
	var selected readplan.Transition
	var selectedRecords uint64
	known := false
	offer := func(method readplan.Method, records, marks uint64, setup time.Duration) bool {
		cost, ok := s.readTransferCost(end, records, marks)
		if !ok {
			return false
		}
		transition := readplan.Transition{Cost: cost + setup, Method: method}
		if !known || transition.Cost < selected.Cost || transition.Cost == selected.Cost && method < selected.Method {
			selected, selectedRecords, known = transition, records, true
		}
		return true
	}
	if state.Stream == interval.Stream && state.Cache != nil && state.Cache.Partition == 0 &&
		state.Cache.OffsetBytes == 0 && state.Cache.LogicalObject == start {
		if end-start == 1 {
			offer(readplan.MethodCache, 0, 0, 0)
		} else if state.Position != nil && state.Position.Partition == 0 && state.Position.OffsetBytes == 0 &&
			start != math.MaxUint64 && state.Position.LogicalObject == start+1 {
			offer(readplan.MethodCache, end-state.Position.LogicalObject, 0, 0)
		}
	}

	// Only a real LOCATE pays positioning time.
	seekKnown := false
	if s.navigator != nil && s.options.ReadModel.Valid() && state.Position != nil {
		target := &entity.TapeBytePosition{LogicalObject: start}
		if setup, ok := s.options.ReadModel.AccessCost(state.Position, target); ok {
			seekKnown = offer(readplan.MethodSeek, end-start, 0, setup)
		}
	}

	// Missing positioning cost cannot justify an avoidable gap READ: without a known LOCATE quote only
	// a zero gap continues, and the reader spaces over a gap inside the Tape file instead of reading it.
	if state.Position != nil && state.Position.Partition == 0 && state.Position.OffsetBytes == 0 && state.Position.LogicalObject <= start {
		from, fromKnown := tarReadStreamFile(state.Stream)
		to, _ := tarReadStreamFile(interval.Stream)
		if fromKnown && to >= from {
			marks := to - from
			if marks <= start-state.Position.LogicalObject &&
				(seekKnown || marks == 0 && start == state.Position.LogicalObject) {
				offer(readplan.MethodContinue, end-state.Position.LogicalObject-marks, marks, 0)
			}
		}
	}

	// Allocate only the chosen successor; competing actions use immutable incoming values while pricing.
	if known {
		if selectedRecords == 0 {
			selected.Next = cloneTarReadState(state)
		} else {
			selected.Next = readplan.State{Position: &entity.TapeBytePosition{LogicalObject: end}, Stream: interval.Stream,
				Cache: &entity.TapeBytePosition{LogicalObject: end - 1}}
		}
	}
	return selected, known
}

func (s *tarReadSession) modelCoversReadRange(interval readplan.Range) bool {
	// EOD is a usable host-next cursor, but never a containing record of a member.
	model := s.options.ReadModel
	if !model.Valid() || !s.validReadRange(interval) {
		return false
	}
	end, _ := tarReadRecordEnd(interval.End, 64)
	return model.covers(interval.Start.Partition, interval.Start.LogicalObject, end)
}

// readTransferCost prices a transfer of records data records and marks filemarks that ends with the
// record before end.
func (s *tarReadSession) readTransferCost(end, records, marks uint64) (time.Duration, bool) {
	// Pure host-buffer work has no native latency or empirical timing prerequisite.
	if records == 0 && marks == 0 {
		return 0, true
	}
	// A nonempty transfer needs the measured rate.
	timing := s.options.ReadTiming
	if timing == nil || timing.BytesPerSecond == nil {
		return 0, false
	}
	rate := *timing.BytesPerSecond
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return 0, false
	}

	// A position map prices the records with each wrap turn up to host-next end; without one the
	// records alone take their bytes at the read rate.
	estimate := 0.0
	if model := s.options.ReadModel; model.Valid() {
		seconds, known := model.ReadingSeconds(&entity.TapeBytePosition{LogicalObject: end - records - marks},
			&entity.TapeBytePosition{LogicalObject: end}, records)
		if !known {
			return 0, false
		}
		estimate = seconds
	} else {
		high, bytes := bits.Mul64(records, uint64(s.options.Mode.MaximumBytes))
		if high != 0 {
			return 0, false
		}
		estimate = float64(bytes) / rate
	}

	// Each crossed filemark adds its fixed overhead.
	if marks != 0 {
		if timing.FilemarkOverheadSeconds == nil || *timing.FilemarkOverheadSeconds < 0 ||
			math.IsNaN(*timing.FilemarkOverheadSeconds) || math.IsInf(*timing.FilemarkOverheadSeconds, 0) {
			return 0, false
		}
		estimate += float64(marks) * *timing.FilemarkOverheadSeconds
	}
	return readSeconds(estimate)
}

func (s *tarReadSession) readState() readplan.State {
	// Host-next and retained bytes remain distinct facts owned by the settled record reader, whose
	// counted position establishes the physical file identity.
	r := s.records
	state := readplan.State{Stream: tarStream(r.file)}
	if object, known := r.nextObject(); known {
		state.Position = &entity.TapeBytePosition{LogicalObject: object}
	}
	if r.retained && !r.boundary.Filemark && !r.boundary.EOD {
		if object, _, known := entity.TarObject(r.file, r.recordStart(), uint32(len(r.buffer))); known {
			state.Cache = &entity.TapeBytePosition{LogicalObject: object}
		}
	}
	return state
}

func sameTarReadState(left, right readplan.State) bool {
	return left.Stream == right.Stream && proto.Equal(left.Position, right.Position) && proto.Equal(left.Cache, right.Cache)
}
