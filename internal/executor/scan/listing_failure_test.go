package scan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

// listingEvent is one step of a listing: a file, or a directory the listing could not read.
type listingEvent struct {
	path string
	// dirErr makes the step a failed directory at path.
	dirErr error
	// signatureErr replaces the file's signature entry read with this failure.
	signatureErr error
	// startErr is the failure of the file's own facts, such as an LTFS start, that the listing reports with it.
	startErr error
	// sourceErr is the failure of resolving the file's source.
	sourceErr error
	// walkErr makes the Backend's walker itself fail at this step, as a tar or LTFS listing does.
	walkErr error
	// modTime replaces the file's modification time when it is not zero.
	modTime time.Time
	// read reports the hash of the file's content, as a listing of packed files that reads it does.
	read bool
}

// timedInfo reports another modification time than its file has.
type timedInfo struct {
	os.FileInfo
	modTime time.Time
}

func (i timedInfo) ModTime() time.Time { return i.modTime }

// eventListing lists a Volume by its events, as a mounted listing that meets failures does.
type eventListing struct {
	checkSession
	events []listingEvent
}

func (s *eventListing) Source(request mediapkg.ReadRequest) (mediapkg.SourceRef, error) {
	for _, event := range s.events {
		if event.path == request.Path && event.sourceErr != nil {
			return mediapkg.SourceRef{}, event.sourceErr
		}
	}
	return s.checkSession.Source(request)
}

func (s *eventListing) WalkInventory(ctx context.Context, content func(read int), yield func(*mediapkg.InventoryEntry) error) error {
	for _, event := range s.events {
		if event.walkErr != nil {
			return event.walkErr
		}
		if event.dirErr != nil {
			if err := yield(&mediapkg.InventoryEntry{Path: event.path, Err: event.dirErr}); err != nil {
				return err
			}
			continue
		}
		filename := filepath.Join(s.root, event.path)
		info, err := os.Stat(filename)
		if err != nil {
			return err
		}
		entry := &mediapkg.InventoryEntry{Path: event.path, Info: info}
		mediapkg.InspectCopy(filename, entry)
		if event.signatureErr != nil {
			entry.Signature = mediapkg.SignatureRead{Err: event.signatureErr}
		}
		entry.Err = event.startErr
		if event.read {
			content, err := os.ReadFile(filename)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(content)
			entry.SHA256 = sum[:]
		}
		if !event.modTime.IsZero() {
			entry.Info = timedInfo{FileInfo: entry.Info, modTime: event.modTime}
		}
		if err := yield(entry); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func eventFiles(paths ...string) []listingEvent {
	events := make([]listingEvent, len(paths))
	for i, path := range paths {
		events[i] = listingEvent{path: path}
	}
	return events
}

// eventDirectories fails count directories with an I/O error.
func eventDirectories(count int) []listingEvent {
	events := make([]listingEvent, count)
	for i := range events {
		events[i] = listingEvent{path: fmt.Sprintf("dir-%02d", i), dirErr: &os.PathError{Op: "readdir", Path: "dir", Err: syscall.EIO}}
	}
	return events
}

// listingRun is a Volume whose files all equal their recorded copies, and the runner of one Scan of it.
type listingRun struct {
	exe    *executor.Executor
	t      *testing.T
	r      *runner
	config *Config
	root   string
	media  *library.Media
	hook   *logrustest.Hook
}

func newListingRun(t *testing.T, names ...string) *listingRun {
	t.Helper()
	return newListingRunWithPreview(t, nil, names...)
}

func newListingRunWithPreview(t *testing.T, previews executor.Previewer, names ...string) *listingRun {
	t.Helper()
	ctx := context.Background()
	exe, volume, media := setupScanExecutorWithPreview(t, previews)
	modified := time.Unix(10, 0)
	var files []*library.MediaFile
	for _, name := range names {
		hash := sha256.Sum256([]byte(name))
		files = append(files, &library.MediaFile{Path: name, Size: int64(len(name)), Mode: 0o644, ModTime: modified, Hash: hash[:]})
		writeScanFile(t, volume.Root, name, []byte(name), 0o644, modified)
	}
	commitScanPositions(t, exe, media, files...)

	id, _ := createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING))
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = scanMedia(media)
	require.NoError(t, r.db.Model(&config).Update("media", config.Media).Error)
	return &listingRun{exe: exe, t: t, r: r, config: &config, root: volume.Root, media: media, hook: logrustest.NewLocal(r.logger)}
}

