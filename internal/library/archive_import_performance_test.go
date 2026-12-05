package library

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// BenchmarkImportArchivePositionSelection measures adding a whole recorded Volume to the Library:
// first the report (dry run), then the admission itself, on one WAL Catalog. The Volume's files lie
// seventy to a directory three levels deep; one in ten has content the Library already holds as a
// File version elsewhere, one in a hundred repeats another file's content and one in a thousand
// has no signature. Both runs must report the counts the fixture predicts.
// Run with -benchtime=1x: the admission creates the Files, so a second one would admit nothing.
func BenchmarkImportArchivePositionSelection(b *testing.B) {
	ctx := context.Background()
	count := archiveImportPerfCount()
	lib, media, want := newArchiveImportPerfFixture(b, count)
	b.Run(fmt.Sprintf("report-%d", count), func(b *testing.B) {
		var got *ArchiveImportResult
		b.ReportAllocs()
		for b.Loop() {
			var err error
			got, err = lib.ImportArchivePositionSelection(ctx, nil, &media.ID, true)
			require.NoError(b, err)
		}
		require.Equal(b, want, archiveImportCounts(got))
	})
	b.Run(fmt.Sprintf("admission-%d", count), func(b *testing.B) {
		var got *ArchiveImportResult
		iterations := 0
		b.ReportAllocs()
		for b.Loop() {
			if iterations != 0 {
				b.Fatal("admission measurements require -benchtime=1x")
			}
			iterations++
			var err error
			got, err = lib.ImportArchivePositionSelection(ctx, nil, &media.ID, false)
			require.NoError(b, err)
		}
		require.Equal(b, want, archiveImportCounts(got))
	})
}

// archiveImportCounts lists the public counters of a result in a comparable form.
func archiveImportCounts(result *ArchiveImportResult) [5]int64 {
	return [5]int64{result.Files, result.Directories, result.SkippedFiles, result.ExistingFiles, result.SkippedUnsigned}
}

// archiveImportPerfCount is 25,000 Volume files for routine runs; YATM_ARCHIVE_IMPORT_PERF_COUNT sets
// a larger confirmation run.
func archiveImportPerfCount() int {
	if count, err := strconv.Atoi(os.Getenv("YATM_ARCHIVE_IMPORT_PERF_COUNT")); err == nil && count > 0 {
		return count
	}
	return 25000
}

// archiveImportPerfContent names the content of Volume file index: file 10k+3 holds content the
// Library already saved, file 100k+57 repeats file 100k+7 and file 1000k+999 is unsigned.
func archiveImportPerfContent(index int) (string, bool) {
	switch {
	case index%1000 == 999:
		return "", false
	case index%10 == 3:
		return fmt.Sprintf("held/%d", index), true
	case index%100 == 57:
		return fmt.Sprintf("volume/%d", index-50), true
	}
	return fmt.Sprintf("volume/%d", index), true
}

func archiveImportPerfSignature(b *testing.B, content string) ([]byte, []byte, int64) {
	hash := sha256.Sum256([]byte(content))
	size := int64(4096 + int(hash[0]))
	signature, err := entity.NewFileSignature(hash[:], size)
	require.NoError(b, err)
	return hash[:], signature, size
}

// newArchiveImportPerfFixture records the Volume and the Library's held content, and returns the
// counts an admission of the whole Volume reports.
func newArchiveImportPerfFixture(b *testing.B, count int) (*Library, *Media, [5]int64) {
	b.Helper()
	ctx := context.Background()
	catalog, err := resource.OpenCatalog("sqlite", filepath.Join(b.TempDir(), "catalog.db"), func(*gorm.DB) error { return nil })
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, catalog.Close()) })
	catalog.Write.Logger = logger.Discard
	catalog.Read.Logger = logger.Discard
	lib := NewWithCatalog(catalog.Write, catalog.Read, nil)
	require.NoError(b, lib.PrepareTemporary(b.TempDir()))
	require.NoError(b, lib.AutoMigrate())

	// An earlier admission left Unforged, and saved Files elsewhere hold one Volume file in ten.
	const seed = 500
	require.NoError(b, catalog.Write.Transaction(func(tx *gorm.DB) error {
		for _, name := range []string{"Unforged", "Organized"} {
			if err := tx.Create(&fileRow{Name: name, Kind: entity.FileKind_FILE_KIND_DIRECTORY}).Error; err != nil {
				return err
			}
		}
		var organized fileRow
		if err := tx.Where("parent_id = 0 AND name = ?", "Organized").First(&organized).Error; err != nil {
			return err
		}
		var files []*fileRow
		var versions []*FileVersion
		flush := func() error {
			if len(files) == 0 {
				return nil
			}
			if err := tx.CreateInBatches(files, seed).Error; err != nil {
				return err
			}
			for index, file := range files {
				versions[index].FileID = file.ID
			}
			if err := tx.CreateInBatches(versions, seed).Error; err != nil {
				return err
			}
			files, versions = files[:0], versions[:0]
			return nil
		}
		for index := 3; index < count; index += 10 {
			content, _ := archiveImportPerfContent(index)
			_, signature, size := archiveImportPerfSignature(b, content)
			files = append(files, &fileRow{ParentID: organized.ID, Name: fmt.Sprintf("h%07d", index), Kind: entity.FileKind_FILE_KIND_REGULAR})
			versions = append(versions, &FileVersion{Signature: signature, Size: size, Mode: 0o644})
			if len(files) == seed {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		return flush()
	}))

	// Record the Volume through the production publication, derived directories included.
	media, err := lib.CommitMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "33333333-3333-3333-3333-333333333333", Name: "Recorded",
		Profile: entity.NewVolumeProfile("", false)}, func(_ context.Context, yield func(*MediaFile) error) error {
		written := time.Unix(1_700_000_000, 0)
		for index := 0; index < count; index++ {
			leaf := index / 70
			file := &MediaFile{Path: fmt.Sprintf("d%03d/d%04d/d%06d/f%07d.dat", leaf/400, leaf/20, leaf, index),
				Size: 4096, Mode: 0o644, ModTime: written, WriteTime: written}
			if content, signed := archiveImportPerfContent(index); signed {
				file.Hash, _, file.Size = archiveImportPerfSignature(b, content)
			}
			if err := yield(file); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(b, err)

	// Every directory holds new content, so the admission creates the Media's directory and all of them.
	var want [5]int64
	leaves := (count + 69) / 70
	want[1] = 1 + int64((leaves+399)/400+(leaves+19)/20+leaves)
	for index := 0; index < count; index++ {
		content, signed := archiveImportPerfContent(index)
		switch {
		case !signed:
			want[2]++
		case content != fmt.Sprintf("volume/%d", index):
			want[3]++
		default:
			want[0]++
		}
	}
	return lib, media, want
}
