package executor

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func readyReadOrderJob(t *testing.T, exe *Executor, kind entity.JobKind) *Job {
	t.Helper()
	// A ready synthetic bundle isolates admission from the different workflows' manifest preparation.
	job := createTestCatalogJob(t, exe, kind)
	require.NoError(t, exe.createBundle(context.Background(), job, &JobRecord{
		ID: singletonJobID, Status: entity.JobStatus_JOB_STATUS_READY, Checkpoint: entity.JobStatus_JOB_STATUS_READY,
	}, func(*gorm.DB) error { return nil }))
	stored, err := exe.GetJob(context.Background(), job.ID)
	require.NoError(t, err)
	exe.runners[job.ID] = &testRunner{exe: exe, job: stored}
	return stored
}

func admittedTapeReadOrder(ctx context.Context, backend *attemptFixture) (entity.TapeReadOrder, error) {
	settings, err := backend.executor.tapeSettings(ctx, "/dev/nst0")
	if err != nil {
		return entity.TapeReadOrder_TAPE_READ_ORDER_UNSPECIFIED, err
	}
	return settings.ReadOrder, nil
}

func TestTapeReadOrderFreezesAtEveryJobAdmission(t *testing.T) {
	for _, kind := range []entity.JobKind{entity.JobKind_JOB_KIND_ARCHIVE, entity.JobKind_JOB_KIND_RESTORE, entity.JobKind_JOB_KIND_SCAN} {
		t.Run(kind.String(), func(t *testing.T) {
			// The admitted clone must survive a Settings edit while the attempt waits for its read preparation.
			ctx := context.Background()
			exe := setupTestExecutor(t)
			value := &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{Device: "/dev/nst0",
				Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{ReadOrder: entity.TapeReadOrder_TAPE_READ_ORDER_AUTO}},
			}}}
			_, err := exe.settings.Device.Save(ctx, value)
			require.NoError(t, err)
			job := readyReadOrderJob(t, exe, kind)
			observed := make(chan entity.TapeReadOrder, 2)
			release := make(chan struct{})
			require.NoError(t, exe.StartJob(ctx, job.ID, kind, func(runCtx context.Context, _ Runner) error {
				backend := &attemptFixture{executor: exe}
				order, err := admittedTapeReadOrder(runCtx, backend)
				if err != nil {
					return err
				}
				observed <- order
				<-release
				order, err = admittedTapeReadOrder(runCtx, backend)
				if err != nil {
					return err
				}
				observed <- order
				return errors.New("controlled Media failure")
			}))
			require.Equal(t, entity.TapeReadOrder_TAPE_READ_ORDER_AUTO, <-observed)
			value.Devices[0].GetTape().ReadOrder = entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL
			_, err = exe.settings.Device.Save(ctx, value)
			require.NoError(t, err)
			close(release)
			require.Equal(t, entity.TapeReadOrder_TAPE_READ_ORDER_AUTO, <-observed)
			waitJobReleased(t, exe, job.ID)

			// A fresh Job observes the edit without restarting the failed Scan or resetting any lifecycle.
			fresh := readyReadOrderJob(t, exe, kind)
			require.NoError(t, exe.StartJob(ctx, fresh.ID, kind, func(runCtx context.Context, _ Runner) error {
				order, err := admittedTapeReadOrder(runCtx, &attemptFixture{executor: exe})
				if err == nil {
					observed <- order
				}
				return err
			}))
			require.Equal(t, entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL, <-observed)
			waitJobReleased(t, exe, fresh.ID)
		})
	}
}

func TestTarAutoFallsBackToLogicalWithoutReadParameters(t *testing.T) {
	ctx := context.Background()
	exe, backend, _, jobID := tarFactoryFixture(t)
	write, err := openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE))
	require.NoError(t, err)
	result, err := write.Finalize(ctx, nil)
	require.NoError(t, err)
	stored, err := exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile})
	require.NoError(t, err)
	exe.endAttempt(jobID)
	require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
	_, err = exe.settings.Device.Save(ctx, &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{Device: "/dev/nst0",
		Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{ReadOrder: entity.TapeReadOrder_TAPE_READ_ORDER_AUTO}},
	}}})
	require.NoError(t, err)
	var diagnostics bytes.Buffer
	backend.logger.SetOutput(&diagnostics)
	read, err := openRead(ctx, backend, tarEncryptedReadTarget(stored))
	require.NoError(t, err)
	require.NoError(t, finalizeErr(read.Finalize(ctx, nil)))
	require.Contains(t, diagnostics.String(), "requested_read_order=TAPE_READ_ORDER_AUTO")
	require.Contains(t, diagnostics.String(), "effective_read_order=TAPE_READ_ORDER_LOGICAL")
}