// run scans the events from an empty manifest and returns the Scan's result.
func (l *listingRun) run(events []listingEvent) error {
	_, err := l.runScope(events)
	return err
}

// runScope is run that also returns the scope the Scan read. Each run starts from an empty manifest
// and the checkpoint before the result is applied.
func (l *listingRun) runScope(events []listingEvent) (*Scope, error) {
	require.NoError(l.t, l.r.db.Where("1 = 1").Delete(&Entry{}).Error)
	require.NoError(l.t, l.r.db.Model(&executor.JobRecord{}).Where("id = 1").Update("checkpoint", entity.JobStatus_JOB_STATUS_PREPARING).Error)
	l.r.resetCounts()
	session := &eventListing{checkSession: checkSession{root: l.root, media: l.media,
		finalize: func(context.Context) error { return nil }}, events: events}
	scope := &Scope{}
	return scope, l.r.readMediaScope(testAttemptContext(context.Background()), l.config, scope, session)
}

// runStopped runs events whose listing stops early, and requires the Scan to fail with the stop
// after it applied what it read.
func (l *listingRun) runStopped(events []listingEvent) {
	l.t.Helper()
	err := l.run(events)
	require.Error(l.t, err)
	require.True(l.t, keepsIncompleteRead(context.Background(), err), "%v", err)
	var record executor.JobRecord
	require.NoError(l.t, l.r.db.First(&record, 1).Error)
	require.Equal(l.t, entity.JobStatus_JOB_STATUS_COMPLETED, record.Checkpoint, "the applied result is recorded")
}

// results counts the Scan's result as progress reports it.
func (l *listingRun) results() resultCounts {
	l.t.Helper()
	counts, err := l.r.countResults(context.Background())
	require.NoError(l.t, err)
	return counts
}

func (l *listingRun) rows() map[string]*Entry {
	l.t.Helper()
	var rows []*Entry
	require.NoError(l.t, l.r.db.Order("path").Find(&rows).Error)
	byPath := make(map[string]*Entry, len(rows))
	for _, row := range rows {
		byPath[row.Path] = row
	}
	return byPath
}

// requireRead fails unless the content read checked the row's copy as unchanged.
func requireRead(t *testing.T, row *Entry) {
	t.Helper()
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_UNCHANGED, row.MatchedChange, row.Path)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_MATCH, row.MatchedFinding, row.Path)
}

func TestMediaScanSkipsADirectoryTheListingCannotRead(t *testing.T) {
	// An I/O error on a directory is that directory's own failure: the listing goes on, the files it
	// listed are still read, and the recorded copies it did not report stay unread, never gone.
	l := newListingRun(t, "a.txt", "b.txt", "c.txt")
	events := append(eventFiles("a.txt"), eventDirectories(1)...)
	events = append(events, eventFiles("c.txt")...)
	require.NoError(t, l.run(events))

	rows := l.rows()
	require.Len(t, rows, 4)
	requireRead(t, rows["a.txt"])
	requireRead(t, rows["c.txt"])
	require.True(t, unreadResult(rows["b.txt"].MatchedChange, rows["b.txt"].MatchedFinding), "the copy the listing did not report is unread")
	for _, row := range rows {
		require.NotEqual(t, entity.ScanChange_SCAN_CHANGE_REMOVED, row.MatchedChange, row.Path)
	}

	// The skipped directory is an unread entry without a record, with its error as the detail.
	require.True(t, unreadResult(rows["dir-00"].MatchedChange, rows["dir-00"].MatchedFinding))
	require.Zero(t, rows["dir-00"].MatchedDetail.GetPositionId())
	require.Contains(t, rows["dir-00"].ObservedDetail.GetFailure(), "input/output error")
	require.EqualValues(t, 2, l.results().unreached, "the directory and the unlisted copy")
	require.EqualValues(t, 1, l.results().unread, "only the copy has a record")

	// The skipped directory is logged with its path and error.
	var logged bool
	for _, entry := range l.hook.AllEntries() {
		if entry.Level == logrus.WarnLevel && entry.Data["path"] == "dir-00" && entry.Data[logrus.ErrorKey] != nil {
			logged = true
		}
	}
	require.True(t, logged, "the skipped directory reaches the Job log")
}

