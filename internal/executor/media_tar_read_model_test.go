package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"sync"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/media/readplan"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func tarReadParametersFixture() (*entity.TapeReadParameters, *entity.InspectDeviceResponse, *entity.TarFormat) {
	return &entity.TapeReadParameters{AppliesTo: &entity.TapeReadApplicability{
			DriveSerial: proto.String("SN1"), DensityCode: proto.Uint32(0),
		}, Reading: &entity.TapeReadTiming{BytesPerSecond: proto.Float64(90_000_000)},
			Completion: &entity.TapeReadCompletion{FullSpanSeconds: proto.Float64(10), FixedSeconds: proto.Float64(0)}},
		&entity.InspectDeviceResponse{SerialNumber: proto.String("SN1"), Firmware: proto.String("0001"),
			Report: &entity.InspectDeviceResponse_Tape{Tape: &entity.TapeDeviceReport{DensityCode: proto.Uint32(0)}}},
		entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 262144)
}

func tarNormalizedParameters() *entity.TapeReadParameters {
	parameters, _, _ := tarReadParametersFixture()
	parameters.Geometry = &entity.TapeReadGeometry{NominalWraps: proto.Uint32(8)}
	parameters.Positioning = &entity.TapeReadPositioning{BaseSeconds: proto.Float64(0),
		ApproachReversalSeconds: proto.Float64(0), SeekSecondsPerWrap: proto.Float64(10)}
	parameters.Reading = &entity.TapeReadTiming{BytesPerSecond: proto.Float64(1e9), FilemarkOverheadSeconds: proto.Float64(0)}
	return parameters
}

func TestTarFactoryLinearModelReachesSharedActionsAndWholeSequence(t *testing.T) {
	for _, test := range []struct {
		order entity.TapeReadOrder
		cm    bool
	}{
		{entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL, false}, {entity.TapeReadOrder_TAPE_READ_ORDER_AUTO, false},
		{entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL, true}, {entity.TapeReadOrder_TAPE_READ_ORDER_AUTO, true},
	} {
		source := "REOWP"
		if test.cm {
			source = "CM"
		}
		t.Run(source+"/"+test.order.String(), func(t *testing.T) {
			// Write actual members before opening a fresh read session with either directory source.
			order := test.order
			ctx := context.Background()
			exe, backend, fixture, _ := tarFactoryFixture(t)
			write, err := newTarFixtureWriteSession(openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)))
			require.NoError(t, err)
			contents := make([][]byte, 4)
			for index := range contents {
				contents[index] = make([]byte, 8192)
				for offset := range contents[index] {
					contents[index][offset] = byte(index + 1)
				}
				tarWriteFixtureMember(t, write, []string{"a", "b", "c", "d"}[index], contents[index])
			}
			result, err := write.Finalize(ctx, nil)
			require.NoError(t, err)
			var members []*tarFixtureFile
			require.NoError(t, tarFixtureInventory(write, result, ctx, func(member *tarFixtureFile) error { members = append(members, member); return nil }))
			require.Len(t, members, 4)
			stored, err := exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile})
			require.NoError(t, err)
			parameters := tarNormalizedParameters()
			require.NotEmpty(t, stored.Profile.GetTape().EncryptionKey)
			parameters.Positioning.BaseSeconds = proto.Float64(.001)
			parameters.Positioning.SeekSecondsPerWrap = proto.Float64(0)
			parameters.Reading.BytesPerSecond = proto.Float64(1e6) // The known gap costs more than the synthetic millisecond seek.
			settings := &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{Device: "/dev/nst0",
				Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{ReadOrder: order, ReadParameters: []*entity.TapeReadParameters{parameters}}},
			}}}
			_, err = exe.settings.Device.Save(ctx, settings)
			require.NoError(t, err)
			admitted, err := exe.withDeviceSettings(ctx)
			require.NoError(t, err)
			settings.Devices[0].GetTape().ReadParameters = nil
			_, err = exe.settings.Device.Save(ctx, settings)
			require.NoError(t, err)
			deviceProvider := &tapetest.MapDrive{ReportingDrive: &tapetest.ReportingDrive{Drive: fixture}, Endpoints: []tape.WrapEndpoint{
				{Object: 5}, {Wrap: 1, Object: 9}, {Wrap: 2, Object: uint64(len(fixture.Records))},
			}}
			if test.cm {
				deviceProvider.CM, err = os.ReadFile("../device/tape/testdata/cm/single-partition-v4.bin")
				require.NoError(t, err)
			}
			exe.tapes.UseProvider(deviceProvider)

			// The prepared model and execution index consume the same complete member intervals.
			read, err := openRead(admitted, backend, tarEncryptedReadTarget(stored))
			require.NoError(t, err)
			finalize := sync.OnceValue(func() error { return finalizeErr(read.Finalize(ctx, nil)) })
			t.Cleanup(func() { require.NoError(t, finalize()) })
			provider, reason, err := read.ReadOrder(ctx)
			require.NoError(t, err)
			ids := []int64{4, 2, 1, 3}
			if order == entity.TapeReadOrder_TAPE_READ_ORDER_AUTO {
				require.NotNil(t, provider, reason)
				input := iter.Seq2[readplan.Span, error](func(yield func(readplan.Span, error) bool) {
					for index, member := range members {
						ranges, known := provider.Ranges(mediapkg.ReadRequest{Path: member.Path, Storage: member.Storage, StoredSize: member.StoredSize})
						require.True(t, known)
						if !yield(readplan.Span{ID: int64(index + 1), Ranges: ranges}, nil) {
							return
						}
					}
				})
				sequence, err := readplan.Plan(ctx, t.TempDir(), provider, input)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, sequence.Close()) })
				ids = nil
				for {
					page, err := sequence.Next(ctx, 1)
					require.NoError(t, err)
					if len(page) == 0 {
						break
					}
					ids = append(ids, page...)
				}
				require.ElementsMatch(t, []int64{1, 2, 3, 4}, ids)
			} else {
				require.Nil(t, provider)
			}
			// Read the committed order and check bytes; directory queries must not scale with member count.
			before := fixture.Reads
			for index, id := range ids {
				member := members[id-1]
				source, err := read.Source(mediapkg.ReadRequest{Path: member.Path, Storage: member.Storage, StoredSize: member.StoredSize})
				require.NoError(t, err)
				file, err := source.Content.Open(ctx)
				require.NoError(t, err)
				data, err := io.ReadAll(file)
				require.NoError(t, err)
				require.NoError(t, file.Close())
				require.Equal(t, contents[id-1], data)
				if order == entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL && index == 0 {
					require.Len(t, fixture.LocateCommands, 1, "LOGICAL also uses complete seek pricing rather than reading the gap")
					locator := member.Storage.Metadata.GetTar()
					object, _, _ := entity.TarObject(locator.TapeFile, locator.OffsetBytes, 4096)
					require.Less(t, fixture.Reads-before, int(object), "only target records are read")
				}
			}
			require.NoError(t, finalize())
			if provider != nil {
				_, known := provider.Evaluate(readplan.State{Position: &entity.TapeBytePosition{}}, readplan.Range{Start: &entity.TapeBytePosition{}, End: &entity.TapeBytePosition{LogicalObject: 1}})
				require.False(t, known)
			}
			require.Equal(t, fixture.Opens, fixture.Closes)
			if test.cm {
				require.Equal(t, 3, deviceProvider.CMCalls)
				require.Contains(t, exe.lastPreparedRead("/dev/nst0").PositionSource, "LTO-CM")
			}
		})
	}
}

