package scan

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor/executortest"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
)

func TestOriginalEditsCopiesAndRenamesKeepIndependentFiles(t *testing.T) {
	exe, source := setupAnalyze(t)
	ctx := context.Background()
	writeAnalyzeFile(t, source, "original", "content one")
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runAnalyze(t, exe, source.ID, true).Phase())
	rows, err := exe.Lib().LocationOriginalsPage(ctx, source.ID, nil, 10)
	require.NoError(t, err)
	owner := rows[0].FileID
	file, err := exe.Lib().GetFile(ctx, owner)
	require.NoError(t, err)
	file.Note = "keep my note"
	require.NoError(t, exe.Lib().SaveFile(ctx, file))
	writeAnalyzeFile(t, source, "original", "content two")
	writeAnalyzeFile(t, source, "copy", "content two")
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runAnalyze(t, exe, source.ID, true).Phase())
	rows, err = exe.Lib().LocationOriginalsPage(ctx, source.ID, nil, 10)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, owner, rows[1].FileID)
	require.NotEqual(t, owner, rows[0].FileID)
	require.NoError(t, os.Rename(filepath.Join(source.RootPath, "original"), filepath.Join(source.RootPath, "renamed")))
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runAnalyze(t, exe, source.ID, true).Phase())
	rows, err = exe.Lib().LocationOriginalsPage(ctx, source.ID, nil, 10)
	require.NoError(t, err)
	require.Equal(t, owner, rows[1].FileID)
	kept, err := exe.Lib().GetFile(ctx, owner)
	require.NoError(t, err)
	require.Equal(t, file.Note, kept.Note)
	versions, _, err := exe.Lib().ListFileVersions(ctx, owner, 0, 10)
	require.NoError(t, err)
	require.Empty(t, versions, "Analyze never manufactures archive history")
}

func TestMetadataOnlyOriginalCanRelocateWithoutAHash(t *testing.T) {
	exe, source := setupAnalyze(t)
	executortest.SkipWithoutNativeIdentity(t, source.RootPath)
	ctx := context.Background()
	writeAnalyzeFile(t, source, "first", "never hash during this sync")
	run := func() {
		reply, err := (&service{exe: exe}).Create(ctx, &entity.CreateScanJobRequest{Spec: &entity.ScanJobSpec{ResultPolicy: entity.ScanResultPolicy_SCAN_RESULT_POLICY_PUBLISH_ORIGINALS, Selections: scanLocationSelections(source.ID), SignaturePolicy: entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY}})
		require.NoError(t, err)
		require.Eventually(t, func() bool { return !exe.IsRunning(reply.Job.Id) }, 15*time.Second, 10*time.Millisecond)
		runner, err := exe.GetJobRunner(ctx, reply.Job.Id)
		require.NoError(t, err)
		require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runner.Phase())
	}
	run()
	rows, err := exe.Lib().LocationOriginalsPage(ctx, source.ID, nil, 10)
	require.NoError(t, err)
	require.Nil(t, rows[0].Signature)
	owner := rows[0].FileID
	require.NoError(t, os.Rename(filepath.Join(source.RootPath, "first"), filepath.Join(source.RootPath, "moved")))
	run()
	rows, err = exe.Lib().LocationOriginalsPage(ctx, source.ID, nil, 10)
	require.NoError(t, err)
	require.Equal(t, owner, rows[0].FileID)
	require.Nil(t, rows[0].Signature)
}

func TestNativeRelocationRetainsTheFile(t *testing.T) {
	// Model content observed by another supported signature producer, keeping native evidence.
	ctx := context.Background()
	exe, source := setupAnalyze(t)
	executortest.SkipWithoutNativeIdentity(t, source.RootPath)
	writeAnalyzeFile(t, source, "first", "unchanged content")
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runAnalyze(t, exe, source.ID, true).Phase())
	source, err := exe.Lib().GetLocation(ctx, source.ID)
	require.NoError(t, err)
	rows, err := exe.Lib().LocationOriginalsPage(ctx, source.ID, nil, 10)
	require.NoError(t, err)
	row := rows[0]
	tracking, err := exe.Lib().ReadFileTrackingKeys(ctx, []int64{row.FileID})
	require.NoError(t, err)
	keys := tracking[row.FileID]
	row.Signature = []byte{0, 255, 42}
	observation := &library.ObservedEntry{Path: row.Path, FileID: row.FileID, Size: row.Size, Mode: row.Mode,
		MtimeNS: row.MtimeNS, Signature: row.Signature, TrackingKeys: keys}
	_, err = exe.Lib().PublishAnalyzed(ctx, source.ID,
		func(_ context.Context, yield func(*library.ObservedEntry) error) error { return yield(observation) }, nil, nil)
	require.NoError(t, err)

	// The path and producer-generated signature miss, so native matching retains the File.
	require.NoError(t, os.Rename(filepath.Join(source.RootPath, "first"), filepath.Join(source.RootPath, "moved")))
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runAnalyze(t, exe, source.ID, true).Phase())
	current, err := exe.Lib().LocationOriginalsPage(ctx, source.ID, nil, 10)
	require.NoError(t, err)
	require.Len(t, current, 1)
	require.Equal(t, rows[0].FileID, current[0].FileID)
}