func TestMediaScanListingStopsAfterTheReadFailureLimit(t *testing.T) {
	// Directory failures count in listing order, and a listed file resets the run.
	l := newListingRun(t, "a.txt", "b.txt", "c.txt")
	require.NoError(t, l.run(append(append(append(append(eventDirectories(mediapkg.ReadFailureLimit-1), eventFiles("a.txt")...),
		eventDirectories(mediapkg.ReadFailureLimit-1)...), eventFiles("b.txt")...), eventFiles("c.txt")...)))
	rows := l.rows()
	requireRead(t, rows["a.txt"])
	requireRead(t, rows["b.txt"])
	requireRead(t, rows["c.txt"])

	// The failure that makes the run reach the limit stops the listing: the files after it are not
	// listed, the content read does not run, and the recorded copies it did not report stay unread.
	l.runStopped(append(append(eventFiles("a.txt"), eventDirectories(mediapkg.ReadFailureLimit)...), eventFiles("b.txt", "c.txt")...))
	rows = l.rows()
	require.Len(t, rows, 3+mediapkg.ReadFailureLimit, "every skipped directory is an entry of the result, the one that stopped the listing included")
	for _, name := range []string{"b.txt", "c.txt"} {
		require.True(t, unreadResult(rows[name].MatchedChange, rows[name].MatchedFinding), name)
	}
	require.NotEqual(t, entity.ScanChange_SCAN_CHANGE_REMOVED, rows["a.txt"].MatchedChange)
}

func TestMediaScanListingCountsSignatureEntryFailures(t *testing.T) {
	// A signature entry that fails with an I/O error while the listing reads it is that file's own
	// failure and counts in the same run as the directory failures.
	names := make([]string, 0, mediapkg.ReadFailureLimit+1)
	for i := 0; i <= mediapkg.ReadFailureLimit; i++ {
		names = append(names, fmt.Sprintf("f%02d.txt", i))
	}
	l := newListingRun(t, names...)
	signatureFailure := func(path string) listingEvent {
		return listingEvent{path: path, signatureErr: &os.PathError{Op: "getxattr", Path: path, Err: syscall.EIO}}
	}

	// Five directories and five files reach the limit together; the file that reaches it keeps its
	// own finding and the next file is not listed.
	events := eventDirectories(5)
	for _, name := range names[:5] {
		events = append(events, signatureFailure(name))
	}
	events = append(events, eventFiles(names[5:]...)...)
	l.runStopped(events)
	rows := l.rows()
	require.Len(t, rows, len(names)+6, "the five skipped directories and the listing root that carries the stop are entries of the result")
	for _, name := range names[:5] {
		require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNREADABLE, rows[name].MatchedFinding, name)
	}
	for _, name := range names[5:] {
		require.True(t, unreadResult(rows[name].MatchedChange, rows[name].MatchedFinding), name)
	}

	// Fewer failures than the limit keep the listing going, and the other files are read.
	events = nil
	for _, name := range names[:mediapkg.ReadFailureLimit-1] {
		events = append(events, signatureFailure(name))
	}
	events = append(events, eventFiles(names[mediapkg.ReadFailureLimit-1:]...)...)
	require.NoError(t, l.run(events))
	rows = l.rows()
	for _, name := range names[:mediapkg.ReadFailureLimit-1] {
		require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNREADABLE, rows[name].MatchedFinding, name)
	}
	for _, name := range names[mediapkg.ReadFailureLimit-1:] {
		requireRead(t, rows[name])
	}
}

