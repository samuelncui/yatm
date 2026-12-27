package tape

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
)

func capacityPage(values ...uint32) []byte {
	data := make([]byte, 4+8*len(values))
	data[0] = 0x0c
	binary.BigEndian.PutUint16(data[2:4], uint16(len(data)-4))
	for i, value := range values {
		offset := 4 + i*8
		binary.BigEndian.PutUint16(data[offset:offset+2], uint16(i+4))
		data[offset+2], data[offset+3] = 0x60, 4
		binary.BigEndian.PutUint32(data[offset+4:offset+8], value)
	}
	return data
}

func TestCapacityUsesRecordedEODDecimalMBAndPreservesUnknown(t *testing.T) {
	for _, tc := range []struct {
		name     string
		values   []uint32
		complete bool
		known    bool
		bytes    uint64
	}{
		{"recorded EOD not head or reserve", []uint32{100, 200, 1000, 199, 50}, true, true, 100_000_000},
		{"beyond EW", []uint32{201, 200}, true, true, 0},
		{"zero distance", []uint32{0, 0}, true, true, 0},
		{"unknown EOD", []uint32{math.MaxUint32, 200}, true, false, 0},
		{"unknown EW", []uint32{100, math.MaxUint32}, true, false, 0},
		{"missing field", []uint32{100}, false, false, 0},
		{"missing both", nil, false, false, 0},
		{"wide multiplication", []uint32{0, math.MaxUint32 - 1}, true, true, uint64(math.MaxUint32-1) * 1_000_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Optional unknown fields never become zero, a head-distance sample or a lower bound.
			remaining, _, complete, err := decodeCapacity(capacityPage(tc.values...))
			if err != nil || complete != tc.complete || (remaining != nil) != tc.known || remaining != nil && *remaining != tc.bytes {
				t.Fatalf("remaining=%v complete=%t err=%v", remaining, complete, err)
			}
		})
	}
}

func TestCapacityRefusesMalformedOrInapplicableLayouts(t *testing.T) {
	for _, change := range []func([]byte) []byte{
		func(data []byte) []byte { return data[:3] },
		func(data []byte) []byte { data[0] = 0x31; return data },
		func(data []byte) []byte { data[0] |= 0x40; return data },
		func(data []byte) []byte { data[1] = 1; return data },
		func(data []byte) []byte { return data[:len(data)-1] },
		func(data []byte) []byte { data[7] = 8; return data },
		func(data []byte) []byte { data[6] = 1; return data },
		func(data []byte) []byte { data[13] = 4; return data },
	} {
		// Page/subpage, envelopes, exact field length/format and uniqueness are checked before arithmetic.
		if _, _, _, err := decodeCapacity(change(capacityPage(100, 200))); !errors.Is(err, ErrMalformed) {
			t.Fatalf("inapplicable capacity layout accepted: %v", err)
		}
	}
}

func TestCapacityAcceptsStandardBinaryAndDocumentedCounterFields(t *testing.T) {
	for _, format := range []byte{0, 3} {
		// SSC binary-list and documented HP counter envelopes carry the same four-byte native fields.
		data := capacityPage(100, 200)
		data[6], data[14] = 0x60|format, 0x60|format
		remaining, _, complete, err := decodeCapacity(data)
		if err != nil || !complete || remaining == nil || *remaining != 100_000_000 {
			t.Fatalf("format=%d remaining=%v complete=%t err=%v", format, remaining, complete, err)
		}
	}
}

func TestCapacityInspectionUsesExactPositionWhenModePartitionAbsent(t *testing.T) {
	for _, known := range []bool{false, true} {
		// The current-partition page carries no partition ID; the preceding passive exact observation owns it.
		queries := 0
		transport := newSerializedTransport(func(command Command) (Response, error) {
			response, err := inspectionFixture(command)
			if command.CDB[0] == 0x5a {
				binary.BigEndian.PutUint16(command.Data[:2], 38) // Omit page10 from the current-mode envelope.
			}
			if command.CDB[0] == 0x34 {
				binary.BigEndian.PutUint32(command.Data[4:8], 17)
				if !known {
					command.Data[0] |= 4
				}
			}
			if command.CDB[0] == 0x4d {
				queries++
			}
			return response, err
		}, func() error { return nil })
		defer transport.Close()
		report, err := inspectTransport(context.Background(), Identity{}, transport)
		if err != nil {
			t.Fatal(err)
		}
		limits := feature(report, entity.DeviceFeatureKind_DEVICE_FEATURE_KIND_CAPACITY_TO_WARNING).GetCapacity()
		if known && (queries != 1 || limits.GetPartition() != 17) || !known && (queries != 0 || limits != nil) {
			t.Fatalf("known=%t queries=%d capacity=%v", known, queries, limits)
		}
	}
}

