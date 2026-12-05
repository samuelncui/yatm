package library

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// BenchmarkCommitMediaNewMedia applies the result of a Media Scan of a Volume without a Library
// record: one CommitMedia creates the Media with every file as a Position, its derived directories
// and the versions of the originals whose content it covers, in batches. The WAL Catalog already
// holds as many originals as the Volume has files; half are saved on another Media, and one Volume
// file in a hundred shares content with an original, two thirds of them unsaved. Besides the total it
// reports the statements of the Position inserts, the directory index and the covered versions, and
// the rest: the commits, the Media totals and building the batches.
// Run with -benchtime=1x: the operation creates the Media, so a second one would repeat it.
func BenchmarkCommitMediaNewMedia(b *testing.B) {
	count := commitMediaPerfCount()
	b.Run(fmt.Sprintf("files-%d", count), func(b *testing.B) {
		ctx := context.Background()
		lib, phases, covered := newCommitMediaPerfFixture(b, count)
		var media *Media
		var started, finished time.Time
		iterations := 0
		b.ReportAllocs()
		for b.Loop() {
			if iterations != 0 {
				b.Fatal("CommitMedia measurements require -benchtime=1x")
			}
			iterations++
			*phases = commitMediaPhases{}
			started = time.Now()
			var err error
			media, err = lib.CommitMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
				Identity: "11111111-1111-1111-1111-111111111111", Name: "Scanned",
				Profile: entity.NewVolumeProfile("", true)}, commitMediaPerfSource(count))
			finished = time.Now()
			require.NoError(b, err)
		}

		// The fixture is valid only when every file and every covered original was published. The
		// readers carry no timing callbacks.
		b.StopTimer()
		measured := *phases
		var files, versions int64
		require.NoError(b, lib.readDB().Model(ModelPosition).Where("media_id = ? AND is_dir = ?", media.ID, false).Count(&files).Error)
		require.NoError(b, lib.readDB().Model(&FileVersion{}).Count(&versions).Error)
		require.EqualValues(b, count, files)
		require.EqualValues(b, int64(count/2)+covered, versions)
		other := finished.Sub(started) - measured.insert - measured.directories - measured.coverage
		b.ReportMetric(float64(measured.insert.Nanoseconds()), "insert-ns/op")
		b.ReportMetric(float64(measured.directories.Nanoseconds()), "directories-ns/op")
		b.ReportMetric(float64(measured.coverage.Nanoseconds()), "coverage-ns/op")
		b.ReportMetric(float64(other.Nanoseconds()), "other-ns/op")
		b.ReportMetric(float64(measured.directoryReads), "directory-reads/op")
	})
}

// commitMediaPerfCount is 25,000 Volume files for routine runs; YATM_COMMIT_MEDIA_PERF_COUNT sets a
// larger confirmation run.
func commitMediaPerfCount() int {
	if count, err := strconv.Atoi(os.Getenv("YATM_COMMIT_MEDIA_PERF_COUNT")); err == nil && count > 0 {
		return count
	}
	return 25000
}

// commitMediaPhases sums the statements of one CommitMedia by phase across its batches: file Position
// inserts, Position reads and directory writes, and the statements on originals and versions.
type commitMediaPhases struct {
	insert, directories, coverage time.Duration
	directoryReads                int
}

func (p *commitMediaPhases) observe(statement *gorm.Statement, elapsed time.Duration) {
	switch statement.Table {
	case "file_locations", "file_versions", "file_version_archives":
		p.coverage += elapsed
	case "positions":
		rows, inserted := statement.Dest.([]*Position)
		switch {
		case strings.HasPrefix(statement.SQL.String(), "SELECT"):
			p.directories += elapsed
			p.directoryReads++
		case inserted && len(rows) > 0 && rows[0].IsDir:
			p.directories += elapsed
		case inserted:
			p.insert += elapsed
		}
	}
}

// register times every create, query and row statement on db, model hooks included. GORM renders a
// subquery as a dry run of its own; it executes nothing and is not timed.
func (p *commitMediaPhases) register(b *testing.B, db *gorm.DB) {
	const key = "commit_media_perf:started"
	start := func(tx *gorm.DB) {
		if !tx.DryRun {
			tx.InstanceSet(key, time.Now())
		}
	}
	finish := func(tx *gorm.DB) {
		if started, ok := tx.InstanceGet(key); ok {
			p.observe(tx.Statement, time.Since(started.(time.Time)))
		}
	}
	callbacks := db.Callback()
	require.NoError(b, callbacks.Create().Before("gorm:before_create").Register("commit_media_perf:start", start))
	require.NoError(b, callbacks.Create().After("gorm:after_create").Register("commit_media_perf:finish", finish))
	require.NoError(b, callbacks.Query().Before("gorm:query").Register("commit_media_perf:start", start))
	require.NoError(b, callbacks.Query().After("gorm:after_query").Register("commit_media_perf:finish", finish))
	require.NoError(b, callbacks.Row().Before("gorm:row").Register("commit_media_perf:start", start))
	require.NoError(b, callbacks.Row().After("gorm:row").Register("commit_media_perf:finish", finish))
}