func TestMediaScanListingCountsFileStartFailures(t *testing.T) {
	// A file whose own facts the listing could not read, as an LTFS start, fails alone and counts
	// toward the limit like any other file failure.
	names := make([]string, 0, mediapkg.ReadFailureLimit+1)
	for i := 0; i <= mediapkg.ReadFailureLimit; i++ {
		names = append(names, fmt.Sprintf("f%02d.txt", i))
	}
	l := newListingRun(t, names...)
	startFailure := func(path string) listingEvent {
		return listingEvent{path: path, startErr: &os.PathError{Op: "getxattr", Path: path, Err: syscall.EIO}}
	}

	// One failure is that file's finding, and the files after it are read.
	events := append([]listingEvent{startFailure(names[0])}, eventFiles(names[1:]...)...)
	require.NoError(t, l.run(events))
	rows := l.rows()
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNREADABLE, rows[names[0]].MatchedFinding)
	for _, name := range names[1:] {
		requireRead(t, rows[name])
	}

	// A run of them reaches the limit, and the file after it is not listed.
	events = nil
	for _, name := range names[:mediapkg.ReadFailureLimit] {
		events = append(events, startFailure(name))
	}
	events = append(events, eventFiles(names[mediapkg.ReadFailureLimit])...)
	l.runStopped(events)
	rows = l.rows()
	for _, name := range names[:mediapkg.ReadFailureLimit] {
		require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNREADABLE, rows[name].MatchedFinding, name)
	}
	last := rows[names[mediapkg.ReadFailureLimit]]
	require.True(t, unreadResult(last.MatchedChange, last.MatchedFinding))
}

func TestMediaScanUnrepresentableMtimeFailsOnlyItsFile(t *testing.T) {
	l := newListingRun(t, "a.txt", "bad.txt", "c.txt")
	events := eventFiles("a.txt", "bad.txt", "c.txt")
	events[1].modTime = time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, l.run(events))

	rows := l.rows()
	require.Len(t, rows, 3)
	requireRead(t, rows["a.txt"])
	requireRead(t, rows["c.txt"])
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNREADABLE, rows["bad.txt"].MatchedFinding)
	require.Contains(t, rows["bad.txt"].ObservedDetail.GetFailure(), "outside the signed Unix nanosecond range")
}

func TestMediaScanListingStopsOnADirectoryErrorThatIsNotItsOwn(t *testing.T) {
	// A permission error, like a lost device, keeps the listing's stop: the Scan reports it and
	// leaves every recorded copy unread.
	l := newListingRun(t, "a.txt", "b.txt")
	events := append(eventFiles("a.txt"), listingEvent{path: "sub", dirErr: os.ErrPermission})
	require.ErrorIs(t, l.run(events), os.ErrPermission)
	for _, row := range l.rows() {
		require.True(t, unreadResult(row.MatchedChange, row.MatchedFinding), row.Path)
	}
}

func TestMediaScanListingStopsWhenADirectoryIsUnavailable(t *testing.T) {
	// A directory error that shows the device is gone, alone or joined with an I/O error, is not the
	// directory's own failure: the listing stops there, the directory is the only skipped entry and
	// every recorded copy is unread.
	for name, cause := range map[string]error{
		"unavailable": &os.PathError{Op: "readdir", Path: "sub", Err: syscall.ENODEV},
		"joined":      errors.Join(&os.PathError{Op: "readdir", Path: "sub", Err: syscall.EIO}, syscall.ENODEV),
	} {
		t.Run(name, func(t *testing.T) {
			l := newListingRun(t, "a.txt", "b.txt")
			scope, err := l.runScope(append(eventFiles("a.txt"), listingEvent{path: "sub", dirErr: cause}))
			require.ErrorIs(t, err, syscall.ENODEV, "the Scan applies what it read and fails")
			require.Len(t, scope.Skipped, 1)
			require.Equal(t, "sub", scope.Skipped[0].Path)
			require.True(t, scope.Unlisted)
			rows := l.rows()
			require.Len(t, rows, 3)
			for _, row := range rows {
				require.True(t, unreadResult(row.MatchedChange, row.MatchedFinding), row.Path)
			}
		})
	}
}

