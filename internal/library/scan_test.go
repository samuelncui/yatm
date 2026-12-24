package library

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library/librarytest"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// scanApplications yields fixed applications in the two passes ApplyScan reads.
func scanApplications(applications ...*ScanApplication) ScanApplications {
	return func(_ context.Context, additions bool, yield func(*ScanApplication) error) error {
		for _, application := range applications {
			if (application.Action == ScanAdd) != additions {
				continue
			}
			if err := yield(application); err != nil {
				return err
			}
		}
		return nil
	}
}

// positionIDs maps each regular path of a Media to its Position ID.
func positionIDs(t *testing.T, lib *Library, mediaID int64) map[string]int64 {
	t.Helper()
	var positions []*Position
	require.NoError(t, lib.db.Where("media_id = ? AND is_dir = ?", mediaID, false).Find(&positions).Error)
	ids := make(map[string]int64, len(positions))
	for _, position := range positions {
		ids[position.Path] = position.ID
	}
	return ids
}

func scanEntry(path string, size int64, mode fs.FileMode, mtime time.Time, content []byte) *entity.ScanEntry {
	hash := sha256.Sum256(content)
	signature, _ := entity.NewFileSignature(hash[:], size)
	return &entity.ScanEntry{Path: path, SizeBytes: size, Mode: uint32(mode), MtimeNs: mtime.UnixNano(), Signature: signature}
}

func TestApplyScanAppliesDecidedChangesAtomically(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	modified := time.Unix(10, 0)
	oldChanged := sha256.Sum256([]byte("old changed"))
	removed := sha256.Sum256([]byte("removed"))
	stable := sha256.Sum256([]byte("stable"))
	moved := sha256.Sum256([]byte("moved"))

	// Publish the existing Volume checkpoint and materialize its logical Files.
	media, err := lib.CommitMedia(ctx, &Media{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "11111111-1111-1111-1111-111111111111", Name: "Volume",
		Profile: entity.NewVolumeProfile("", false),
	}, mediaFileSource(
		&MediaFile{Path: "changed.txt", Size: 11, Mode: 0o644, ModTime: modified, Hash: oldChanged[:]},
		&MediaFile{Path: "moved.txt", Size: 5, Mode: 0o644, ModTime: modified, Hash: moved[:]},
		&MediaFile{Path: "removed.txt", Size: 7, Mode: 0o644, ModTime: modified, Hash: removed[:]},
		&MediaFile{Path: "stable.txt", Size: 6, Mode: 0o644, ModTime: modified, Hash: stable[:]},
	))
	require.NoError(t, err)
	var archived []int64
	require.NoError(t, lib.db.Model(ModelPosition).Where("is_dir = ? AND signature IS NOT NULL", false).Order("id").Pluck("id", &archived).Error)
	_, err = lib.ImportArchivePositions(ctx, archived)
	require.NoError(t, err)
	oldFile, err := lib.GetByPath(ctx, Root.ID, "Unforged/"+media.Identity+"/changed.txt")
	require.NoError(t, err)
	ids := positionIDs(t, lib, media.ID)

	// Add a path, replace changed content, remove a vanished copy, mark a copy damaged and move one;
	// the moved copy's old path takes a new copy in the additions pass.
	applied, err := lib.ApplyScan(ctx, media.ID, 7, scanApplications(
		&ScanApplication{Action: ScanAdd, Entry: scanEntry("added.txt", 5, 0o644, modified, []byte("added"))},
		&ScanApplication{Action: ScanReplace, PositionID: ids["changed.txt"], Entry: scanEntry("changed.txt", 11, 0o600, modified.Add(time.Second), []byte("new changed"))},
		&ScanApplication{Action: ScanRemove, PositionID: ids["removed.txt"]},
		&ScanApplication{Action: ScanCheck, PositionID: ids["stable.txt"], Health: entity.PositionHealth_POSITION_HEALTH_DAMAGED},
		&ScanApplication{Action: ScanMove, PositionID: ids["moved.txt"], Entry: scanEntry("dir/moved.txt", 5, 0o644, modified, []byte("moved"))},
		&ScanApplication{Action: ScanAdd, Entry: scanEntry("moved.txt", 3, 0o644, modified, []byte("new"))},
	))
	require.NoError(t, err)
	require.Equal(t, int64(5+11+3+5+6), applied.WrittenBytes)

	// Scan changes inventory only; saved File history and organization remain unchanged.
	var positions []*Position
	require.NoError(t, db.Where("media_id = ? AND is_dir = ?", media.ID, false).Order("path").Find(&positions).Error)
	byPath := make(map[string]*Position, len(positions))
	for _, position := range positions {
		byPath[position.Path] = position
	}
	require.Len(t, byPath, 5)
	changed := sha256.Sum256([]byte("new changed"))
	require.Equal(t, changed[:], contentHash(byPath["changed.txt"].Signature))
	require.Equal(t, uint32(0o600), byPath["changed.txt"].Mode)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, byPath["changed.txt"].HealthStatus)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, byPath["stable.txt"].HealthStatus)
	require.Equal(t, int64(7), byPath["stable.txt"].HealthDetail.GetJobId())
	require.Equal(t, stable[:], contentHash(byPath["stable.txt"].Signature), "health never rewrites recorded content")
	require.Equal(t, ids["moved.txt"], byPath["dir/moved.txt"].ID, "a move keeps the copy's record")
	librarytest.RequirePathTrees(t, db)
	require.NotEqual(t, ids["moved.txt"], byPath["moved.txt"].ID)
	newFile, err := lib.GetByPath(ctx, Root.ID, "Unforged/"+media.Identity+"/changed.txt")
	require.NoError(t, err)
	require.Equal(t, oldFile.ID, newFile.ID)
	require.Equal(t, oldFile.Hash, newFile.Hash)
	var directories int64
	require.NoError(t, db.Model(ModelPosition).Where("media_id = ? AND is_dir = ? AND path = ?", media.ID, true, "dir/").Count(&directories).Error)
	require.Equal(t, int64(1), directories, "the directory index follows the moved copy")
}

