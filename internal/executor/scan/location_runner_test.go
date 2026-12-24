package scan

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/executor/executortest"
	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

func setupAnalyze(t *testing.T) (*executor.Executor, *library.Location) {
	// Most analysis tests do not need a Preview module.
	t.Helper()
	return setupAnalyzeWithPreview(t, nil)
}

func setupAnalyzeWithPreview(t *testing.T, previews executor.Previewer) (*executor.Executor, *library.Location) {
	t.Helper()
	exe, source, _ := setupAnalyzeCatalog(t, previews)
	return exe, source
}

// setupAnalyzeCatalog also returns the catalog handle so a test can observe or block its statements.
func setupAnalyzeCatalog(t *testing.T, previews executor.Previewer) (*executor.Executor, *library.Location, *gorm.DB) {
	// Keep the real source directory separate from both catalog and Job resources.
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	db, err := resource.OpenSQLite(filepath.Join(root, "catalog.db"))
	require.NoError(t, err)
	settings := testSettings(t, db)
	l := library.NewWithSettings(db, settings.LibraryReader)
	require.NoError(t, l.AutoMigrate())
	require.NoError(t, settings.AutoMigrate())
	sourceRoot := filepath.Join(root, "source")
	require.NoError(t, os.Mkdir(sourceRoot, 0755))
	exe := executor.New(
		db, l, settings, nil, executor.Paths{Source: sourceRoot, Work: filepath.Join(root, "work"), Access: []executor.AccessRange{{Root: sourceRoot}}},
		executor.Scripts{}, previews,
	)
	require.NoError(t, exe.AutoMigrate())
	t.Cleanup(func() {
		for _, id := range exe.RunningJobIDs() {
			_ = exe.Cancel(id)
		}
		require.Eventually(t, func() bool { return len(exe.RunningJobIDs()) == 0 }, 10*time.Second, 10*time.Millisecond)
	})

	// Register through the Library model with the same canonical path produced by API admission.
	source := &library.Location{Name: "Daily", RootPath: sourceRoot, ExecutorID: "local", Config: &entity.LocationConfig{Ignore: &entity.IgnoreRules{Format: "gitignore", Text: "/excluded\n/future"}}}
	require.NoError(t, l.CreateLocation(context.Background(), source))
	return exe, source, db
}

func writeAnalyzeFile(t *testing.T, source *library.Location, name, content string) {
	t.Helper()
	filename := filepath.Join(source.RootPath, filepath.FromSlash(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0755))
	require.NoError(t, os.WriteFile(filename, []byte(content), 0644))
}

func analyzeMode(force bool) entity.ScanSignaturePolicy {
	if force {
		return entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ
	}
	return entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING
}

func runAnalyze(t *testing.T, exe *executor.Executor, sourceID int64, force bool) *runner {
	// Invoke the same asynchronous creation flow as the public RPC.
	t.Helper()
	reply, err := (&service{exe: exe}).Create(context.Background(), &entity.CreateScanJobRequest{Spec: &entity.ScanJobSpec{ResultPolicy: entity.ScanResultPolicy_SCAN_RESULT_POLICY_PUBLISH_ORIGINALS, Selections: scanLocationSelections(sourceID), SignaturePolicy: analyzeMode(force)}})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !exe.IsRunning(reply.Job.Id) }, 30*time.Second, 10*time.Millisecond)

	// Retain the runner for semantic manifest and phase assertions after the operation finishes.
	value, err := exe.GetJobRunner(context.Background(), reply.Job.Id)
	require.NoError(t, err)
	return value.(*runner)
}

