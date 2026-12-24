package library

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func tarTestMedia() *Media {
	return &Media{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "TAR001", Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 262144), "")}
}

func TestTarProfileAndLocatorJSONLRoundTrip(t *testing.T) {
	// Commit real typed BLOBs, including a zero-length member, whose frames hold its header and trailer.
	ctx := context.Background()
	_, source := newTestLibrary(t)
	_, target := newTestLibrary(t)
	locator := &entity.TarMetadata{TapeFile: 2, OffsetBytes: 1024}
	metadata := locator.Pack()
	media, err := source.CommitMedia(ctx, tarTestMedia(), mediaFileSource(&MediaFile{
		Path: "archives/0000000000000002/empty.txt", Mode: 0640, StorageMetadata: metadata, StoredSize: proto.Int64(1550),
	}))
	require.NoError(t, err)
	var backup bytes.Buffer
	require.NoError(t, source.Export(ctx, &backup, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION}))

	// JSONL keeps the immutable cartridge and locator, rather than reconstructing physical placement.
	require.NoError(t, target.Import(ctx, &backup, false))
	restored, err := target.GetMedia(ctx, media.ID)
	require.NoError(t, err)
	require.True(t, proto.Equal(media.Profile, restored.Profile))
	var position Position
	require.NoError(t, target.db.Where("media_id = ? AND is_dir = ?", media.ID, false).First(&position).Error)
	require.True(t, proto.Equal(metadata, position.StorageMetadata))
	require.Equal(t, proto.Int64(1550), position.StoredSize)
	require.Equal(t, entity.TarStorageOrder(locator), position.StorageOrder())
	require.Equal(t, uint64(2), binary.BigEndian.Uint64(position.StorageOrder()))
	require.Equal(t, uint64(1024), binary.BigEndian.Uint64(position.StorageOrder()[8:]))
}

func TestLibraryJSONLImportsPositionsBeforeMedia(t *testing.T) {
	for _, format := range []string{entity.TapeFormatLTFSV1, entity.TapeFormatTarPAXV1} {
		t.Run(format, func(t *testing.T) {
			// Export ordinary typed inventory spanning more than one validation page.
			ctx := context.Background()
			_, source := newTestLibrary(t)
			_, target := newTestLibrary(t)
			media := tarTestMedia()
			if format == entity.TapeFormatLTFSV1 {
				media.Profile = entity.NewTapeProfile(nil, "")
			}
			stored, err := source.CommitMedia(ctx, media, func(_ context.Context, yield func(*MediaFile) error) error {
				for i := range batchSize + 1 {
					locator := &entity.TarMetadata{TapeFile: 0, OffsetBytes: uint64(i) * 512}
					file := &MediaFile{Path: fmt.Sprintf("archives/0000000000000001/file-%03d", i), Mode: 0644}
					if format == entity.TapeFormatTarPAXV1 {
						file.StorageMetadata, file.StoredSize = locator.Pack(), proto.Int64(512)
					}
					if err := yield(file); err != nil {
						return err
					}
				}
				return nil
			})
			require.NoError(t, err)
			var backup bytes.Buffer
			require.NoError(t, source.Export(ctx, &backup, []entity.LibraryEntityType{
				entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION,
			}))

			// Keep framing intact while moving every Position ahead of its Media owner.
			lines := bytes.Split(bytes.TrimSpace(backup.Bytes()), []byte("\n"))
			slices.Reverse(lines[1 : len(lines)-1])
			require.NoError(t, target.Import(ctx, bytes.NewReader(bytes.Join(lines, []byte("\n"))), false))
			positions, err := target.ListMediaFilePositions(ctx, stored.ID, "", batchSize+2)
			require.NoError(t, err)
			require.Len(t, positions, batchSize+1)
			if format == entity.TapeFormatTarPAXV1 {
				require.Zero(t, positions[0].StorageMetadata.GetTar().TapeFile)
			}
		})
	}
}