func TestApplyScanLeavesNoPendingDifferenceInADataObject(t *testing.T) {
	// The copy decides, not its Media: on one Volume an ordinary copy's difference waits for the user, while
	// a copy in a data object is damaged or missing.
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	modified, content := time.Unix(10, 0), sha256.Sum256([]byte("content"))
	file := func(path string, storage *entity.StorageMetadata) *MediaFile {
		file := &MediaFile{Path: path, Size: 7, Mode: 0o644, ModTime: modified, Hash: content[:], StorageMetadata: storage}
		if storage != nil {
			file.StoredSize = proto.Int64(1550)
		}
		return file
	}
	packed := func(offset uint64) *entity.StorageMetadata {
		return (&entity.TarMetadata{ObjectPath: ".yatm/data/1.tar.zst", OffsetBytes: offset}).Pack()
	}
	media, err := lib.CommitMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "0b5ae8f7", Name: "one", Profile: entity.NewVolumeProfile("", false)},
		mediaFileSource(file("a-packed", packed(0)), file("b-packed", packed(1550)), file("plain", nil), file("plain-gone", nil)))
	require.NoError(t, err)
	ids := positionIDs(t, lib, media.ID)
	changed := func(path string, storage *entity.StorageMetadata) *ScanApplication {
		return &ScanApplication{Action: ScanCheck, PositionID: ids[path], Health: healthPendingChanged, Detail: &entity.PositionHealthDetail{CheckedAtNs: 5, JobId: 7,
			Observed: &entity.PositionObservation{Signature: []byte("other"), SizeBytes: 9, Mode: 0o644, MtimeNs: 20, Storage: storage}}}
	}
	_, err = lib.ApplyScan(ctx, media.ID, 7, scanApplications(changed("a-packed", packed(0)), changed("plain", nil),
		&ScanApplication{Action: ScanCheck, PositionID: ids["b-packed"], Health: healthPendingVanished},
		&ScanApplication{Action: ScanCheck, PositionID: ids["plain-gone"], Health: healthPendingVanished}))
	require.NoError(t, err)
	positions, err := lib.ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	health := map[string]entity.PositionHealth{}
	for _, position := range positions {
		health[position.Path] = position.HealthStatus
		require.Equal(t, int64(7), position.HealthDetail.GetJobId())
		require.Equal(t, position.Path == "plain", position.HealthDetail.GetObserved() != nil, position.Path)
	}
	require.Equal(t, map[string]entity.PositionHealth{"a-packed": entity.PositionHealth_POSITION_HEALTH_DAMAGED, "b-packed": entity.PositionHealth_POSITION_HEALTH_MISSING,
		"plain": healthPendingChanged, "plain-gone": healthPendingVanished}, health)
}

