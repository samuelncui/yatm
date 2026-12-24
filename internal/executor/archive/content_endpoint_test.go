package archive

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

type endpointWriteSession struct {
	plainWrite
	opened    map[string]transfer.ContentMetadata
	bytes     map[string]*bytes.Buffer
	completed []*mediapkg.CompletedFile
}

func (*endpointWriteSession) Capabilities() mediapkg.Capabilities {
	return mediapkg.Capabilities{Write: mediapkg.AccessSequential}
}

func (*endpointWriteSession) Media() *mediapkg.Descriptor {
	return &mediapkg.Descriptor{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ABC001"}
}

func (s *endpointWriteSession) Target(path string, _ int64) (mediapkg.TargetRef, error) {
	return mediapkg.TargetRef{Content: &archiveEndpointTarget{session: s, path: path}, MediaPath: path}, nil
}

func (s *endpointWriteSession) Finalize(context.Context, error) (*mediapkg.WriteResult, error) {
	return &mediapkg.WriteResult{Media: s.Media(),
		Inventory: func(ctx context.Context, yield func(*mediapkg.CompletedFile) error) error {
			for _, file := range s.completed {
				if err := yield(file); err != nil {
					return err
				}
			}
			return nil
		}}, nil
}

type archiveEndpointTarget struct {
	session *endpointWriteSession
	path    string
}

func (e *archiveEndpointTarget) Position() (*entity.StoragePosition, *int64) { return nil, nil }

func (e *archiveEndpointTarget) Open(_ context.Context, metadata transfer.ContentMetadata) (transfer.ContentWriter, error) {
	e.session.opened[e.path] = metadata
	e.session.bytes[e.path] = new(bytes.Buffer)
	return &archiveEndpointWriter{archiveEndpointTarget: e}, nil
}

type archiveEndpointWriter struct{ *archiveEndpointTarget }

func (w *archiveEndpointWriter) WriteOwned(data []byte, release func()) error {
	defer release()
	_, err := w.session.bytes[w.path].Write(data)
	return err
}

func (w *archiveEndpointWriter) Finish(_ []byte, cause error) error {
	if cause == nil {
		w.session.completed = append(w.session.completed, reconciliationIndexEntry(w.path, int64(w.session.bytes[w.path].Len())))
	}
	return nil
}

func TestArchiveEndpointUsesActualFactsAndFinalInventory(t *testing.T) {
	// Freeze a missing first source and two native sources whose actual size differs from the manifest.
	root := t.TempDir()
	stamp := time.Unix(1700000000, 0)
	var manifest []*Item
	for index, name := range []string{"a-missing.txt", "b-present.txt", "c-present.txt"} {
		source := filepath.Join(root, name)
		if index != 0 {
			require.NoError(t, os.WriteFile(source, []byte("actual "+name), 0640))
			require.NoError(t, os.Chtimes(source, stamp, stamp))
		}
		manifest = append(manifest, &Item{ID: int64(index + 1), Status: entity.CopyStatus_COPY_STATUS_PENDING,
			Size: 999, TargetPath: name, Data: &entity.ArchiveManifestFile{SourcePath: source, FileId: 1}})
	}
	runner := newItemTestRunner(t, manifest...)
	reporter := startTestReporter(t, runner)
	session := &endpointWriteSession{opened: make(map[string]transfer.ContentMetadata), bytes: make(map[string]*bytes.Buffer)}

	// The real engine lane feeds native sources into endpoint writers and the Archive result writer.
	stream, err := transfer.NewStream(context.Background(), reporter.onResults, transfer.WithHashPolicy(transfer.HashRead),
		transfer.SetToDevice(transfer.LinearDevice(true)))
	require.NoError(t, err)
	source := &copySource{failures: new(mediapkg.ReadFailures), reservations: new(mediapkg.Reservations), runner: runner, session: session, pageSize: 2}
	copyErr := source.consume(context.Background(), stream)
	require.NoError(t, copyErr)
	require.NoError(t, reporter.Close())
	require.ErrorContains(t, reporter.err(), "a-missing.txt")
	result, err := session.Finalize(context.Background(), copyErr)
	require.NoError(t, err)
	require.NoError(t, runner.reconcileWriteResult(context.Background(), result))

	// Failed source Open creates no member; successful endpoint results use frozen names, actual facts and the exact Media path.
	require.NotContains(t, session.opened, "a-missing.txt")
	require.Len(t, session.opened, 2)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, readItemStatus(t, runner, 1))
	for _, item := range manifest[1:] {
		actual := []byte("actual " + item.TargetPath)
		metadata := session.opened[item.TargetPath]
		require.EqualValues(t, len(actual), metadata.Info.Size())
		require.Equal(t, fs.FileMode(0640), metadata.Info.Mode().Perm())
		require.Equal(t, stamp, metadata.Info.ModTime())
		require.Equal(t, actual, session.bytes[item.TargetPath].Bytes())
		stored := runnerItem(t, runner, item.ID)
		require.Equal(t, entity.CopyStatus_COPY_STATUS_STAGED, stored.Status)
		require.Equal(t, item.TargetPath, stored.MediaPath)
		require.EqualValues(t, len(actual), stored.Result.SizeBytes)
		require.Equal(t, sha256Sum(actual), resultHash(stored.Result))
		require.NotNil(t, stored.Result.Storage)
	}
}