func TestOptionalCapacityRejectsMutationAndClosedOrCanceledAdmission(t *testing.T) {
	// Optional priority applies only to the bounded passive form, never a data/control command.
	calls := 0
	transport := capacityTestTransport(func(Command) (Response, error) { calls++; return Response{Completed: true}, nil },
		func() (*serializedTransport, error) {
			t.Fatal("rejected command attached the query lane")
			return nil, nil
		}, func() error { return nil })
	command := capacityCommand()
	for _, change := range []struct {
		index int
		value byte
	}{{0, 0x4c}, {1, 1}, {2, 0x0c}, {2, 0x71}, {3, 1}, {5, 1}, {9, 1}} {
		altered := command
		altered.CDB = append([]byte(nil), command.CDB...)
		altered.CDB[change.index] = change.value
		if _, err := transport.ExecuteCapacity(context.Background(), altered); err == nil || calls != 0 {
			t.Fatalf("unsafe optional command=%x err=%v", altered.CDB, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := transport.ExecuteCapacity(ctx, command); !errors.Is(err, context.Canceled) || calls != 0 {
		t.Fatalf("canceled err=%v", err)
	}
	if err := transport.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := transport.ExecuteCapacity(context.Background(), command); !errors.Is(err, io.ErrClosedPipe) || calls != 0 {
		t.Fatalf("closed err=%v", err)
	}
}

func TestCapacityInspectionUncertaintyRemainsAttemptWide(t *testing.T) {
	// Optional semantic absence is local, but an actual unknown command/reset cannot continue preparation.
	closes := 0
	transport := newSerializedTransport(func(command Command) (Response, error) {
		if command.CDB[0] == 0x4d {
			return Response{Completed: true, HostStatus: 8}, nil // Linux DID_RESET.
		}
		return inspectionFixture(command)
	}, func() error { closes++; return nil })
	device, err := NewDevice(context.Background(), Identity{}, transport)
	if device != nil || !errors.Is(err, ErrUncertain) || closes != 1 {
		t.Fatalf("device=%v err=%v closes=%d", device, err, closes)
	}
}

func TestCapacityUnknownPhysicalOutcomePoisonsFollowingCommands(t *testing.T) {
	// A sample error cannot erase native uncertainty or authorize another command/cleanup release.
	calls := 0
	execute := func(Command) (Response, error) { calls++; return Response{Completed: true, HostStatus: 8}, nil }
	transport := capacityTestTransport(func(Command) (Response, error) { return Response{Completed: true}, nil },
		func() (*serializedTransport, error) {
			return newSerializedTransport(execute, func() error { return nil }), nil
		}, func() error { return nil })
	capacity := &Capacity{transport: transport}
	if _, err := capacity.Observe(context.Background()); !errors.Is(err, ErrUncertain) {
		t.Fatalf("err=%v", err)
	}
	if _, err := capacity.Observe(context.Background()); !errors.Is(err, ErrUncertain) || calls != 1 {
		t.Fatalf("later err=%v calls=%d", err, calls)
	}
	if err := transport.Close(); !errors.Is(err, ErrUncertain) {
		t.Fatalf("cleanup dropped uncertainty: %v", err)
	}
}

func TestCapacityInspectionFailuresRemainFeatureLocal(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		// Unknown optional capacity cannot revoke the independently observed baseline operation facts.
		transport := newSerializedTransport(func(command Command) (Response, error) {
			if command.CDB[0] == 0x4d {
				if malformed {
					return Response{Completed: true, Residual: int32(len(command.Data) - 1)}, nil
				}
				return Response{Completed: true, Status: 2, Sense: fixedSense(0x70, 5, 0x20, 0, false, 0, 0)}, nil
			}
			return inspectionFixture(command)
		}, func() error { return nil })
		defer transport.Close()
		report, err := inspectTransport(context.Background(), Identity{}, transport)
		if err != nil || report.Reason != 0 {
			t.Fatalf("optional capacity invalidated baseline: %v %v", report, err)
		}
		f := feature(report, entity.DeviceFeatureKind_DEVICE_FEATURE_KIND_CAPACITY_TO_WARNING)
		if f.Reason == 0 || f.GetCapacity() != nil || f.Evidence != entity.DeviceFeatureEvidence_DEVICE_FEATURE_EVIDENCE_UNSPECIFIED {
			t.Fatalf("failed fresh sample invented evidence: %v", f)
		}
	}
}

func TestCapacityInspectionReadinessLossOverridesEarlierReadyObservation(t *testing.T) {
	for _, noMedium := range []bool{false, true} {
		// A clean capacity rejection can reveal actual medium loss/not-ready after TUR initially succeeded.
		transport := newSerializedTransport(func(command Command) (Response, error) {
			if command.CDB[0] == 0x4d {
				asc := byte(4)
				if noMedium {
					asc = 0x3a
				}
				return Response{Completed: true, Status: 2, Sense: fixedSense(0x70, 2, asc, 0, false, 0, 0)}, nil
			}
			return inspectionFixture(command)
		}, func() error { return nil })
		defer transport.Close()
		report, err := inspectTransport(context.Background(), Identity{}, transport)
		want := entity.DeviceReason_DEVICE_REASON_NOT_READY
		if noMedium {
			want = entity.DeviceReason_DEVICE_REASON_NO_MEDIUM
		}
		if err != nil || report.Reason != want || report.GetTape().GetMediumPresent() == noMedium {
			t.Fatalf("readiness loss no-medium=%t report=%v err=%v", noMedium, report, err)
		}
		for _, kind := range []entity.DeviceFeatureKind{entity.DeviceFeatureKind_DEVICE_FEATURE_KIND_SEQUENTIAL_READ, entity.DeviceFeatureKind_DEVICE_FEATURE_KIND_SEQUENTIAL_WRITE} {
			f := feature(report, kind)
			if f.Availability != entity.DeviceFeatureAvailability_DEVICE_FEATURE_AVAILABILITY_UNAVAILABLE || f.Reason != want {
				t.Fatalf("baseline remained available after readiness loss: %v", f)
			}
		}
	}
}

func TestCapacityCounterSupportDoesNotDisappearWithUnknownValue(t *testing.T) {
	for _, complete := range []bool{false, true} {
		// Observed standardized counters remain supported when their present value is a valid unknown sentinel.
		device := &Device{report: newReport(Identity{})}
		sample := &CapacitySample{Partition: 7, IssuedAt: time.Now(), CompletedAt: time.Now(), Quality: CapacityUnknown}
		support, quality := entity.DeviceFeatureSupport_DEVICE_FEATURE_SUPPORT_PARTIAL, entity.TapeCapacityQuality_TAPE_CAPACITY_QUALITY_UNSPECIFIED
		if complete {
			sample.Quality = CapacityEstimate
			support, quality = entity.DeviceFeatureSupport_DEVICE_FEATURE_SUPPORT_SUPPORTED, entity.TapeCapacityQuality_TAPE_CAPACITY_QUALITY_ESTIMATE
		}
		device.reportCapacity(sample, true, nil)
		f := feature(device.Report(), entity.DeviceFeatureKind_DEVICE_FEATURE_KIND_CAPACITY_TO_WARNING)
		if f.Support != support || f.Availability != entity.DeviceFeatureAvailability_DEVICE_FEATURE_AVAILABILITY_UNKNOWN ||
			f.GetCapacity().RemainingBytes != nil || f.GetCapacity().Quality != quality || f.GetCapacity().GetPartition() != 7 {
			t.Fatalf("known counter support confused with unknown value: %v", f)
		}

		// A failed fresh query clears this observation; no stale field or evidence becomes a new sample.
		device.reportCapacity(nil, true, ErrMalformed)
		f = feature(device.Report(), entity.DeviceFeatureKind_DEVICE_FEATURE_KIND_CAPACITY_TO_WARNING)
		if f.GetCapacity() != nil || f.Evidence != entity.DeviceFeatureEvidence_DEVICE_FEATURE_EVIDENCE_UNSPECIFIED {
			t.Fatalf("failed query retained fresh evidence: %v", f)
		}
	}
}

func TestCapacityPreparationKeepsEstimateQualificationUnknown(t *testing.T) {
	// A configured single partition permits one estimate without enabling continuous polling.
	d := fixtureDevice(t, newDeviceFixture())
	if _, err := d.Configure(context.Background(), entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, 512), Read); err != nil {
		t.Fatal(err)
	}
	capacity, err := d.Capacity(context.Background())
	if err != nil || capacity == nil || capacity.Initial == nil {
		t.Fatalf("capacity=%v err=%v", capacity, err)
	}
	sample := capacity.Initial
	if sample.Partition != 0 || sample.Quality != CapacityEstimate || sample.RemainingBytes == nil || *sample.RemainingBytes != 100_000_000 ||
		sample.IssuedAt.IsZero() || sample.CompletedAt.Before(sample.IssuedAt) {
		t.Fatalf("estimate=%+v", sample)
	}
	if err := d.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
}