func TestAnalyzePublishesBoundedCompleteIndex(t *testing.T) {
	// Cross several manifest pages and include dot files, duplicate content, zero bytes, and excluded subtrees.
	exe, source := setupAnalyze(t)
	const generatedFiles = batchSize*4 + 3
	for i := 0; i < generatedFiles; i++ {
		writeAnalyzeFile(t, source, fmt.Sprintf("folder/%04d", i), fmt.Sprint(i))
	}
	writeAnalyzeFile(t, source, ".hidden/empty", "")
	writeAnalyzeFile(t, source, ".yatm.json", "ordinary source content")
	writeAnalyzeFile(t, source, "duplicate", "0")
	writeAnalyzeFile(t, source, "excluded/file", "never indexed")
	require.NoError(t, os.Mkdir(filepath.Join(source.RootPath, "empty-dir"), 0755))
	require.NoError(t, os.Symlink("folder/0000", filepath.Join(source.RootPath, "link")))
	r := runAnalyze(t, exe, source.ID, false)
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, r.Phase())

	// Every physical path is independent even when current content matches.
	ctx := context.Background()
	progress, err := (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: r.job.ID})
	require.NoError(t, err)
	require.EqualValues(t, generatedFiles+3, progress.AddedCount)
	var rows []*library.FileLocation
	var after *library.FileLocation
	for {
		page, err := exe.Lib().LocationOriginalsPage(ctx, source.ID, after, 1000)
		require.NoError(t, err)
		rows = append(rows, page...)
		if len(page) < 1000 {
			break
		}
		after = page[len(page)-1]
	}
	require.Len(t, rows, generatedFiles+3)
	fileIDs := map[string]int64{}
	for _, row := range rows {
		fileIDs[row.Path] = row.FileID
	}
	require.NotEqual(t, fileIDs["duplicate"], fileIDs["folder/0000"])
	require.NotContains(t, fileIDs, "link")
	require.NotContains(t, fileIDs, "excluded/file")

	// A second successful manual analysis reuses all unchanged metadata facts.
	next := runAnalyze(t, exe, source.ID, false)
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, next.Phase())
	progress, err = (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: next.job.ID})
	require.NoError(t, err)
	require.EqualValues(t, generatedFiles+3, progress.UnchangedCount)
	require.Zero(t, progress.AddedCount+progress.ChangedCount+progress.RemovedCount)
}

func TestAnalyzeUnavailableEmptyAndTypeReplacement(t *testing.T) {
	// Preserve the last successful index when its bound root disappears.
	exe, source := setupAnalyze(t)
	writeAnalyzeFile(t, source, "old", "retained content")
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runAnalyze(t, exe, source.ID, false).Phase())
	require.NoError(t, os.Rename(source.RootPath, source.RootPath+"-offline"))
	failed := runAnalyze(t, exe, source.ID, false)
	require.Equal(t, entity.JobPhase_JOB_PHASE_UNSPECIFIED, failed.Phase())
	rows, err := exe.Lib().LocationOriginalsPage(context.Background(), source.ID, nil, 100)
	require.NoError(t, err)
	require.Len(t, rows, 1)

	// A failed preparation is terminal, so a new Job performs the fresh attempt; a regular file
	// becoming a symlink legitimately leaves the index.
	require.NoError(t, os.Rename(source.RootPath+"-offline", source.RootPath))
	require.NoError(t, os.Remove(filepath.Join(source.RootPath, "old")))
	require.NoError(t, os.Symlink("missing", filepath.Join(source.RootPath, "old")))
	fresh := runAnalyze(t, exe, source.ID, false)
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, fresh.Phase())
	rows, err = exe.Lib().LocationOriginalsPage(context.Background(), source.ID, nil, 100)
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestAnalyzeForceRehashesMetadataStableContent(t *testing.T) {
	// An unchanged metadata tuple may reuse cached facts; force rehash explicitly reads the bytes.
	exe, source := setupAnalyze(t)
	writeAnalyzeFile(t, source, "file", "before")
	first := runAnalyze(t, exe, source.ID, false)
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, first.Phase())
	info, err := os.Stat(filepath.Join(source.RootPath, "file"))
	require.NoError(t, err)
	writeAnalyzeFile(t, source, "file", "after!")
	require.NoError(t, os.Chtimes(filepath.Join(source.RootPath, "file"), info.ModTime(), info.ModTime()))
	rehashed := runAnalyze(t, exe, source.ID, true)
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, rehashed.Phase())
	result, err := (&service{exe: exe}).GetProgress(context.Background(), &entity.GetScanJobProgressRequest{Id: rehashed.job.ID})
	require.NoError(t, err)
	require.EqualValues(t, 1, result.ChangedCount)

	// Force-read publication records the content examined during the operation.
	rows, err := exe.Lib().LocationOriginalsPage(context.Background(), source.ID, nil, 100)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.EqualValues(t, 6, rows[0].Size)
}

func TestLocationScanOfALogBeingWritten(t *testing.T) {
	// On a busy host the log can stand still for as long as its read takes, which says nothing.
	for attempt := 0; !scanLogBeingWritten(t); attempt++ {
		require.Less(t, attempt, 20, "the log never grew during its read")
	}
}