func TestApplyScanKeepsRecordsWithTheObservedPlacement(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	media, err := lib.CommitMedia(ctx, &Media{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "33333333-3333-3333-3333-333333333333",
		Profile: entity.NewVolumeProfile("", false),
	}, mediaFileSource(
		&MediaFile{Path: "changed.txt", Size: 8, StoredSize: proto.Int64(3), Mode: 0o644, StorageMetadata: &entity.StorageMetadata{Compression: "zstd"}},
		&MediaFile{Path: "kept.txt", Size: 10, StoredSize: proto.Int64(4), Mode: 0o644, StorageMetadata: &entity.StorageMetadata{Compression: "zstd"}},
		&MediaFile{Path: "recompressed.txt", Size: 10, StoredSize: proto.Int64(4), Mode: 0o644, StorageMetadata: &entity.StorageMetadata{Compression: "zstd"}},
		&MediaFile{Path: "touched.txt", Size: 1, Mode: 0o644},
	))
	require.NoError(t, err)
	ids := positionIDs(t, lib, media.ID)

	// Applied entries take their observed stored sizes, including none; a kept record takes the
	// placement the read observed, and a metadata update the observed mode and mtime.
	mode := uint32(fs.FileMode(0o644))
	added := &entity.ScanEntry{Path: "added.txt", SizeBytes: 5, StoredSizeBytes: proto.Int64(2), Mode: mode,
		Storage: &entity.StoragePosition{Metadata: &entity.StorageMetadata{Compression: "zstd"}}}
	recompressed := &entity.ScanEntry{Path: "recompressed.txt", SizeBytes: 10, StoredSizeBytes: proto.Int64(6), Mode: mode,
		Storage: &entity.StoragePosition{Metadata: &entity.StorageMetadata{Compression: "lz4"}}}
	applied, err := lib.ApplyScan(ctx, media.ID, 1, scanApplications(
		&ScanApplication{Action: ScanAdd, Entry: added},
		&ScanApplication{Action: ScanReplace, PositionID: ids["changed.txt"], Entry: &entity.ScanEntry{Path: "changed.txt", SizeBytes: 9, Mode: mode}},
		&ScanApplication{Action: ScanCheck, PositionID: ids["kept.txt"]},
		&ScanApplication{Action: ScanCheck, PositionID: ids["recompressed.txt"], Entry: recompressed, Health: entity.PositionHealth_POSITION_HEALTH_HEALTHY},
		&ScanApplication{Action: ScanUpdate, PositionID: ids["touched.txt"], Entry: &entity.ScanEntry{Path: "touched.txt", SizeBytes: 1, Mode: uint32(fs.FileMode(0o600)), MtimeNs: 42}},
	))
	require.NoError(t, err)
	require.Equal(t, int64(2+9+4+6+1), applied.WrittenBytes)
	positions, _, err := lib.ListPositionsPage(ctx, media.ID, "", "", 10)
	require.NoError(t, err)
	byPath := make(map[string]*Position, len(positions))
	for _, position := range positions {
		byPath[position.Path] = position
	}
	require.Equal(t, proto.Int64(2), byPath["added.txt"].StoredSize)
	require.Nil(t, byPath["changed.txt"].StoredSize)
	require.Equal(t, proto.Int64(4), byPath["kept.txt"].StoredSize)
	require.Equal(t, proto.Int64(6), byPath["recompressed.txt"].StoredSize)
	require.Equal(t, "lz4", byPath["recompressed.txt"].StorageMetadata.GetCompression())
	require.Equal(t, uint32(0o600), byPath["touched.txt"].Mode)
	require.Equal(t, int64(42), byPath["touched.txt"].MtimeNS)
}