func TestMediaScanListingCountsSourceFailures(t *testing.T) {
	// A file whose source cannot be resolved fails alone and counts toward the limit like any file.
	names := make([]string, 0, mediapkg.ReadFailureLimit+1)
	for i := 0; i <= mediapkg.ReadFailureLimit; i++ {
		names = append(names, fmt.Sprintf("f%02d.txt", i))
	}
	l := newListingRun(t, names...)
	sourceFailure := func(path string) listingEvent {
		return listingEvent{path: path, sourceErr: &os.PathError{Op: "lstat", Path: path, Err: syscall.EIO}}
	}

	// A run of them reaches the limit, and the file after it is not listed.
	var events []listingEvent
	for _, name := range names[:mediapkg.ReadFailureLimit] {
		events = append(events, sourceFailure(name))
	}
	events = append(events, eventFiles(names[mediapkg.ReadFailureLimit])...)
	l.runStopped(events)
	rows := l.rows()
	for _, name := range names[:mediapkg.ReadFailureLimit] {
		require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNREADABLE, rows[name].MatchedFinding, name)
	}
	last := rows[names[mediapkg.ReadFailureLimit]]
	require.True(t, unreadResult(last.MatchedChange, last.MatchedFinding))

	// A listed file between them separates the runs.
	events = nil
	for _, name := range names[:mediapkg.ReadFailureLimit-1] {
		events = append(events, sourceFailure(name))
	}
	events = append(events, eventFiles(names[mediapkg.ReadFailureLimit-1])...)
	events = append(events, sourceFailure(names[mediapkg.ReadFailureLimit]))
	require.NoError(t, l.run(events))
	requireRead(t, l.rows()[names[mediapkg.ReadFailureLimit-1]])
}

func TestMediaScanSkippedDirectoryMakesTheResultIncomplete(t *testing.T) {
	skipped := listingEvent{path: "dir-00", dirErr: &os.PathError{Op: "readdir", Path: "dir-00", Err: syscall.EIO}}

	// A skipped directory leaves an unread entry even when every recorded copy was listed and the
	// only other file is new, which the applied result adds.
	l := newListingRun(t, "a.txt")
	writeScanFile(t, l.root, "new.txt", []byte("new"), 0o644, time.Unix(10, 0))
	require.NoError(t, l.run(append(append(eventFiles("a.txt"), skipped), eventFiles("new.txt")...)))
	rows := l.rows()
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_ADDED, rows["new.txt"].MatchedChange)
	counts := l.results()
	require.EqualValues(t, 1, counts.unreached, "the skipped directory makes the result incomplete")
	require.Zero(t, counts.unread, "no recorded copy was left unread")
	positions, err := l.exe.Lib().ListMediaFilePositions(context.Background(), l.media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 2)

	// A medium without a record is incomplete the same way, and applying creates its record from the
	// files read without the skipped entry.
	l = newListingRun(t, "a.txt")
	l.withoutRecord()
	require.NoError(t, l.run(append(eventFiles("a.txt"), skipped)))
	counts = l.results()
	require.EqualValues(t, 1, counts.unreached)
	require.Zero(t, counts.unread)
	require.Positive(t, l.config.Media.MediaId)
	positions, err = l.exe.Lib().ListMediaFilePositions(context.Background(), l.config.Media.MediaId, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 1)

	// A listing that skipped nothing is complete.
	l = newListingRun(t, "a.txt")
	require.NoError(t, l.run(eventFiles("a.txt")))
	require.Zero(t, l.results().unreached)
}

// withoutRecord makes the Scan's medium one the Library has no record of.
func (l *listingRun) withoutRecord() {
	l.t.Helper()
	_, err := l.exe.Lib().DeleteMedia(context.Background(), false, l.media.ID)
	require.NoError(l.t, err)
	l.config.Media = &entity.ScanMedia{Identity: l.media.Identity, Profile: l.media.Profile}
	require.NoError(l.t, l.r.db.Model(l.config).Update("media", l.config.Media).Error)
}