// scanLogBeingWritten scans a Location while a program appends to a log there, and reports whether the log
// grew before its read ended.
func scanLogBeingWritten(t *testing.T) bool {
	exe, source := setupAnalyze(t)
	writeAnalyzeFile(t, source, "app.log", "a line of the log\n")
	writeAnalyzeFile(t, source, "steady.txt", "steady")
	filename := filepath.Join(source.RootPath, "app.log")
	require.NoError(t, os.Truncate(filename, 32<<20))
	log, err := os.OpenFile(filename, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	stop, stopped := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				stopped <- log.Close()
				return
			default:
			}
			if _, err := log.WriteString("a line of the log\n"); err != nil {
				stopped <- errors.Join(err, log.Close())
				return
			}
		}
	}()
	r := runAnalyze(t, exe, source.ID, false)
	close(stop)
	require.NoError(t, <-stopped)

	// The Scan completes whatever the log does.
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, r.Phase())
	var entry Entry
	require.NoError(t, r.db.Where("path = ?", "app.log").First(&entry).Error)
	if entry.MatchedFinding != entity.ScanFinding_SCAN_FINDING_UNREADABLE {
		return false
	}
	require.Contains(t, entry.ObservedDetail.GetFailure(), "content size mismatch")
	requireResultsMatch(t, r)

	// No hash it could compute describes the size it saw, so neither the Library nor the file itself keeps a
	// signature of the log. The file beside it is recorded.
	rows, err := exe.Lib().LocationOriginalsPage(context.Background(), source.ID, nil, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "steady.txt", rows[0].Path)
	_, status, err := signature.Read(filename)
	require.NoError(t, err)
	require.Equal(t, signature.Missing, status)
	return true
}

func TestLocationChangeFollowsReadContent(t *testing.T) {
	// The comparison after the read reports a known original by the content this Scan read, whatever
	// the read policy, a missing recorded signature or a native replacement suggested before it.
	fill, force, known := entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING,
		entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY
	unchanged, changed := entity.ScanChange_SCAN_CHANGE_UNCHANGED, entity.ScanChange_SCAN_CHANGE_CHANGED
	// keepTimes writes content to the file's own inode or, for a native replacement, to a new inode
	// renamed over it; either way the size, mode and mtime stay those the first Scan recorded.
	keepTimes := func(content string, replace bool) func(*testing.T, *library.Location) {
		return func(t *testing.T, source *library.Location) {
			filename := filepath.Join(source.RootPath, "file")
			info, err := os.Stat(filename)
			require.NoError(t, err)
			target := filename
			if replace {
				target = filepath.Join(source.RootPath, "replacement")
			}
			require.NoError(t, os.WriteFile(target, []byte(content), info.Mode()))
			require.NoError(t, os.Chtimes(target, info.ModTime(), info.ModTime()))
			require.NoError(t, os.Rename(target, filename))
		}
	}
	for _, tc := range []struct {
		name          string
		first, second entity.ScanSignaturePolicy
		mutate        func(*testing.T, *library.Location)
		native        bool
		want          entity.ScanChange
	}{
		{name: "forced read of unchanged content", first: fill, second: force, want: unchanged},
		{name: "forced read of rewritten content", first: fill, second: force, mutate: keepTimes("after!", false), want: changed},
		{name: "original without a recorded signature", first: known, second: fill, want: changed},
		{name: "native replacement with equal content", first: fill, second: fill, mutate: keepTimes("before", true), native: true, want: unchanged},
		{name: "native replacement with other content", first: fill, second: fill, mutate: keepTimes("after!", true), native: true, want: changed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			exe, source := setupAnalyze(t)
			if tc.native {
				executortest.SkipWithoutNativeIdentity(t, source.RootPath)
			}
			writeAnalyzeFile(t, source, "file", "before")
			spec := func(policy entity.ScanSignaturePolicy) *entity.ScanJobSpec {
				return &entity.ScanJobSpec{ResultPolicy: entity.ScanResultPolicy_SCAN_RESULT_POLICY_PUBLISH_ORIGINALS,
					Selections: scanLocationSelections(source.ID), SignaturePolicy: policy}
			}
			first, _ := runAnalysis(t, exe, spec(tc.first))
			require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, first.Phase())
			if tc.native {
				// A replacement is recognized only through the native identity the first Scan recorded.
				original, err := exe.Lib().GetFileLocationAtPath(ctx, source.ID, "file")
				require.NoError(t, err)
				evidence, err := exe.Lib().ReadFileTrackingKeys(ctx, []int64{original.FileID})
				require.NoError(t, err)
				require.NotEmpty(t, evidence[original.FileID], "the first Scan recorded no native identity")
			}
			if tc.mutate != nil {
				tc.mutate(t, source)
			}

			r, progress := runAnalysis(t, exe, spec(tc.second))
			require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, r.Phase())
			var entry Entry
			require.NoError(t, r.db.Where("path = ?", "file").First(&entry).Error)
			require.Equal(t, tc.want, entry.MatchedChange)
			require.EqualValues(t, map[bool]int64{true: 1}[tc.want == unchanged], progress.UnchangedCount)
			require.EqualValues(t, map[bool]int64{true: 1}[tc.want == changed], progress.ChangedCount)
			requireResultsMatch(t, r)
		})
	}
}