func TestApplyScanKeepsRecordedLTFSExtentsWhenTheReadObservedNone(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	extents := func(block uint64) *entity.StorageMetadata {
		return (&entity.LtfsMetadata{Extents: []*entity.LtfsExtent{{Partition: "b", StartBlock: block, ByteCount: 10}}}).Pack()
	}
	compressed := extents(30)
	compressed.Compression = "zstd"
	old := sha256.Sum256([]byte("old"))
	media, err := lib.CommitMedia(ctx, &Media{
		Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "LTF001",
		Profile: entity.NewTapeProfile(nil, ""),
	}, mediaFileSource(
		&MediaFile{Path: "blank.txt", Size: 10, Mode: 0o644, StorageMetadata: extents(50)},
		&MediaFile{Path: "changed.txt", Size: 3, Mode: 0o644, Hash: old[:], StorageMetadata: extents(60)},
		&MediaFile{Path: "checked.txt", Size: 10, Mode: 0o644, StorageMetadata: extents(10)},
		&MediaFile{Path: "moved.txt", Size: 10, Mode: 0o644, StorageMetadata: extents(40)},
		&MediaFile{Path: "notes.txt.yatm.zst", Size: 20, StoredSize: proto.Int64(10), Mode: 0o644, StorageMetadata: compressed},
		&MediaFile{Path: "touched.txt", Size: 10, Mode: 0o644, StorageMetadata: extents(20)},
	))
	require.NoError(t, err)
	ids := positionIDs(t, lib, media.ID)

	// A mounted LTFS observes no extents: unchanged copies keep theirs, and a moved copy takes none.
	mode := uint32(fs.FileMode(0o644))
	_, err = lib.ApplyScan(ctx, media.ID, 1, scanApplications(
		&ScanApplication{Action: ScanCheck, PositionID: ids["checked.txt"], Entry: &entity.ScanEntry{Path: "checked.txt", SizeBytes: 10, Mode: mode,
			Storage: &entity.StoragePosition{Order: []byte{1}}}, Health: entity.PositionHealth_POSITION_HEALTH_HEALTHY},
		&ScanApplication{Action: ScanUpdate, PositionID: ids["touched.txt"], Entry: &entity.ScanEntry{Path: "touched.txt", SizeBytes: 10,
			Mode: uint32(fs.FileMode(0o600)), MtimeNs: 7}},
		&ScanApplication{Action: ScanCheck, PositionID: ids["notes.txt.yatm.zst"], Entry: &entity.ScanEntry{Path: "notes.txt.yatm.zst", SizeBytes: 20,
			StoredSizeBytes: proto.Int64(10), Mode: mode, Storage: &entity.StoragePosition{Metadata: &entity.StorageMetadata{Compression: "zstd"}}}},
		&ScanApplication{Action: ScanMove, PositionID: ids["moved.txt"], Entry: &entity.ScanEntry{Path: "elsewhere.txt", SizeBytes: 10, Mode: mode}},
		// A copy recorded without content takes the content read and keeps its extents; changed content takes none.
		&ScanApplication{Action: ScanReplace, PositionID: ids["blank.txt"], Entry: scanEntry("blank.txt", 10, 0o644, time.Unix(1, 0), []byte("blank content"))},
		&ScanApplication{Action: ScanReplace, PositionID: ids["changed.txt"], Entry: scanEntry("changed.txt", 3, 0o644, time.Unix(1, 0), []byte("new"))},
	))
	require.NoError(t, err)
	positions, _, err := lib.ListPositionsPage(ctx, media.ID, "", "", 10)
	require.NoError(t, err)
	byPath := make(map[string]*Position, len(positions))
	for _, position := range positions {
		byPath[position.Path] = position
	}
	require.True(t, proto.Equal(extents(10), byPath["checked.txt"].StorageMetadata))
	require.True(t, proto.Equal(extents(20), byPath["touched.txt"].StorageMetadata))
	require.Equal(t, uint32(0o600), byPath["touched.txt"].Mode)
	require.True(t, proto.Equal(compressed, byPath["notes.txt.yatm.zst"].StorageMetadata))
	require.Nil(t, byPath["elsewhere.txt"].StorageMetadata.GetLtfs())
	require.True(t, proto.Equal(extents(50), byPath["blank.txt"].StorageMetadata))
	require.NotEmpty(t, byPath["blank.txt"].Signature)
	require.Nil(t, byPath["changed.txt"].StorageMetadata.GetLtfs())
}

