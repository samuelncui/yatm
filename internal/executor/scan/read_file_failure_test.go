package scan

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/stretchr/testify/require"
)

func TestFileReadFailureClassification(t *testing.T) {
	// Every Media kind and result policy separates a file's failure from a lost device the same way.
	medium := fmt.Errorf("%w, %w", tape.ErrMediumError, &tape.CommandError{Sense: tape.Sense{Key: 3, ASC: 0x11}})
	for _, err := range []error{syscall.EIO, medium, os.ErrNotExist, os.ErrPermission, io.ErrUnexpectedEOF} {
		require.True(t, isFileReadFailure(err), "%v", err)
		require.NoError(t, deviceGone(err), "%v", err)
	}
	for _, err := range []error{syscall.ENODEV, syscall.ENXIO, mediapkg.ErrReadUnavailable, tape.ErrBusy, tape.ErrUncertain} {
		require.ErrorIs(t, deviceGone(err), err)
	}

	// The read limit is never a file's own failure, for a Media or for original files.
	require.False(t, isFileReadFailure(executor.ErrReadFailureLimit))
	require.NoError(t, deviceGone(executor.ErrReadFailureLimit))

	// Original files have no device that can be gone, so only the limit stops them.
	require.True(t, isFileReadFailure(syscall.ENODEV))
	require.NoError(t, locationSource(&Config{Spec: &entity.ScanJobSpec{}}).stop(nil, syscall.ENODEV))
}

func TestMediaContentReadFailureOfNativeFile(t *testing.T) {
	// Every kind of Media session records an unreadable native file as that file's finding.
	for _, test := range []struct {
		name    string
		session mediapkg.ReadSession
	}{
		{"volume", &checkSession{}},
		{"tape", &sequentialCheckSession{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "member")
			require.NoError(t, os.WriteFile(path, []byte("x"), 0o000))
			t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
			if f, err := os.Open(path); err == nil {
				require.NoError(t, f.Close())
				t.Skip("current user can read files without permission bits")
			}
			r := newProgressRunner(t)
			entry := &Entry{Path: "member", ObservedDetail: &entity.ScanObservedDetail{SourcePath: path}, ObservedUnread: true, MatchedFinding: entity.ScanFinding_SCAN_FINDING_NOT_CHECKED}
			require.NoError(t, r.db.Create(entry).Error)
			config := &Config{Spec: volumeScanSpec("11111111-1111-1111-1111-111111111111", entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ)}

			require.NoError(t, r.readContent(testAttemptContext(context.Background()), config, &Scope{}, r.mediaSource(config, test.session), nil))
			var stored Entry
			require.NoError(t, r.db.First(&stored, entry.ID).Error)
			require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNREADABLE, stored.MatchedFinding)
			require.False(t, stored.ObservedUnread)
		})
	}
}

func TestMediaScanFileFailureIsThatFilesFinding(t *testing.T) {
	// Each kind of Media session marks only the failing file; later files are still read and applied.
	for _, sequential := range []bool{true, false} {
		t.Run(map[bool]string{true: "tape", false: "volume"}[sequential], func(t *testing.T) {
			exe, volume, media := setupVerifyExecutor(t)
			bad := saveVerifyFile(t, exe, volume, media, "bad", []byte("bad"))
			good := saveVerifyFile(t, exe, volume, media, "z-good", []byte("good"))
			id, _ := createVerifyJob(t, exe, volume)
			value, err := exe.GetJobRunner(context.Background(), id)
			require.NoError(t, err)
			r := value.(*runner)
			var config Config
			require.NoError(t, r.db.First(&config, 1).Error)
			config.Media = scanMedia(media)
			session := &sourceFailureSession{inventoryFixture: inventoryFixture{checkSession: checkSession{root: volume.Root, media: media},
				paths: []string{"bad", "z-good"}}, err: syscall.EIO, fail: map[string]bool{"bad": true}, sequential: sequential}
			require.NoError(t, r.readMediaScope(testAttemptContext(context.Background()), &config, &Scope{}, session))
			applyResult(t, r, &config, &entity.ApplyScanJobRequest{})
			require.Equal(t, entity.PositionHealth_POSITION_HEALTH_UNREADABLE, readVerifyPosition(t, exe, bad).HealthStatus)
			require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, readVerifyPosition(t, exe, good).HealthStatus)
		})
	}
}

type faultInventorySession struct {
	inventoryFixture
	err  error
	fail map[string]bool
}

