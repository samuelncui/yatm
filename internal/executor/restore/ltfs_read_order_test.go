package restore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type ltfsNativeRestoreSession struct {
	media.ReadSession
	provider media.ReadOrderProvider
	root     string
	resolved []string
	// starts are the order keys the mounted LTFS reports; a path without one reports err.
	starts map[string][]byte
	err    error
	asked  []string
}

func (*ltfsNativeRestoreSession) Capabilities() media.Capabilities {
	return media.Capabilities{Read: media.AccessSequential}
}

func (s *ltfsNativeRestoreSession) ReadOrder(context.Context) (media.ReadOrderProvider, string, error) {
	return s.provider, "", nil
}

func (s *ltfsNativeRestoreSession) Source(request media.ReadRequest) (media.SourceRef, error) {
	s.resolved = append(s.resolved, request.Path)
	return media.SourceRef{Path: filepath.Join(s.root, request.Path)}, nil
}

func (s *ltfsNativeRestoreSession) OrderKey(request media.ReadRequest) ([]byte, error) {
	path := request.Path
	s.asked = append(s.asked, path)
	if key, ok := s.starts[path]; ok {
		return key, nil
	}
	return nil, s.err
}

// ltfsStartKey is the order key of a first block at block of partition q.
func ltfsStartKey(block uint64) []byte {
	return entity.StorageOrder((&entity.LtfsMetadata{Extents: []*entity.LtfsExtent{{Partition: "q", StartBlock: block}}}).Pack())
}

// ltfsRestoreProvider is the real LTFS provider over a two-wrap model of partition q.
func ltfsRestoreProvider(t *testing.T) media.ReadOrderProvider {
	t.Helper()
	model, err := media.NewReadCostModel(media.ReadModelProfile{ID: "LTFS Restore fixture",
		SnapshotValid: func() bool { return true },
		BOT:           map[uint32]uint64{1: 0}, Coefficients: media.ReadModelCoefficients{Seek: 1000},
		Wraps: []media.ReadModelWrap{
			{Partition: 1, Wrap: 0, Full: true, Endpoint: proto.Uint64(100), Direction: media.ReadWrapForward},
			{Partition: 1, Wrap: 1, Full: true, Endpoint: proto.Uint64(200), Direction: media.ReadWrapReverse},
		}})
	require.NoError(t, err)
	provider, reason := media.NewLTFSReadOrderProvider(media.LTFSReadOptions{BlockBytes: 262144,
		Compression: proto.Bool(false), Partitions: map[string]uint32{"q": 1}, Model: model,
		Completion: &media.ReadCompletion{FullSpanSeconds: 1000},
		DataEnd:    &entity.TapeBytePosition{Partition: 1, LogicalObject: 200}})
	require.NotNil(t, provider, reason)
	return provider
}

// consumeLTFSRestore feeds the Media's pending copies through the production Restore feeder and
// returns the attempt's error.
func consumeLTFSRestore(t *testing.T, runner *jobRestoreRunner, session *ltfsNativeRestoreSession, mediaID int64, batch int) error {
	t.Helper()
	buffer := startTestBuffer(t, runner)
	items := &copyItems{failures: new(media.ReadFailures), runner: runner, mediaID: mediaID, session: session, batch: batch}
	engine, err := transfer.NewStream(t.Context(), buffer.onResults, transfer.WithHashPolicy(transfer.HashReadRefresh),
		transfer.Overwrite(true), transfer.SetFromDevice(media.DeviceOptions(media.AccessSequential)...),
		transfer.WithResultBatch(100), transfer.WithResultBuffer(100), transfer.WithResultFlushInterval(time.Hour))
	require.NoError(t, err)
	return errors.Join(items.consume(t.Context(), engine), buffer.Close())
}

