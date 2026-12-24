package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/dataformat"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestFailedJobCleanupReportsRemovalFailure(t *testing.T) {
	// A bundle that cannot be removed does not stop the remaining catalog removals.
	if os.Geteuid() == 0 {
		t.Skip("permission fixture requires an unprivileged user")
	}
	exe := setupTestExecutor(t)
	job := createTestCatalogJob(t, exe, entity.JobKind_JOB_KIND_UNSPECIFIED)
	path := exe.jobWorkPath(job.ID)
	require.NoError(t, os.MkdirAll(path, 0700))
	parent := filepath.Dir(path)
	t.Cleanup(func() { require.NoError(t, os.Chmod(parent, 0700)) })
	require.NoError(t, os.Chmod(parent, 0500))

	// The caller receives the bundle failure after the catalog entry is removed.
	err := exe.cleanupFailedJob(context.Background(), job.ID)
	require.ErrorIs(t, err, os.ErrPermission)
	var count int64
	require.NoError(t, exe.db.Unscoped().Model(&jobRow{}).Where("id = ?", job.ID).Count(&count).Error)
	require.Zero(t, count)
	require.DirExists(t, path)

	// A later attempt removes the retained bundle.
	require.NoError(t, os.Chmod(parent, 0700))
	require.NoError(t, exe.cleanupFailedJob(context.Background(), job.ID))
	require.NoDirExists(t, path)
}

type cleanupFailureRunner struct {
	testRunner
	failure error
}

func (r *cleanupFailureRunner) Close() error { return r.failure }

func TestFailedJobCleanupRetainsRunnerOnCloseFailure(t *testing.T) {
	// Retain failed construction resources while their owner reports an unsettled close.
	exe := setupTestExecutor(t)
	job := createTestCatalogJob(t, exe, entity.JobKind_JOB_KIND_UNSPECIFIED)
	failure := errors.New("runner close failed")
	runner := &cleanupFailureRunner{failure: failure}
	exe.runners[job.ID] = runner
	require.NoError(t, os.MkdirAll(exe.jobWorkPath(job.ID), 0700))

	// A successful explicit cleanup can subsequently release the same runner and bundle.
	require.ErrorIs(t, exe.cleanupFailedJob(context.Background(), job.ID), failure)
	require.Same(t, runner, exe.runners[job.ID])
	require.DirExists(t, exe.jobWorkPath(job.ID))
	runner.failure = nil
	require.NoError(t, exe.cleanupFailedJob(context.Background(), job.ID))
	require.NotContains(t, exe.runners, job.ID)
	require.NoDirExists(t, exe.jobWorkPath(job.ID))
}

func TestDeleteJobRetainsRunnerOnCloseFailure(t *testing.T) {
	exe := setupTestExecutor(t)
	job := waitJobStatus(t, exe, createTestJob(t, exe, entity.JobKind_JOB_KIND_ARCHIVE, 0).ID, entity.JobStatus_JOB_STATUS_READY)
	old := exe.removeRunner(job.ID)
	require.NoError(t, old.Close())
	failure := errors.New("owned cleanup failed")
	runner := &cleanupFailureRunner{failure: failure}
	exe.runners[job.ID] = runner
	_, err := exe.DeleteJobs(context.Background(), false, job.ID)
	require.ErrorIs(t, err, failure)
	require.Same(t, runner, exe.runners[job.ID])
	require.FileExists(t, exe.stateDBPath(job.ID))
	runner.failure = nil
	_, err = exe.DeleteJobs(context.Background(), false, job.ID)
	require.NoError(t, err)
	require.NotContains(t, exe.runners, job.ID)
}

func TestDeleteJobTombstonesWhenShutdownInterruptsIt(t *testing.T) {
	// Server shutdown cancels the delete's context once the bundle is gone, before the tombstone.
	exe := setupTestExecutor(t)
	job := waitJobStatus(t, exe, createTestJob(t, exe, entity.JobKind_JOB_KIND_ARCHIVE, 0).ID, entity.JobStatus_JOB_STATUS_READY)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, exe.db.Callback().Update().Before("gorm:update").Register("test:shutdown", func(*gorm.DB) {
		if _, err := os.Lstat(exe.jobWorkPath(job.ID)); errors.Is(err, os.ErrNotExist) {
			cancel()
		}
	}))
	t.Cleanup(func() { _ = exe.db.Callback().Update().Remove("test:shutdown") })

	// The row never stays live without its bundle, which the next start would refuse.
	_, err := exe.DeleteJobs(ctx, false, job.ID)
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	_, err = exe.GetJob(context.Background(), job.ID)
	require.ErrorIs(t, err, ErrJobNotFound)
	require.NoError(t, dataformat.CheckBundles(exe.db, exe.paths.Work))
}

func TestDeleteJobNeedsTheParityScratchDirectoryOnlyForARestore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission fixture requires an unprivileged user")
	}
	ctx := t.Context()
	exe := setupTestExecutor(t)
	scratch := t.TempDir()
	exe.paths.DataShardScratch, exe.paths.ParityShardScratch = scratch, scratch
	archive := waitJobStatus(t, exe, createTestJob(t, exe, entity.JobKind_JOB_KIND_ARCHIVE, 0).ID, entity.JobStatus_JOB_STATUS_READY)
	restore := waitJobStatus(t, exe, createTestJob(t, exe, entity.JobKind_JOB_KIND_RESTORE, 0).ID, entity.JobStatus_JOB_STATUS_FAILED)
	results := exe.RestoreScratch(restore.ID)
	require.NoError(t, os.Mkdir(results, 0o700))
	t.Cleanup(func() { require.NoError(t, os.Chmod(scratch, 0o700)) })
	require.NoError(t, os.Chmod(scratch, 0))

	// Only a Restore can have left intermediate results there, and keeps its record until they are gone.
	_, err := exe.DeleteJobs(ctx, false, archive.ID)
	require.NoError(t, err)
	_, err = exe.DeleteJobs(ctx, false, restore.ID)
	require.ErrorIs(t, err, os.ErrPermission)
	require.DirExists(t, exe.jobWorkPath(restore.ID))
	require.NoError(t, os.Chmod(scratch, 0o700))
	_, err = exe.DeleteJobs(ctx, false, restore.ID)
	require.NoError(t, err)
	require.NoDirExists(t, results)
}