func TestTarLocatorRejectsMalformedPublication(t *testing.T) {
	for name, mutate := range map[string]func(*Media, *MediaFile){
		"no locator":      func(_ *Media, f *MediaFile) { f.StorageMetadata = nil },
		"no stored size":  func(_ *Media, f *MediaFile) { f.StoredSize = nil },
		"empty member":    func(_ *Media, f *MediaFile) { f.StoredSize = proto.Int64(0) },
		"offset range":    func(_ *Media, f *MediaFile) { f.StorageMetadata.GetTar().OffsetBytes = math.MaxUint64 },
		"wrong backend":   func(_ *Media, f *MediaFile) { f.StorageMetadata = (&entity.LtfsMetadata{}).Pack() },
		"invalid profile": func(m *Media, _ *MediaFile) { m.Profile.GetTape().GetTar().RecordBytes = proto.Uint32(100) },
	} {
		t.Run(name, func(t *testing.T) {
			// A malformed locator must not register Media or publish any Position.
			db, lib := newTestLibrary(t)
			media := tarTestMedia()
			locator := &entity.TarMetadata{TapeFile: 1}
			file := &MediaFile{Path: "archives/0000000000000001/member", Mode: 0644, StoredSize: proto.Int64(1024), StorageMetadata: locator.Pack()}
			mutate(media, file)
			_, err := lib.CommitMedia(context.Background(), media, mediaFileSource(file))
			require.Error(t, err)
			var count int64
			require.NoError(t, db.Model(&Media{}).Count(&count).Error)
			require.Zero(t, count)
		})
	}
}