func TestApplyScanRollsBackInvalidApplication(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	hash := sha256.Sum256([]byte("fixture"))
	media, err := lib.CommitMedia(ctx, &Media{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "22222222-2222-2222-2222-222222222222",
		Profile: entity.NewVolumeProfile("", false),
	}, mediaFileSource(&MediaFile{Path: "file.txt", Size: 7, Mode: 0o644, Hash: hash[:]}))
	require.NoError(t, err)
	ids := positionIDs(t, lib, media.ID)

	// Reject an invalid later entry and roll back the earlier changes and directory rebuild.
	_, err = lib.ApplyScan(ctx, media.ID, 1, scanApplications(
		&ScanApplication{Action: ScanCheck, PositionID: ids["file.txt"], Health: entity.PositionHealth_POSITION_HEALTH_DAMAGED},
		&ScanApplication{Action: ScanAdd, Entry: scanEntry("added.txt", 7, 0o644, time.Unix(1, 0), []byte("fixture"))},
		&ScanApplication{Action: ScanAdd, Entry: scanEntry("../invalid", 7, 0o644, time.Unix(1, 0), []byte("fixture"))},
	))
	require.Error(t, err)
	var positions []*Position
	require.NoError(t, db.Where("media_id = ? AND is_dir = ?", media.ID, false).Order("path").Find(&positions).Error)
	require.Len(t, positions, 1)
	require.Equal(t, "file.txt", positions[0].Path)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, positions[0].HealthStatus)

	// A Position of another Media and an existing path are refused too.
	_, err = lib.ApplyScan(ctx, media.ID, 1, scanApplications(&ScanApplication{Action: ScanCheck, PositionID: ids["file.txt"] + 100,
		Health: entity.PositionHealth_POSITION_HEALTH_DAMAGED}))
	require.ErrorContains(t, err, "scanned Position is missing")
	_, err = lib.ApplyScan(ctx, media.ID, 1, scanApplications(&ScanApplication{Action: ScanAdd, Entry: scanEntry("file.txt", 7, 0o644, time.Unix(1, 0), []byte("fixture"))}))
	require.ErrorContains(t, err, `create scanned Media Position failed, path="file.txt"`)
}

func TestCheckScanSetsAsideTheEntriesApplyingWouldRefuse(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	hash := sha256.Sum256([]byte("fixture"))
	media, err := lib.CommitMedia(ctx, &Media{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "44444444-4444-4444-4444-444444444444",
		Profile: entity.NewVolumeProfile("", false),
	}, mediaFileSource(
		&MediaFile{Path: "gone.txt", Size: 7, Mode: 0o644, Hash: hash[:]},
		&MediaFile{Path: "held.txt", Size: 7, Mode: 0o644, Hash: hash[:]},
		&MediaFile{Path: "moved.txt", Size: 7, Mode: 0o644, Hash: hash[:]},
	))
	require.NoError(t, err)
	ids := positionIDs(t, lib, media.ID)
	entry := func(path string) *entity.ScanEntry {
		return scanEntry(path, 7, 0o644, time.Unix(1, 0), []byte("fixture"))
	}
	source := scanApplications(
		&ScanApplication{Action: ScanRemove, PositionID: ids["gone.txt"]},
		&ScanApplication{Action: ScanMove, PositionID: ids["moved.txt"], Entry: entry("moved-to.txt")},
		&ScanApplication{Action: ScanCheck, PositionID: ids["held.txt"] + 100, Health: entity.PositionHealth_POSITION_HEALTH_DAMAGED},
		&ScanApplication{Action: ScanAdd, Entry: entry("gone.txt")},     // freed by the removal
		&ScanApplication{Action: ScanAdd, Entry: entry("moved.txt")},    // freed by the move
		&ScanApplication{Action: ScanAdd, Entry: entry("held.txt")},     // held by a copy that stays
		&ScanApplication{Action: ScanAdd, Entry: entry("moved-to.txt")}, // taken by the move
		&ScanApplication{Action: ScanAdd, Entry: entry("../invalid")},   // not a path of the Media
		&ScanApplication{Action: ScanAdd, Entry: entry("new.txt")},
	)

	applications, setAside, err := lib.CheckScan(ctx, media.ID, source)
	require.NoError(t, err)
	reasons := map[string]string{}
	for _, entry := range setAside {
		reasons[entry.Path] = entry.Reason
	}
	require.Len(t, setAside, 4)
	require.Contains(t, reasons["held.txt"], "already exists")
	require.Contains(t, reasons["moved-to.txt"], "already exists")
	require.Contains(t, reasons, "../invalid")
	require.Contains(t, reasons[""], "scanned Position is missing")

	_, err = lib.ApplyScan(ctx, media.ID, 1, applications)
	require.NoError(t, err)
	var paths []string
	positions, _, err := lib.ListPositionsPage(ctx, media.ID, "", "", 20)
	require.NoError(t, err)
	for _, position := range positions {
		paths = append(paths, position.Path)
	}
	require.ElementsMatch(t, []string{"held.txt", "gone.txt", "moved.txt", "moved-to.txt", "new.txt"}, paths)

	// A result with nothing to set aside is applied whole.
	_, setAside, err = lib.CheckScan(ctx, media.ID, scanApplications(&ScanApplication{Action: ScanAdd, Entry: entry("other.txt")}))
	require.NoError(t, err)
	require.Empty(t, setAside)
}

