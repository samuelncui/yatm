package archive

import (
	"fmt"
	"io/fs"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/entity"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

func TestArchiveCopyFailureSidesDecideTheStop(t *testing.T) {
	// A failed original stops writing only when its device is lost; a failed Media write does, unless the
	// target refused only the file's own name or metadata. Every item keeps its PENDING row either way.
	sourceEIO := fmt.Errorf("%w, %w", transfer.ErrSourceRead, &fs.PathError{Op: "read", Path: "/source/file.txt", Err: syscall.EIO})
	targetEIO := &fs.PathError{Op: "write", Path: "/volume/file.txt", Err: syscall.EIO}
	sourceLost := fmt.Errorf("%w, %w", transfer.ErrSourceRead, &fs.PathError{Op: "read", Path: "/source/file.txt", Err: syscall.ENODEV})
	const written, read = "archive Media write failed", "a device is unavailable"
	for _, test := range []struct {
		name    string
		result  transfer.Result
		stopErr error
		message string
	}{
		{"source failure inside the target error", transfer.Result{Targets: []transfer.TargetResult{{Path: "file.txt", Err: sourceEIO}}}, nil, ""},
		{"source failure of the item", transfer.Result{Err: &fs.PathError{Op: "open", Path: "/source/file.txt", Err: syscall.ENOENT}}, nil, ""},
		{"lost source device while reading", transfer.Result{Targets: []transfer.TargetResult{{Path: "file.txt", Err: sourceLost}}}, syscall.ENODEV, read},
		{"lost source device before the copy", transfer.Result{Err: &fs.PathError{Op: "open", Path: "/source/file.txt", Err: syscall.ENXIO}}, syscall.ENXIO, read},
		{"Media write I/O error", transfer.Result{Targets: []transfer.TargetResult{{Path: "file.txt", Err: targetEIO}}}, syscall.EIO, written},
		{"read-only Media", transfer.Result{Targets: []transfer.TargetResult{{Path: "file.txt", Err: transfer.ErrTargetDropToReadonly}}}, transfer.ErrTargetDropToReadonly, written},
		{"existing name", transfer.Result{Targets: []transfer.TargetResult{{Path: "file.txt", Err: fs.ErrExist}}}, nil, ""},
		{"name too long", transfer.Result{Targets: []transfer.TargetResult{{Path: "file.txt", Err: syscall.ENAMETOOLONG}}}, nil, ""},
		{"metadata too large", transfer.Result{Targets: []transfer.TargetResult{{Path: "file.txt", Err: transfer.ErrTargetMetadata}}}, nil, ""},
		{"settled endpoint refusal", transfer.Result{Targets: []transfer.TargetResult{{Path: "file.txt",
			Err: fmt.Errorf("%w, unsupported tar member path", transfer.ErrMemberSettled)}}}, nil, ""},
		{"no space keeps the capacity rule", transfer.Result{Targets: []transfer.TargetResult{{Path: "file.txt", Err: transfer.ErrTargetNoSpace}}}, nil, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			runner := newItemTestRunner(t, &Item{
				ID: 1, Status: entity.CopyStatus_COPY_STATUS_PENDING, Size: 4, TargetPath: "file.txt",
				Data: &entity.ArchiveManifestFile{SourcePath: "/source/file.txt"},
			})
			reporter := startTestReporter(t, runner)
			test.result.Job = &copyItem{runner: runner, item: runnerItem(t, runner, 1), mediaTarget: mediapkg.TargetRef{Path: "file.txt"}}
			err := reporter.onResults([]transfer.Result{test.result})
			if test.stopErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, test.stopErr)
				require.ErrorContains(t, err, test.message)
			}
			_ = reporter.Close()
			require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, readItemStatus(t, runner, 1))
			// Every failure, that of an original the engine could not open included, is a file failure the
			// attempt reports after Finalize.
			require.ErrorContains(t, reporter.err(), "file.txt")
		})
	}
}

func TestArchiveStopsAfterConsecutiveSourceIOFailures(t *testing.T) {
	items := make([]*Item, mediapkg.ReadFailureLimit)
	for i := range items {
		items[i] = &Item{ID: int64(i + 1), Status: entity.CopyStatus_COPY_STATUS_PENDING, Size: 4,
			TargetPath: fmt.Sprintf("file-%02d.txt", i), Data: &entity.ArchiveManifestFile{SourcePath: fmt.Sprintf("/source/file-%02d.txt", i)}}
	}
	runner := newItemTestRunner(t, items...)
	reporter := startTestReporter(t, runner)
	sourceEIO := fmt.Errorf("%w, %w", transfer.ErrSourceRead, syscall.EIO)
	for i, item := range items {
		target := &copyItem{runner: runner, item: runnerItem(t, runner, item.ID), mediaTarget: mediapkg.TargetRef{Path: item.TargetPath}}
		reporter.failures.Issue([]transfer.Item{target})
		err := reporter.onResults([]transfer.Result{{Job: target, Targets: []transfer.TargetResult{{Path: item.TargetPath, Err: sourceEIO}}}})
		if i < len(items)-1 {
			require.NoError(t, err, i)
			continue
		}
		require.ErrorIs(t, err, mediapkg.ErrReadFailureLimit)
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
	sourceEIO := fmt.Errorf("%w, %w", transfer.ErrSourceRead, syscall.EIO)
	for _, test := range []struct {
		id  int64
		err error
	}{{1, sourceEIO}, {2, transfer.ErrTargetNoSpace}} {
		target := &copyItem{runner: runner, item: runnerItem(t, runner, test.id), mediaTarget: mediapkg.TargetRef{Path: items[test.id-1].TargetPath}}
		require.NoError(t, reporter.onResults([]transfer.Result{{Job: target, Targets: []transfer.TargetResult{{Path: items[test.id-1].TargetPath, Err: test.err}}}}))
	}
	require.NoError(t, reporter.Close())
	require.ErrorIs(t, reporter.err(), syscall.EIO)
	require.True(t, mediapkg.IsTargetNoSpace(reporter.err()), "the later no-space outcome is kept: %v", reporter.err())
}
