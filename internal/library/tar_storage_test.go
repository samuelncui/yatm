package library

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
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
	// Commit real typed BLOBs, including a zero-length member of one header block.
	ctx := context.Background()
	_, source := newTestLibrary(t)
	_, target := newTestLibrary(t)
	locator := &entity.TarMetadata{TapeFile: 2, OffsetBytes: 1024, EndOffsetBytes: 1536}
	metadata := locator.Pack()
	media, err := source.CommitMedia(ctx, tarTestMedia(), mediaFileSource(&MediaFile{
		Path: "archives/0000000000000002/empty.txt", Mode: 0640, StorageMetadata: metadata,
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
					locator := &entity.TarMetadata{TapeFile: 0, OffsetBytes: uint64(i) * 512, EndOffsetBytes: uint64(i+1) * 512}
					file := &MediaFile{Path: fmt.Sprintf("archives/0000000000000001/file-%03d", i), Mode: 0644}
					if format == entity.TapeFormatTarPAXV1 {
						file.StorageMetadata = locator.Pack()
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
		"start alignment": func(_ *Media, f *MediaFile) { f.StorageMetadata.GetTar().OffsetBytes = 1 },
		"end alignment":   func(_ *Media, f *MediaFile) { f.StorageMetadata.GetTar().EndOffsetBytes = 1000 },
		"stored size":     func(_ *Media, f *MediaFile) { f.StoredSize = proto.Int64(1023) },
		"empty member":    func(_ *Media, f *MediaFile) { f.StorageMetadata.GetTar().EndOffsetBytes = 0 },
		"wrong backend":   func(_ *Media, f *MediaFile) { f.StorageMetadata = (&entity.LtfsMetadata{}).Pack() },
		"invalid profile": func(m *Media, _ *MediaFile) { m.Profile.GetTape().GetTar().RecordBytes = proto.Uint32(100) },
	} {
		t.Run(name, func(t *testing.T) {
			// A malformed locator must not register Media or publish any Position.
			db, lib := newTestLibrary(t)
			media := tarTestMedia()
			locator := &entity.TarMetadata{TapeFile: 1, OffsetBytes: 0, EndOffsetBytes: 1024}
			file := &MediaFile{Path: "archives/0000000000000001/member", Mode: 0644, StorageMetadata: locator.Pack()}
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
			metadata := &entity.TarMetadata{TapeFile: 1, OffsetBytes: uint64(i) * 512, EndOffsetBytes: uint64(i+1) * 512}
			if err := yield(&MediaFile{
				Path: fmt.Sprintf("archives/0000000000000001/file-%03d", i), Mode: 0644,
				StorageMetadata: metadata.Pack(),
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
		Update("storage_metadata", (&entity.TarMetadata{TapeFile: 1, EndOffsetBytes: 0}).Pack()).Error)
	var backup bytes.Buffer
	require.NoError(t, source.Export(ctx, &backup, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION}))

	// An empty-range member rolls back Media as well as Position publication.
	require.Error(t, target.Import(ctx, &backup, false))
	var count int64
	require.NoError(t, target.db.Model(&Media{}).Count(&count).Error)
	require.Zero(t, count)
}

func TestTarCompressedLocatorPublicationAndImport(t *testing.T) {
	// A compressed member's frames need not align; its stored size equals the extent they occupy.
	ctx := context.Background()
	_, source := newTestLibrary(t)
	plain := &entity.TarMetadata{TapeFile: 1, OffsetBytes: 0, EndOffsetBytes: 1024}
	compressed := &entity.TarMetadata{TapeFile: 2, OffsetBytes: 1000, EndOffsetBytes: 1337}
	media, err := source.CommitMedia(ctx, tarTestMedia(), mediaFileSource(
		&MediaFile{Path: "archives/0000000000000001/plain", Mode: 0644, Size: 10,
			StorageMetadata: plain.Pack()},
		&MediaFile{Path: "archives/0000000000000002/packed", Mode: 0644, Size: 5000, StoredSize: proto.Int64(337),
			StorageMetadata: entity.WithCompression(compressed.Pack(), "zstd")},
	))
	require.NoError(t, err)
	require.Equal(t, int64(10+337), media.WrittenBytes)
	export := func() *bytes.Buffer {
		var backup bytes.Buffer
		require.NoError(t, source.Export(ctx, &backup, []entity.LibraryEntityType{
			entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION,
		}))
		return &backup
	}
	_, target := newTestLibrary(t)
	require.NoError(t, target.Import(ctx, export(), false))

	// Import rejects a stored size that disagrees with the extent and rolls back the whole replacement.
	require.NoError(t, source.db.Model(&Position{}).Where("media_id = ? AND path = ?", media.ID, "archives/0000000000000002/packed").
		Update("stored_size", 336).Error)
	db, rejected := newTestLibrary(t)
	require.ErrorContains(t, rejected.Import(ctx, export(), false), "stored size")
	var count int64
	require.NoError(t, db.Model(&Media{}).Count(&count).Error)
	require.Zero(t, count)

	// Scan publication applies the same rule to a compressed member it enumerated.
	mode := uint32(0o644)
	locator := &entity.TarMetadata{TapeFile: 2, OffsetBytes: 1337, EndOffsetBytes: 1400}
	_, err = target.ApplyScan(ctx, media.ID, 1, scanApplications(&ScanApplication{Action: ScanAdd, Entry: &entity.ScanEntry{
		Path: "archives/0000000000000002/later", SizeBytes: 9000, StoredSizeBytes: proto.Int64(62), Mode: mode,
		Storage: &entity.StoragePosition{Order: entity.TarStorageOrder(locator), Metadata: entity.WithCompression(locator.Pack(), "zstd")}}}))
	require.ErrorContains(t, err, "stored size differs")
}