func TestKnownOnlyHashReuseComparesNativeIdentityWithinOneScope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*library.FileTrackingKey)
		reuse  bool
	}{
		// A remount can assign another device number; that alone must not discard the recorded hash.
		{"different scope", func(key *library.FileTrackingKey) { key.Scope, key.KeyValue = key.Scope+"-remounted", []byte("other") }, true},
		{"same scope other inode", func(key *library.FileTrackingKey) { key.KeyValue = []byte("replaced") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			exe, source := setupAnalyze(t)
			executortest.SkipWithoutNativeIdentity(t, source.RootPath)
			writeAnalyzeFile(t, source, "file", "recorded content")
			run := func() {
				reply, err := (&service{exe: exe}).Create(ctx, &entity.CreateScanJobRequest{Spec: &entity.ScanJobSpec{ResultPolicy: entity.ScanResultPolicy_SCAN_RESULT_POLICY_PUBLISH_ORIGINALS, Selections: scanLocationSelections(source.ID), SignaturePolicy: entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY}})
				require.NoError(t, err)
				require.Eventually(t, func() bool { return !exe.IsRunning(reply.Job.Id) }, 15*time.Second, 10*time.Millisecond)
				runner, err := exe.GetJobRunner(ctx, reply.Job.Id)
				require.NoError(t, err)
				require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runner.Phase())
			}
			run()
			rows, err := exe.Lib().LocationOriginalsPage(ctx, source.ID, nil, 10)
			require.NoError(t, err)
			row := rows[0]
			require.Empty(t, signatureHash(row.Signature))
			tracking, err := exe.Lib().ReadFileTrackingKeys(ctx, []int64{row.FileID})
			require.NoError(t, err)
			keys := tracking[row.FileID]
			require.NotEmpty(t, keys)

			// Record a hash with the native evidence the next observation is compared against.
			hash := sha256.Sum256([]byte("recorded content"))
			tc.mutate(keys[0])
			observation := &library.ObservedEntry{Path: row.Path, FileID: row.FileID, Size: row.Size, Mode: row.Mode,
				MtimeNS: row.MtimeNS, Signature: testSignature(hash[:], row.Size), TrackingKeys: keys}
			_, err = exe.Lib().PublishAnalyzed(ctx, source.ID,
				func(_ context.Context, yield func(*library.ObservedEntry) error) error { return yield(observation) }, nil, nil)
			require.NoError(t, err)

			run()
			current, err := exe.Lib().GetFileLocationAtPath(ctx, source.ID, "file")
			require.NoError(t, err)
			require.Equal(t, row.FileID, current.FileID)
			if tc.reuse {
				require.Equal(t, hash[:], signatureHash(current.Signature))
			} else {
				require.Empty(t, signatureHash(current.Signature))
			}
		})
	}
}

func TestHashFactsCorrectMetadataOnlyChangeClassification(t *testing.T) {
	// A valid new cache may disprove an unchanged metadata tuple; it must appear in the Diff.
	before, after := sha256.Sum256([]byte("before")), sha256.Sum256([]byte("after!"))
	item := &Item{ObservedSize: 6, ObservedDetail: &entity.ScanObservedDetail{Mode: 0644, MtimeNs: 1}, MatchedChange: entity.ScanChange_SCAN_CHANGE_UNCHANGED,
		MatchedDetail: &entity.ScanMatchedDetail{Prior: &entity.ObservedEntry{SizeBytes: 6, Mode: 0644, MtimeNs: 1, Signature: testSignature(before[:], 6)}}}
	applyHash(item, after[:])
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_CHANGED, item.MatchedChange)
	require.NotEqual(t, item.MatchedDetail.GetPrior().Signature, item.ObservedSignature)

	// Equal observed content keeps its unchanged classification.
	applyHash(item, before[:])
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_UNCHANGED, item.MatchedChange)
	require.Equal(t, item.MatchedDetail.GetPrior().Signature, item.ObservedSignature)
}