// settlingEndpointTarget writes members like archiveEndpointTarget but settles a failed member,
// as the tar writer does after padding it, and runs onOpen before opening a member.
type settlingEndpointTarget struct {
	*archiveEndpointTarget
	onOpen func()
}

func (e *settlingEndpointTarget) Open(ctx context.Context, metadata transfer.ContentMetadata) (transfer.ContentWriter, error) {
	if e.onOpen != nil {
		e.onOpen()
	}
	writer, err := e.archiveEndpointTarget.Open(ctx, metadata)
	return &settlingEndpointWriter{archiveEndpointWriter: writer.(*archiveEndpointWriter)}, err
}

type settlingEndpointWriter struct{ *archiveEndpointWriter }

func (w *settlingEndpointWriter) Finish(sha256 []byte, cause error) error {
	if cause != nil {
		return fmt.Errorf("%w, member padded", transfer.ErrMemberSettled)
	}
	return w.archiveEndpointWriter.Finish(sha256, nil)
}

// settlingEndpointSession runs onTarget when the copy source asks for a file's target, and gives
// that target the file's onOpen hook.
type settlingEndpointSession struct {
	*endpointWriteSession
	onTarget, onOpen map[string]func()
}

func (s *settlingEndpointSession) Target(path string, _ int64) (mediapkg.TargetRef, error) {
	if hook := s.onTarget[path]; hook != nil {
		hook()
	}
	return mediapkg.TargetRef{Content: &settlingEndpointTarget{
		archiveEndpointTarget: &archiveEndpointTarget{session: s.endpointWriteSession, path: path}, onOpen: s.onOpen[path]}, MediaPath: path}, nil
}

func TestArchiveEndpointSettledSourceFailureFailsOnlyItsFile(t *testing.T) {
	// An original that fails mid-read under an endpoint that settles the member fails only its own
	// item: the stream finishes normally and later files publish, and the attempt reports the file.
	root := t.TempDir()
	var manifest []*Item
	for index, name := range []string{"a.txt", "b-shrinks.txt", "c.txt"} {
		source := filepath.Join(root, name)
		require.NoError(t, os.WriteFile(source, []byte("content of "+name), 0o640))
		if index == 0 {
			// The first original fills the buffer memory, so the second is not read before the stream is there.
			require.NoError(t, os.Truncate(source, transfer.MinBufferMemory+1))
		}
		manifest = append(manifest, &Item{ID: int64(index + 1), Status: entity.CopyStatus_COPY_STATUS_PENDING,
			Size: 999, TargetPath: name, Data: &entity.ArchiveManifestFile{SourcePath: source, FileId: 1}})
	}
	runner := newItemTestRunner(t, manifest...)
	reporter := startTestReporter(t, runner)
	// The second original shrinks after the engine recorded its size and before it is read, so its read
	// fails mid-member. Endpoint members run one at a time, and a.txt's holds the lane until the
	// copy source asks for c.txt's target; with one row per page, that is after the engine indexed
	// b-shrinks.txt.
	open := make(chan struct{})
	session := &settlingEndpointSession{
		endpointWriteSession: &endpointWriteSession{opened: make(map[string]transfer.ContentMetadata), bytes: make(map[string]*bytes.Buffer)},
		onOpen:               map[string]func(){"a.txt": func() { <-open }},
		onTarget: map[string]func(){"c.txt": func() {
			defer close(open)
			require.NoError(t, os.Truncate(manifest[1].Data.SourcePath, 2))
		}},
	}
	stream, err := transfer.NewStream(context.Background(), reporter.onResults, transfer.WithHashPolicy(transfer.HashRead),
		transfer.SetToDevice(transfer.LinearDevice(true)), transfer.WithBufferMemory(transfer.MinBufferMemory))
	require.NoError(t, err)
	source := &copySource{failures: new(mediapkg.ReadFailures), reservations: new(mediapkg.Reservations), runner: runner, session: session, pageSize: 1}
	require.NoError(t, source.consume(context.Background(), stream))
	require.NoError(t, reporter.Close())
	require.ErrorIs(t, reporter.err(), transfer.ErrSourceRead)

	result, err := session.Finalize(context.Background(), nil)
	require.NoError(t, err)
	require.NoError(t, runner.reconcileWriteResult(context.Background(), result))
	require.Equal(t, entity.CopyStatus_COPY_STATUS_STAGED, readItemStatus(t, runner, 1))
	require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, readItemStatus(t, runner, 2))
	require.Equal(t, entity.CopyStatus_COPY_STATUS_STAGED, readItemStatus(t, runner, 3))
}
