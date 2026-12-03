package restore

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestRestoreTapeSelectionReadsTheBarcodeOfLTFSAndTarAlike(t *testing.T) {
	for _, format := range []string{entity.TapeFormatLTFSV1, entity.TapeFormatTarPAXV1} {
		t.Run(format, func(t *testing.T) {
			// The readinfo adapter reports the loaded Tape's barcode, which alone selects the pending Tape.
			ctx := context.Background()
			base, lib := setupTestExecutor(t)
			script := filepath.Join(t.TempDir(), "read-info")
			require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nprintf '{\"barcode\":\"TAR001L6\"}' > \"$OUT\"\n"), 0755))
			db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "executor.db"))
			require.NoError(t, err)
			exe := executor.New(db, lib, base.Settings(), []string{"/dev/nst0"}, base.Paths(), executor.Scripts{Tapes: devicepkg.TapeScripts{ReadInfo: script}}, nil)
			require.NoError(t, exe.AutoMigrate())
			_, file := createMediaFile(t, lib, newTapeMedia("TAR001"), "", "file.txt", []byte("saved"), nil)
			job := createRestoreJob(t, exe, file.ID)
			waitIndexed(t, exe, job.ID)
			value, err := exe.GetJobRunner(ctx, job.ID)
			require.NoError(t, err)
			runner := value.(*jobRestoreRunner)
			var frozen Copy
			require.NoError(t, runner.db.First(&frozen).Error)
			profile := entity.NewTapeProfile(nil, "")
			if format == entity.TapeFormatTarPAXV1 {
				profile = entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 262144), "")
			}
			require.NoError(t, runner.db.Model(&Media{}).Where("id = ?", frozen.MediaID).Update("profile", profile).Error)

			// A caller's expectations are never trusted; the frozen candidate supplies them.
			request := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0"}
			request.ExpectedIdentity, request.ExpectedMediaId = "CLIENT", 99
			request.ExpectedProfile = entity.NewTapeProfile(nil, "")
			type selectionResult struct {
				target *entity.ReadMediaTarget
				err    error
			}
			result := make(chan selectionResult, 1)
			require.NoError(t, exe.StartJob(ctx, job.ID, entity.JobKind_JOB_KIND_RESTORE, func(attempt context.Context, _ executor.Runner) error {
				selected, _, err := runner.frozenReadTarget(attempt, request)
				result <- selectionResult{selected, err}
				return err
			}))
			var selected *entity.ReadMediaTarget
			select {
			case observed := <-result:
				require.NoError(t, observed.err)
				selected = observed.target
			case <-time.After(5 * time.Second):
				t.Fatal("Tape selection did not settle")
			}
			require.Eventually(t, func() bool { return !exe.IsRunning(job.ID) }, 5*time.Second, time.Millisecond)
			require.Equal(t, "/dev/nst0", selected.GetDevice())
			require.EqualValues(t, frozen.MediaID, selected.ExpectedMediaId)
			require.Equal(t, "TAR001", selected.ExpectedIdentity)
			require.True(t, proto.Equal(profile, selected.ExpectedProfile))
		})
	}
}

func TestRestoreTapeSelectionUsesOnlyFrozenPendingFacts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "candidates.db"))
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&Media{}, &Copy{}))
	runner := &jobRestoreRunner{db: db}
	profile := entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 262144)
	require.NoError(t, db.Create(&Media{ID: 1, Identity: "LTFS001", Profile: entity.NewTapeProfile(nil, "")}).Error)
	require.NoError(t, db.Create(&Media{ID: 2, Identity: "TAR001", Profile: entity.NewTapeProfile(profile, "")}).Error)
	require.NoError(t, db.Create(&Media{ID: 3, Identity: "VOL001", Profile: entity.NewVolumeProfile("", false)}).Error)
	for id := int64(1); id <= 3; id++ {
		require.NoError(t, db.Create(&Copy{ID: id, ItemID: id, MediaID: id, Status: entity.CopyStatus_COPY_STATUS_PENDING}).Error)
	}

	// The reported barcode selects either format.
	selected, err := runner.frozenMedia(ctx, entity.MediaKind_MEDIA_KIND_TAPE, "TAR001")
	require.NoError(t, err)
	require.EqualValues(t, 2, selected.ID)
	ltfs, err := runner.frozenMedia(ctx, entity.MediaKind_MEDIA_KIND_TAPE, "LTFS001")
	require.NoError(t, err)
	require.NotNil(t, ltfs.Profile.GetTape().GetLtfs())

	// An unknown barcode, another Media kind and a settled candidate select nothing.
	_, err = runner.frozenMedia(ctx, entity.MediaKind_MEDIA_KIND_TAPE, "UNKNOWN")
	require.ErrorContains(t, err, "no frozen pending")
	_, err = runner.frozenMedia(ctx, entity.MediaKind_MEDIA_KIND_TAPE, "VOL001")
	require.ErrorContains(t, err, "no frozen pending")
	require.NoError(t, db.Model(&Copy{}).Where("id = ?", 2).Update("status", entity.CopyStatus_COPY_STATUS_COMPLETED).Error)
	_, err = runner.frozenMedia(ctx, entity.MediaKind_MEDIA_KIND_TAPE, "TAR001")
	require.ErrorContains(t, err, "no frozen pending")
}

func TestRestoreTapeSelectionRejectsAmbiguousFrozenMedia(t *testing.T) {
	// Reused barcodes cannot authorize choosing one of two frozen cartridge incarnations.
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "candidates.db"))
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&Media{}, &Copy{}))
	for index := int64(1); index <= 2; index++ {
		require.NoError(t, db.Create(&Media{ID: index, Identity: "SAME001", Profile: entity.NewTapeProfile(nil, "")}).Error)
		require.NoError(t, db.Create(&Copy{ID: index, ItemID: index, MediaID: index, Status: entity.CopyStatus_COPY_STATUS_PENDING}).Error)
	}
	runner := &jobRestoreRunner{db: db}
	_, err = runner.frozenMedia(context.Background(), entity.MediaKind_MEDIA_KIND_TAPE, "SAME001")
	require.ErrorContains(t, err, "ambiguous frozen pending")
}