func TestScanSignatureCacheFollowsTheJobChoice(t *testing.T) {
	for _, tc := range []struct {
		name   string
		choice *bool
		writes bool
	}{
		{"unset writes", nil, true},
		{"explicit write", proto.Bool(true), true},
		{"skip", proto.Bool(false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Both reading policies hash the original; only the Job's choice decides the cache write.
			for _, policy := range []entity.ScanSignaturePolicy{
				entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING,
				entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ,
			} {
				exe, source := setupAnalyze(t)
				writeAnalyzeFile(t, source, "file", "content")
				reply, err := (&service{exe: exe}).Create(context.Background(), &entity.CreateScanJobRequest{Spec: &entity.ScanJobSpec{
					ResultPolicy: entity.ScanResultPolicy_SCAN_RESULT_POLICY_PUBLISH_ORIGINALS, Selections: scanLocationSelections(source.ID),
					SignaturePolicy: policy, WriteSignatureCache: tc.choice,
				}})
				require.NoError(t, err)
				require.Eventually(t, func() bool { return !exe.IsRunning(reply.Job.Id) }, 30*time.Second, 10*time.Millisecond)
				rows, err := exe.Lib().LocationOriginalsPage(context.Background(), source.ID, nil, 10)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.NotEmpty(t, signatureHash(rows[0].Signature), "the Scan read the original either way")

				entry, valid, err := signature.ReadCached(filepath.Join(source.RootPath, "file"))
				require.NoError(t, err)
				require.Equal(t, tc.writes, valid, policy.String())
				if tc.writes {
					contentSum := sha256.Sum256([]byte("content"))
					require.Equal(t, contentSum[:], entry.SHA256)
				}
			}
		})
	}
}

func TestAnalyzeRejectsUnknownPreviewPolicy(t *testing.T) {
	// Unknown Preview policies fail before creating a Job.
	exe, source := setupAnalyze(t)
	_, err := (&service{exe: exe}).Create(context.Background(), &entity.CreateScanJobRequest{Spec: &entity.ScanJobSpec{ResultPolicy: entity.ScanResultPolicy_SCAN_RESULT_POLICY_PUBLISH_ORIGINALS, Selections: scanLocationSelections(source.ID), PreviewPolicy: entity.PreviewPolicy(99)}})
	require.ErrorContains(t, err, "invalid Scan Preview policy")
}

func TestWalkSelectionUsesLocationPathGuard(t *testing.T) {
	// Explicit selections share the Executor guard: no symlink ancestor or leaf is followed.
	ctx := context.Background()
	exe, source := setupAnalyze(t)
	writeAnalyzeFile(t, source, "folder/file", "content")
	require.NoError(t, os.Symlink("folder", filepath.Join(source.RootPath, "alias")))
	require.NoError(t, os.Symlink("folder/file", filepath.Join(source.RootPath, "leaf")))
	var seen []string
	yield := func(name string, _ os.FileInfo) error {
		seen = append(seen, name)
		return nil
	}
	require.Error(t, walkSelection(ctx, exe, source, "alias/file", yield))
	require.Error(t, walkSelection(ctx, exe, source, "leaf", yield))
	require.NoError(t, walkSelection(ctx, exe, source, "folder/file", yield))
	require.Equal(t, []string{"folder/file"}, seen)
}
