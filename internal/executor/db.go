package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/dataformat"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

func (e *Executor) createBundle(
	ctx context.Context,
	job *Job,
	record *JobRecord,
	initialize func(*gorm.DB) error,
) error {
	// Create the complete directory layout before exposing runner resources.
	dir, err := e.EnsureJobWorkPath(ctx, job.ID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "tapes"), 0o755); err != nil {
		return fmt.Errorf("create job Tape directory failed, %w", err)
	}

	// Persist immutable bundle identity as a small JSON file.
	metadata, err := json.Marshal(dataformat.NewBundle(job.ID, job.CreatedAtNS))
	if err != nil {
		return fmt.Errorf("encode job metadata failed, id=%d, %w", job.ID, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "job.json"), metadata, 0o644); err != nil {
		return fmt.Errorf("write job metadata failed, id=%d, %w", job.ID, err)
	}

	// Initialize the singleton common record before kind-specific tables.
	db, err := resource.OpenWALSQLite(e.stateDBPath(job.ID))
	if err != nil {
		return fmt.Errorf("create Job DB failed, id=%d, %w", job.ID, err)
	}
	defer resource.CloseDB(db)
	if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.AutoMigrate(&JobRecord{}); err != nil {
			return fmt.Errorf("create common schema failed, %w", err)
		}
		if err := tx.Create(record).Error; err != nil {
			return fmt.Errorf("create common record failed, %w", err)
		}
		if err := initialize(tx); err != nil {
			return fmt.Errorf("initialize typed schema failed, %w", err)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("create Job DB failed, id=%d, %w", job.ID, err)
	}
	return nil
}

func (e *Executor) NewStateDB(_ context.Context, jobID int64) (*gorm.DB, error) {
	// Opening existing state must not turn an unsupported bundle into a current one.
	if err := dataformat.CheckBundle(e.jobWorkPath(jobID), jobID); err != nil {
		return nil, err
	}
	if _, err := os.Stat(e.stateDBPath(jobID)); err != nil {
		return nil, fmt.Errorf("open Job DB failed, id=%d, %w", jobID, err)
	}
	db, err := resource.OpenWALSQLite(e.stateDBPath(jobID))
	if err != nil {
		return nil, fmt.Errorf("open Job DB failed, id=%d, %w", jobID, err)
	}
	return db, nil
}

func (e *Executor) openStateDB(jobID int64) (*gorm.DB, func(), error) {
	db, err := e.NewStateDB(context.Background(), jobID)
	if err != nil {
		return nil, nil, err
	}
	return db, func() { _ = resource.CloseDB(db) }, nil
}

func (e *Executor) stateDBPath(jobID int64) string {
	return filepath.Join(e.jobWorkPath(jobID), "state.db")
}

// UpdateJobStatus moves the Job record's status and checkpoint from one state to another inside
// the caller's transaction, in the same order as Executor.UpdateJobStatus; a record in any other
// state is left unchanged.
func UpdateJobStatus(tx *gorm.DB, from, to entity.JobStatus) error {
	return tx.Model(&JobRecord{}).Where("id = ? AND status = ?", singletonJobID, from).
		Updates(map[string]any{"status": to, "checkpoint": to}).Error
}

// ReadJobStatus returns the committed status of the Job record in a Job state database.
func ReadJobStatus(ctx context.Context, db *gorm.DB) (entity.JobStatus, error) {
	record := new(JobRecord)
	if err := db.WithContext(ctx).First(record, singletonJobID).Error; err != nil {
		return entity.JobStatus_JOB_STATUS_UNSPECIFIED, err
	}
	return record.Status, nil
}
