package restore

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/media"
	"github.com/stretchr/testify/require"
)

// resolveSession fails the source resolution of the paths it has an error for.
type resolveSession struct {
	testReadSession
	errs     map[string]error
	resolved []string
}

func (s *resolveSession) Source(request media.ReadRequest) (media.SourceRef, error) {
	s.resolved = append(s.resolved, request.Path)
	if err := s.errs[request.Path]; err != nil {
		return media.SourceRef{}, err
	}
	return s.testReadSession.Source(request)
}

// newResolveFeed freezes a Restore of count files named f00, f01, ... and feeds them through a
// session that fails the resolution of the files in errs.
func newResolveFeed(t *testing.T, count, batch int, errs map[string]error) (*copyItems, *resolveSession, *jobRestoreRunner) {
	t.Helper()
	files := make(map[string][]byte, count)
	for i := range count {
		files[fmt.Sprintf("f%02d", i)] = []byte(fmt.Sprintf("content %02d", i))
	}
	runner, _, copies := setupVolumeRestore(t, "resolve", files)
	session := &resolveSession{
		testReadSession: testReadSession{root: "/media", capabilities: media.Capabilities{Read: media.AccessConcurrentRandom}},
		errs:            errs,
	}
	return &copyItems{failures: new(executor.ReadFailures), runner: runner, mediaID: copies[0].MediaID, session: session, batch: batch}, session, runner
}

// failing maps each named file to err.
func failing(err error, names ...string) map[string]error {
	errs := make(map[string]error, len(names))
	for _, name := range names {
		errs[name] = err
	}
	return errs
}

func eio(name string) error { return &fs.PathError{Op: "lstat", Path: name, Err: syscall.EIO} }

func TestRestoreSourceResolutionDeviceLossStopsTheRead(t *testing.T) {
	for _, batch := range []int{1, 3} {
		t.Run(fmt.Sprint("batch ", batch), func(t *testing.T) {
			// The file before the lost one is handed over; the lost one fails on its own and stops the
			// read, so the file after it is never resolved.
			lost := &fs.PathError{Op: "lstat", Path: "f01", Err: syscall.ENODEV}
			source, session, runner := newResolveFeed(t, 3, batch, failing(lost, "f01"))
			items, err := source.nextPage(t.Context())
			require.NoError(t, err)
			require.Len(t, items, 1)
			_, err = source.nextPage(t.Context())
			require.ErrorIs(t, err, syscall.ENODEV)
			require.ErrorContains(t, err, "a device is unavailable")
			require.Equal(t, []string{"f00", "f01"}, session.resolved)

			// The copy keeps its own failure and every copy stays pending.
			require.ErrorIs(t, source.failure, syscall.ENODEV)
			var outputs []File
			require.NoError(t, runner.db.Find(&outputs).Error)
			var messages int
			for _, output := range outputs {
				if output.ResultDetail.GetMessage() != "" {
					messages++
					require.Contains(t, output.ResultDetail.GetMessage(), "resolve Restore Media source failed")
				}
			}
			require.Equal(t, 1, messages)
			var pending int64
			require.NoError(t, runner.db.Model(&Copy{}).Where("status = ?", entity.CopyStatus_COPY_STATUS_PENDING).Count(&pending).Error)
			require.EqualValues(t, 3, pending)
		})
	}

	// A lost device on the first file stops the read before anything is handed over.
	source, session, _ := newResolveFeed(t, 3, 3, failing(syscall.ENXIO, "f00"))
	_, err := source.nextPage(t.Context())
	require.ErrorIs(t, err, syscall.ENXIO)
	require.Equal(t, []string{"f00"}, session.resolved)
}

func TestRestoreSourceResolutionIOErrorsCountInReadOrder(t *testing.T) {
	// Ten resolution failures with an I/O error in a row stop the read at the tenth.
	names := make([]string, executor.ReadFailureLimit)
	for i := range names {
		names[i] = fmt.Sprintf("f%02d", i)
	}
	errs := map[string]error{}
	for _, name := range names {
		errs[name] = eio(name)
	}
	source, session, _ := newResolveFeed(t, executor.ReadFailureLimit+2, 4, errs)
	_, err := source.nextPage(t.Context())
	require.ErrorIs(t, err, executor.ErrReadFailureLimit)
	require.Equal(t, names, session.resolved, "the files after the limit are never resolved")
	require.ErrorIs(t, source.failure, syscall.EIO)

	// One fewer is no stop: the read goes on to the files that resolve.
	delete(errs, names[len(names)-1])
	source, _, _ = newResolveFeed(t, executor.ReadFailureLimit+2, 4, errs)
	items, err := source.nextPage(t.Context())
	require.NoError(t, err)
	require.Len(t, items, 3)
}

