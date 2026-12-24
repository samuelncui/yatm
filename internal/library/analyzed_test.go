package library

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestPublishAnalyzedPartialRangeRetainsCompleteScanMarkers(t *testing.T) {
	// Establish complete-scan history and originals in selected and unselected ranges.
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	_, err := lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(
		observedTestEntry("outside.txt", "untouched"),
		observedTestEntry("selected/kept.txt", "old"),
		observedTestEntry("selected/removed.txt", "removed")), nil, nil)
	require.NoError(t, err)
	before, err := lib.LocationOriginalsPage(ctx, location.ID, nil, 10)
	require.NoError(t, err)
	require.Len(t, before, 3)

	// A selected range can publish new facts and absence without a whole-Location Job marker.
	_, err = lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(&ObservedEntry{
		FileID: before[1].FileID, Path: before[1].Path, Size: 19, Mode: 0644, MtimeNS: 2000000001,
	}), observedTestManifest(&ObservedEntry{FileID: before[2].FileID, Path: before[2].Path}), nil)
	require.NoError(t, err)
	after, err := lib.LocationOriginalsPage(ctx, location.ID, nil, 10)
	require.NoError(t, err)
	require.Len(t, after, 2)
	require.Equal(t, before[0], after[0])
	require.Equal(t, before[1].FileID, after[1].FileID)
	require.EqualValues(t, 19, after[1].Size)
	require.Empty(t, contentHash(after[1].Signature))
	require.Empty(t, after[1].Signature)
	_, err = lib.GetFile(ctx, before[2].FileID)
	require.NoError(t, err, "absence detaches the original without removing its logical File")
	_, err = lib.GetLocation(ctx, location.ID)
	require.NoError(t, err)
}

func TestPublishAnalyzedReconcilesOnlyObservedOriginals(t *testing.T) {
	// Seed two valid originals with known copies but no saved-version ownership yet.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	media := &Media{Name: "Copies", Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "11111111-1111-1111-1111-111111111111", Profile: entity.NewVolumeProfile("", false)}
	require.NoError(t, db.Create(media).Error)
	selected, outside := &File{Name: "selected"}, &File{Name: "outside"}
	createFileRows(t, db, selected, outside)
	for _, file := range []*File{selected, outside} {
		signature := []byte(file.Name)
		require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: file.Name, Size: 4, Signature: signature}).Error)
		require.NoError(t, db.Create(&FileLocation{FileID: file.ID, LocationID: location.ID,
			Path: file.Name, Size: 4, Mode: 0644, MtimeNS: 123, Signature: signature}).Error)
	}

	// A partial observation must not scan or create ownership for unrelated originals.
	_, err := lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(&ObservedEntry{
		FileID: selected.ID, Path: selected.Name, Size: 4, Mode: 0644, MtimeNS: 123,
		Signature: []byte(selected.Name),
	}), nil, nil)
	require.NoError(t, err)
	var versions []*FileVersion
	require.NoError(t, db.Order("file_id").Find(&versions).Error)
	require.Len(t, versions, 1)
	require.Equal(t, selected.ID, versions[0].FileID)
}

// TestPublishAnalyzedRepeatAfterInterruptionConverges stops a publication that spans several batches
// and publishes the same observations again: the Catalog equals one uninterrupted publication's,
// and no File loses its original while the publication is incomplete. Relocated Files move both
// towards a later batch and towards the first one.
func TestPublishAnalyzedRepeatAfterInterruptionConverges(t *testing.T) {
	want, _ := publishRepeatScenario(t, func(*gorm.DB, *repeatScenario, string) bool { return false })
	for _, test := range []struct {
		name string
		fail func(*gorm.DB, *repeatScenario, string) bool
	}{
		{"absent batch", func(_ *gorm.DB, _ *repeatScenario, statement string) bool { return statement == "delete" }},
		{"second manifest batch", func(tx *gorm.DB, s *repeatScenario, _ string) bool { return writesPath(tx, s.written[1]) }},
		{"last manifest batch", func(tx *gorm.DB, s *repeatScenario, _ string) bool { return writesPath(tx, s.written[2]) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, interrupted := publishRepeatScenario(t, test.fail)
			require.True(t, interrupted)
			require.Equal(t, want, got)
		})
	}
}

// repeatScenario is the second observation of the Location: its path-ordered manifest, its absent
// originals, and for each manifest batch the first path it writes.
type repeatScenario struct {
	manifest, absent []*ObservedEntry
	written          []string
}

func writesPath(tx *gorm.DB, path string) bool {
	original, ok := tx.Statement.Dest.(*FileLocation)
	return ok && original.Path == path
}