func TestCheckScanSetsAsideMovesOntoHeldPathsAndDuplicateAdditions(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	hash := sha256.Sum256([]byte("fixture"))
	media, err := lib.CommitMedia(ctx, &Media{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "55555555-5555-5555-5555-555555555555",
		Profile: entity.NewVolumeProfile("", false),
	}, mediaFileSource(
		&MediaFile{Path: "a.txt", Size: 7, Mode: 0o644, Hash: hash[:]},
		&MediaFile{Path: "b.txt", Size: 7, Mode: 0o644, Hash: hash[:]},
		&MediaFile{Path: "c.txt", Size: 7, Mode: 0o644, Hash: hash[:]},
	))
	require.NoError(t, err)
	ids := positionIDs(t, lib, media.ID)
	entry := func(path string) *entity.ScanEntry {
		return scanEntry(path, 7, 0o644, time.Unix(1, 0), []byte("fixture"))
	}

	// a.txt cannot move onto b.txt, which stays; c.txt then cannot take a.txt, which therefore stays held.
	applications, setAside, err := lib.CheckScan(ctx, media.ID, scanApplications(
		&ScanApplication{Action: ScanMove, PositionID: ids["a.txt"], Entry: entry("b.txt")},
		&ScanApplication{Action: ScanMove, PositionID: ids["c.txt"], Entry: entry("a.txt")},
		&ScanApplication{Action: ScanAdd, Entry: entry("dup.txt")},
		&ScanApplication{Action: ScanAdd, Entry: entry("dup.txt")},
	))
	require.NoError(t, err)
	require.Len(t, setAside, 3)
	require.Contains(t, setAside[0].Reason, "moved Scan path already exists")
	require.Contains(t, setAside[1].Reason, "moved Scan path already exists")
	require.Contains(t, setAside[2].Reason, "added Scan path already exists")

	_, err = lib.ApplyScan(ctx, media.ID, 1, applications)
	require.NoError(t, err)
	positions, _, err := lib.ListPositionsPage(ctx, media.ID, "", "", 20)
	require.NoError(t, err)
	var paths []string
	for _, position := range positions {
		paths = append(paths, position.Path)
	}
	require.ElementsMatch(t, []string{"a.txt", "b.txt", "c.txt", "dup.txt"}, paths, "the first of two additions still applies")

	// A move into a path its own move frees, in the order the transaction applies them, is accepted.
	_, setAside, err = lib.CheckScan(ctx, media.ID, scanApplications(
		&ScanApplication{Action: ScanMove, PositionID: ids["a.txt"], Entry: entry("z.txt")},
		&ScanApplication{Action: ScanMove, PositionID: ids["c.txt"], Entry: entry("a.txt")},
	))
	require.NoError(t, err)
	require.Empty(t, setAside)
}

