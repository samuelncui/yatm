package restore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

func TestRestoreMediaPreservesItemAndLateCheckpointFailures(t *testing.T) {
	// One output fails locally while an independent source produces complete bytes.
	runner, target, copies := setupVolumeRestore(t, "joined-errors", map[string][]byte{
		"a-changed.txt": []byte("first"), "b-readable.txt": []byte("second"),
	})
	var changed, readable *copyCandidate
	for _, copy := range copies {
		if filepath.Base(copy.MediaPath) == "a-changed.txt" {
			changed = copy
		} else {
			readable = copy
		}
	}
	require.NotNil(t, changed)
	require.NotNil(t, readable)
	// A path this Job already claimed now holds other bytes.
	filename := runner.restoreTarget(changed.TargetPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0755))
	require.NoError(t, os.WriteFile(filename, []byte("different bytes"), 0600))
	require.NoError(t, runner.db.Model(&File{}).Where("item_id = ?", changed.ItemID).Update("output_read_media_id", changed.MediaID).Error)

	// Delay the last checkpoint until the engine has returned from its asynchronous result handoff.
	checkpointErr := errors.New("late Restore checkpoint failure")
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		t.Cleanup(unblock)
		require.NoError(t, runner.db.Callback().Create().Before("gorm:create").Register("test:late-checkpoint", func(tx *gorm.DB) {
			output, ok := tx.Statement.Dest.(*File)
			if tx.Statement.Table != "files" || !ok || !output.staged() || output.ItemID != readable.ItemID {
				return
			}
			close(entered)
			<-release
			tx.AddError(checkpointErr)
		}))
		t.Cleanup(func() { _ = runner.db.Callback().Create().Remove("test:late-checkpoint") })
		result := make(chan error, 1)
		require.NoError(t, runner.exe.StartJob(context.Background(), runner.job.ID, entity.JobKind_JOB_KIND_RESTORE,
			func(ctx context.Context, value executor.Runner) error {
				err := value.(*jobRestoreRunner).restore(ctx, &entity.RestoreMediaRequest{Id: runner.job.ID, Target: target})
				result <- err
				return err
			}))
		<-entered
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("Media attempt returned before its checkpoint settled: %v", err)
		default:
		}
		unblock()
		err := <-result
		synctest.Wait()

		// The final attempt error must retain both independent causes after physical cleanup.
		var local *restoreItemError
		require.ErrorAs(t, err, &local)
		require.ErrorContains(t, local, "reserved Restore output changed")
		require.ErrorIs(t, err, checkpointErr)
		require.False(t, runner.exe.IsRunning(runner.job.ID))
		require.FileExists(t, runner.restoreTarget(readable.TargetPath))
		var outputs []File
		require.NoError(t, runner.db.Find(&outputs).Error)
		for _, output := range outputs {
			require.False(t, output.staged())
			require.False(t, output.ResultCompleted)
		}
	})
}

func TestRestoreSignatureCacheChoicesAreIndependent(t *testing.T) {
	source, target := signatureCacheSides(&entity.RestoreJobSpec{}, true)
	require.True(t, source && target, "unset choices write both sides")
	source, target = signatureCacheSides(&entity.RestoreJobSpec{WriteSourceSignatureCache: proto.Bool(false)}, true)
	require.False(t, source)
	require.True(t, target)
	source, target = signatureCacheSides(&entity.RestoreJobSpec{WriteTargetSignatureCache: proto.Bool(false)}, true)
	require.True(t, source)
	require.False(t, target)
}

func TestRestoreWritesNoSignatureCacheOntoMediaWithoutOne(t *testing.T) {
	// A Tape or Disc keeps no signature cache, so even the unset source choice leaves it unchanged.
	for _, spec := range []*entity.RestoreJobSpec{{}, {WriteSourceSignatureCache: proto.Bool(true)}} {
		source, target := signatureCacheSides(spec, false)
		require.False(t, source)
		require.True(t, target, "restored files still receive the cache")
	}
}

func TestRestoreRefusesTheValuesOfATapeWithoutARecord(t *testing.T) {
	// Only a Media Scan reads a Tape without a record; a Restore reads recorded Tapes.
	exe, _ := setupTestExecutor(t)
	key := "v1:" + strings.Repeat("00", 32)
	for _, target := range []*entity.ReadMediaTarget{
		nil,
		{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0", Profile: entity.NewTapeProfile(nil, "")},
		{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0", Profile: entity.NewTapeProfile(nil, key)},
		{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0", Profile: entity.NewTapeProfile(&entity.TarFormat{}, "")},
	} {
		_, err := (&service{exe: exe}).RestoreMedia(context.Background(), &entity.RestoreMediaRequest{Id: 1, Target: target})
		require.ErrorIs(t, err, executor.ErrInvalidRequest)
	}
}
