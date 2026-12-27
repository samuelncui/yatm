package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

func (e *Executor) logPath(jobID int64) string {
	return filepath.Join(e.jobWorkPath(jobID), "job.log")
}

// JobLogWriter keeps a descriptor only during an active attempt. Idle diagnostic
// writes append through short-lived files while the cached runner keeps its counters.
type JobLogWriter struct {
	lock   sync.Mutex
	path   string
	file   *os.File
	active bool
	closed bool
}

func (e *Executor) NewLogWriter(ctx context.Context, jobID int64) (*JobLogWriter, error) {
	if _, err := e.EnsureJobWorkPath(ctx, jobID); err != nil {
		return nil, fmt.Errorf("ensure job work path failed, job_id=%d, %w", jobID, err)
	}
	path := e.logPath(jobID)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("create job log failed, path=%q, %w", path, err)
	}

	if err := file.Close(); err != nil {
		return nil, err
	}
	return &JobLogWriter{path: path}, nil
}

func (w *JobLogWriter) Write(data []byte) (int, error) {
	w.lock.Lock()
	defer w.lock.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}

	// Opening is lazy, so progress-only reads never retain a log descriptor.
	if w.file == nil {
		file, err := os.OpenFile(w.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
		if err != nil {
			return 0, err
		}
		w.file = file
	}
	n, err := w.file.Write(data)
	if !w.active {
		err = errors.Join(err, w.file.Close())
		w.file = nil
	}
	return n, err
}

func (w *JobLogWriter) setActive(active bool) error {
	w.lock.Lock()
	defer w.lock.Unlock()
	if w.closed {
		return os.ErrClosed
	}
	w.active = active
	if active || w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

func (w *JobLogWriter) Close() error {
	w.lock.Lock()
	defer w.lock.Unlock()
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// RunnerFiles are the Job bundle handles a runner owns from creation until its Close.
type RunnerFiles struct {
	DB  *gorm.DB
	Log *JobLogWriter
	// Logger writes the runner's diagnostics to both stderr and the Job log.
	Logger *logrus.Logger
}

// OpenRunnerFiles opens the Job's append log and its existing state database for a new runner.
// A failure releases whatever it already opened, so the caller owns handles only on success.
func (e *Executor) OpenRunnerFiles(ctx context.Context, jobID int64) (*RunnerFiles, error) {
	log, err := e.NewLogWriter(ctx, jobID)
	if err != nil {
		return nil, err
	}

	// Opening existing state never migrates the bundle's schema.
	db, err := e.NewStateDB(ctx, jobID)
	if err != nil {
		_ = log.Close()
		return nil, err
	}

	logger := logrus.New()
	logger.SetOutput(io.MultiWriter(os.Stderr, log))
	return &RunnerFiles{DB: db, Log: log, Logger: logger}, nil
}

// CloseRunnerFiles releases a runner's state database and log independently, reporting each failure.
func CloseRunnerFiles(db *gorm.DB, log *JobLogWriter) error {
	dbErr := resource.CloseDB(db)
	if err := log.Close(); err != nil {
		return errors.Join(dbErr, fmt.Errorf("close job log failed, %w", err))
	}
	return dbErr
}

// SetRunnerFilesActive changes descriptor retention without replacing the runner
// or its database handle. database/sql closes borrowed connections when they return.
func SetRunnerFilesActive(db *gorm.DB, log *JobLogWriter, active bool) error {
	connections, err := db.DB()
	if err != nil {
		return err
	}
	idle := 0
	if active {
		idle = 1
	}
	connections.SetMaxIdleConns(idle)
	return log.setActive(active)
}

func (e *Executor) NewLogReader(_ context.Context, jobID int64) (*os.File, error) {
	path := e.logPath(jobID)
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open job log failed, path=%q, %w", path, err)
	}

	return file, nil
}

const (
	jobLogScanBytes = 1 << 20
	jobLogReadChunk = 64 << 10
	jobLogPageLines = 200
)

// JobLogLine is one physical line, or one fragment of a longer line, of a Job log.
type JobLogLine struct {
	Offset       int64
	EndOffset    int64
	Text         string
	Level        string
	Continuation bool
	Complete     bool
}

// JobLogQuery selects one bounded region of a Job log. A nil Cursor starts at the tail for
// older reads and at the beginning for newer reads.
type JobLogQuery struct {
	Cursor *int64
	Older  bool
	Level  string
	Query  string
}

// JobLogPage is the result of one bounded read; the cursors name the next region in either direction.
type JobLogPage struct {
	Lines        []*JobLogLine
	BeforeCursor int64
	AfterCursor  int64
	HasOlder     bool
	HasNewer     bool
}

// ListLogLines reads one bounded region from the retained Job log. A missing log is an empty page.
func (e *Executor) ListLogLines(ctx context.Context, jobID int64, query JobLogQuery) (*JobLogPage, error) {
	if query.Level != "" && !validLogLevel(query.Level) {
		return nil, usertext.With(fmt.Errorf("%w: invalid log level, level=%q", ErrInvalidRequest, query.Level), "This log level does not exist. Use trace, debug, info, warning, error, fatal, or panic.")
	}

	reader, err := e.NewLogReader(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("open log failed, %w", err)
	}
	if reader == nil {
		return &JobLogPage{}, nil
	}
	defer reader.Close()
	info, err := reader.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat log failed, %w", err)
	}

	if query.Older {
		return listOlderLogLines(reader, info.Size(), query)
	}
	return listNewerLogLines(reader, info.Size(), query)
}

