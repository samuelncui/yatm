package files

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
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// BenchmarkKeepIdenticalGroups keeps one copy of every group of a Locations Identical result, one
// request a group as the web interface sends them: each request validates the group's current
// connected component and observes every copy, then removes the other copies to their Location's
// Trash and publishes the removals. Every group has three recorded copies four directories deep on a
// WAL Catalog, two in the first Location and one in the second; the request keeps the first copy, so
// it removes one copy from each Location. Fingerprints come from one complete Find outside the
// timer. Run with -benchtime=1x: the requests remove their copies, so a second pass would find no
// groups.
func BenchmarkKeepIdenticalGroups(b *testing.B) {
	groups := identicalKeepPerfGroups()
	b.Run(fmt.Sprintf("groups-%d", groups), func(b *testing.B) {
		ctx := context.Background()
		exe, catalog, scope, requests, roots := newIdenticalKeepPerfFixture(b, groups)
		iterations := 0
		var elapsed time.Duration
		b.ReportAllocs()
		for b.Loop() {
			if iterations != 0 {
				b.Fatal("Keep measurements require -benchtime=1x")
			}
			iterations++
			started := time.Now()
			for _, request := range requests {
				seed, err := strconv.ParseInt(request.GroupId, 10, 64)
				require.NoError(b, err)
				stream := &summaryStream{ctx: ctx}
				require.NoError(b, KeepIdentical(exe, scope, seed, request, stream))
				require.True(b, stream.last.Completed)
				require.EqualValues(b, 2, stream.last.SucceededCount)
			}
			elapsed = time.Since(started)
		}

		// The run is valid only when every survivor stayed, every other copy is in its Location's Trash
		// and only the survivors' originals remain.
		b.StopTimer()
		var originals int64
		require.NoError(b, catalog.Read.Model(&library.FileLocation{}).Count(&originals).Error)
		require.EqualValues(b, groups, originals)
		for _, request := range requests {
			require.FileExists(b, filepath.Join(roots[0], request.Keep.GetLocation().Path))
		}
		for _, root := range roots {
			entries, err := os.ReadDir(filepath.Join(root, library.LocationTrashDirectory))
			require.NoError(b, err)
			require.NotEmpty(b, entries)
		}
		b.ReportMetric(float64(elapsed.Nanoseconds())/float64(groups), "ns/group")
	})
}

// identicalKeepPerfGroups is 1,000 groups for routine runs; YATM_IDENTICAL_KEEP_PERF_GROUPS sets a
// larger confirmation run.
func identicalKeepPerfGroups() int {
	if count, err := strconv.Atoi(os.Getenv("YATM_IDENTICAL_KEEP_PERF_GROUPS")); err == nil && count > 0 {
		return count
	}
	return 1000
}