// commitMediaPerfSource yields count Volume files in path order, seventy to a directory three levels
// deep. File 100s+50 has the content of original s when s is a multiple of three, which is saved,
// and of the unsaved original count/2+s otherwise.
func commitMediaPerfSource(count int) MediaFileSource {
	return func(_ context.Context, yield func(*MediaFile) error) error {
		checked := time.Now().UnixNano()
		for index := 0; index < count; index++ {
			content := fmt.Sprintf("volume/%d", index)
			if shared := index / 100; index%100 == 50 {
				original := shared
				if shared%3 != 0 {
					original = count/2 + shared
				}
				content = fmt.Sprintf("original/%d", original)
			}
			hash, size := commitMediaPerfContent(content)
			leaf := index / 70
			mtime := time.Unix(1_600_000_000+int64(index*7919%count), 0)
			if err := yield(&MediaFile{Path: fmt.Sprintf("d%03d/d%04d/d%06d/f%07d.dat", leaf/400, leaf/20, leaf, index),
				Size: size, Mode: 0o644, ModTime: mtime, WriteTime: mtime, Hash: hash,
				CheckedAtNS: checked, HealthJobID: 20}); err != nil {
				return err
			}
		}
		return nil
	}
}

func commitMediaPerfContent(content string) ([]byte, int64) {
	hash := sha256.Sum256([]byte(content))
	return hash[:], 1<<20 + int64(binary.BigEndian.Uint16(hash[:2]))
}

// newCommitMediaPerfFixture builds a WAL Catalog with count originals, the first half saved with one
// copy each on another Media, and returns how many originals the new Media covers without a version.
func newCommitMediaPerfFixture(b *testing.B, count int) (*Library, *commitMediaPhases, int64) {
	b.Helper()
	ctx := context.Background()
	catalog, err := resource.OpenCatalog("sqlite", filepath.Join(b.TempDir(), "catalog.db"), func(*gorm.DB) error { return nil })
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, catalog.Close()) })
	catalog.Write.Logger = logger.Discard
	lib := NewWithCatalog(catalog.Write, catalog.Read, nil)
	require.NoError(b, lib.PrepareTemporary(b.TempDir()))
	require.NoError(b, lib.AutoMigrate())
	location := &Location{Name: "Originals", ExecutorID: "local", RootPath: filepath.Join(b.TempDir(), "originals")}
	require.NoError(b, lib.CreateLocation(ctx, location))
	archive, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "22222222-2222-2222-2222-222222222222", Name: "Archive", Profile: entity.NewVolumeProfile("", false)})
	require.NoError(b, err)

	// Seed rows directly, so the fixture does not depend on the publication paths being measured.
	const seed = 500
	require.NoError(b, catalog.Write.Transaction(func(tx *gorm.DB) error {
		parent := &fileRow{Name: "originals", Kind: entity.FileKind_FILE_KIND_DIRECTORY}
		if err := tx.Create(parent).Error; err != nil {
			return err
		}
		for start := 0; start < count; start += seed {
			end := min(start+seed, count)
			files := make([]*fileRow, 0, end-start)
			for index := start; index < end; index++ {
				files = append(files, &fileRow{ParentID: parent.ID, Name: fmt.Sprintf("o%07d", index), Kind: entity.FileKind_FILE_KIND_REGULAR})
			}
			if err := tx.CreateInBatches(files, seed).Error; err != nil {
				return err
			}
			var originals []*FileLocation
			var versions []*FileVersion
			var copies []*Position
			for offset, file := range files {
				index := start + offset
				hash, size := commitMediaPerfContent(fmt.Sprintf("original/%d", index))
				signature, err := entity.NewFileSignature(hash, size)
				if err != nil {
					return err
				}
				originals = append(originals, &FileLocation{FileID: file.ID, LocationID: location.ID,
					Path: fmt.Sprintf("o/%07d", index), Size: size, Mode: 0o644, MtimeNS: int64(index), Signature: signature})
				if index >= count/2 {
					continue
				}
				versions = append(versions, &FileVersion{FileID: file.ID, Signature: signature, Size: size, Mode: 0o644, MtimeNS: int64(index)})
				copies = append(copies, &Position{MediaID: archive.ID, Path: fmt.Sprintf("a/%07d", index), WrittenAtNS: int64(index),
					Signature: signature, Size: size, FileDetail: &entity.PositionFile{Mode: 0o644, MtimeNs: int64(index)}})
			}
			if err := tx.CreateInBatches(originals, seed).Error; err != nil {
				return err
			}
			if len(versions) == 0 {
				continue
			}
			if err := tx.CreateInBatches(versions, seed).Error; err != nil {
				return err
			}
			archived := make([]*FileVersionArchive, 0, len(versions))
			for _, version := range versions {
				archived = append(archived, &FileVersionArchive{VersionID: version.ID, ArchivedAtNS: 1_700_000_000_000_000_000 + version.ID})
			}
			if err := tx.CreateInBatches(archived, seed).Error; err != nil {
				return err
			}
			if err := tx.CreateInBatches(copies, seed).Error; err != nil {
				return err
			}
		}
		return nil
	}))

	// File 100s+50 covers an unsaved original when s is not a multiple of three.
	var covered int64
	for shared := 0; shared*100+50 < count; shared++ {
		if shared%3 != 0 {
			covered++
		}
	}
	phases := new(commitMediaPhases)
	phases.register(b, catalog.Write)
	return lib, phases, covered
}
