package files

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// BenchmarkPermanentDeleteTrashSubtree deletes one large directory inside the Library Trash for good,
// as the web interface does: a dry run states the counts its confirmation shows, then the confirmed
// Remove deletes the subtree. A hundred Files share each leaf directory and a hundred leaves each
// middle directory. Every File has a saved version with one save observation, every second File an
// original with a tracking key and every tenth File a tag. It reports the confirmation and the
// deletion separately. Run with -benchtime=1x: the operation deletes its fixture.
func BenchmarkPermanentDeleteTrashSubtree(b *testing.B) {
	count := permanentPerfCount()
	b.Run(fmt.Sprintf("files-%d", count), func(b *testing.B) {
		ctx := context.Background()
		exe, catalog, selected, directories := newPermanentPerfFixture(b, count)
		s := &service{exe: exe, permanent: true}
		spec := &entity.FileOperationSpec{Kind: opRemove, Sources: []*entity.FileOperationRef{libraryRef(selected)}}
		var counted, removed *entity.FileOperationSummary
		var confirm, remove time.Duration
		iterations := 0
		b.ReportAllocs()
		for b.Loop() {
			if iterations != 0 {
				b.Fatal("permanent delete measurements require -benchtime=1x")
			}
			iterations++
			started := time.Now()
			stream := &summaryStream{ctx: ctx}
			require.NoError(b, s.execute(spec, true, stream))
			counted = stream.last
			confirmed := time.Now()
			stream = &summaryStream{ctx: ctx}
			require.NoError(b, s.execute(spec, false, stream))
			removed = stream.last
			confirm, remove = confirmed.Sub(started), time.Since(confirmed)
		}

		// The run is valid only when the confirmation counted the whole subtree and the Remove deleted
		// exactly it, keeping the Trash and the container that held the selection.
		b.StopTimer()
		require.EqualValues(b, count, counted.FileCount)
		require.EqualValues(b, directories, counted.DirectoryCount)
		require.EqualValues(b, count, counted.VersionCount)
		require.True(b, removed.Completed)
		require.EqualValues(b, int64(count)+directories, removed.SucceededCount)
		for model, expected := range map[any]int64{library.ModelFile: 2, &library.FileVersion{}: 0, &library.FileVersionArchive{}: 0,
			&library.FileLocation{}: 0, &library.FileTrackingKey{}: 0, library.ModelFileTag: 0} {
			var rows int64
			require.NoError(b, catalog.Read.Model(model).Count(&rows).Error)
			require.Equal(b, expected, rows)
		}
		b.ReportMetric(float64(confirm.Nanoseconds()), "confirm-ns/op")
		b.ReportMetric(float64(remove.Nanoseconds()), "delete-ns/op")
	})
}

// permanentPerfCount is 10,000 Files for routine runs; YATM_PERMANENT_DELETE_PERF_COUNT sets a larger
// confirmation run, 990,000 for about a million entries.
func permanentPerfCount() int {
	if count, err := strconv.Atoi(os.Getenv("YATM_PERMANENT_DELETE_PERF_COUNT")); err == nil && count > 0 {
		return count
	}
	return 10000
}

// summaryStream keeps only the latest summary, so a large result stream does not retain its entries.
type summaryStream struct {
	ctx  context.Context
	last *entity.FileOperationSummary
}

func (s *summaryStream) Context() context.Context { return s.ctx }
func (s *summaryStream) Send(update *entity.FileOperationResult) error {
	if update.Summary != nil {
		s.last = update.Summary
	}
	return nil
}

