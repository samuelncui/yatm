package archive

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/executor"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type stoppedTarTransport struct {
	commands     atomic.Int32
	closes       atomic.Int32
	finalWarning bool
	budgetStop   bool
}

func (t *stoppedTarTransport) Execute(_ context.Context, command tape.Command) (tape.Response, error) {
	t.commands.Add(1)
	if t.finalWarning && command.CDB[0] == 0x0a {
		sense := make([]byte, 18)
		sense[0], sense[2], sense[7], sense[13] = 0xf0, 0x40, 10, 2
		binary.BigEndian.PutUint32(sense[3:7], uint32(len(command.Data)))
		return tape.Response{Completed: true, Status: 2, Residual: int32(len(command.Data)), Sense: sense}, nil
	}
	if t.budgetStop && command.CDB[0] == 0x0a {
		if len(command.Data) != 262144 {
			return tape.Response{}, errors.New("refused member emitted bytes beyond the normal tar trailer's full record")
		}
		for _, value := range command.Data {
			if value != 0 {
				return tape.Response{}, errors.New("refused member emitted a header or payload")
			}
		}
		return tape.Response{Completed: true}, nil
	}
	if (t.finalWarning || t.budgetStop) && command.CDB[0] == 0x10 {
		return tape.Response{Completed: true}, nil
	}
	return tape.Response{}, errors.New("stopped tar Session issued another command")
}

func (t *stoppedTarTransport) Close() error {
	t.closes.Add(1)
	return nil
}

func TestEmptyTarFormatRegistersNoMedia(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		finalWarning, budgetStop bool
	}{
		{name: "final buffered WRITE EW", finalWarning: true},
		{name: "cached capacity before header", budgetStop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Freeze a real original and retain its pending work across a target-full Media attempt.
			ctx := context.Background()
			exe := setupTestExecutor(t, executor.Scripts{})
			require.NoError(t, os.WriteFile(filepath.Join(exe.Paths().Source, "file.txt"), []byte("saved"), 0644))
			job := createArchiveJob(t, exe, &archiveTestSource{Base: exe.Paths().Source, Path: []string{"file.txt"}})
			waitIndexed(t, exe, job.ID)
			value, err := exe.GetJobRunner(ctx, job.ID)
			require.NoError(t, err)
			runner := value.(*jobArchiveRunner)
			before := runner.progressSnapshot()
			descriptor := &mediapkg.Descriptor{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "EMP001", CreateTime: time.Unix(1, 0),
				Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 262144), "")}

			// Exercise prepared/settled EW and a cached refusal through the same ordinary publication boundary.
			transport := &stoppedTarTransport{finalWarning: tc.finalWarning, budgetStop: tc.budgetStop}
			mode := tape.RecordMode{MaximumBytes: 262144, WarningCounts: true}
			var capacity *mediapkg.TarCapacityOptions
			if tc.budgetStop {
				now := time.Now().Add(-time.Millisecond)
				capacity = &mediapkg.TarCapacityOptions{Initial: &tape.CapacitySample{
					IssuedAt: now, CompletedAt: now, RemainingBytes: proto.Uint64(0), Quality: tape.CapacityEstimate,
				}}
			}
			session, err := mediapkg.NewTarWriteSession(tape.Records{Transport: transport, Mode: mode, Timeout: time.Second}, mediapkg.TarSessionOptions{
				Media: descriptor, Mode: mode, TapeFile: 1,
				Capacity: capacity,
				Release:  func(context.Context) error { return transport.Close() },
			})
			require.NoError(t, err)
			target := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: descriptor.Identity, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Profile: entity.NewTapeProfile(&entity.TarFormat{}, "")}

			// Admit the ordinary Archive lifecycle; a real engine, Session finalization and Library publish together.
			outcome := make(chan error, 1)
			require.NoError(t, exe.StartJob(ctx, job.ID, entity.JobKind_JOB_KIND_ARCHIVE, func(attempt context.Context, _ executor.Runner) error {
				if err := runner.state.Transition(executor.MediaOperationPreparingMedia); err != nil {
					outcome <- err
					return err
				}
				err := runner.archivePreparedMedia(attempt, target, session, nil)
				err = errors.Join(err, runner.state.Transition(executor.MediaOperationWaitingForMedia))
				outcome <- err
				return err
			}))
			var attemptErr error
			select {
			case attemptErr = <-outcome:
			case <-time.After(5 * time.Second):
				t.Fatal("empty tar FORMAT did not settle")
			}
			require.Eventually(t, func() bool { return !exe.IsRunning(job.ID) }, 5*time.Second, time.Millisecond)
			require.ErrorIs(t, attemptErr, mediapkg.ErrTargetNoSpace)
			if tc.budgetStop {
				require.NotErrorIs(t, attemptErr, tape.ErrEarlyWarning)
			} else {
				require.ErrorIs(t, attemptErr, tape.ErrEarlyWarning)
			}

			// As for LTFS, a FORMAT that publishes no file registers no Media, Job property or report.
			media, err := exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_TAPE, descriptor.Identity)
			require.NoError(t, err)
			require.Nil(t, media)
			var item Item
			require.NoError(t, runner.db.First(&item).Error)
			require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, item.Status)
			require.Empty(t, item.MediaPath)
			require.Nil(t, item.Result)

			// The stopped operation is still recorded, with no file and no Media ID.
			records := readMediaRecords(t, exe, job.ID)
			require.Len(t, records, 1)
			require.Equal(t, "tape", records[0]["kind"])
			require.Equal(t, "format", records[0]["mode"])
			require.Equal(t, descriptor.Identity, records[0]["identity"])
			require.NotContains(t, records[0], "media_id")
			require.Zero(t, records[0]["file_count"])
			require.Contains(t, records[0]["error"], mediapkg.ErrTargetNoSpace.Error())

			// The READY checkpoint retains the stop cause without advancing content progress.
			state, err := exe.GetJob(ctx, job.ID)
			require.NoError(t, err)
			require.Equal(t, entity.JobStatus_JOB_STATUS_READY, state.Status)
			require.Equal(t, entity.JobStatus_JOB_STATUS_READY, state.Checkpoint)
			require.Contains(t, state.Error, mediapkg.ErrTargetNoSpace.Error())
			if tc.budgetStop {
				require.Contains(t, state.Error, "capacity admission stopped")
			} else {
				require.Contains(t, state.Error, tape.ErrEarlyWarning.Error())
			}
			after := runner.progressSnapshot()
			require.Equal(t, before.CopiedBytes, after.CopiedBytes)
			require.Equal(t, before.CopiedFileCount, after.CopiedFileCount)
			require.Equal(t, before.TotalBytes, after.TotalBytes)
			require.Equal(t, before.TotalFileCount, after.TotalFileCount)
			require.Equal(t, entity.JobPhase_JOB_PHASE_UNSPECIFIED, after.GetStage().GetPhase())
			if tc.finalWarning {
				require.EqualValues(t, 2, transport.commands.Load(), "one final WRITE and one completing filemark")
				require.NotContains(t, state.Error, "missing staged files")
			} else {
				require.Zero(t, transport.commands.Load())
			}
			require.EqualValues(t, 1, transport.closes.Load())

		})
	}
}