func TestTarReadParametersFreezeBeforeDevicePreparation(t *testing.T) {
	// Freeze nested measurements through the actual StartJob admission, before any device wait.
	ctx := context.Background()
	exe := setupTestExecutor(t)
	parameters, report, _ := tarReadParametersFixture()
	settings := &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{Device: "/dev/nst0",
		Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{ReadParameters: []*entity.TapeReadParameters{parameters}}},
	}}}
	_, err := exe.settings.Device.Save(ctx, settings)
	require.NoError(t, err)
	job := readyReadOrderJob(t, exe, entity.JobKind_JOB_KIND_RESTORE)
	observed := make(chan *entity.TapeReadParameters, 2)
	release := make(chan struct{})
	releaseRun := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseRun)
	require.NoError(t, exe.StartJob(ctx, job.ID, entity.JobKind_JOB_KIND_RESTORE, func(runCtx context.Context, _ Runner) error {
		backend := &attemptFixture{executor: exe}
		for attempt := 0; attempt < 2; attempt++ {
			settings, err := backend.executor.tapeSettings(runCtx, "/dev/nst0")
			if err != nil {
				return err
			}
			selected, source, _ := settings.ReadParameters(report)
			if source != "configured" {
				return fmt.Errorf("the configured read parameters were not selected, source=%q", source)
			}
			observed <- selected
			if attempt == 0 {
				<-release
			}
		}
		return errors.New("controlled Media failure")
	}))
	first := <-observed
	require.True(t, proto.Equal(parameters, first))
	first.Reading.BytesPerSecond = proto.Float64(1)
	parameters.AppliesTo.DriveSerial = proto.String("replacement-drive")
	parameters.Reading.BytesPerSecond = proto.Float64(123)
	_, err = exe.settings.Device.Save(ctx, settings)
	require.NoError(t, err)
	releaseRun()

	// Neither an isolated default edit nor a saved replacement can mutate the admitted measurement.
	second := <-observed
	require.Equal(t, "SN1", second.AppliesTo.GetDriveSerial())
	require.Equal(t, float64(90_000_000), second.Reading.GetBytesPerSecond())
	waitJobReleased(t, exe, job.ID)
	fresh, err := exe.tapeSettings(ctx, "/dev/nst0")
	require.NoError(t, err)
	replaced := proto.Clone(report).(*entity.InspectDeviceResponse)
	replaced.SerialNumber = proto.String("replacement-drive")
	selected, source, _ := fresh.ReadParameters(replaced)
	require.Equal(t, "configured", source)
	require.Equal(t, "replacement-drive", selected.AppliesTo.GetDriveSerial())
	require.Equal(t, float64(123), selected.Reading.GetBytesPerSecond())
}