// newIdenticalKeepPerfFixture writes the copies and seeds their Files, originals and native tracking
// keys directly, so the fixture does not depend on the paths being measured. It reads every group's
// fingerprint from one complete Find.
func newIdenticalKeepPerfFixture(b *testing.B, groups int) (*executor.Executor, *resource.Catalog, library.IdenticalScope, []*entity.KeepIdenticalRequest, []string) {
	b.Helper()
	ctx := context.Background()
	base := b.TempDir()
	work := filepath.Join(base, "work")
	catalog, err := resource.OpenCatalog("sqlite", filepath.Join(base, "catalog.db"), func(*gorm.DB) error { return nil })
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, catalog.Close()) })
	catalog.Write.Logger = logger.Discard
	lib := library.NewWithCatalog(catalog.Write, catalog.Read, nil)
	require.NoError(b, lib.PrepareTemporary(work))
	require.NoError(b, lib.AutoMigrate())
	var access []executor.AccessRange
	roots := make([]string, 2)
	for index := range roots {
		roots[index] = filepath.Join(base, fmt.Sprintf("location-%d", index))
		require.NoError(b, os.Mkdir(roots[index], 0o755))
		access = append(access, executor.AccessRange{Root: roots[index]})
	}
	exe := executor.NewWithCatalog(catalog.Write, catalog.Read, lib, nil, nil, nil,
		executor.Paths{Work: work, Access: access}, executor.Scripts{}, nil)
	require.NoError(b, exe.AutoMigrate())
	scope := library.IdenticalScope{Source: library.IdenticalLocations}
	locations := make([]*library.Location, len(roots))
	for index, root := range roots {
		roots[index], err = exe.LocationRoot(root)
		require.NoError(b, err)
		locations[index] = &library.Location{Name: fmt.Sprintf("Copies %d", index), ExecutorID: "local", RootPath: roots[index]}
		require.NoError(b, lib.CreateLocation(ctx, locations[index]))
		scope.Roots = append(scope.Roots, library.IdenticalRoot{LocationID: locations[index].ID})
	}

	// Copy i lives in photos/yYYYY/dDD/ of both Locations and in backup/photos/yYYYY/dDD/ of the first.
	type copyPlacement struct {
		location int
		path     string
	}
	placements := func(index int) []copyPlacement {
		relative := fmt.Sprintf("photos/y%04d/d%02d/IMG_%06d.JPG", 2000+index/1000, index%100, index)
		return []copyPlacement{{0, relative}, {0, "backup/" + relative}, {1, relative}}
	}
	tracker := executor.NewTracker()
	parent, err := lib.MkdirAll(ctx, 0, "copies", 0o755)
	require.NoError(b, err)
	const seed = 500
	requests := make([]*entity.KeepIdenticalRequest, 0, groups)
	require.NoError(b, catalog.Write.Transaction(func(tx *gorm.DB) error {
		for start := 0; start < groups; start += seed {
			end := min(start+seed, groups)
			rows := make([]map[string]any, 0, 3*(end-start))
			for index := start; index < end; index++ {
				for member := range placements(index) {
					rows = append(rows, map[string]any{"parent_id": parent.ID, "name": fmt.Sprintf("IMG_%06d-%d.JPG", index, member),
						"kind": int(entity.FileKind_FILE_KIND_REGULAR), "note": ""})
				}
			}
			if err := tx.Table("files").CreateInBatches(rows, seed).Error; err != nil {
				return err
			}
			var ids []int64
			if err := tx.Table("files").Where("parent_id = ?", parent.ID).Order("id").Offset(3*start).Limit(len(rows)).Pluck("id", &ids).Error; err != nil {
				return err
			}
			var originals []*library.FileLocation
			var keys []*library.FileTrackingKey
			for index := start; index < end; index++ {
				hash := sha256.Sum256([]byte(fmt.Sprintf("copy/%d", index)))
				content := hash[:]
				signature, err := entity.NewFileSignature(hash[:], int64(len(content)))
				if err != nil {
					return err
				}
				for member, placement := range placements(index) {
					full := filepath.Join(roots[placement.location], filepath.FromSlash(placement.path))
					if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
						return err
					}
					if err := os.WriteFile(full, content, 0o644); err != nil {
						return err
					}
					// The Executor's Lstat carries the Linux birth time its tracking keys include.
					info, err := executor.Lstat(full)
					if err != nil {
						return err
					}
					id := ids[3*(index-start)+member]
					originals = append(originals, &library.FileLocation{FileID: id, LocationID: locations[placement.location].ID,
						Path: placement.path, Size: info.Size(), Mode: uint32(info.Mode()), MtimeNS: info.ModTime().UnixNano(), Signature: signature})
					for _, key := range tracker.Observe(full, info) {
						key.FileID = id
						keys = append(keys, key)
					}
				}
				requests = append(requests, &entity.KeepIdenticalRequest{GroupId: strconv.FormatInt(ids[3*(index-start)], 10),
					Keep: &entity.FileOperationRef{Target: &entity.FileOperationRef_Location{Location: &entity.LocationEntryRef{
						LocationId: locations[0].ID, Path: placements(index)[0].path}}}})
			}
			if err := tx.CreateInBatches(originals, seed).Error; err != nil {
				return err
			}
			if len(keys) > 0 {
				if err := tx.CreateInBatches(keys, seed).Error; err != nil {
					return err
				}
			}
		}
		return nil
	}))

	// The web interface reviews each group's fingerprint in a retained Find result.
	snapshot, err := lib.OpenIdenticalSnapshot(ctx, scope)
	require.NoError(b, err)
	defer func() { require.NoError(b, snapshot.Close()) }()
	require.EqualValues(b, groups, snapshot.GroupCount)
	for _, request := range requests {
		group, err := snapshot.Group(request.GroupId)
		require.NoError(b, err)
		require.EqualValues(b, 3, group.Count)
		request.Fingerprint = group.Fingerprint
	}
	return exe, catalog, scope, requests, roots
}
