package media

import (
	"context"
	"io"
	"math"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/media/readplan"
	"google.golang.org/protobuf/proto"
)

func tarReadModelFixture(t *testing.T, valid func() bool) *ReadCostModel {
	t.Helper()
	if valid == nil {
		valid = func() bool { return true }
	}
	model, err := NewReadCostModel(ReadModelProfile{ID: "software-only tar fixture", SnapshotValid: valid,
		BOT:          map[uint32]uint64{0: 0},
		Wraps:        []ReadModelWrap{{Partition: 0, Wrap: 7, Band: 2, Direction: ReadWrapForward, Full: true, Endpoint: proto.Uint64(10000)}},
		Coefficients: ReadModelCoefficients{Base: 10}, ReadObjectSeconds: 1})
	if err != nil {
		t.Fatal(err)
	}
	return model
}

func tarReadTimingFixture() *entity.TapeReadTiming {
	return &entity.TapeReadTiming{BytesPerSecond: proto.Float64(4096),
		FilemarkOverheadSeconds: proto.Float64(0.25)}
}

func TestTarReadFinishWithdrawsWithSessionState(t *testing.T) {
	for _, state := range []string{"failed", "active", "finalized", "consumption-deviation", "invalidated-map"} {
		t.Run(state, func(t *testing.T) {
			d, options, _ := tarPositionFixture(t, false, 4096, []tarPositionMember{{name: "file", data: []byte("x")}})
			valid := true
			options.ReadModel = tarReadModelFixture(t, func() bool { return valid })
			options.ReadCompletion = &ReadCompletion{FullSpanSeconds: 10}
			options.Release = func(context.Context) error { t.Fatal("cost evaluation performed physical release"); return nil }
			session, err := newTarTestReadSession(d, options)
			if err != nil {
				t.Fatal(err)
			}
			s := session.(*tarReadSession)
			provider := &tarReadOrderProvider{session: s}
			from := readplan.State{Position: &entity.TapeBytePosition{LogicalObject: 100}}
			if _, known := provider.Finish(from); !known {
				t.Fatal("ready Session has no completion estimate")
			}
			switch state {
			case "failed":
				s.failed = io.ErrUnexpectedEOF
			case "active":
				s.active = true
			case "finalized":
				s.finalized = true
			case "consumption-deviation":
				s.readOrderDisabled = true
			case "invalidated-map":
				valid = false
			}
			if _, known := provider.Finish(from); known {
				t.Fatal("unavailable Session still quoted completion")
			}
			if d.observations != 0 {
				t.Fatal("completion estimate queried the device")
			}
		})
	}
}

func TestTarReadOrderFallbackDoesNotObservePosition(t *testing.T) {
	// Missing positioning evidence preserves the baseline without an optional cursor query.
	d, options, _ := tarPositionFixture(t, false, 4096, []tarPositionMember{{name: "first", data: []byte("x")}})
	d.positionErr = tape.ErrUncertain
	options.ReadOrderReason = "positioning remains unqualified"
	session, err := newTarTestReadSession(d, options)
	if err != nil {
		t.Fatal(err)
	}
	provider, reason, err := session.ReadOrder(context.Background())
	if err != nil || provider != nil || reason == "" || d.observations != 0 {
		t.Fatalf("fallback=%v reason=%q err=%v observations=%d", provider, reason, err, d.observations)
	}
}

func TestTarReadOrderTracksComputedRangesAndSharedRecord(t *testing.T) {
	// One actual record can satisfy a later or earlier member with no motion or measured timing.
	d, options, members := tarPositionFixture(t, false, 4096, []tarPositionMember{
		{name: "first", data: []byte("one")}, {name: "second", data: []byte("two")}})
	options.ReadModel = tarReadModelFixture(t, nil)
	session, _ := newTarTestReadSession(d, options)
	provider, _, _ := session.ReadOrder(context.Background())
	first := tarPositionRequest(members[0])
	ranges, ok := provider.Ranges(first)
	if !ok || len(ranges) != 1 || !proto.Equal(ranges[0].Start, &entity.TapeBytePosition{LogicalObject: 1}) ||
		!proto.Equal(ranges[0].End, &entity.TapeBytePosition{LogicalObject: 1, OffsetBytes: uint32(members[0].end)}) || ranges[0].Stream != tarStream(1) {
		t.Fatalf("exact range=%v known=%t", ranges, ok)
	}
	readPositionMember(t, session, first, members[0].data)

	// Current reports the host-next object separately from the retained containing record.
	current, known, err := provider.Current(context.Background())
	if err != nil || !known || current.Position.LogicalObject != 2 || current.Cache.LogicalObject != 1 ||
		current.Stream != tarStream(1) || d.observations != 0 {
		t.Fatalf("current=%v known=%t err=%v", current, known, err)
	}
	intervals, _ := provider.Ranges(tarPositionRequest(members[1]))
	transition, known := provider.Evaluate(current, intervals[0])
	if !known || transition.Method != readplan.MethodCache || transition.Cost != (0) || !sameTarReadState(current, transition.Next) {
		t.Fatalf("cached transition=%v known=%t", transition, known)
	}
	reads, locates := d.reads, len(d.locates)
	readPositionMember(t, session, tarPositionRequest(members[1]), members[1].data)
	readPositionMember(t, session, first, members[0].data)
	if d.reads != reads || len(d.locates) != locates {
		t.Fatalf("shared record reread: reads=%d/%d locates=%d/%d", d.reads, reads, len(d.locates), locates)
	}
}

