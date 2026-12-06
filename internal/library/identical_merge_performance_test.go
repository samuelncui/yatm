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

// BenchmarkMergeIdenticalGroups merges every group of a Library Identical result one request at a
// time, as FilesService.MergeIdentical does for each group the web interface sends: the request
// rebuilds the group's current connected component, checks the reviewed fingerprint and the
// target's membership, then merges the other members into the target. Every group has three Files
// on a WAL Catalog: the target with an original and its saved version, a second File with an
// original, the same saved content and an older version of its own, and a third File known only by
// the same saved content. Each saved version has one save observation, and every File has a tag and
// a Note. Fingerprints come from one complete Find outside the timer. Run with -benchtime=1x: the
// merges retire their sources, so a second pass would find no groups.
func BenchmarkMergeIdenticalGroups(b *testing.B) {
	groups := identicalMergePerfGroups()
	b.Run(fmt.Sprintf("groups-%d", groups), func(b *testing.B) {
		ctx := context.Background()
		lib, fixture := newIdenticalMergePerfFixture(b, groups)
		scope := IdenticalScope{Source: IdenticalLibrary}
		iterations := 0
		var elapsed time.Duration
		b.ReportAllocs()
		for b.Loop() {
			if iterations != 0 {
				b.Fatal("Merge measurements require -benchtime=1x")
			}
			iterations++
			started := time.Now()
			for _, group := range fixture {
				merged, err := mergeIdenticalPerfGroup(ctx, lib, scope, group)
				require.NoError(b, err)
				require.EqualValues(b, 2, merged)
			}
			elapsed = time.Since(started)
		}

		// The run is valid only when every source left the Library for the Trash, the targets kept
		// their originals and the shared saved content became one version per target.
		b.StopTimer()
		db := lib.readDB()
		var trashed, originals, versions int64
		require.NoError(b, db.Model(&fileRow{}).Where("parent_id IN (?)",
			db.Model(&fileRow{}).Select("id").Where("parent_id IN (?)",
				db.Model(&fileRow{}).Select("id").Where("parent_id = ?", TrashFileID))).Count(&trashed).Error)
		require.NoError(b, db.Model(&FileLocation{}).Count(&originals).Error)
		require.NoError(b, db.Model(&FileVersion{}).Count(&versions).Error)
		require.EqualValues(b, 2*groups, trashed)
		require.EqualValues(b, groups, originals)
		require.EqualValues(b, 2*groups, versions)
		b.ReportMetric(float64(elapsed.Nanoseconds())/float64(groups), "ns/group")
	})
}

// identicalMergePerfGroups is 1,000 groups for routine runs; YATM_IDENTICAL_MERGE_PERF_GROUPS sets a
// larger confirmation run.
func identicalMergePerfGroups() int {
	if count, err := strconv.Atoi(os.Getenv("YATM_IDENTICAL_MERGE_PERF_GROUPS")); err == nil && count > 0 {
		return count
	}
	return 1000
}

type identicalMergePerfGroup struct {
	id          string
	fingerprint string
	target      int64
}

// mergeIdenticalPerfGroup performs the steps of one FilesService.MergeIdentical request.
func mergeIdenticalPerfGroup(ctx context.Context, lib *Library, scope IdenticalScope, group identicalMergePerfGroup) (_ int64, rerr error) {
	seed, err := strconv.ParseInt(group.id, 10, 64)
	if err != nil {
		return 0, err
	}
	snapshot, err := lib.OpenIdenticalComponent(ctx, scope, seed)
	if err != nil {
		return 0, err
	}
	defer func() {
		if err := snapshot.Close(); err != nil && rerr == nil {
			rerr = err
		}
	}()
	current, err := snapshot.CurrentGroup(group.id, group.fingerprint)
	if err != nil {
		return 0, err
	}
	found, err := snapshot.HasMember(current.ID, group.target)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, fmt.Errorf("target %d is not a member of group %s", group.target, group.id)
	}
	return lib.MergeFileMembers(ctx, group.target, func(yield func([]int64) error) error {
		return snapshot.WalkMembers(current.ID, func(members []IdenticalMember) error {
			ids := make([]int64, 0, len(members))
			for _, member := range members {
				if member.FileID != group.target {
					ids = append(ids, member.FileID)
				}
			}
			return yield(ids)
		})
	}, false)
}

