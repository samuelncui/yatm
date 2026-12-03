package scan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/stretchr/testify/require"
)

// capturedFixture is a Session whose filesystem leaves a captured Index at unmount.
type capturedFixture struct {
	inventoryFixture
	index      mediapkg.FinalInventory
	indexError error
	finalized  bool
}

// Finalize returns the Index only after it, as the Index LTFS writes at unmount is. An Index that
// cannot be examined fails when consumed.
func (s *capturedFixture) Finalize(ctx context.Context, cause error) (mediapkg.FinalInventory, error) {
	s.finalized = true
	if _, err := s.inventoryFixture.Finalize(ctx, cause); err != nil {
		return nil, err
	}
	if s.indexError != nil {
		return func(context.Context, func(*mediapkg.CompletedFile) error) error { return s.indexError }, nil
	}
	return s.index, nil
}

func capturedIndexOf(files map[string]*entity.LtfsMetadata) mediapkg.FinalInventory {
	return func(_ context.Context, yield func(*mediapkg.CompletedFile) error) error {
		for path, ltfs := range files {
			if err := yield(&mediapkg.CompletedFile{Path: path, Storage: &entity.StoragePosition{Metadata: ltfs.Pack()}}); err != nil {
				return err
			}
		}
		return nil
	}
}

// scanTape runs a Media Scan of a Tape without a Library record over a session with the given
// captured Index (nil for none), and applies its result as Apply does for such a Tape: it commits
// the Media with every file the read found.
func scanTape(t *testing.T, index mediapkg.FinalInventory, indexError error) (*runner, *library.Media) {
	t.Helper()
	ctx := context.Background()
	exe, volume, _ := setupScanExecutor(t)
	modified := time.Unix(10, 0)
	writeScanFile(t, volume.Root, "plain.txt", []byte("plain"), 0o644, modified)
	writeScanFile(t, volume.Root, "unlisted.txt", []byte("unlisted"), 0o644, modified)
	writeCompressedCopy(t, filepath.Join(volume.Root, "packed.txt.yatm.zst"), []byte("packed"), compression.Zstd)
	require.NoError(t, os.Chmod(filepath.Join(volume.Root, "packed.txt.yatm.zst"), 0o644))
	require.NoError(t, os.Chtimes(filepath.Join(volume.Root, "packed.txt.yatm.zst"), modified, modified))

	id, _ := createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING))
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	tape := &library.Media{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "LTF001", Name: "LTF001",
		Profile: entity.NewTapeProfile(nil, "")}
	config.Media = &entity.ScanMedia{Identity: tape.Identity, Profile: tape.Profile}
	require.NoError(t, r.db.Model(&config).Update("media", config.Media).Error)
	session := &capturedFixture{inventoryFixture: inventoryFixture{checkSession: checkSession{root: volume.Root, media: tape},
		paths: []string{"plain.txt", "unlisted.txt", "packed.txt.yatm.zst"}, storage: &entity.StoragePosition{Order: []byte{1}}},
		index: index, indexError: indexError}
	require.NoError(t, r.readMediaScope(testAttemptContext(ctx), &config, &Scope{}, session))
	require.True(t, session.finalized)

	stored, err := exe.Lib().CommitMedia(ctx, tape, r.newMediaFiles)
	require.NoError(t, err)
	return r, stored
}

func capturedExtents(t *testing.T, r *runner, tape *library.Media) map[string]*entity.StorageMetadata {
	t.Helper()
	positions, err := r.exe.Lib().ListMediaFilePositions(context.Background(), tape.ID, "", 10)
	require.NoError(t, err)
	stored := map[string]*entity.StorageMetadata{}
	for _, position := range positions {
		stored[position.Path] = position.StorageMetadata
	}
	require.Len(t, stored, 3)
	return stored
}

func plainIndex() mediapkg.FinalInventory {
	return capturedIndexOf(map[string]*entity.LtfsMetadata{
		"plain.txt":           {Extents: []*entity.LtfsExtent{{Partition: "b", StartBlock: 10, ByteCount: 5}}},
		"packed.txt.yatm.zst": {Extents: []*entity.LtfsExtent{{Partition: "b", StartBlock: 20, ByteCount: 1}}},
		"elsewhere.txt":       {Extents: []*entity.LtfsExtent{{Partition: "b", StartBlock: 30, ByteCount: 1}}},
	})
}