func TestMediaScanStoppedListingIsIncompleteWithoutARecord(t *testing.T) {
	ioErr := &os.PathError{Op: "readdir", Path: "dir", Err: syscall.EIO}
	sourceFailure := func(path string) listingEvent {
		return listingEvent{path: path, sourceErr: &os.PathError{Op: "lstat", Path: path, Err: syscall.EIO}}
	}
	names := make([]string, mediapkg.ReadFailureLimit-1)
	for i := range names {
		names[i] = fmt.Sprintf("f%02d.txt", i)
	}
	for name, test := range map[string]struct {
		events []listingEvent
		known  bool
		stop   string
	}{
		// Failed files then a directory reach the limit: the directory is where the listing stopped.
		"limit": {events: append(func() []listingEvent {
			var events []listingEvent
			for _, name := range names {
				events = append(events, sourceFailure(name))
			}
			return events
		}(), listingEvent{path: "dir", dirErr: ioErr}), stop: "dir"},
		// A lost device stops a KNOWN_ONLY listing after its first file.
		"device lost": {events: append(eventFiles("a.txt"), listingEvent{path: "sub", dirErr: &os.PathError{Op: "readdir", Path: "sub", Err: syscall.ENODEV}}), known: true, stop: "sub"},
		// An error that is not an I/O error stops the listing too.
		"not an I/O error": {events: append(eventFiles("a.txt"), listingEvent{path: "sub", dirErr: os.ErrPermission}), stop: "sub"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newListingRun(t, append([]string{"a.txt"}, names...)...)
			l.withoutRecord()
			if test.known {
				l.config.Spec.SignaturePolicy = entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY
			}
			if name == "not an I/O error" {
				require.ErrorIs(t, l.run(test.events), os.ErrPermission)
			} else {
				l.runStopped(test.events)
			}
			stopped := l.rows()[test.stop]
			require.NotNil(t, stopped, "the entry that stopped the listing is a row")
			require.True(t, unreadResult(stopped.MatchedChange, stopped.MatchedFinding))
			require.Zero(t, stopped.MatchedDetail.GetPositionId())
			require.NotEmpty(t, stopped.ObservedDetail.GetFailure())
			require.Positive(t, l.results().unreached, "the result is incomplete")
		})
	}
}

func TestMediaScanStopWithoutASkippedEntryIsCarriedByTheRoot(t *testing.T) {
	// A stop at a file that has its own row, or a failure of the Backend's walker, leaves no skipped
	// row; the listing root carries it, so a medium without a record is incomplete too.
	names := make([]string, mediapkg.ReadFailureLimit)
	for i := range names {
		names[i] = fmt.Sprintf("f%02d.txt", i)
	}
	var atLimit []listingEvent
	for _, name := range names {
		atLimit = append(atLimit, listingEvent{path: name, sourceErr: &os.PathError{Op: "lstat", Path: name, Err: syscall.EIO}})
	}
	for name, events := range map[string][]listingEvent{
		"file reaches the limit": atLimit,
		"walker error":           append(eventFiles(names[0]), listingEvent{walkErr: syscall.ENODEV}),
	} {
		t.Run(name, func(t *testing.T) {
			l := newListingRun(t, names...)
			l.withoutRecord()
			l.runStopped(events)
			root := l.rows()["."]
			require.NotNil(t, root)
			require.True(t, unreadResult(root.MatchedChange, root.MatchedFinding))
			require.Zero(t, root.MatchedDetail.GetPositionId())
			require.NotEmpty(t, root.ObservedDetail.GetFailure())
			require.Positive(t, l.results().unreached, "the result is incomplete")
		})
	}

	// A stop that left a skipped row of its own adds no root row.
	l := newListingRun(t, "a.txt")
	l.withoutRecord()
	l.runStopped(append(eventFiles("a.txt"), listingEvent{path: "sub", dirErr: &os.PathError{Op: "readdir", Path: "sub", Err: syscall.ENODEV}}))
	require.NotContains(t, l.rows(), ".")
}

func TestMediaScanAppliesContentTheStoppedListingRead(t *testing.T) {
	// A stopped listing skips the content read, so only what the listing itself read is checked.
	l := newListingRun(t, "a.txt", "b.txt", "c.txt")
	l.runStopped([]listingEvent{{path: "a.txt", read: true}, {path: "b.txt"}, {walkErr: syscall.ENODEV}})
	rows := l.rows()
	requireRead(t, rows["a.txt"])
	require.NotZero(t, rows["a.txt"].ObservedDetail.GetCheckedAtNs())
	for _, name := range []string{"b.txt", "c.txt"} {
		require.True(t, unreadResult(rows[name].MatchedChange, rows[name].MatchedFinding), name)
	}
}

func TestMediaScanSkippedEntryKeepsItsReasonAtARecordedPath(t *testing.T) {
	l := newListingRun(t, "a.txt", "b.txt")
	skipped := listingEvent{path: "b.txt", dirErr: &os.PathError{Op: "lstat", Path: "b.txt", Err: syscall.EIO}}
	require.NoError(t, l.run(append(eventFiles("a.txt"), skipped)))
	row := l.rows()["b.txt"]
	require.True(t, unreadResult(row.MatchedChange, row.MatchedFinding))
	require.NotZero(t, row.MatchedDetail.GetPositionId(), "the row is still the recorded copy's")
	require.Contains(t, row.ObservedDetail.GetFailure(), "input/output error")
}