// newIdenticalMergePerfFixture seeds the groups directly, so the fixture does not depend on the
// paths being measured, and reads every group's fingerprint from one complete Find.
func newIdenticalMergePerfFixture(b *testing.B, groups int) (*Library, []identicalMergePerfGroup) {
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

	const seed = 500
	result := make([]identicalMergePerfGroup, 0, groups)
	require.NoError(b, catalog.Write.Transaction(func(tx *gorm.DB) error {
		parents := make([]*fileRow, 0, 100)
		for index := range cap(parents) {
			parents = append(parents, &fileRow{Name: fmt.Sprintf("d%02d", index), Kind: entity.FileKind_FILE_KIND_DIRECTORY})
		}
		if err := tx.Create(parents).Error; err != nil {
			return err
		}
		for start := 0; start < groups; start += seed {
			end := min(start+seed, groups)
			files := make([]*fileRow, 0, 3*(end-start))
			for index := start; index < end; index++ {
				parent := parents[index%len(parents)].ID
				for member, name := range []string{"IMG_%06d.JPG", "IMG_%06d (copy).JPG", "IMG_%06d (saved).JPG"} {
					files = append(files, &fileRow{ParentID: parent, Name: fmt.Sprintf(name, index),
						Kind: entity.FileKind_FILE_KIND_REGULAR, Note: fmt.Sprintf("note %d", member)})
				}
			}
			if err := tx.CreateInBatches(files, seed).Error; err != nil {
				return err
			}
			var originals []*FileLocation
			var versions []*FileVersion
			var tags []*FileTag
			for offset := 0; offset < len(files); offset += 3 {
				index := start + offset/3
				hash := sha256.Sum256([]byte(fmt.Sprintf("shared/%d", index)))
				shared, err := entity.NewFileSignature(hash[:], 1<<20)
				if err != nil {
					return err
				}
				older := sha256.Sum256([]byte(fmt.Sprintf("older/%d", index)))
				previous, err := entity.NewFileSignature(older[:], 1<<19)
				if err != nil {
					return err
				}
				target, copied, saved := files[offset], files[offset+1], files[offset+2]
				for member, file := range []*fileRow{target, copied} {
					originals = append(originals, &FileLocation{FileID: file.ID, LocationID: location.ID,
						Path: fmt.Sprintf("photos/d%02d/%d/%s", index%100, member, file.Name), Size: 1 << 20, Mode: 0o644,
						MtimeNS: int64(index), Signature: shared})
				}
				for _, file := range []*fileRow{target, copied, saved} {
					versions = append(versions, &FileVersion{FileID: file.ID, Signature: shared, Size: 1 << 20, Mode: 0o644, MtimeNS: int64(index)})
					tags = append(tags, &FileTag{FileID: file.ID, Tag: fmt.Sprintf("tag-%d", file.ID%7)})
				}
				versions = append(versions, &FileVersion{FileID: copied.ID, Signature: previous, Size: 1 << 19, Mode: 0o644, MtimeNS: int64(index)})
				result = append(result, identicalMergePerfGroup{id: strconv.FormatInt(target.ID, 10), target: target.ID})
			}
			if err := tx.CreateInBatches(originals, seed).Error; err != nil {
				return err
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
			if err := tx.CreateInBatches(tags, seed).Error; err != nil {
				return err
			}
		}
		return nil
	}))

	// The web interface reviews each group's fingerprint in a retained Find result.
	snapshot, err := lib.OpenIdenticalSnapshot(ctx, IdenticalScope{Source: IdenticalLibrary})
	require.NoError(b, err)
	defer func() { require.NoError(b, snapshot.Close()) }()
	require.EqualValues(b, groups, snapshot.GroupCount)
	for index := range result {
		group, err := snapshot.Group(result[index].id)
		require.NoError(b, err)
		require.EqualValues(b, 3, group.Count)
		result[index].fingerprint = group.Fingerprint
	}
	return lib, result
}
