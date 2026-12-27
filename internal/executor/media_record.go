package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

// MediaRecord is the outcome of one Media operation of a Job.
type MediaRecord struct {
	// Operation is "archive", "restore" or "scan".
	Operation string
	Kind      entity.MediaKind
	Device    string
	Identity  string
	Name      string
	// MediaID is zero while the Media is not registered.
	MediaID int64
	// Mode is set for writes only.
	Mode  entity.ArchiveWriteMode
	Files int64
	Bytes int64
	// Skipped is the entries a Scan's listing skipped; zero for every other operation.
	Skipped int64
	// Err is the error that ended the operation, nil on success.
	Err error
}

// mediaRecordLine is the persisted form of a MediaRecord.
type mediaRecordLine struct {
	Time      time.Time `json:"time"`
	Operation string    `json:"operation"`
	Kind      string    `json:"kind"`
	Device    string    `json:"device"`
	Identity  string    `json:"identity"`
	Name      string    `json:"name"`
	MediaID   int64     `json:"media_id,omitempty"`
	Mode      string    `json:"mode,omitempty"`
	FileCount int64     `json:"file_count"`
	Bytes     int64     `json:"bytes"`
	Skipped   int64     `json:"skipped,omitempty"`
	Error     string    `json:"error,omitempty"`
}

func (e *Executor) mediaRecordPath(jobID int64) string {
	return filepath.Join(e.jobWorkPath(jobID), "media.jsonl")
}

// RecordMedia appends the outcome of a Media operation to the Job's troubleshooting record. A
// failure to write it is a warning: it never fails the Job.
func (e *Executor) RecordMedia(ctx context.Context, jobID int64, logger *logrus.Logger, record MediaRecord) {
	if err := appendMediaRecord(e.mediaRecordPath(jobID), record); err != nil {
		logger.WithContext(ctx).WithError(err).Warnf("write Media record failed, operation=%q identity=%q", record.Operation, record.Identity)
	}
}

// appendMediaRecord writes the record as one line in a single append, so an interrupted write
// cannot corrupt the lines before it.
func appendMediaRecord(path string, record MediaRecord) error {
	line := mediaRecordLine{
		Time: time.Now().UTC(), Operation: record.Operation, Kind: enumName(record.Kind.String(), "MEDIA_KIND_"),
		Device: record.Device, Identity: record.Identity, Name: record.Name, MediaID: record.MediaID,
		FileCount: record.Files, Bytes: record.Bytes, Skipped: record.Skipped,
	}
	if record.Mode != entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_UNSPECIFIED {
		line.Mode = enumName(record.Mode.String(), "ARCHIVE_WRITE_MODE_")
	}
	if record.Err != nil {
		line.Error = usertext.Describe(record.Err)
	}
	data, err := json.Marshal(line)
	if err != nil {
		return fmt.Errorf("encode Media record failed, %w", err)
	}

	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open Media record failed, path=%q, %w", path, err)
	}
	if _, err := file.Write(append(data, '\n')); err != nil {
		_ = file.Close()
		return fmt.Errorf("append Media record failed, path=%q, %w", path, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close Media record failed, path=%q, %w", path, err)
	}
	return nil
}

func enumName(name, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(name, prefix))
}