func TestApplyScanTouchesDirectoriesOnlyWithTheInventory(t *testing.T) {
	// A Volume holds more copies than one write of their health takes.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	modified := time.Unix(10, 0)
	files := make([]*MediaFile, positionBatchSize+2)
	for index := range files {
		hash := sha256.Sum256(fmt.Appendf(nil, "%d", index))
		files[index] = &MediaFile{Path: fmt.Sprintf("dir/%05d", index), Size: 5, Mode: 0o644, ModTime: modified, Hash: hash[:]}
	}
	media, err := lib.CommitMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "11111111-1111-1111-1111-111111111111", Profile: entity.NewVolumeProfile("", false)}, mediaFileSource(files...))
	require.NoError(t, err)
	ids := positionIDs(t, lib, media.ID)
	directory := func() *Position {
		stored := new(Position)
		require.NoError(t, db.Where("media_id = ? AND is_dir = ?", media.ID, true).First(stored).Error)
		return stored
	}
	before := directory()

	// One copy was marked missing and one has a pending difference; every copy is then found as recorded.
	require.NoError(t, db.Model(ModelPosition).Where("id = ?", ids["dir/00000"]).
		Update("health_status", entity.PositionHealth_POSITION_HEALTH_MISSING).Error)
	require.NoError(t, db.Model(ModelPosition).Where("id = ?", ids["dir/00001"]).
		Update("health_status", entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED).Error)
	unchanged := func(mtime time.Time) []*ScanApplication {
		applications := make([]*ScanApplication, 0, len(files))
		for _, file := range files {
			applications = append(applications, &ScanApplication{Action: ScanUpdate, PositionID: ids[file.Path],
				Health: entity.PositionHealth_POSITION_HEALTH_HEALTHY,
				Entry:  &entity.ScanEntry{Path: file.Path, SizeBytes: 5, Mode: 0o644, MtimeNs: mtime.UnixNano()}})
		}
		return applications
	}
	applied, err := lib.ApplyScan(ctx, media.ID, 7, scanApplications(unchanged(modified)...))
	require.NoError(t, err)

	// Each copy records this check, and the derived directory stays the row it was.
	var checked []*Position
	require.NoError(t, db.Where("media_id = ? AND is_dir = ?", media.ID, false).Find(&checked).Error)
	for _, position := range checked {
		require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, position.HealthStatus, position.Path)
		require.Equal(t, int64(7), position.HealthDetail.GetJobId(), position.Path)
	}
	require.Equal(t, before.ID, directory().ID)
	require.Equal(t, media.WrittenBytes, applied.WrittenBytes)

	// A later mtime changes the copies alone; a directory holds no size and no times.
	later := modified.Add(time.Hour)
	_, err = lib.ApplyScan(ctx, media.ID, 8, scanApplications(unchanged(later)...))
	require.NoError(t, err)
	var touched int64
	require.NoError(t, db.Model(ModelPosition).Where("media_id = ? AND mtime_ns = ?", media.ID, later.UnixNano()).Count(&touched).Error)
	require.EqualValues(t, len(files), touched)
	require.Equal(t, before, directory())
	require.Equal(t, &Position{ID: before.ID, MediaID: media.ID, Name: "dir", Path: "dir/", IsDir: true, Mode: directoryMode,
		HealthStatus: entity.PositionHealth_POSITION_HEALTH_HEALTHY}, before)
}

func TestApplyScanReadsAndRecordsHealthyCopiesInPages(t *testing.T) {
	// A Media Scan finds each of 300 copies as recorded.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	files := make([]*MediaFile, 0, 300)
	for index := range cap(files) {
		files = append(files, treeFile(fmt.Sprintf("%02d/%03d", index/10, index)))
	}
	media := treeVolume(t, lib, files...)
	var applications []*ScanApplication
	for path, id := range positionIDs(t, lib, media.ID) {
		applications = append(applications, &ScanApplication{Action: ScanUpdate, PositionID: id, Health: entity.PositionHealth_POSITION_HEALTH_HEALTHY,
			Entry: scanEntry(path, 1, 0o644, time.Unix(1, 0), []byte(path))})
	}

	// Checking and applying take a few statements for all of them.
	var statements int
	count := func(*gorm.DB) { statements++ }
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:count", count))
	require.NoError(t, db.Callback().Update().After("gorm:update").Register("test:count", count))
	source, aside, err := lib.CheckScan(ctx, media.ID, scanApplications(applications...))
	require.NoError(t, err)
	require.Empty(t, aside)
	_, err = lib.ApplyScan(ctx, media.ID, 7, source)
	require.NoError(t, err)
	require.LessOrEqual(t, statements, 10)

	var checked int64
	positions, err := lib.ListMediaFilePositions(ctx, media.ID, "", len(applications))
	require.NoError(t, err)
	for _, position := range positions {
		if position.HealthDetail.GetJobId() == 7 {
			checked++
		}
	}
	require.EqualValues(t, len(applications), checked)
}
