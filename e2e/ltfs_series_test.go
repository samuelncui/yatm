//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type ltfsSeriesInfo struct {
	name string
	size int64
}

func (i ltfsSeriesInfo) Name() string       { return i.name }
func (i ltfsSeriesInfo) Size() int64        { return i.size }
func (i ltfsSeriesInfo) Mode() fs.FileMode  { return 0o644 }
func (i ltfsSeriesInfo) ModTime() time.Time { return time.Unix(1_700_000_000, 5) }
func (i ltfsSeriesInfo) IsDir() bool        { return false }
func (i ltfsSeriesInfo) Sys() any           { return nil }

func TestLTFSSeriesMember(t *testing.T) {
	// The Media layer writes and reads a Media series member on the official LTFS file backend: its objects
	// are files of the mounted Tape, and it is recorded from the Index LTFS captures at unmount.
	if os.Getenv("YATM_E2E_LTFS") != "1" {
		t.Skip("set YATM_E2E_LTFS=1 to run the LTFS file-backend E2E test")
	}
	for _, command := range []string{"mkltfs", "ltfs", "fusermount"} {
		_, err := exec.LookPath(command)
		require.NoErrorf(t, err, "%s is required", command)
	}
	ctx := t.Context()
	root := t.TempDir()
	work, drive := filepath.Join(root, "work"), filepath.Join(root, "tapes", "ABC001")
	require.NoError(t, os.MkdirAll(work, 0o755))
	queue := devicepkg.NewQueue()
	tapes := devicepkg.NewTapes(queue, []string{drive}, devicepkg.TapeScripts{
		Encrypt: testScript(t, "encrypt-noop.sh"), Mkfs: testScript(t, "mkfs-file.sh"), Mount: testLTFSFileMount(t),
		Umount: testScript(t, "umount-file.sh"), ReadInfo: testScript(t, "read-info-file.sh"),
	}, work)
	backends := &mediapkg.Backends{Tapes: tapes}

	// One attempt a Media operation, with the record the Library would hold.
	var stored *mediapkg.Descriptor
	attempt := func() *mediapkg.Attempt {
		leases := queue.NewLeases()
		t.Cleanup(leases.Release)
		return &mediapkg.Attempt{JobID: 1, Leases: leases, Logger: logrus.New(), Work: work,
			Media: func(context.Context, string) (*mediapkg.Descriptor, error) { return stored, nil },
			TapeDir: func(context.Context, string) (string, error) {
				directory := filepath.Join(work, "tapes", "ABC001")
				return directory, os.MkdirAll(directory, 0o755)
			},
			TapeSettings: func(context.Context, string) (*mediapkg.TapeSettings, error) {
				return &mediapkg.TapeSettings{ReadOrder: entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL}, nil
			},
			PreparedRead:        func(string, *entity.TapePreparedRead) {},
			PreparedReadPlanned: func(string, int64, entity.TapeReadOrder, string) {},
		}
	}

	payload := bytes.Repeat([]byte("parity of earlier members "), 1<<20/8)
	sum := sha256.Sum256(payload)
	series := &entity.MediaSeries{Id: 3, Name: "e2e", K: 2, M: 1, ShardSizeBytes: 64 << 20, Code: entity.SeriesCode_SERIES_CODE_CAUCHY_REED_SOLOMON_GF256}
	var parity []*entity.SeriesPlace
	var area []byte
	type copied struct {
		data    []byte
		request mediapkg.ReadRequest
	}
	var copies []copied
	write := func(number uint64, files map[string][]byte) {
		// A FORMAT starts the member; the next write continues it.
		facts := &mediapkg.SeriesWrite{Write: number, DataBytes: 128<<20 - int64(len(area)),
			Accepted: func(p []byte) error { area = append(area, p...); return nil }}
		target := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: drive, Identity: "ABC001", Name: "member",
			Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}
		if stored == nil {
			target.Mode, target.Profile = entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, entity.NewTapeProfile(nil, "")
			facts.Header = &entity.SeriesMediaHeader{Series: series, SeriesNumber: 2, WrittenAtNs: time.Now().UnixNano()}
			facts.Parity = []mediapkg.ParityShardWrite{{
				Header:  &entity.ParityShardHeader{Series: series, Group: 1, Index: 1, PayloadBytes: int64(len(payload)), PayloadSha256: hex.EncodeToString(sum[:])},
				Payload: bytes.NewReader(payload),
				Files:   func(_ context.Context, yield func([]byte) error) error { return yield([]byte(`{"type":"position"}`)) },
			}}
			facts.Register = func(_ context.Context, media *mediapkg.Descriptor, places []*entity.SeriesPlace) (*mediapkg.Descriptor, error) {
				registered := *media
				registered.ID, registered.Profile = 1, proto.Clone(media.Profile).(*entity.MediaProfile)
				registered.Profile.Series = &entity.SeriesMemberProfile{WriteState: entity.SeriesWriteState_SERIES_WRITE_STATE_WRITING}
				stored, parity = &registered, places
				return stored, nil
			}
		}
		a := attempt()
		defer a.Leases.Release()
		a.Series = facts
		backend, err := backends.ForWrite(ctx, a, target)
		require.NoError(t, err)
		session, err := backend.OpenWrite(ctx, a, target)
		require.NoError(t, err)
		refs := make(map[string]mediapkg.TargetRef)
		for name, data := range files {
			ref, err := session.Target(name, int64(len(data)))
			require.NoError(t, err)
			writer, err := ref.Content.Open(ctx, transfer.ContentMetadata{Info: ltfsSeriesInfo{name: name, size: int64(len(data))}})
			require.NoError(t, err)
			require.NoError(t, writer.WriteOwned(data, func() {}))
			hash := sha256.Sum256(data)
			require.NoError(t, writer.Finish(hash[:], nil))
			refs[name] = ref
		}
		result, err := session.Finalize(ctx, nil)
		require.NoError(t, err)
		require.NoError(t, result.Stop)
		require.NotNil(t, result.DataObject)
		stored.Profile.Series.DataObjects = append(stored.Profile.Series.DataObjects, result.DataObject)
		require.EqualValues(t, len(area), stored.Profile.Series.DataAreaBytes(), "the Index lists all that was written")
		for name, ref := range refs {
			staged, size := ref.Position()
			position, err := result.FinalizeStorage(staged, size)
			require.NoError(t, err)
			require.NotNil(t, position)
			copies = append(copies, copied{data: files[name], request: mediapkg.ReadRequest{Path: name, Storage: position, StoredSize: size}})
		}
	}
	write(1, map[string][]byte{"photos/a.bin": bytes.Repeat([]byte("a"), 3<<20), "photos/empty": nil})
	write(2, map[string][]byte{"photos/b.bin": bytes.Repeat([]byte("bcd"), 700*1024)})

	// Read it back as the recorded member, then as a Tape the Library does not know.
	for _, recorded := range []bool{true, false} {
		media := *stored
		if !recorded {
			media.ID, media.Profile = 0, proto.Clone(stored.Profile).(*entity.MediaProfile)
			media.Profile.Series = nil
		}
		a := attempt()
		require.NoError(t, tapes.Acquire(ctx, a.Leases, drive, nil))
		identified, err := tapes.Identify(ctx, a.Leases, drive, a.Logger)
		require.NoError(t, err)
		backend, err := backends.For(media.Kind, media.Profile)
		require.NoError(t, err)
		read, err := backend.OpenRead(ctx, a, &entity.ReadMediaTarget{Kind: media.Kind, Device: drive}, &media, identified)
		require.NoError(t, err)
		header, err := mediapkg.ReadSeriesHeader(ctx, read)
		require.NoError(t, err)
		require.Equal(t, "ABC001", header.MediaIdentity)
		_, err = mediapkg.CheckParityShard(ctx, read, parity[0], nil)
		require.NoError(t, err)
		pieces, err := stored.Profile.Series.DataAreaRange(1000, int64(len(area))-2000)
		require.NoError(t, err)
		require.Len(t, pieces, 2)
		var raw []byte
		for _, piece := range pieces {
			reader, err := mediapkg.ReadDataArea(ctx, read, piece)
			require.NoError(t, err)
			content, err := io.ReadAll(reader)
			require.NoError(t, errors.Join(err, reader.Close()))
			raw = append(raw, content...)
		}
		require.True(t, bytes.Equal(area[1000:len(area)-1000], raw))
		var listed int
		require.NoError(t, read.WalkInventory(ctx, nil, func(entry *mediapkg.InventoryEntry) error {
			require.NoError(t, entry.Err)
			listed++
			return nil
		}))
		require.Equal(t, len(copies), listed)
		for _, value := range copies {
			ref, err := read.Source(value.request)
			require.NoError(t, err)
			file, err := ref.Content.Open(ctx)
			require.NoError(t, err)
			content, err := io.ReadAll(file)
			require.NoError(t, errors.Join(err, file.Close()))
			require.True(t, bytes.Equal(value.data, content))
		}
		_, err = read.Finalize(ctx, nil)
		require.NoError(t, err)
		a.Leases.Release()
	}
}
