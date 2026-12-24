package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/dataformat"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/sirupsen/logrus"
)

var (
	ErrBundleMissing = dataformat.ErrBundleMissing
	ErrOrphanBundle  = errors.New("job bundle has no catalog entry")
)

func (e *Executor) ReconcileStorage(ctx context.Context) error {
	// Reject unsupported formats before cleanup or reconciliation can write anything.
	if _, err := dataformat.CheckCatalog(e.db); err != nil {
		return err
	}
	if err := dataformat.CheckBundles(e.db, e.paths.Work); err != nil {
		return err
	}

	// Recovery owns incomplete creation cleanup only after format validation succeeds.
	jobsRoot := filepath.Join(e.paths.Work, "jobs")
	if err := os.MkdirAll(jobsRoot, 0o755); err != nil {
		return fmt.Errorf("create Job storage root failed, %w", err)
	}

	// Validate every catalog entry and clean only clearly incomplete creations.
	var catalog []*jobRow
	if err := e.db.WithContext(ctx).Find(&catalog).Error; err != nil {
		return fmt.Errorf("read job catalog during recovery failed, %w", err)
	}
	known := make(map[int64]struct{}, len(catalog))
	for _, job := range catalog {
		known[job.ID] = struct{}{}
		record, err := e.validateBundle(job.ID, job.Kind)
		if err != nil {
			return err
		}
		if record != nil {
			if record.Status != entity.JobStatus_JOB_STATUS_PREPARING {
				continue
			}
			if err := e.settleInterrupted(ctx, job.ID); err != nil {
				return err
			}
			continue
		}
		if err := os.Remove(e.jobWorkPath(job.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove incomplete Job bundle failed, id=%d, %w", job.ID, err)
		}
		if err := e.db.WithContext(ctx).Unscoped().Delete(&jobRow{}, job.ID).Error; err != nil {
			return fmt.Errorf("remove incomplete Job catalog entry failed, id=%d, %w", job.ID, err)
		}
		delete(known, job.ID)
	}

	// An unreferenced complete bundle may contain user data, so report it instead of deleting it.
	entries, err := os.ReadDir(jobsRoot)
	if err != nil {
		return fmt.Errorf("scan Job storage root failed, %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id, err := strconv.ParseInt(entry.Name(), 10, 64)
		if err != nil {
			continue
		}
		if _, exists := known[id]; exists {
			continue
		}
		dir := filepath.Join(jobsRoot, entry.Name())
		empty, err := bundleDirectoryEmpty(dir)
		if err != nil {
			return err
		}
		if empty {
			if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove incomplete orphan Job directory failed, path=%q, %w", dir, err)
			}
			continue
		}
		return fmt.Errorf("job_id=%d, %w", id, ErrOrphanBundle)
	}

	return nil
}

// settleInterrupted fails a Job whose preparation, Scan read or Calibration ended with the process that ran it.
// Its state would otherwise report for ever that the work goes on, with nothing left to cancel or wait for. What
// the attempt recorded stays, and nothing runs again.
func (e *Executor) settleInterrupted(ctx context.Context, jobID int64) error {
	// Creation holds the Job lock until its attempt is registered, and an attempt records its result before it ends.
	unlockJob := e.lockJob(jobID)
	defer unlockJob()
	if e.IsRunning(jobID) {
		return nil
	}
	db, closeDB, err := e.openStateDB(jobID)
	if err != nil {
		return err
	}
	defer closeDB()
	settled := db.WithContext(ctx).Model(&JobRecord{}).
		Where("id = ? AND status = ?", singletonJobID, entity.JobStatus_JOB_STATUS_PREPARING).
		Updates(map[string]any{"status": entity.JobStatus_JOB_STATUS_FAILED, "error": attemptInterrupted})
	if settled.Error != nil {
		return fmt.Errorf("settle interrupted Job failed, id=%d, %w", jobID, settled.Error)
	}
	if settled.RowsAffected > 0 {
		logrus.Warnf("Job was interrupted by the end of the service, id=%d", jobID)
		e.TouchJob(jobID)
	}
	return nil
}

// validateBundle returns the common record of a complete bundle, or nil for an empty directory.
func (e *Executor) validateBundle(jobID int64, kind entity.JobKind) (_ *JobRecord, returnErr error) {
	// Only a literally empty creation directory is eligible for automatic cleanup.
	empty, err := bundleDirectoryEmpty(e.jobWorkPath(jobID))
	if err != nil {
		return nil, err
	}
	if empty {
		return nil, nil
	}

	// CheckBundles already validated the bundle metadata; the state DB must be a real file.
	statePath := e.stateDBPath(jobID)
	info, err := os.Lstat(statePath)
	if err != nil {
		return nil, fmt.Errorf("inspect Job bundle file failed, path=%q, %w", statePath, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("Job bundle file is not regular, path=%q", statePath)
	}

	// This validation owns its state connection and reports cleanup failures with the original error.
	db, err := e.NewStateDB(context.Background(), jobID)
	if err != nil {
		return nil, fmt.Errorf("job_id=%d, %w: %v", jobID, ErrBundleMissing, err)
	}
	defer func() { returnErr = errors.Join(returnErr, resource.CloseDB(db)) }()
	record := new(JobRecord)
	if err := db.First(record, singletonJobID).Error; err != nil {
		return nil, fmt.Errorf("validate Job DB failed, id=%d, %w", jobID, err)
	}

	// Check only the manifest/configuration required by the existing durable checkpoint.
	facts, registered := jobFactsOf(kind)
	if !registered {
		return nil, fmt.Errorf("invalid Job kind in catalog, id=%d kind=%d", jobID, kind)
	}
	manifestTable := facts.ManifestTable
	if manifestTable != "" && !db.Migrator().HasTable(manifestTable) {
		return nil, fmt.Errorf("committed Job bundle is missing manifest table, id=%d table=%q", jobID, manifestTable)
	}
	if facts.ConfigRequired || record.Checkpoint == entity.JobStatus_JOB_STATUS_PREPARING {
		if !db.Migrator().HasTable("config") {
			return nil, fmt.Errorf("committed Job bundle is missing config table, id=%d", jobID)
		}
		var count int64
		if err := db.Table("config").Count(&count).Error; err != nil {
			return nil, fmt.Errorf("validate Job config failed, id=%d, %w", jobID, err)
		}
		if count != 1 {
			return nil, fmt.Errorf("committed Job bundle has invalid config count, id=%d count=%d", jobID, count)
		}
		return record, nil
	}
	// Only emptiness matters, so one row answers without counting the manifest.
	var present []int64
	if err := db.Table(manifestTable).Limit(1).Pluck("id", &present).Error; err != nil {
		return nil, fmt.Errorf("validate Job manifest failed, id=%d, %w", jobID, err)
	}
	if len(present) == 0 && record.Status != entity.JobStatus_JOB_STATUS_COMPLETED {
		return nil, fmt.Errorf("committed Job bundle has empty unfinished manifest, id=%d", jobID)
	}
	return record, nil
}

func bundleDirectoryEmpty(dir string) (empty bool, returnErr error) {
	// Inspect the path itself so a symlink cannot authorize removal of another directory.
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("path=%q, %w", dir, ErrBundleMissing)
	}
	if err != nil {
		return false, fmt.Errorf("inspect Job bundle directory failed, path=%q, %w", dir, err)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("Job bundle path is not a directory, path=%q", dir)
	}

	// One entry is enough to preserve a nonempty bundle; release the directory on every return.
	handle, err := os.Open(dir)
	if err != nil {
		return false, fmt.Errorf("open Job bundle directory failed, path=%q, %w", dir, err)
	}
	defer func() {
		if err := handle.Close(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close Job bundle directory failed, path=%q, %w", dir, err))
		}
	}()
	_, err = handle.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read Job bundle directory failed, path=%q, %w", dir, err)
	}
	return false, nil
}