func TestAnalyzeVisibleCopiesKeepIndependentOrganization(t *testing.T) {
	// Coexisting copies do not steal the original's identity, even with identical content.
	exe, source := setupAnalyze(t)
	ctx := context.Background()
	writeAnalyzeFile(t, source, "original", "same content")
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runAnalyze(t, exe, source.ID, true).Phase())
	original, err := exe.Lib().GetFileLocationAtPath(ctx, source.ID, "original")
	require.NoError(t, err)
	source, err = exe.Lib().GetLocation(ctx, source.ID)
	require.NoError(t, err)
	writeAnalyzeFile(t, source, "copy", "same content")
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runAnalyze(t, exe, source.ID, true).Phase())
	copy, err := exe.Lib().GetFileLocationAtPath(ctx, source.ID, "copy")
	require.NoError(t, err)
	require.NotEqual(t, original.FileID, copy.FileID)
	require.NoError(t, os.Rename(filepath.Join(source.RootPath, "copy"), filepath.Join(source.RootPath, "renamed")))
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runAnalyze(t, exe, source.ID, true).Phase())
	renamed, err := exe.Lib().GetFileLocationAtPath(ctx, source.ID, "renamed")
	require.NoError(t, err)
	require.Equal(t, copy.FileID, renamed.FileID)

	// Explicit cleanup may remove an unbound organizer; later observation creates a fresh identity.
	require.NoError(t, os.Mkdir(filepath.Join(source.RootPath, "excluded"), 0755))
	require.NoError(t, os.Rename(filepath.Join(source.RootPath, "renamed"), filepath.Join(source.RootPath, "excluded", "held")))
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runAnalyze(t, exe, source.ID, true).Phase())
	_, err = exe.Lib().Trim(ctx, false, true, false)
	require.NoError(t, err)
	_, err = exe.Lib().GetFile(ctx, copy.FileID)
	require.ErrorIs(t, err, library.ErrFileNotFound)
	require.NoError(t, os.Rename(filepath.Join(source.RootPath, "excluded", "held"), filepath.Join(source.RootPath, "returned")))
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runAnalyze(t, exe, source.ID, true).Phase())
	returned, err := exe.Lib().GetFileLocationAtPath(ctx, source.ID, "returned")
	require.NoError(t, err)
	require.NotEqual(t, copy.FileID, returned.FileID)
	require.NoError(t, os.Rename(filepath.Join(source.RootPath, "returned"), filepath.Join(source.RootPath, "last-name")))
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runAnalyze(t, exe, source.ID, true).Phase())
	last, err := exe.Lib().GetFileLocationAtPath(ctx, source.ID, "last-name")
	require.NoError(t, err)
	require.Equal(t, returned.FileID, last.FileID)
}

func TestAnalyzeBasicPathReplacementClearsPreviousContent(t *testing.T) {
	// A new inode with the same size/mode/mtime retains path organization, not the old content assessment.
	exe, source := setupAnalyze(t)
	executortest.SkipWithoutNativeIdentity(t, source.RootPath)
	ctx := context.Background()
	writeAnalyzeFile(t, source, "original", "before")
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runAnalyze(t, exe, source.ID, true).Phase())
	old, err := exe.Lib().LocationOriginalsPage(ctx, source.ID, nil, 10)
	require.NoError(t, err)
	require.NotEmpty(t, old)
	evidence, err := exe.Lib().ReadFileTrackingKeys(ctx, []int64{old[0].FileID})
	require.NoError(t, err)
	require.NotEmpty(t, evidence[old[0].FileID])
	filename := filepath.Join(source.RootPath, "original")
	info, err := os.Stat(filename)
	require.NoError(t, err)
	replacement := filepath.Join(source.RootPath, "replacement")
	require.NoError(t, os.WriteFile(replacement, []byte("after!"), info.Mode()))
	require.NoError(t, os.Chtimes(replacement, info.ModTime(), info.ModTime()))
	require.NoError(t, os.Rename(replacement, filename))
	r, _ := runAnalysis(t, exe, &entity.ScanJobSpec{ResultPolicy: entity.ScanResultPolicy_SCAN_RESULT_POLICY_PUBLISH_ORIGINALS, Selections: scanLocationSelections(source.ID), SignaturePolicy: entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY})
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, r.Phase())
	current, err := exe.Lib().LocationOriginalsPage(ctx, source.ID, nil, 10)
	require.NoError(t, err)
	require.Equal(t, old[0].FileID, current[0].FileID)
	require.Empty(t, current[0].Signature)
	require.Empty(t, signatureHash(current[0].Signature))
}
