package archive

import (
	"fmt"
	"io/fs"
	"syscall"
	"testing"

	"github.com/samuelncui/acp"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/stretchr/testify/require"
)

func TestArchiveCopyFailureSidesDecideTheStop(t *testing.T) {
	// A failed original never stops writing; a failed Media write does, unless the target refused
	// only the file's own name. Every item keeps its PENDING row either way.
	sourceEIO := fmt.Errorf("%w, %w", acp.ErrSourceRead, &fs.PathError{Op: "read", Path: "/source/file.txt", Err: syscall.EIO})
	targetEIO := &fs.PathError{Op: "write", Path: "/volume/file.txt", Err: syscall.EIO}
	for _, test := range []struct {
		name    string
		result  acp.Result
		stopErr error
	}{
		{"source failure inside the target error", acp.Result{Targets: []acp.TargetResult{{Path: "file.txt", Err: sourceEIO}}}, nil},
		{"source failure of the item", acp.Result{Err: &fs.PathError{Op: "open", Path: "/source/file.txt", Err: syscall.ENOENT}}, nil},
		{"Media write I/O error", acp.Result{Targets: []acp.TargetResult{{Path: "file.txt", Err: targetEIO}}}, syscall.EIO},
		{"read-only Media", acp.Result{Targets: []acp.TargetResult{{Path: "file.txt", Err: acp.ErrTargetDropToReadonly}}}, acp.ErrTargetDropToReadonly},
		{"existing name", acp.Result{Targets: []acp.TargetResult{{Path: "file.txt", Err: fs.ErrExist}}}, nil},
		{"name too long", acp.Result{Targets: []acp.TargetResult{{Path: "file.txt", Err: syscall.ENAMETOOLONG}}}, nil},
		{"settled endpoint refusal", acp.Result{Targets: []acp.TargetResult{{Path: "file.txt",
			Err: fmt.Errorf("%w, unsupported tar member path", acp.ErrMemberSettled)}}}, nil},
		{"no space keeps the capacity rule", acp.Result{Targets: []acp.TargetResult{{Path: "file.txt", Err: acp.ErrTargetNoSpace}}}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner := newItemTestRunner(t, &Item{
				ID: 1, Status: entity.CopyStatus_COPY_STATUS_PENDING, Size: 4, TargetPath: "file.txt",
				Data: &entity.ArchiveManifestFile{SourcePath: "/source/file.txt"},
			})
			reporter := startTestReporter(t, runner)
			test.result.Job = &copyItem{runner: runner, item: runnerItem(t, runner, 1), mediaTarget: mediapkg.TargetRef{Path: "file.txt"}}
			err := reporter.onResults([]acp.Result{test.result})
			if test.stopErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, test.stopErr)
				require.ErrorContains(t, err, "archive Media write failed")
			}
			_ = reporter.Close()
			require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, readItemStatus(t, runner, 1))
			// Every failed target, a settled member included, is a file failure the attempt reports after
			// Finalize; an item ACP could not process stays pending without one.
			if test.result.Err == nil {
				require.Error(t, reporter.err())
			} else {
				require.NoError(t, reporter.err())
			}
		})
	}
}

func TestArchiveStopsAfterConsecutiveSourceIOFailures(t *testing.T) {
	items := make([]*Item, executor.ReadFailureLimit)
	for i := range items {
		items[i] = &Item{ID: int64(i + 1), Status: entity.CopyStatus_COPY_STATUS_PENDING, Size: 4,
			TargetPath: fmt.Sprintf("file-%02d.txt", i), Data: &entity.ArchiveManifestFile{SourcePath: fmt.Sprintf("/source/file-%02d.txt", i)}}
	}
	runner := newItemTestRunner(t, items...)
	reporter := startTestReporter(t, runner)
	sourceEIO := fmt.Errorf("%w, %w", acp.ErrSourceRead, syscall.EIO)
	for i, item := range items {
		target := &copyItem{runner: runner, item: runnerItem(t, runner, item.ID), mediaTarget: mediapkg.TargetRef{Path: item.TargetPath}}
		reporter.failures.Issue([]acp.Item{target})
		err := reporter.onResults([]acp.Result{{Job: target, Targets: []acp.TargetResult{{Path: item.TargetPath, Err: sourceEIO}}}})
		if i < len(items)-1 {
			require.NoError(t, err, i)
			continue
		}
		require.ErrorIs(t, err, executor.ErrReadFailureLimit)
	}
}

func TestArchiveFileFailureKeepsALaterNoSpace(t *testing.T) {
	// The first failed file stays the attempt's reason, but a later file that found the Media full
	// still reaches Finalize and the capacity checkpoint as a no-space outcome.
	items := []*Item{
		{ID: 1, Status: entity.CopyStatus_COPY_STATUS_PENDING, Size: 4, TargetPath: "a.txt", Data: &entity.ArchiveManifestFile{SourcePath: "/source/a.txt"}},
		{ID: 2, Status: entity.CopyStatus_COPY_STATUS_PENDING, Size: 4, TargetPath: "b.txt", Data: &entity.ArchiveManifestFile{SourcePath: "/source/b.txt"}},
	}
	runner := newItemTestRunner(t, items...)
	reporter := startTestReporter(t, runner)
	sourceEIO := fmt.Errorf("%w, %w", acp.ErrSourceRead, syscall.EIO)
	for _, test := range []struct {
		id  int64
		err error
	}{{1, sourceEIO}, {2, acp.ErrTargetNoSpace}} {
		target := &copyItem{runner: runner, item: runnerItem(t, runner, test.id), mediaTarget: mediapkg.TargetRef{Path: items[test.id-1].TargetPath}}
		require.NoError(t, reporter.onResults([]acp.Result{{Job: target, Targets: []acp.TargetResult{{Path: items[test.id-1].TargetPath, Err: test.err}}}}))
	}
	require.NoError(t, reporter.Close())
	require.ErrorIs(t, reporter.err(), syscall.EIO)
	require.True(t, mediapkg.IsTargetNoSpace(reporter.err()), "the later no-space outcome is kept: %v", reporter.err())
}
