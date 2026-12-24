package library

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library/librarytest"
	"github.com/stretchr/testify/require"
)

func TestMediaOnlyImportRejectsRebindingRetainedPositions(t *testing.T) {
	// A retained physical copy belongs to the original Media identity, not merely its integer ID.
	ctx := context.Background()
	target := newJSONLTestLibrary(t)
	_, err := target.CreateMedia(ctx, &Media{ID: 1, Kind: entity.MediaKind_MEDIA_KIND_TAPE,
		Identity: "ORIGINAL", Profile: entity.NewTapeProfile(nil, "")})
	require.NoError(t, err)
	require.NoError(t, target.db.Create(&Position{ID: 1, MediaID: 1, Path: "saved.txt",
		Signature: []byte("saved-content"), Mode: 0o644, Size: 10}).Error)

	// A valid Media-only snapshot from another catalog happens to reuse that numeric ID.
	source := newJSONLTestLibrary(t)
	_, err = source.CreateMedia(ctx, &Media{ID: 1, Kind: entity.MediaKind_MEDIA_KIND_TAPE,
		Identity: "DIFFERENT", Profile: entity.NewTapeProfile(nil, "")})
	require.NoError(t, err)
	var snapshot bytes.Buffer
	require.NoError(t, source.Export(ctx, &snapshot, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA}))

	// Reject the replacement atomically instead of claiming that the copy exists on different media.
	require.Error(t, target.Import(ctx, bytes.NewReader(snapshot.Bytes()), false))
	media, err := target.GetMedia(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, "ORIGINAL", media.Identity)
	position, err := readTestPosition(target, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), position.MediaID)
}

func TestMediaOnlyImportValidatesAllRetainedOwners(t *testing.T) {
	// Exercise metadata refresh and every immutable-owner boundary through the actual export format.
	for _, test := range []struct {
		name         string
		change       func(*Media)
		omitLast     bool
		wantConflict bool
	}{
		{name: "metadata refresh", change: func(value *Media) { value.Name, value.CapacityBytes = "Updated", 2048 }},
		{name: "profile changes", change: func(value *Media) {
			value.Profile = entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), "")
		}, wantConflict: true},
		{name: "identity changes", change: func(value *Media) { value.Identity = "DIFFERENT" }, wantConflict: true},
		{name: "owner moves to another ID", change: func(value *Media) { value.ID += 1000 }, wantConflict: true},
		{name: "owner omitted", omitLast: true, wantConflict: true},
		{name: "Media kind changes", change: func(value *Media) {
			value.Kind, value.Identity = entity.MediaKind_MEDIA_KIND_VOLUME, "c22e342a-e679-47e8-a48a-b250e4e96661"
			value.Profile = entity.NewVolumeProfile("", false)
		}, wantConflict: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Put the changed owner beyond the first page and retain separate File metadata for rollback checks.
			ctx := context.Background()
			target, source := newJSONLTestLibrary(t), newJSONLTestLibrary(t)
			require.NoError(t, target.SaveFile(ctx, &File{ID: 1, Name: "kept"}))
			require.NoError(t, source.SaveFile(ctx, &File{ID: 1, Name: "replacement"}))
			for index := 1; index <= batchSize+1; index++ {
				owner := &Media{ID: int64(index), Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: fmt.Sprintf("TAPE%03d", index),
					Profile: entity.NewTapeProfile(nil, "")}
				_, err := target.CreateMedia(ctx, owner)
				require.NoError(t, err)
				require.NoError(t, target.db.Create(&Position{ID: int64(index), MediaID: owner.ID, Path: "saved.txt"}).Error)
				if index == batchSize+1 && test.omitLast {
					continue
				}
				if index == batchSize+1 && test.change != nil {
					test.change(owner)
				}
				_, err = source.CreateMedia(ctx, owner)
				require.NoError(t, err)
			}
			var snapshot bytes.Buffer
			require.NoError(t, source.Export(ctx, &snapshot, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE}))

			// Validate the whole replacement before exposing either imported Media or File organization.
			err := target.Import(ctx, bytes.NewReader(snapshot.Bytes()), false)
			if test.wantConflict {
				require.ErrorContains(t, err, "Media-only import")
				file, err := target.GetFile(ctx, 1)
				require.NoError(t, err)
				require.Equal(t, "kept", file.Name)
				owner, err := target.GetMedia(ctx, int64(batchSize+1))
				require.NoError(t, err)
				require.Equal(t, fmt.Sprintf("TAPE%03d", batchSize+1), owner.Identity)
				require.NotNil(t, owner.Profile.GetTape().GetLtfs())
				return
			}
			require.NoError(t, err)
			owner, err := target.GetMedia(ctx, int64(batchSize+1))
			require.NoError(t, err)
			require.Equal(t, "Updated", owner.Name)
			require.Equal(t, int64(2048), owner.CapacityBytes)
			position, err := readTestPosition(target, int64(batchSize+1))
			require.NoError(t, err)
			require.Equal(t, owner.ID, position.MediaID)
		})
	}
}