func TestRestoreSourceResolutionRunsFollowReadOrder(t *testing.T) {
	// Nine I/O failures, a file that reads, then nine more: the file that reads separates the runs,
	// even though its result arrives after the later failures were resolved.
	errs := map[string]error{}
	for i := range 19 {
		if i != 9 {
			name := fmt.Sprintf("f%02d", i)
			errs[name] = eio(name)
		}
	}
	source, _, _ := newResolveFeed(t, 19, 100, errs)
	items, err := source.nextPage(t.Context())
	require.NoError(t, err)
	require.Len(t, items, 1)
	source.failures.Issue(items)
	_, err = source.nextPage(t.Context())
	require.ErrorIs(t, err, io.EOF)
	require.NoError(t, source.failures.Observe(items[0], nil))
}

func TestRestoreSourceResolutionOtherErrorsAreTheCopysOwn(t *testing.T) {
	// A missing path is the copy's own failure: it neither stops the read, counts, nor separates
	// two runs of I/O failures.
	errs := map[string]error{}
	for i := range executor.ReadFailureLimit + 1 {
		name := fmt.Sprintf("f%02d", i)
		errs[name] = eio(name)
	}
	errs["f05"] = &fs.PathError{Op: "lstat", Path: "f05", Err: fs.ErrNotExist}
	source, session, _ := newResolveFeed(t, 14, 4, errs)
	_, err := source.nextPage(t.Context())
	require.ErrorIs(t, err, executor.ErrReadFailureLimit)
	require.Len(t, session.resolved, executor.ReadFailureLimit+1)

	// Without I/O errors the whole manifest fails copy by copy and the read still ends normally.
	errs = map[string]error{}
	for i := range 12 {
		name := fmt.Sprintf("f%02d", i)
		errs[name] = &fs.PathError{Op: "lstat", Path: name, Err: fs.ErrNotExist}
	}
	source, session, _ = newResolveFeed(t, 12, 4, errs)
	_, err = source.nextPage(t.Context())
	require.ErrorIs(t, err, io.EOF)
	require.Len(t, session.resolved, 12)
	require.ErrorIs(t, source.failure, fs.ErrNotExist)
}

func TestRestoreStartLookupFailuresFollowTheReadRules(t *testing.T) {
	files := map[string][]byte{}
	for i := range 12 {
		files[fmt.Sprintf("f%02d", i)] = []byte(fmt.Sprintf("content %02d", i))
	}
	run := func(t *testing.T, lookup error) (*ltfsNativeRestoreSession, error) {
		runner, _, copies := setupVolumeRestore(t, "ltfs-lookup", files)
		session := &ltfsNativeRestoreSession{root: t.TempDir(), err: lookup}
		return session, consumeLTFSRestore(t, runner, session, copies[0].MediaID, 3)
	}

	// A lost device stops the read at the first lookup, and that copy keeps its message.
	runner, _, copies := setupVolumeRestore(t, "ltfs-lookup-lost", files)
	session := &ltfsNativeRestoreSession{root: t.TempDir(), err: &fs.PathError{Op: "read", Path: "f00", Err: syscall.ENODEV}}
	err := consumeLTFSRestore(t, runner, session, copies[0].MediaID, 3)
	require.ErrorIs(t, err, syscall.ENODEV)
	require.Len(t, session.asked, 1)
	require.Empty(t, session.resolved)
	var outputs []File
	require.NoError(t, runner.db.Find(&outputs).Error)
	messages := 0
	for _, file := range outputs {
		if strings.Contains(file.ResultDetail.GetMessage(), "read Restore Media start failed") {
			messages++
		}
	}
	require.Equal(t, 1, messages)

	// Ten I/O errors in a row stop it at the tenth lookup.
	session, err = run(t, syscall.EIO)
	require.ErrorIs(t, err, executor.ErrReadFailureLimit)
	require.Len(t, session.asked, executor.ReadFailureLimit)
	require.Empty(t, session.resolved)

	// A successful lookup is the device answering, so it resets the run: nine I/O errors, a lookup
	// that succeeds and the next errors do not reach the limit, and the scattered failures stay the
	// copies' own while every other copy is read.
	runner, _, copies = setupVolumeRestore(t, "ltfs-lookup-run", files)
	session = &ltfsNativeRestoreSession{root: t.TempDir(), err: syscall.EIO, starts: map[string][]byte{"f09": []byte("a"), "f11": []byte("b")}}
	for _, copy := range copies {
		require.NoError(t, os.WriteFile(filepath.Join(session.root, copy.MediaPath), files[copy.MediaPath], 0o600))
	}
	err = consumeLTFSRestore(t, runner, session, copies[0].MediaID, 3)
	require.ErrorIs(t, err, syscall.EIO)
	require.NotErrorIs(t, err, executor.ErrReadFailureLimit)
	require.Len(t, session.asked, len(files))
	require.Len(t, session.resolved, 2)

	// Any other error is the copy's own: every file is asked and fails alone.
	session, err = run(t, fs.ErrNotExist)
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.NotErrorIs(t, err, executor.ErrReadFailureLimit)
	require.Len(t, session.asked, len(files))
}