// newPermanentPerfFixture builds a WAL Catalog whose Library Trash holds one directory with count
// Files below it, and returns that directory's ID and how many directories its subtree has.
func newPermanentPerfFixture(b *testing.B, count int) (*executor.Executor, *resource.Catalog, int64, int64) {
	b.Helper()
	ctx := context.Background()
	base := b.TempDir()
	root, work := filepath.Join(base, "originals"), filepath.Join(base, "work")
	require.NoError(b, os.Mkdir(root, 0o755))
	catalog, err := resource.OpenCatalog("sqlite", filepath.Join(base, "catalog.db"), func(*gorm.DB) error { return nil })
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, catalog.Close()) })
	catalog.Write.Logger = logger.Discard
	lib := library.NewWithCatalog(catalog.Write, catalog.Read, nil)
	require.NoError(b, lib.PrepareTemporary(work))
	require.NoError(b, lib.AutoMigrate())
	exe := executor.NewWithCatalog(catalog.Write, catalog.Read, lib, nil, nil, nil,
		executor.Paths{Work: work, Access: []executor.AccessRange{{Root: root}}}, executor.Scripts{}, nil)
	require.NoError(b, exe.AutoMigrate())
	root, err = exe.LocationRoot(root)
	require.NoError(b, err)
	location := &library.Location{Name: "Originals", ExecutorID: "local", RootPath: root}
	require.NoError(b, lib.CreateLocation(ctx, location))

	// Seed rows directly, so the fixture does not depend on the operation being measured: the Trash,
	// its container 1, the selected directory 2, then the middle and leaf directories and the Files.
	const seed = 500
	directory, regular := int(entity.FileKind_FILE_KIND_DIRECTORY), int(entity.FileKind_FILE_KIND_REGULAR)
	leaves := (count + 99) / 100
	middles := (leaves + 99) / 100
	firstLeaf, firstFile := int64(3+middles), int64(3+middles+leaves)
	row := func(id, parent int64, name string, kind int) map[string]any {
		return map[string]any{"id": id, "parent_id": parent, "name": name, "kind": kind, "note": ""}
	}
	require.NoError(b, catalog.Write.Transaction(func(tx *gorm.DB) error {
		rows := []map[string]any{row(library.TrashFileID, 0, library.TrashName, directory), row(1, library.TrashFileID, "1", directory), row(2, 1, "big", directory)}
		for middle := 0; middle < middles; middle++ {
			rows = append(rows, row(int64(3+middle), 2, fmt.Sprintf("m%03d", middle), directory))
		}
		for leaf := 0; leaf < leaves; leaf++ {
			rows = append(rows, row(firstLeaf+int64(leaf), int64(3+leaf/100), fmt.Sprintf("l%05d", leaf), directory))
		}
		if err := tx.Table("files").CreateInBatches(rows, seed).Error; err != nil {
			return err
		}
		for start := 0; start < count; start += seed {
			end := min(start+seed, count)
			files := make([]map[string]any, 0, end-start)
			versions := make([]*library.FileVersion, 0, end-start)
			var originals []*library.FileLocation
			var keys []*library.FileTrackingKey
			var tags []*library.FileTag
			for index := start; index < end; index++ {
				id := firstFile + int64(index)
				files = append(files, row(id, firstLeaf+int64(index/100), fmt.Sprintf("f%07d.dat", index), regular))
				versions = append(versions, &library.FileVersion{FileID: id, Signature: []byte(fmt.Sprintf("saved/%07d", index)), Size: int64(index)})
				if index%2 == 0 {
					originals = append(originals, &library.FileLocation{FileID: id, LocationID: location.ID, Path: fmt.Sprintf("o/%07d.dat", index), Mode: 0o644})
					keys = append(keys, &library.FileTrackingKey{FileID: id, Kind: library.TrackingNative, Scope: "perf", KeyValue: []byte(strconv.Itoa(index))})
				}
				if index%10 == 0 {
					tags = append(tags, &library.FileTag{FileID: id, Tag: "kept"})
				}
			}
			if err := tx.Table("files").CreateInBatches(files, seed).Error; err != nil {
				return err
			}
			if err := tx.CreateInBatches(versions, seed).Error; err != nil {
				return err
			}
			archived := make([]*library.FileVersionArchive, 0, len(versions))
			for _, version := range versions {
				archived = append(archived, &library.FileVersionArchive{VersionID: version.ID, ArchivedAtNS: 1_700_000_000_000_000_000 + version.ID})
			}
			for _, batch := range []any{archived, originals, keys, tags} {
				if err := tx.CreateInBatches(batch, seed).Error; err != nil {
					return err
				}
			}
		}
		return nil
	}))
	return exe, catalog, 2, int64(1 + middles + leaves)
}