func TestTapeScanLoadsTheCapturedIndexExtentsAfterUnmounting(t *testing.T) {
	r, tape := scanTape(t, plainIndex(), nil)

	// The result carries the extents of the files the Index lists, and a compressed copy keeps its algorithm.
	var rows []*Entry
	require.NoError(t, r.db.Order("path").Find(&rows).Error)
	byPath := map[string]*Entry{}
	for _, row := range rows {
		byPath[row.Path] = row
	}
	require.Len(t, byPath, 3)
	require.EqualValues(t, 10, byPath["plain.txt"].ObservedDetail.GetStorage().GetLtfs().GetExtents()[0].StartBlock)
	require.Equal(t, "zstd", byPath["packed.txt.yatm.zst"].ObservedDetail.GetStorage().GetCompression())
	require.EqualValues(t, 20, byPath["packed.txt.yatm.zst"].ObservedDetail.GetStorage().GetLtfs().GetExtents()[0].StartBlock)

	// A file the Index does not list has none, and an Index file the Scan did not list adds nothing.
	require.Nil(t, byPath["unlisted.txt"].ObservedDetail.GetStorage().GetLtfs())

	// The copies the applied result creates carry the extents; the file the Index does not list is
	// recorded without them.
	stored := capturedExtents(t, r, tape)
	require.EqualValues(t, 10, stored["plain.txt"].GetLtfs().GetExtents()[0].StartBlock)
	require.EqualValues(t, 20, stored["packed.txt.yatm.zst"].GetLtfs().GetExtents()[0].StartBlock)
	require.Equal(t, "zstd", stored["packed.txt.yatm.zst"].GetCompression())
	require.Nil(t, stored["unlisted.txt"].GetLtfs())
}

func TestTapeScanWithoutACapturedIndexLeavesNoExtents(t *testing.T) {
	r, tape := scanTape(t, nil, nil)
	for path, metadata := range capturedExtents(t, r, tape) {
		require.Nil(t, metadata.GetLtfs(), path)
	}
}

func TestTapeScanContinuesWhenTheCapturedIndexIsUnusable(t *testing.T) {
	// An Index that fails after listing files leaves no extents, not the ones read before the failure.
	listed := plainIndex()
	broken := func(ctx context.Context, yield func(*mediapkg.CompletedFile) error) error {
		if err := listed(ctx, yield); err != nil {
			return err
		}
		return errors.New("index is truncated")
	}
	for name, run := range map[string]func(*testing.T) (*runner, *library.Media){
		"parse failure": func(t *testing.T) (*runner, *library.Media) { return scanTape(t, broken, nil) },
		"read failure":  func(t *testing.T) (*runner, *library.Media) { return scanTape(t, nil, errors.New("stat failed")) },
	} {
		t.Run(name, func(t *testing.T) {
			r, tape := run(t)
			for path, metadata := range capturedExtents(t, r, tape) {
				require.Nil(t, metadata.GetLtfs(), path)
			}
			var rows []*Entry
			require.NoError(t, r.db.Find(&rows).Error)
			require.Len(t, rows, 3)
			for _, row := range rows {
				require.Nil(t, row.ObservedDetail.GetStorage().GetLtfs(), row.Path)
			}
		})
	}
}

func TestCapturedExtentsSkipEntriesTheReadNeverObserved(t *testing.T) {
	r, _ := scanTape(t, nil, nil)

	// A row without an observation, as a removed or unread one has, takes no extents.
	require.NoError(t, r.db.Create(&Entry{Path: "gone.txt", MatchedChange: entity.ScanChange_SCAN_CHANGE_REMOVED}).Error)
	require.NoError(t, r.loadCapturedExtents(context.Background(), capturedIndexOf(map[string]*entity.LtfsMetadata{
		"gone.txt":  {Extents: []*entity.LtfsExtent{{Partition: "b", StartBlock: 1, ByteCount: 1}}},
		"plain.txt": {Extents: []*entity.LtfsExtent{{Partition: "b", StartBlock: 10, ByteCount: 5}}},
	})))
	var gone, plain Entry
	require.NoError(t, r.db.Where("path = ?", "gone.txt").First(&gone).Error)
	require.Nil(t, gone.ObservedDetail)
	require.NoError(t, r.db.Where("path = ?", "plain.txt").First(&plain).Error)
	require.EqualValues(t, 10, plain.ObservedDetail.GetStorage().GetLtfs().GetExtents()[0].StartBlock)
}
