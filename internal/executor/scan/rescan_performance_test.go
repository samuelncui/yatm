package scan

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/executor/executortest"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
)

// BenchmarkScanVolumeInventoryRescan re-scans a Volume whose files all equal their recorded
// Positions: the Scan reads each small file and publishes nothing until its result is applied, so it
// measures enumeration, the content read, the comparison and the manifest writes of an unchanged
// re-scan. Run in an exclusively reserved window with
// -benchtime=1x -count=1; fixture construction and Job deletion are outside the measured interval.
func BenchmarkScanVolumeInventoryRescan(b *testing.B) {
	for _, count := range []int{rescanCount()} {
		b.Run(fmt.Sprintf("unchanged/%d", count), func(b *testing.B) {
			exe, media := newRescanFixture(b, count)
			ctx := context.Background()
			spec := volumeScanSpec(media.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING)
			var completeTime time.Duration
			iterations := 0
			b.ReportAllocs()
			for b.Loop() {
				if iterations != 0 {
					b.Fatal("re-scan measurements require -benchtime=1x")
				}
				iterations++
				started := time.Now()
				created, err := Create(ctx, exe, &entity.CreateScanJobRequest{Spec: spec})
				if err != nil {
					b.Fatal(err)
				}
				job := waitInputJob(b, exe, created.Job.Id)
				completeTime += time.Since(started)
				if job.Status != entity.JobStatus_JOB_STATUS_COMPLETED {
					b.Fatalf("Scan failed: status=%s error=%s", job.Status, job.Error)
				}

				// The fixture is valid only while every file is recognized as unchanged.
				b.StopTimer()
				progress, err := (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: job.ID})
				if err != nil || progress.UnchangedCount != int64(count) || progress.AddedCount+progress.ChangedCount+progress.RemovedCount != 0 {
					b.Fatalf("re-scan was not all unchanged: progress=%v error=%v", progress, err)
				}
				if _, err := exe.DeleteJobs(ctx, false, job.ID); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
			b.ReportMetric(float64(completeTime.Nanoseconds())/float64(b.N), "complete-ns/op")
		})
	}
}

// rescanCount is 10,000 files for routine runs; YATM_SCAN_PERF_RESCAN_COUNT sets a larger
// confirmation run.
func rescanCount() int {
	if count, err := strconv.Atoi(os.Getenv("YATM_SCAN_PERF_RESCAN_COUNT")); err == nil && count > 0 {
		return count
	}
	return 10000
}

// newRescanFixture writes count files on a Volume and records each as a Position with the file's
// size, mode, mtime and hash, as a completed earlier inventory would have.
func newRescanFixture(t testing.TB, count int) (*executor.Executor, *library.Media) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	db, err := resource.OpenSQLite(filepath.Join(root, "catalog.db"))
	require.NoError(t, err)
	settings := settingspkg.New(db, settingspkg.PreviewDefinition{})
	lib := library.NewWithSettings(db, settings.LibraryReader)
	require.NoError(t, lib.AutoMigrate())
	require.NoError(t, settings.AutoMigrate())
	volumes := executortest.New(t)
	volume := newDiskVolume(t, volumes, "fixture")
	profile := entity.NewVolumeProfile("", false)
	media := &library.Media{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: volume.Identity, Name: "fixture",
		Profile: profile, CreatedAtNS: time.Now().UnixNano(),
	}
	var scripts executor.Scripts
	volumes.Configure(&scripts)
	exe := executor.New(db, lib, settings, nil, executor.Paths{Work: filepath.Join(root, "work")}, scripts, nil)
	volumes.Use(exe)
	require.NoError(t, exe.AutoMigrate())
	t.Cleanup(func() {
		for _, id := range exe.RunningJobIDs() {
			_ = exe.Cancel(id)
		}
		require.Eventually(t, func() bool { return len(exe.RunningJobIDs()) == 0 }, 10*time.Second, time.Millisecond)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, sqlDB.Close())
	})

	// One content and mtime keep the fixture small; 1,000 files per directory keep listings bounded.
	content := []byte("unchanged content")
	sum := sha256.Sum256(content)
	modified := time.Unix(1_700_000_000, 0)
	paths := make([]string, count)
	for i := range paths {
		paths[i] = fmt.Sprintf("d%04d/f%07d", i/1000, i)
		filename := filepath.Join(volume.Root, filepath.FromSlash(paths[i]))
		if i%1000 == 0 {
			require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0o755))
		}
		require.NoError(t, os.WriteFile(filename, content, 0o644))
		require.NoError(t, os.Chtimes(filename, modified, modified))
	}
	stored, err := lib.CommitMedia(context.Background(), media, func(_ context.Context, yield func(*library.MediaFile) error) error {
		for _, path := range paths {
			if err := yield(&library.MediaFile{
				Path: path, Size: int64(len(content)), Mode: 0o644, ModTime: modified, WriteTime: modified, Hash: sum[:],
			}); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)
	return exe, stored
}