func TestTarJSONLRejectsMalformedLocatorAtomically(t *testing.T) {
	// Export can preserve corrupt retained evidence, but import must validate its format combination.
	ctx := context.Background()
	source := newJSONLTestLibrary(t)
	target := newJSONLTestLibrary(t)
	media, err := source.CommitMedia(ctx, tarTestMedia(), func(_ context.Context, yield func(*MediaFile) error) error {
		for i := range batchSize + 1 {
			metadata := &entity.TarMetadata{TapeFile: 1, OffsetBytes: uint64(i) * 512}
			if err := yield(&MediaFile{
				Path: fmt.Sprintf("archives/0000000000000001/file-%03d", i), Mode: 0644,
				StorageMetadata: metadata.Pack(), StoredSize: proto.Int64(512),
			}); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)

	// A corrupt member beyond the first validation page must roll back earlier valid records too.
	require.NoError(t, source.db.Model(&Position{}).
		Where("media_id = ? AND path = ?", media.ID, fmt.Sprintf("archives/0000000000000001/file-%03d", batchSize)).
		Update("stored_size", 0).Error)
	var backup bytes.Buffer
	require.NoError(t, source.Export(ctx, &backup, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION}))

	// A member without stored bytes rolls back Media as well as Position publication.
	require.Error(t, target.Import(ctx, &backup, false))
	var count int64
	require.NoError(t, target.db.Model(&Media{}).Count(&count).Error)
	require.Zero(t, count)
}

func TestTarStoredSizePublicationAndImport(t *testing.T) {
	// Every tar copy counts its stored size, header and trailer included, whether or not its content is
	// compressed; only a compressed one names an algorithm. Frames need not align.
	ctx := context.Background()
	_, source := newTestLibrary(t)
	media, err := source.CommitMedia(ctx, tarTestMedia(), mediaFileSource(
		&MediaFile{Path: "a/plain", Mode: 0644, Size: 10, StoredSize: proto.Int64(2062), StorageMetadata: (&entity.TarMetadata{TapeFile: 1}).Pack()},
		&MediaFile{Path: "b/packed", Mode: 0644, Size: 5000, StoredSize: proto.Int64(337),
			StorageMetadata: entity.WithCompression((&entity.TarMetadata{TapeFile: 1, OffsetBytes: 2062}).Pack(), "zstd")},
	))
	require.NoError(t, err)
	require.Equal(t, int64(2062+337), media.WrittenBytes)
	export := func() *bytes.Buffer {
		var backup bytes.Buffer
		require.NoError(t, source.Export(ctx, &backup, []entity.LibraryEntityType{
			entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION,
		}))
		return &backup
	}
	_, target := newTestLibrary(t)
	require.NoError(t, target.Import(ctx, export(), false))
	positions, _, err := target.ListPositionsPage(ctx, media.ID, "a/", "", 10)
	require.NoError(t, err)
	require.Equal(t, proto.Int64(2062), positions[0].StoredSize)
	require.Empty(t, positions[0].StorageMetadata.GetCompression())

	// Import rejects a tar copy without a stored size and rolls back the whole replacement.
	require.NoError(t, source.db.Model(&Position{}).Where("media_id = ? AND path = ?", media.ID, "a/plain").
		Update("stored_size", nil).Error)
	db, rejected := newTestLibrary(t)
	require.ErrorContains(t, rejected.Import(ctx, export(), false), "stored size")
	var count int64
	require.NoError(t, db.Model(&Media{}).Count(&count).Error)
	require.Zero(t, count)

	// Scan publication applies the same rule to a member it enumerated.
	locator := &entity.TarMetadata{TapeFile: 2, OffsetBytes: 1337}
	added := &entity.ScanEntry{Path: "c/later", SizeBytes: 9000, Mode: 0o644,
		Storage: &entity.StoragePosition{Order: entity.TarStorageOrder(locator), Metadata: locator.Pack()}}
	_, err = target.ApplyScan(ctx, media.ID, 1, scanApplications(&ScanApplication{Action: ScanAdd, Entry: added}))
	require.ErrorContains(t, err, "stored size")
	added.StoredSizeBytes = proto.Int64(10062)
	applied, err := target.ApplyScan(ctx, media.ID, 1, scanApplications(&ScanApplication{Action: ScanAdd, Entry: added}))
	require.NoError(t, err)
	require.Equal(t, int64(2062+337+10062), applied.WrittenBytes)
}

func TestDataObjectLocatorRoundTrip(t *testing.T) {
	// Every Media that keeps a Media series member's objects as files takes positions in them, whether or not
	// its record belongs to a series; a tar Tape takes none.
	ctx := context.Background()
	metadata := entity.WithCompression((&entity.TarMetadata{ObjectPath: ".yatm/data/2.tar.lz4", OffsetBytes: 4097}).Pack(), "lz4")
	file := func() *MediaFile {
		return &MediaFile{Path: "photos/a.txt", Mode: 0o640, Size: 9000, StoredSize: proto.Int64(1550), StorageMetadata: proto.Clone(metadata).(*entity.StorageMetadata)}
	}
	for name, media := range map[string]*Media{
		"Volume": {Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "0b5ae8f7", Name: "one", Profile: entity.NewVolumeProfile("", false)},
		"Disc":   {Kind: entity.MediaKind_MEDIA_KIND_DISC, Identity: "2026-01-02", Name: "two", Profile: entity.NewDiscProfile("two")},
		"LTFS":   {Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ABC001", Name: "three", Profile: entity.NewTapeProfile(nil, "")},
	} {
		t.Run(name, func(t *testing.T) {
			_, source := newTestLibrary(t)
			_, target := newTestLibrary(t)
			stored, err := source.CommitMedia(ctx, media, mediaFileSource(file()))
			require.NoError(t, err)
			var backup bytes.Buffer
			require.NoError(t, source.Export(ctx, &backup, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION}))
			exported := bytes.Clone(backup.Bytes())
			require.NoError(t, target.Import(ctx, &backup, false))
			positions, err := target.ListMediaFilePositions(ctx, stored.ID, "", 10)
			require.NoError(t, err)
			require.Len(t, positions, 1)
			require.True(t, proto.Equal(metadata, positions[0].StorageMetadata))
			require.Equal(t, entity.TarStorageOrder(metadata.GetTar()), positions[0].StorageOrder())

			// A parity shard's file list has the line the backup has.
			line, err := PositionRecord(positions[0])
			require.NoError(t, err)
			require.Contains(t, string(exported), "\n"+string(line)+"\n")
			require.Contains(t, string(line), `"objectPath":".yatm/data/2.tar.lz4"`)
		})
	}
	_, lib := newTestLibrary(t)
	_, err := lib.CommitMedia(ctx, tarTestMedia(), mediaFileSource(file()))
	require.ErrorContains(t, err, "another Media format")
	onVolume := file()
	onVolume.StorageMetadata.GetTar().ObjectPath = ""
	_, err = lib.CommitMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "0b5ae8f7", Name: "one", Profile: entity.NewVolumeProfile("", false)}, mediaFileSource(onVolume))
	require.ErrorContains(t, err, "another Media format")
}