func publishRepeatScenario(t *testing.T, fail func(*gorm.DB, *repeatScenario, string) bool) ([]string, bool) {
	t.Helper()
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	media := &Media{Name: "Copies", Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "11111111-1111-1111-1111-111111111111", Profile: entity.NewVolumeProfile("", false)}
	require.NoError(t, db.Create(media).Error)

	// The first observation records 2,300 originals under d/ and 20 under t/ with native evidence.
	var initial []*ObservedEntry
	for i := 0; i < 2300; i++ {
		initial = append(initial, observedTestEntry(fmt.Sprintf("d/%05d", i), fmt.Sprint("d", i)))
	}
	for i := 0; i < 20; i++ {
		entry := observedTestEntry(fmt.Sprintf("t/%05d", i), fmt.Sprint("t", i))
		entry.TrackingKeys = []*FileTrackingKey{{Kind: TrackingNative, Scope: "fs", KeyValue: []byte(fmt.Sprint("t", i))}}
		initial = append(initial, entry)
	}
	_, err := lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(initial...), nil, nil)
	require.NoError(t, err)
	ids := make(map[string]int64, len(initial))
	for _, entry := range initial {
		ids[entry.Path] = entry.FileID
	}

	// The second observation, as a Scan's matching states it: removed originals are absent, relocated
	// Files keep their identity at the new path and stay out of absent, and new content has no File.
	// Copies of changed and of every third new content give those originals saved versions.
	second := func() *repeatScenario {
		s := &repeatScenario{}
		write := func(entry *ObservedEntry) { s.manifest = append(s.manifest, entry) }
		for i := 0; i < 2300; i++ {
			name := fmt.Sprintf("d/%05d", i)
			entry := observedTestEntry(name, fmt.Sprint("d", i))
			entry.FileID = ids[name]
			switch {
			case i%400 == 11:
				s.absent = append(s.absent, &ObservedEntry{FileID: ids[name], Path: name})
			case i%500 == 7:
				entry.Path = fmt.Sprintf("m/%05d", i)
				write(entry)
			case i%300 == 5:
				changed := observedTestEntry(name, fmt.Sprint("changed", i))
				changed.FileID, changed.MtimeNS = ids[name], entry.MtimeNS+1
				write(changed)
			default:
				write(entry)
			}
		}
		for i := 0; i < 20; i++ {
			entry := observedTestEntry(fmt.Sprintf("a/%05d", i), fmt.Sprint("t", i))
			entry.FileID = ids[fmt.Sprintf("t/%05d", i)]
			entry.TrackingKeys = []*FileTrackingKey{{Kind: TrackingNative, Scope: "fs", KeyValue: []byte(fmt.Sprint("t", i))}}
			write(entry)
		}
		for i := 0; i < 150; i++ {
			write(observedTestEntry(fmt.Sprintf("n/%05d", i), fmt.Sprint("new", i)))
		}
		slices.SortFunc(s.manifest, func(a, b *ObservedEntry) int { return strings.Compare(a.Path, b.Path) })
		for start := 0; start < len(s.manifest); start += publicationBatch {
			for _, entry := range s.manifest[start:min(start+publicationBatch, len(s.manifest))] {
				if !strings.HasPrefix(entry.Path, "d/") || ids[entry.Path] == 0 || entry.MtimeNS != 1000000001 {
					s.written = append(s.written, entry.Path)
					break
				}
			}
		}
		return s
	}
	for i := 0; i < 2300; i += 3 {
		for _, content := range []string{fmt.Sprint("changed", i+2), fmt.Sprint("new", i)} {
			stored := observedTestEntry(fmt.Sprint("copies/", content), content)
			require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: stored.Path, Size: stored.Size, Signature: stored.Signature}).Error)
		}
	}

	// An injected failure stops the first attempt; every File still holds an original unless absent.
	scenario := second()
	require.Len(t, scenario.written, 3, "the manifest spans three batches")
	var armed atomic.Bool
	injected := errors.New("injected publication failure")
	check := func(statement string) func(*gorm.DB) {
		return func(tx *gorm.DB) {
			if armed.Load() && tx.Statement.Table == "file_locations" && fail(tx, scenario, statement) {
				tx.AddError(injected)
			}
		}
	}
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:fail-create", check("create")))
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:fail-update", check("update")))
	require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("test:fail-delete", check("delete")))
	armed.Store(true)
	_, err = lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(scenario.manifest...), observedTestManifest(scenario.absent...), nil)
	armed.Store(false)
	interrupted := err != nil
	if interrupted {
		require.ErrorIs(t, err, injected)
		removed := make(map[int64]bool, len(scenario.absent))
		for _, entry := range scenario.absent {
			removed[entry.FileID] = true
		}
		var held []int64
		require.NoError(t, db.Model(&FileLocation{}).Where("is_dir = ?", false).Pluck("file_id", &held).Error)
		for _, id := range ids {
			if !removed[id] {
				require.Contains(t, held, id, "an incomplete publication never detaches a File it keeps")
			}
		}

		// Publishing the observations again, as a new Scan would state them, finishes the work.
		_, err = lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(second().manifest...), observedTestManifest(second().absent...), nil)
	}
	require.NoError(t, err)
	return publishedCatalog(t, db, lib), interrupted
}

// publishedCatalog lists each original with its File's logical path and evidence, and each saved
// version, in a form independent of File ID allocation.
func publishedCatalog(t *testing.T, db *gorm.DB, lib *Library) []string {
	t.Helper()
	ctx := context.Background()
	var rows []*fileRow
	require.NoError(t, db.Where("kind = ?", entity.FileKind_FILE_KIND_REGULAR).Find(&rows).Error)
	files := make([]*File, 0, len(rows))
	for _, row := range rows {
		files = append(files, row.file())
	}
	names, err := lib.ReadFilePaths(ctx, files)
	require.NoError(t, err)
	var originals []*FileLocation
	require.NoError(t, db.Order("path").Find(&originals).Error)
	var keys []*FileTrackingKey
	require.NoError(t, db.Order("file_id, scope, key_value").Find(&keys).Error)
	var versions []*FileVersion
	require.NoError(t, db.Order("file_id, signature").Find(&versions).Error)
	result := []string{fmt.Sprint("files ", len(files))}
	for _, original := range originals {
		result = append(result, fmt.Sprintf("original %s %d %o %d %x %s", original.Path, original.Size, original.Mode,
			original.MtimeNS, original.Signature, names[original.FileID]))
	}
	for _, key := range keys {
		result = append(result, fmt.Sprintf("key %s %v %s %x", names[key.FileID], key.Kind, key.Scope, key.KeyValue))
	}
	for _, version := range versions {
		result = append(result, fmt.Sprintf("version %s %x %d", names[version.FileID], version.Signature, version.Size))
	}
	slices.Sort(result)
	return result
}