func TestTarReadOrderCurrentIsTheCountedPosition(t *testing.T) {
	// The prepared Session knows Tape file 1's first object without a cursor query.
	d, options, _ := tarPositionFixture(t, false, 4096, []tarPositionMember{{name: "first", data: []byte("x")}})
	d.positionErr = tape.ErrUncertain
	options.ReadModel = tarReadModelFixture(t, nil)
	session, _ := newTarTestReadSession(d, options)
	provider, _, _ := session.ReadOrder(context.Background())
	state, known, err := provider.Current(context.Background())
	if err != nil || !known || state.Position.LogicalObject != 1 || state.Stream != tarStream(1) || state.Cache != nil || d.observations != 0 {
		t.Fatalf("state=%v known=%t err=%v observations=%d", state, known, err, d.observations)
	}
}

func TestTarReadOrderRangesComeFromOffsetsAndAddressWidth(t *testing.T) {
	// Planning uses the exact end that the offset and stored size name: a record boundary is the next object.
	d, options, members := tarPositionFixture(t, false, 512, []tarPositionMember{{name: "first", data: []byte("x"), raw: true}})
	options.ReadModel = tarReadModelFixture(t, nil)
	session, _ := newTarTestReadSession(d, options)
	provider, _, _ := session.ReadOrder(context.Background())
	request := tarPositionRequest(members[0])
	intervals, ok := provider.Ranges(request)
	if !ok || !proto.Equal(intervals[0].End, &entity.TapeBytePosition{LogicalObject: 5, OffsetBytes: 17}) {
		t.Fatalf("range=%v", intervals)
	}
	*request.StoredSize = 2048
	intervals, ok = provider.Ranges(request)
	if !ok || !proto.Equal(intervals[0].End, &entity.TapeBytePosition{LogicalObject: 5}) {
		t.Fatalf("range=%v", intervals)
	}

	// An object beyond a 32-bit navigator's LOCATE range cannot enter optimized planning.
	d.bits = 32
	request.Storage = tarStorage(1, math.MaxUint32*512)
	if _, ok := provider.Ranges(request); ok {
		t.Fatal("32-bit range address overflow accepted")
	}
}

func TestTarReadOrderRejectsAnInvalidatedModelBeforeObserving(t *testing.T) {
	// Snapshot invalidation affects provider admission before any cursor query.
	d, options, _ := tarPositionFixture(t, false, 4096, []tarPositionMember{{name: "first", data: []byte("x")}})
	valid := true
	options.ReadModel = tarReadModelFixture(t, func() bool { return valid })
	session, _ := newTarTestReadSession(d, options)
	valid = false
	provider, reason, err := session.ReadOrder(context.Background())
	if err != nil || provider != nil || reason == "" || d.observations != 0 {
		t.Fatalf("provider=%v reason=%q err=%v", provider, reason, err)
	}
}

func TestTarReadOrderWithdrawsAfterSafeConsumptionDeviation(t *testing.T) {
	for _, mode := range []string{"different host-next"} {
		t.Run(mode, func(t *testing.T) {
			// Keep actual member bytes intact while withdrawing only the optional consumption model.
			d, options, members := tarPositionFixture(t, false, 4096, []tarPositionMember{
				{name: "first", data: []byte("one")}, {name: "second", data: []byte("two")}})
			options.ReadModel = tarReadModelFixture(t, nil)
			session, _ := newTarTestReadSession(d, options)
			provider, _, _ := session.ReadOrder(context.Background())
			source, _ := session.Source(tarPositionRequest(members[0]))
			reader, err := source.Content.Open(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, reader); err != nil {
				t.Fatal(err)
			}
			state := session.(*tarReadSession)
			state.records.next += 4096
			if err := reader.Close(); err != nil {
				t.Fatal(err)
			}

			// Withdrawal keeps the existing verified-byte reading path available.
			next := tarPositionRequest(members[1])
			if _, known := provider.Ranges(next); known {
				t.Fatal("withdrawn ranges remain available")
			}
			if current, known, err := provider.Current(context.Background()); known || current.Position != nil || err != nil {
				t.Fatalf("current=%v known=%t err=%v", current, known, err)
			}
			if _, known := usableReadScore(provider, readOrderPosition(102), readOrderPosition(200)); known {
				t.Fatal("withdrawn score remains available")
			}
			readPositionMember(t, session, next, members[1].data)
			if !state.readOrderDisabled || state.failed != nil {
				t.Fatalf("disabled=%t failed=%v", state.readOrderDisabled, state.failed)
			}
		})
	}
}