func listOlderLogLines(reader *os.File, size int64, query JobLogQuery) (*JobLogPage, error) {
	end := size
	if query.Cursor != nil && *query.Cursor < end {
		end = *query.Cursor
	}
	start := end
	// head holds [start, cut), the leading bytes not yet split. The lines of [cut, end) follow a
	// newline that is not the region's last byte, so older bytes never change them: each chunk is
	// split and matched once, and groups keeps their matches with the newest group first.
	cut := end
	var head []byte
	var groups [][]*JobLogLine
	whole := 0
	var matched []*JobLogLine
	for start > 0 && end-start < jobLogScanBytes {
		chunkStart := max(int64(0), start-jobLogReadChunk, end-jobLogScanBytes)
		chunk, err := readLogRegion(reader, chunkStart, start)
		if err != nil {
			return nil, err
		}
		head = append(chunk, head...)
		start = chunkStart
		if newline := bytes.IndexByte(chunk, '\n'); newline >= 0 && start+int64(newline) < end-1 {
			boundary := start + int64(newline) + 1
			spans, err := splitLogLines(reader, boundary, head[boundary-start:])
			if err != nil {
				return nil, err
			}
			group := matchingLogLines(spans, query)
			groups, whole = append(groups, group), whole+len(group)
			head, cut = head[:boundary-start], boundary
		}

		// Prefer whole lines, leaving the leading incomplete line for the next older page.
		pageStart := cut
		var leading []*JobLogLine
		if start == 0 || cut == end {
			var data []byte
			pageStart, data = olderLogBoundary(start, head)
			spans, err := splitLogLines(reader, pageStart, data)
			if err != nil {
				return nil, err
			}
			leading = matchingLogLines(spans, query)
		}
		if len(leading)+whole >= jobLogPageLines || start == 0 || end-start == jobLogScanBytes {
			matched = leading
			for i := len(groups) - 1; i >= 0; i-- {
				matched = append(matched, groups[i]...)
			}
			start = pageStart
			break
		}
	}
	if len(matched) > jobLogPageLines {
		matched = matched[len(matched)-jobLogPageLines:]
		start = matched[0].Offset
	}
	return logPage(matched, start, end, size), nil
}

func listNewerLogLines(reader *os.File, size int64, query JobLogQuery) (*JobLogPage, error) {
	start := int64(0)
	if query.Cursor != nil {
		start = min(*query.Cursor, size)
	}
	end := start
	// tail holds [cut, end), the bytes after the last newline, not yet split. The lines of
	// [start, cut) end in a newline, so newer bytes never change them: each chunk is split and
	// matched once.
	cut := start
	var tail []byte
	var whole []*JobLogLine
	var matched []*JobLogLine
	for end < size && end-start < jobLogScanBytes {
		chunkEnd := min(size, end+jobLogReadChunk, start+jobLogScanBytes)
		chunk, err := readLogRegion(reader, end, chunkEnd)
		if err != nil {
			return nil, err
		}
		tail = append(tail, chunk...)
		if newline := bytes.LastIndexByte(chunk, '\n'); newline >= 0 {
			boundary := end + int64(newline) + 1
			spans, err := splitLogLines(reader, cut, tail[:boundary-cut])
			if err != nil {
				return nil, err
			}
			whole = append(whole, matchingLogLines(spans, query)...)
			tail, cut = tail[boundary-cut:], boundary
		}
		end = chunkEnd

		// Stop on a line boundary when the next page can take the remaining bytes.
		pageEnd := cut
		var trailing []*JobLogLine
		if end == size || cut == start {
			var data []byte
			pageEnd, data = newerLogBoundary(cut, end, size, tail)
			spans, err := splitLogLines(reader, cut, data)
			if err != nil {
				return nil, err
			}
			trailing = matchingLogLines(spans, query)
		}
		if len(whole)+len(trailing) >= jobLogPageLines || end == size || end-start == jobLogScanBytes {
			matched = append(whole, trailing...)
			end = pageEnd
			break
		}
	}
	if len(matched) > jobLogPageLines {
		matched = matched[:jobLogPageLines]
		end = matched[len(matched)-1].EndOffset
	}
	return logPage(matched, start, end, size), nil
}