func TestLegacyTapeOnlyImportPreservesRetainedOwners(t *testing.T) {
	// legacy partial backups use the same owner guard rather than trusting reused Tape IDs.
	for _, test := range []struct {
		name   string
		change func(*legacyLibraryTape)
		fail   bool
	}{
		{name: "metadata refresh", change: func(value *legacyLibraryTape) { value.Name = "Updated" }},
		{name: "different barcode", change: func(value *legacyLibraryTape) { value.Barcode = "DIFFERENT" }, fail: true},
		{name: "different encryption", change: func(value *legacyLibraryTape) { value.Encryption = "changed" }, fail: true},
		{name: "different ID", change: func(value *legacyLibraryTape) { value.ID = 2 }, fail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Preserve one known legacy-format copy while replacing only its Tape metadata.
			ctx := context.Background()
			lib := newJSONLTestLibrary(t)
			_, err := lib.CreateMedia(ctx, &Media{ID: 1, Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ORIGINAL",
				Profile: entity.NewTapeProfile(nil, "")})
			require.NoError(t, err)
			require.NoError(t, lib.db.Create(&Position{ID: 1, MediaID: 1, Path: "saved.txt"}).Error)
			tape := &legacyLibraryTape{ID: 1, Barcode: "ORIGINAL"}
			test.change(tape)
			snapshot, err := json.Marshal(map[string]any{"tapes": []*legacyLibraryTape{tape}})
			require.NoError(t, err)

			// Reject immutable changes, while accepting ordinary legacy metadata refreshes.
			err = lib.Import(ctx, bytes.NewReader(snapshot), false)
			if test.fail {
				require.ErrorContains(t, err, "Media-only import")
			} else {
				require.NoError(t, err)
			}
			owner, err := lib.GetMedia(ctx, 1)
			require.NoError(t, err)
			require.Equal(t, "ORIGINAL", owner.Identity)
			require.Empty(t, owner.Profile.GetTape().EncryptionKey)
			if !test.fail {
				require.Equal(t, "Updated", owner.Name)
			}
		})
	}
}

func TestImportsWithoutFilesKeepTheOriginalsOfALocation(t *testing.T) {
	// The originals of a Location, some below directories, stay when a backup replaces only Media.
	ctx := context.Background()
	source := newJSONLTestLibrary(t)
	_, err := source.CreateMedia(ctx, &Media{ID: 1, Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "REPLACED", Profile: entity.NewTapeProfile(nil, "")})
	require.NoError(t, err)
	var snapshot bytes.Buffer
	require.NoError(t, source.Export(ctx, &snapshot, []entity.LibraryEntityType{
		entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION}))
	legacy, err := json.Marshal(map[string]any{"tapes": []*legacyLibraryTape{{ID: 1, Barcode: "REPLACED"}}, "positions": []*legacyLibraryPosition{}})
	require.NoError(t, err)
	for name, backup := range map[string][]byte{"JSONL": snapshot.Bytes(), "legacy JSON": legacy} {
		t.Run(name, func(t *testing.T) {
			db, lib := newTestLibrary(t)
			location := locationTestSource(t, lib)
			observe(t, lib, location.ID, "top", "a/b/deep")
			require.ErrorIs(t, lib.Import(ctx, bytes.NewReader(backup), true), ErrImportDryRun)
			require.NoError(t, lib.Import(ctx, bytes.NewReader(backup), false))
			librarytest.RequirePathTrees(t, db)
			require.Equal(t, []string{"a/b/deep", "top"}, originalPaths(t, lib, location.ID))
			media, err := lib.GetMedia(ctx, 1)
			require.NoError(t, err)
			require.Equal(t, "REPLACED", media.Identity)
		})
	}
}

func TestImportsRefuseImpossibleCopies(t *testing.T) {
	// A copy without a place of its own, or with less than no content, comes from a damaged backup.
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)
	legacy, err := json.Marshal(map[string]any{"tapes": []*legacyLibraryTape{{ID: 1, Barcode: "TAPE01"}},
		"positions": []*legacyLibraryPosition{{ID: -5, TapeID: 1, Path: "a/b"}}})
	require.NoError(t, err)
	require.ErrorContains(t, lib.Import(ctx, bytes.NewReader(legacy), false), "invalid legacy Position identity")

	_, err = lib.CreateMedia(ctx, &Media{ID: 1, Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "TAPE01", Profile: entity.NewTapeProfile(nil, "")})
	require.NoError(t, err)
	require.NoError(t, lib.db.Create(&Position{MediaID: 1, Path: "a/b", Size: 7}).Error)
	var backup bytes.Buffer
	require.NoError(t, lib.Export(ctx, &backup, []entity.LibraryEntityType{
		entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION}))
	require.Contains(t, backup.String(), `"size":7`)
	damaged := strings.Replace(backup.String(), `"size":7`, `"size":-7`, 1)
	require.ErrorContains(t, lib.Import(ctx, strings.NewReader(damaged), false), "invalid imported Position size")
}