func TestTarFactoryLogicalReadUsesApplicableTimingAndRetainedRecord(t *testing.T) {
	for _, condition := range []string{"configured", "different drive", "no drive serial", "unknown encrypted algorithm"} {
		t.Run(condition, func(t *testing.T) {
			// A real writer provides two members sharing one physical record and frozen read conditions.
			ctx := context.Background()
			exe, backend, fixture, _ := tarFactoryFixture(t)
			fixture.HideAlgorithm = condition == "unknown encrypted algorithm"
			format := tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)
			format.Profile.GetTape().GetTar().RecordBytes = proto.Uint32(8192)
			write, err := newTarFixtureWriteSession(openWrite(ctx, backend, format))
			require.NoError(t, err)
			contents := [][]byte{[]byte("first content"), []byte("second content")}
			for index, data := range contents {
				tarWriteFixtureMember(t, write, []string{"first", "second"}[index], data)
			}
			result, err := write.Finalize(ctx, nil)
			require.NoError(t, err)
			var members []*tarFixtureFile
			require.NoError(t, tarFixtureInventory(write, result, ctx, func(member *tarFixtureFile) error {
				members = append(members, member)
				return nil
			}))
			require.Len(t, members, 2)
			require.Less(t, members[1].Storage.Metadata.GetTar().OffsetBytes+uint64(*members[1].StoredSize), uint64(8192))
			stored, err := exe.Lib().CreateMedia(ctx, &library.Media{
				Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile,
			})
			require.NoError(t, err)
			parameters, _, _ := tarReadParametersFixture()
			require.NotEmpty(t, stored.Profile.GetTape().EncryptionKey)
			switch condition {
			case "different drive":
				parameters.AppliesTo.DriveSerial = proto.String("another drive")
			case "no drive serial":
				parameters.AppliesTo.DriveSerial = nil
			}
			settings := &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{Device: "/dev/nst0",
				Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{
					ReadOrder: entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL, ReadParameters: []*entity.TapeReadParameters{parameters},
				}},
			}}}
			_, err = exe.settings.Device.Save(ctx, settings)
			require.NoError(t, err)
			admitted, err := exe.withDeviceSettings(ctx)
			require.NoError(t, err)
			parameters.AppliesTo.DriveSerial = proto.String("replacement after admission")
			_, err = exe.settings.Device.Save(ctx, settings)
			require.NoError(t, err)

			// Reading policy is independent of AUTO: the admitted or built-in rate prices Continue without seek timing.
			read, err := openRead(admitted, backend, tarEncryptedReadTarget(stored))
			require.NoError(t, err)
			finalize := sync.OnceValue(func() error { return finalizeErr(read.Finalize(ctx, nil)) })
			t.Cleanup(func() { require.NoError(t, finalize()) })
			order, _, err := read.ReadOrder(ctx)
			require.NoError(t, err)
			require.Nil(t, order, "LOGICAL does not expose candidate ranking")
			prepared := exe.lastPreparedRead("/dev/nst0")
			if condition == "different drive" {
				require.Equal(t, "builtin", prepared.ParametersSource)
				require.Contains(t, prepared.ApplicabilityReason, "another drive")
			} else {
				require.Equal(t, "configured", prepared.ParametersSource)
				require.Empty(t, prepared.ApplicabilityReason)
			}
			beforeReads, beforeLocates := fixture.Reads, len(fixture.LocateCommands)
			for _, index := range []int{0, 1, 0} {
				member := members[index]
				source, err := read.Source(mediapkg.ReadRequest{Path: member.Path, Storage: member.Storage, StoredSize: member.StoredSize})
				require.NoError(t, err)
				file, err := source.Content.Open(ctx)
				require.NoError(t, err)
				data, err := io.ReadAll(file)
				require.NoError(t, err)
				require.NoError(t, file.Close())
				require.Equal(t, contents[index], data)
				require.Equal(t, beforeReads+1, fixture.Reads, "later and repeated members reuse the actual retained record")
			}
			require.Len(t, fixture.LocateCommands, beforeLocates)
			require.NoError(t, finalize())
			require.Equal(t, fixture.Opens, fixture.Closes)
		})
	}
}