func (s *faultInventorySession) Source(request mediapkg.ReadRequest) (mediapkg.SourceRef, error) {
	if !s.fail[request.Path] {
		return s.checkSession.Source(request)
	}
	return mediapkg.SourceRef{}, &os.PathError{Op: "stat", Path: request.Path, Err: s.err}
}

func TestMediaScanFileFailureKeepsPriorPosition(t *testing.T) {
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	modified := time.Unix(10, 0)
	oldHash := sha256.Sum256([]byte("old"))
	commitScanPositions(t, exe, media, &library.MediaFile{Path: "keep.txt", Size: 3, Mode: 0o644, ModTime: modified, Hash: oldHash[:]})
	writeScanFile(t, volume.Root, "keep.txt", []byte("changed"), 0o644, modified.Add(time.Second))
	writeScanFile(t, volume.Root, "new-bad.txt", []byte("bad"), 0o644, modified)
	writeScanFile(t, volume.Root, "good.txt", []byte("good"), 0o644, modified)

	// One paused Job holds the Volume; every attempt below clears the manifest and runs the pipeline.
	id, _ := createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING))
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = scanMedia(media)
	run := func(cause error, fail ...string) (error, bool) {
		require.NoError(t, r.db.Where("1 = 1").Delete(&Entry{}).Error)
		r.resetCounts()
		failing := map[string]bool{}
		for _, name := range fail {
			failing[name] = true
		}
		finalized := false
		session := &faultInventorySession{
			inventoryFixture: inventoryFixture{checkSession: checkSession{root: volume.Root, media: media,
				finalize: func(context.Context) error { finalized = true; return nil }}, paths: []string{"good.txt", "keep.txt", "new-bad.txt"}},
			err: cause, fail: failing,
		}
		return r.readMediaScope(testAttemptContext(ctx), &config, &Scope{}, session), finalized
	}
	positions := func() map[string]*library.Position {
		listed, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
		require.NoError(t, err)
		byPath := map[string]*library.Position{}
		for _, position := range listed {
			byPath[position.Path] = position
		}
		return byPath
	}

	// A lost device stops the read; the Scan keeps what it read, and nothing reaches the Library
	// until the result is applied.
	err, finalized := run(syscall.ENODEV, "new-bad.txt")
	require.NoError(t, err)
	require.True(t, finalized)
	require.Len(t, positions(), 1)
	var unread int64
	require.NoError(t, r.db.Model(&Entry{}).Where("matched_change = ? AND matched_finding = ?", entity.ScanChange_SCAN_CHANGE_UNSPECIFIED,
		entity.ScanFinding_SCAN_FINDING_NOT_CHECKED).Count(&unread).Error)
	require.Positive(t, unread, "the files the read did not reach stay unread")

	// Per-file failures skip only the failing files; the existing Position keeps its prior facts.
	err, _ = run(syscall.EIO, "keep.txt", "new-bad.txt")
	require.NoError(t, err)
	applyResult(t, r, &config, &entity.ApplyScanJobRequest{})
	published := positions()
	require.Len(t, published, 2)
	require.Equal(t, oldHash[:], signatureHash(published["keep.txt"].Signature))
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_UNREADABLE, published["keep.txt"].HealthStatus)
	require.NotContains(t, published, "new-bad.txt")
	goodHash := sha256.Sum256([]byte("good"))
	require.Equal(t, goodHash[:], signatureHash(published["good.txt"].Signature))
}

func TestMediaScanUnreadableFileIsNotAddedAndDirectoryFailureKeepsInventory(t *testing.T) {
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	writeScanFile(t, volume.Root, "good.txt", []byte("good"), 0o644, time.Unix(1, 0))
	writeScanFile(t, volume.Root, "bad.txt", []byte("bad"), 0o000, time.Unix(1, 0))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(volume.Root, "bad.txt"), 0o644) })
	if f, err := os.Open(filepath.Join(volume.Root, "bad.txt")); err == nil {
		require.NoError(t, f.Close())
		t.Skip("current user can read files without permission bits")
	}

	scanAndApply(t, exe, volume, false, &entity.ApplyScanJobRequest{})
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 1)
	require.Equal(t, "good.txt", positions[0].Path)

	// An unreadable directory fails the inventory and keeps the previous one.
	require.NoError(t, os.MkdirAll(filepath.Join(volume.Root, "locked"), 0o755))
	require.NoError(t, os.Chmod(filepath.Join(volume.Root, "locked"), 0o000))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(volume.Root, "locked"), 0o755) })
	failed := createScanJob(t, exe, volume, false)
	waitScanStatus(t, exe, failed.ID, entity.JobStatus_JOB_STATUS_FAILED)
	positions, err = exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 1)
}