func TestRestoreConsumesLTFSProviderSequenceAsNativePaths(t *testing.T) {
	for _, batch := range []int{1, 3} {
		for _, recorded := range []bool{true, false} {
			t.Run(strconv.Itoa(batch)+"/recorded-extents="+strconv.FormatBool(recorded), func(t *testing.T) {
				// Recorded fragmented extents are planned; copies without them follow the starts the
				// mounted LTFS reports. The engine still opens ordinary native files; the empty file has no start
				// and is read like the others.
				files := map[string][]byte{"a": []byte("aa"), "b": []byte("b"), "c": []byte("c"), "d": []byte("d"), "empty": {}}
				runner, _, copies := setupVolumeRestore(t, "ltfs-native", files)
				session := &ltfsNativeRestoreSession{root: t.TempDir(), provider: ltfsRestoreProvider(t), starts: map[string][]byte{}}
				starts := map[string]uint64{"a": 10, "b": 20, "c": 80, "d": 120}
				for _, copy := range copies {
					require.NoError(t, os.WriteFile(filepath.Join(session.root, copy.MediaPath), files[copy.MediaPath], 0600))
					if copy.MediaPath == "empty" {
						session.starts["empty"] = []byte{}
						continue
					}
					row := Copy{PlacementOrder: []byte{}, PlacementDetail: &entity.RestoreCopyPlacement{}}
					if recorded {
						metadata := &entity.LtfsMetadata{Extents: []*entity.LtfsExtent{{Partition: "q",
							StartBlock: starts[copy.MediaPath], ByteCount: 1}}}
						if copy.MediaPath == "a" {
							metadata.Extents = append(metadata.Extents, &entity.LtfsExtent{Partition: "q", StartBlock: 79, ByteCount: 1, FileOffsetBytes: 1})
						}
						row = Copy{PlacementOrder: ltfsStartKey(starts[copy.MediaPath]), PlacementDetail: &entity.RestoreCopyPlacement{StorageMetadata: metadata.Pack()}}
					} else {
						session.starts[copy.MediaPath] = ltfsStartKey(starts[copy.MediaPath])
					}
					require.NoError(t, runner.db.Model(&Copy{}).Where("id = ?", copy.ID).
						Select("placement_order", "placement_detail").Updates(&row).Error)
				}

				// The production Restore feeder submits the same complete order across different engine batch sizes.
				require.NoError(t, consumeLTFSRestore(t, runner, session, copies[0].MediaID, batch))
				if recorded {
					require.ElementsMatch(t, []string{"empty", "a", "c", "d", "b"}, session.resolved)
					require.Empty(t, session.asked, "recorded extents need no reported start")
				} else {
					require.Equal(t, []string{"empty", "a", "b", "c", "d"}, session.resolved, "the empty file reads first")
					require.ElementsMatch(t, []string{"empty", "a", "b", "c", "d"}, session.asked)
					var unchanged []Copy
					require.NoError(t, runner.db.Find(&unchanged).Error)
					for _, copy := range unchanged {
						require.Empty(t, copy.PlacementOrder, "reported starts do not rewrite the frozen Job")
					}
				}

				// Every output, the empty one included, awaits ordinary Media finalization.
				var outputs []File
				require.NoError(t, runner.db.Find(&outputs).Error)
				require.Len(t, outputs, 5)
				for _, output := range outputs {
					require.True(t, output.staged())
					require.False(t, output.ResultCompleted)
					require.False(t, output.ResultDamaged)
				}
				for _, copy := range copies {
					actual, err := os.ReadFile(runner.restoreTarget(copy.TargetPath))
					require.NoError(t, err)
					require.Equal(t, files[copy.MediaPath], actual)
				}
			})
		}
	}
}

func TestRestoreFailsOnlyACopyWithoutAReportedStart(t *testing.T) {
	// A missing file fails alone; the rest still read in start order.
	files := map[string][]byte{"a": []byte("a"), "gone": []byte("g"), "b": []byte("b")}
	runner, _, copies := setupVolumeRestore(t, "ltfs-missing", files)
	session := &ltfsNativeRestoreSession{root: t.TempDir(), starts: map[string][]byte{"a": ltfsStartKey(30), "b": ltfsStartKey(5)},
		err: os.ErrNotExist}
	for _, copy := range copies {
		require.NoError(t, os.WriteFile(filepath.Join(session.root, copy.MediaPath), files[copy.MediaPath], 0600))
	}
	err := consumeLTFSRestore(t, runner, session, copies[0].MediaID, 3)
	require.ErrorIs(t, err, os.ErrNotExist, "the attempt reports the file that failed")
	require.NotErrorIs(t, err, media.ErrReadUnavailable)
	require.Equal(t, []string{"b", "a"}, session.resolved)
	gone := map[int64]bool{}
	for _, copy := range copies {
		gone[copy.ItemID] = copy.MediaPath == "gone"
	}
	var outputs []File
	require.NoError(t, runner.db.Find(&outputs).Error)
	require.Len(t, outputs, 3)
	for _, output := range outputs {
		require.Equal(t, !gone[output.ItemID], output.staged())
		if gone[output.ItemID] {
			require.Contains(t, output.ResultDetail.GetMessage(), "read Restore Media start failed")
		}
	}

	// A nonempty file without a reported start makes the read unavailable and ends the attempt.
	runner, _, copies = setupVolumeRestore(t, "ltfs-unavailable", files)
	session = &ltfsNativeRestoreSession{root: t.TempDir(), err: media.ErrReadUnavailable}
	require.ErrorIs(t, consumeLTFSRestore(t, runner, session, copies[0].MediaID, 3), media.ErrReadUnavailable)
	require.Empty(t, session.resolved)

	// An empty file without a start does not make the read unavailable and reads first.
	files = map[string][]byte{"a": []byte("a"), "empty": {}}
	runner, _, copies = setupVolumeRestore(t, "ltfs-empty-first", files)
	session = &ltfsNativeRestoreSession{root: t.TempDir(), starts: map[string][]byte{"a": ltfsStartKey(30), "empty": {}}}
	for _, copy := range copies {
		require.NoError(t, os.WriteFile(filepath.Join(session.root, copy.MediaPath), files[copy.MediaPath], 0600))
	}
	require.NoError(t, consumeLTFSRestore(t, runner, session, copies[0].MediaID, 3))
	require.Equal(t, []string{"empty", "a"}, session.resolved)

	// A nonempty file without a start still ends the attempt when an empty file sits beside it.
	runner, _, copies = setupVolumeRestore(t, "ltfs-empty-unavailable", files)
	session = &ltfsNativeRestoreSession{root: t.TempDir(), starts: map[string][]byte{"empty": {}}, err: media.ErrReadUnavailable}
	require.ErrorIs(t, consumeLTFSRestore(t, runner, session, copies[0].MediaID, 3), media.ErrReadUnavailable)
	require.Empty(t, session.resolved)
}

func (*ltfsNativeRestoreSession) ReadOrderPlanned(entity.TapeReadOrder, string) {}