func olderLogBoundary(start int64, data []byte) (int64, []byte) {
	if start == 0 {
		return start, data
	}
	if newline := bytes.IndexByte(data, '\n'); newline >= 0 && newline < len(data)-1 {
		return start + int64(newline+1), data[newline+1:]
	}
	for len(data) > 0 && !utf8.RuneStart(data[0]) {
		start++
		data = data[1:]
	}
	return start, data
}

func newerLogBoundary(start, end, size int64, data []byte) (int64, []byte) {
	if end == size {
		return end, data
	}
	if newline := bytes.LastIndexByte(data, '\n'); newline >= 0 {
		return start + int64(newline+1), data[:newline+1]
	}
	for trim := 0; trim < utf8.UTFMax && len(data) > 0 && !utf8.Valid(data); trim++ {
		end--
		data = data[:len(data)-1]
	}
	return end, data
}

func readLogRegion(reader *os.File, start, end int64) ([]byte, error) {
	data := make([]byte, end-start)
	if _, err := reader.ReadAt(data, start); err != nil && err != io.EOF {
		return nil, fmt.Errorf("read log region failed, offset=%d, %w", start, err)
	}
	return data, nil
}

func splitLogLines(reader *os.File, start int64, data []byte) ([]*JobLogLine, error) {
	if len(data) == 0 {
		return nil, nil
	}
	continuation := false
	if start > 0 {
		previous := []byte{0}
		if _, err := reader.ReadAt(previous, start-1); err != nil {
			return nil, fmt.Errorf("read log line boundary failed, offset=%d, %w", start-1, err)
		}
		continuation = previous[0] != '\n'
	}

	spans := make([]*JobLogLine, 0, bytes.Count(data, []byte{'\n'})+1)
	for len(data) > 0 {
		length := bytes.IndexByte(data, '\n')
		complete := length >= 0
		if !complete {
			length = len(data)
		}
		consumed := length
		if complete {
			consumed++
		}
		end := start + int64(consumed)
		content := strings.ToValidUTF8(string(data[:length]), "�")
		spans = append(spans, &JobLogLine{
			Offset: start, EndOffset: end, Text: content, Level: logLevel(content), Continuation: continuation, Complete: complete,
		})
		start = end
		data = data[consumed:]
		continuation = false
	}
	return spans, nil
}

func logLevel(line string) string {
	for _, field := range strings.Fields(line) {
		if level, ok := strings.CutPrefix(field, "level="); ok {
			level = strings.Trim(level, "\"")
			if validLogLevel(level) {
				return level
			}
		}
	}
	return ""
}

func validLogLevel(level string) bool {
	switch level {
	case "trace", "debug", "info", "warning", "error", "fatal", "panic":
		return true
	}
	return false
}

func matchingLogLines(spans []*JobLogLine, query JobLogQuery) []*JobLogLine {
	text := strings.ToLower(query.Query)
	matched := make([]*JobLogLine, 0, min(len(spans), jobLogPageLines))
	for _, span := range spans {
		// A byte cursor can begin inside a line whose level or earlier query text is outside this
		// bounded read. Retain that continuation as context rather than silently truncating a
		// filtered line. Continuation tells the caller its filter match is not guaranteed.
		if span.Continuation {
			matched = append(matched, span)
			continue
		}
		if query.Level != "" && span.Level != query.Level {
			continue
		}
		if text != "" && !strings.Contains(strings.ToLower(span.Text), text) {
			continue
		}
		matched = append(matched, span)
	}
	return matched
}

func logPage(lines []*JobLogLine, start, end, size int64) *JobLogPage {
	return &JobLogPage{Lines: lines, BeforeCursor: start, AfterCursor: end, HasOlder: start > 0, HasNewer: end < size}
}