func TestMediaScanLogsTheRootPathOfAFailedRoot(t *testing.T) {
	// The Media's root has the empty listing path: its entry is "." and the log names the opened path.
	l := newListingRun(t, "a.txt")
	root := listingEvent{dirErr: &os.PathError{Op: "open", Path: "/media/root", Err: syscall.EIO}}
	scope, err := l.runScope([]listingEvent{root})
	require.NoError(t, err)
	require.Len(t, scope.Skipped, 1)
	require.Equal(t, ".", scope.Skipped[0].Path)
	var logged bool
	for _, entry := range l.hook.AllEntries() {
		logged = logged || entry.Data["path"] == "/media/root"
	}
	require.True(t, logged)
}

func readMediaRecords(t *testing.T, exe *executor.Executor, jobID int64) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(exe.Paths().Work, "jobs", fmt.Sprint(jobID), "media.jsonl"))
	require.NoError(t, err)
	var records []map[string]any
	for _, line := range bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n")) {
		var record map[string]any
		require.NoError(t, json.Unmarshal(line, &record), string(line))
		delete(record, "time")
		records = append(records, record)
	}
	return records
}

func TestMediaScanRecordsOneLineWhenItsReadEnds(t *testing.T) {
	// A Scan that skipped a directory records the files it processed and the entries it skipped.
	l := newListingRun(t, "a.txt", "b.txt", "c.txt")
	scope, err := l.runScope(append(append(eventFiles("a.txt"), eventDirectories(1)...), eventFiles("c.txt")...))
	require.NoError(t, err)
	l.r.recordMediaScan(context.Background(), l.config, scope, &err)
	records := readMediaRecords(t, l.exe, l.r.job.ID)
	require.Equal(t, []map[string]any{{
		"operation": "scan", "kind": "volume", "device": l.config.Spec.Target.Device, "identity": l.media.Identity, "name": l.media.Name,
		"media_id": float64(l.media.ID), "file_count": float64(2), "bytes": float64(len("a.txt") + len("c.txt")), "skipped": float64(1),
	}}, records)

	// A failed read records the error that ended it and no skipped count.
	failure := errors.New("device lost")
	l.r.recordMediaScan(context.Background(), l.config, &Scope{}, &failure)
	records = readMediaRecords(t, l.exe, l.r.job.ID)
	require.Len(t, records, 2)
	require.Equal(t, "device lost", records[1]["error"])
	require.NotContains(t, records[1], "skipped")
	require.NotContains(t, records[1], "mode")
}

func TestMediaScanRecordsASuccessfulAndAFailedScan(t *testing.T) {
	// Each Scan of the Job appends one line, whatever the outcome.
	exe, volume, media := setupScanExecutor(t)
	writeScanFile(t, volume.Root, "a.txt", []byte("aaa"), 0o644, time.Unix(10, 0))
	writeScanFile(t, volume.Root, "b.txt", []byte("bb"), 0o644, time.Unix(10, 0))
	job, _ := scanVolume(t, exe, volume, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING)
	records := readMediaRecords(t, exe, job.ID)
	require.Equal(t, []map[string]any{{
		"operation": "scan", "kind": "volume", "device": volumeScanSpec(volume.Identity, 0).Target.Device, "identity": volume.Identity,
		"name": media.Name, "media_id": float64(media.ID), "file_count": float64(2), "bytes": float64(5),
	}}, records)

	// A Volume that cannot be read fails the Scan before any file: the line carries the error.
	away := filepath.Join(t.TempDir(), "away")
	require.NoError(t, os.Rename(volume.Root, away))
	id, run := createVerifyJob(t, exe, volume)
	run()
	waitVerifyIdle(t, exe, id, entity.JobStatus_JOB_STATUS_FAILED)
	records = readMediaRecords(t, exe, id)
	require.Len(t, records, 1)
	require.Equal(t, "scan", records[0]["operation"])
	require.NotEmpty(t, records[0]["error"])
	require.EqualValues(t, 0, records[0]["file_count"])
}
