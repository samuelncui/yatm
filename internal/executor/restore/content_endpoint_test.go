package restore

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/samuelncui/yatm/entity"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

type endpointReadSession struct {
	mediapkg.ReadSession
	source *restoreContentSource
}

func (*endpointReadSession) Capabilities() mediapkg.Capabilities {
	return mediapkg.Capabilities{Read: mediapkg.AccessSequential}
}

func (*endpointReadSession) ReadOrder(ctx context.Context) (mediapkg.ReadOrderProvider, string, error) {
	return mediapkg.RandomAccessOrder{}.ReadOrder(ctx)
}

func (*endpointReadSession) ReadOrderPlanned(entity.TapeReadOrder, string) {}

func (*endpointReadSession) OrderKey(mediapkg.ReadRequest) ([]byte, error) { return nil, nil }

func (s *endpointReadSession) Source(mediapkg.ReadRequest) (mediapkg.SourceRef, error) {
	return mediapkg.SourceRef{Content: s.source}, nil
}

type restoreContentSource struct {
	content         []byte
	info            fs.FileInfo
	openErr         error
	statErr         error
	attrs           map[string][]byte
	attrsErr        error
	closeErr        error
	openFileOnError bool
	opens           atomic.Int64
	closes          atomic.Int64
}

func (s *restoreContentSource) Open(context.Context) (fs.File, error) {
	s.opens.Add(1)
	if s.openErr != nil && !s.openFileOnError {
		return nil, s.openErr
	}
	return &restoreContentReader{Reader: bytes.NewReader(s.content), source: s}, s.openErr
}

type restoreContentReader struct {
	*bytes.Reader
	source *restoreContentSource
}

func (r *restoreContentReader) Stat() (fs.FileInfo, error) { return r.source.info, r.source.statErr }

func (r *restoreContentReader) Xattrs() (map[string][]byte, error) {
	return r.source.attrs, r.source.attrsErr
}

func (r *restoreContentReader) Close() error {
	r.source.closes.Add(1)
	return r.source.closeErr
}

func TestRestoreEndpointFailureCannotPublishOrAdoptOutput(t *testing.T) {
	for _, boundary := range []string{"open", "open with file", "stat", "xattrs", "close", "stopped lane"} {
		t.Run(boundary, func(t *testing.T) {
			// Freeze a real Restore candidate, while its bytes come from a content endpoint.
			ctx := context.Background()
			content := []byte("saved content")
			runner, _, candidates := setupVolumeRestore(t, "endpoint-"+boundary, map[string][]byte{"file.txt": content})
			candidate := candidates[0]
			metadataPath := filepath.Join(t.TempDir(), "metadata")
			require.NoError(t, os.WriteFile(metadataPath, content, 0o640))
			info, err := os.Stat(metadataPath)
			require.NoError(t, err)
			failure := errors.New("invalid member " + boundary)
			source := &restoreContentSource{content: content, info: info}
			switch boundary {
			case "stopped lane":
				failure = errors.Join(mediapkg.ErrReadUnavailable, os.ErrPermission)
				source.openErr = failure
			case "open", "open with file":
				source.openErr = failure
				source.openFileOnError = boundary == "open with file"
			case "stat":
				source.statErr = failure
			case "xattrs":
				source.attrsErr = failure
			default:
				source.closeErr = failure
			}
			session := &endpointReadSession{source: source}
			transfer := func() error {
				// Drive the same pager, transfer stream and result writer as a Media attempt.
				buffer := startTestBuffer(t, runner)
				items := &copyItems{failures: new(mediapkg.ReadFailures), runner: runner, mediaID: candidate.MediaID, session: session, batch: 1}
				engine, err := transfer.NewStream(ctx, buffer.onResults, transfer.WithHashPolicy(transfer.HashReadRefresh),
					transfer.Overwrite(true), transfer.SetFromDevice(mediapkg.DeviceOptions(session.Capabilities().Read)...))
				require.NoError(t, err)
				return errors.Join(items.consume(ctx, engine), buffer.Close())
			}

			// Matching payload bytes are insufficient: failed member closure must leave no output.
			require.ErrorIs(t, transfer(), failure)
			_, err = os.Stat(runner.restoreTarget(candidate.TargetPath))
			require.ErrorIs(t, err, os.ErrNotExist)
			var output File
			require.NoError(t, runner.db.First(&output, candidate.ItemID).Error)
			require.False(t, output.staged())
			require.False(t, output.ResultCompleted)
			var stored Copy
			require.NoError(t, runner.db.First(&stored, candidate.ID).Error)
			require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, stored.Status)
			require.Equal(t, entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED, stored.HealthDetail.GetStatus())
			require.EqualValues(t, 1, source.opens.Load())
			if boundary != "open" && boundary != "stopped lane" {
				require.EqualValues(t, 1, source.closes.Load())
			}

			// The next explicit attempt transfers again instead of adopting a leaked final path.
			source.openErr, source.statErr, source.attrsErr, source.closeErr = nil, nil, nil, nil
			require.NoError(t, transfer())
			require.EqualValues(t, 2, source.opens.Load())
			actual, err := os.ReadFile(runner.restoreTarget(candidate.TargetPath))
			require.NoError(t, err)
			require.Equal(t, content, actual)
			require.NoError(t, runner.db.First(&output, candidate.ItemID).Error)
			require.True(t, output.staged())
			require.False(t, output.ResultCompleted, "Media finalization still owns Library publication")
		})
	}
}

func TestRestoreReadsEmptyFileForItsArchivedMetadata(t *testing.T) {
	// A tar member carries an empty file's xattrs only on the Media, so Restore reads the member like
	// any other file and applies its archived mode, mtime and raw empty/binary attributes.
	ctx := context.Background()
	runner, _, candidates := setupVolumeRestore(t, "empty-metadata", map[string][]byte{"empty.txt": {}})
	candidate := candidates[0]
	metadataPath := filepath.Join(t.TempDir(), "metadata")
	require.NoError(t, os.WriteFile(metadataPath, nil, 0o640))
	info, err := os.Stat(metadataPath)
	require.NoError(t, err)
	attrs := map[string][]byte{"user.empty": {}, "user.binary": {0, '\n', 255}}
	source := &restoreContentSource{info: info, attrs: attrs}
	session := &endpointReadSession{source: source}

	buffer := startTestBuffer(t, runner)
	items := &copyItems{failures: new(mediapkg.ReadFailures), runner: runner, mediaID: candidate.MediaID, session: session, batch: 1}
	engine, err := transfer.NewStream(ctx, buffer.onResults, transfer.WithHashPolicy(transfer.HashReadRefresh),
		transfer.Overwrite(true), transfer.SetFromDevice(mediapkg.DeviceOptions(session.Capabilities().Read)...))
	require.NoError(t, err)
	require.NoError(t, errors.Join(items.consume(ctx, engine), buffer.Close()))
	require.EqualValues(t, 1, source.opens.Load(), "the empty file is read through its Media")

	target := runner.restoreTarget(candidate.TargetPath)
	stat, err := os.Stat(target)
	require.NoError(t, err)
	require.Zero(t, stat.Size())
	require.Equal(t, fs.FileMode(candidate.Mode)&restoredModeBits, stat.Mode().Perm()&restoredModeBits)
	require.Equal(t, candidate.MtimeNS, stat.ModTime().UnixNano())
	for name, want := range attrs {
		value := make([]byte, 16)
		n, err := unix.Getxattr(target, name, value)
		require.NoError(t, err, name)
		require.Equal(t, want, append([]byte{}, value[:n]...), name)
	}
}
