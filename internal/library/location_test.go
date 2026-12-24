package library

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func locationTestSource(t *testing.T, l *Library) *Location {
	t.Helper()
	s := &Location{Name: "Everyday", ExecutorID: "local", RootPath: filepath.Join(t.TempDir(), "source")}
	require.NoError(t, l.CreateLocation(context.Background(), s))
	return s
}

func TestLocationNameUsesThePathComponentRule(t *testing.T) {
	// A Location name is one import-directory component and may hold literal backslashes.
	_, lib := newTestLibrary(t)
	accepted := &Location{Name: `Home\NAS`, ExecutorID: "local", RootPath: filepath.Join(t.TempDir(), "source")}
	require.NoError(t, lib.CreateLocation(context.Background(), accepted))

	for _, name := range []string{"", " ", ".", "..", "a/b", "a\x00b", "bad\xff", strings.Repeat("n", 201)} {
		s := &Location{Name: name, ExecutorID: "local", RootPath: filepath.Join(t.TempDir(), "source")}
		require.ErrorContains(t, lib.CreateLocation(context.Background(), s), "invalid Location name", "%q", name)
	}
}

func TestLocationRootBelongsToOneLocation(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	first := locationTestSource(t, lib)

	// The same executor cannot register the root again; the error names it.
	again := &Location{Name: "Again", ExecutorID: "local", RootPath: first.RootPath}
	err := lib.CreateLocation(ctx, again)
	require.ErrorIs(t, err, ErrLocationRootTaken)
	require.ErrorContains(t, err, first.RootPath)

	// Another executor has its own paths.
	require.NoError(t, lib.CreateLocation(ctx, &Location{Name: "Elsewhere", ExecutorID: "other", RootPath: first.RootPath}))

	// A change to a root in use is refused and leaves the Location as it was.
	second := locationTestSource(t, lib)
	root := second.RootPath
	second.RootPath = first.RootPath
	_, err = lib.UpdateLocation(ctx, second)
	require.ErrorIs(t, err, ErrLocationRootTaken)
	stored, err := lib.GetLocation(ctx, second.ID)
	require.NoError(t, err)
	require.Equal(t, root, stored.RootPath)

	// Saving a Location with its own root succeeds.
	stored.Name = "Renamed"
	_, err = lib.UpdateLocation(ctx, stored)
	require.NoError(t, err)

	// Importing configured directories reuses the registration of each root.
	require.NoError(t, lib.ImportLocationPaths(ctx, "local", first.RootPath, root))
	locations, _, err := lib.ListLocations(ctx, LocationListFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, locations, 3)
}

func TestLocationRootOfMaximumLength(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	root := "/" + strings.Repeat("r/", (entity.MaxPathBytes-2)/2) + "rr"[:entity.MaxPathBytes-1-(entity.MaxPathBytes-2)/2*2]
	require.Len(t, root, entity.MaxPathBytes)
	source := &Location{Name: "Deep", ExecutorID: "local", RootPath: root}
	require.NoError(t, lib.CreateLocation(ctx, source))
	require.ErrorIs(t, lib.CreateLocation(ctx, &Location{Name: "Again", ExecutorID: "local", RootPath: root}), ErrLocationRootTaken)
}

func TestConcurrentLocationRegistrationsOfOneRoot(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	root := filepath.Join(t.TempDir(), "source")

	// Exactly one of the registrations succeeds.
	results := make([]error, 8)
	var group sync.WaitGroup
	for i := range results {
		group.Add(1)
		go func() {
			defer group.Done()
			results[i] = lib.CreateLocation(ctx, &Location{Name: "Race", ExecutorID: "local", RootPath: root})
		}()
	}
	group.Wait()

	succeeded := 0
	for _, err := range results {
		if err == nil {
			succeeded++
			continue
		}
		require.ErrorIs(t, err, ErrLocationRootTaken)
	}
	require.Equal(t, 1, succeeded)
}

func TestLocationConfigStoredAsProtobuf(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	source := locationTestSource(t, lib)
	source.Config.UseMmap = true
	source.Config.Ignore = &entity.IgnoreRules{Format: "gitignore", Text: "private/\n"}
	_, err := lib.UpdateLocation(ctx, source)
	require.NoError(t, err)

	var stored []byte
	require.NoError(t, db.Raw("SELECT config FROM locations WHERE id = ?", source.ID).Row().Scan(&stored))
	config := new(entity.LocationConfig)
	require.NoError(t, config.Scan(stored))
	require.True(t, proto.Equal(source.Config, config))
	reloaded, err := lib.GetLocation(ctx, source.ID)
	require.NoError(t, err)
	require.True(t, reloaded.Config.GetUseMmap())
	require.Equal(t, "private/\n", reloaded.Config.GetIgnore().GetText())
	require.False(t, db.Migrator().HasColumn(&Location{}, "write_tracking_uuid"))
	require.False(t, db.Migrator().HasColumn(&Location{}, "exclusions"))
}

func observedTestEntry(name, content string) *ObservedEntry {
	hash := sha256.Sum256([]byte(content))
	signature, err := entity.NewFileSignature(hash[:], int64(len(content)))
	if err != nil {
		panic(err)
	}
	return &ObservedEntry{Path: name, Size: int64(len(content)), Mode: 0644, MtimeNS: 1000000001, Signature: signature}
}

// publishComplete publishes a complete observation of one Location: the manifest states what is
// there, and every recorded original it no longer contains is retired, the way a Scan publishes its
// observed rows together with the REMOVED ones as the absent manifest.
func publishComplete(t *testing.T, l *Library, locationID int64, rows ...*ObservedEntry) *Location {
	t.Helper()
	ctx := context.Background()
	present := make(map[int64]bool, len(rows))
	for _, row := range rows {
		present[row.FileID] = true
	}
	previous, err := l.LocationOriginalsPage(ctx, locationID, nil, 1000)
	require.NoError(t, err)
	location, err := l.PublishAnalyzed(ctx, locationID, observedTestManifest(rows...),
		func(_ context.Context, yield func(*ObservedEntry) error) error {
			for _, row := range previous {
				if present[row.FileID] {
					continue
				}
				if err := yield(&ObservedEntry{FileID: row.FileID, Path: row.Path}); err != nil {
					return err
				}
			}
			return nil
		}, nil)
	require.NoError(t, err)
	return location
}

func observedTestManifest(rows ...*ObservedEntry) ObservationManifest {
	return func(_ context.Context, yield func(*ObservedEntry) error) error {
		for _, row := range rows {
			if err := yield(row); err != nil {
				return err
			}
		}
		return nil
	}
}

func TestLocationPublicationPreservesIdentityAndTrimProtection(t *testing.T) {
	// Publish duplicate content as independent Library identities.
	ctx := context.Background()
	_, l := newTestLibrary(t)
	s := locationTestSource(t, l)
	s = publishComplete(t, l, s.ID, observedTestEntry("a.txt", "same"), observedTestEntry("dir/b.txt", "same"))
	rows, err := l.LocationOriginalsPage(ctx, s.ID, nil, 100)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.NotEqual(t, rows[0].FileID, rows[1].FileID)
	file, err := l.GetFile(ctx, rows[0].FileID)
	require.NoError(t, err)
	file.Name, file.Note = "organized.txt", "keep this note"
	require.NoError(t, l.SaveFile(ctx, file))

	// A physical rename keeps all logical facts.
	renamed := observedTestEntry("renamed.txt", "same")
	renamed.FileID = file.ID // The Scan matcher supplies the chosen identity before publication.
	s = publishComplete(t, l, s.ID, renamed)
	_, err = l.Trim(ctx, true, true, false)
	require.NoError(t, err)
	kept, err := l.GetFile(ctx, file.ID)
	require.NoError(t, err)
	require.Equal(t, "organized.txt", kept.Name)
	require.Equal(t, "keep this note", kept.Note)

	// A matched path overwrite changes current facts, not the organized File.
	changed := observedTestEntry("renamed.txt", "new")
	changed.FileID = file.ID
	s = publishComplete(t, l, s.ID, changed)
	rows, err = l.LocationOriginalsPage(ctx, s.ID, nil, 100)
	require.NoError(t, err)
	require.Equal(t, file.ID, rows[0].FileID)
	created, err := l.GetFile(ctx, rows[0].FileID)
	require.NoError(t, err)
	require.Equal(t, "keep this note", created.Note)
	_, err = l.GetFile(ctx, file.ID)
	require.NoError(t, err)

	// Source removal only removes positions; explicit Trim is the separate metadata cleanup.
	_, err = l.DeleteLocation(ctx, s.ID, false)
	require.NoError(t, err)
	_, err = l.GetFile(ctx, created.ID)
	require.NoError(t, err)
	_, err = l.Trim(ctx, true, true, false)
	require.NoError(t, err)
	_, err = l.GetFile(ctx, created.ID)
	require.ErrorIs(t, err, ErrFileNotFound)
}

func TestLocationPublicationDoesNotBorrowHistoricalIdentity(t *testing.T) {
	ctx := context.Background()
	db, l := newTestLibrary(t)
	source := locationTestSource(t, l)
	position := observedTestEntry("ordinary.txt", "content")
	signature, err := entity.NewFileSignature(contentHash(position.Signature), position.Size)
	require.NoError(t, err)
	existing := &File{Name: "organized.txt", Mode: 0644, Note: "preserve"}
	require.NoError(t, l.SaveFile(ctx, existing))
	require.NoError(t, db.Create(&FileVersion{FileID: existing.ID, Signature: signature, Size: position.Size}).Error)
	_, err = l.PublishAnalyzed(ctx, source.ID, observedTestManifest(position), nil, nil)
	require.NoError(t, err)
	rows, err := l.LocationOriginalsPage(ctx, source.ID, nil, 100)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NotEqual(t, existing.ID, rows[0].FileID)
	kept, err := l.GetFile(ctx, existing.ID)
	require.NoError(t, err)
	require.Equal(t, "preserve", kept.Note)
}

func TestIgnoreRulesAndLifecycle(t *testing.T) {
	// Typed rules preserve their original order and subtree boundaries.
	text := "# Keep the configuration verbatim\n/logs/current\n/future\n/logs\n/logs\n"
	rules, err := NormalizeIgnoreRules(&entity.IgnoreRules{Format: "gitignore", Text: text})
	require.NoError(t, err)
	require.Equal(t, text, rules.Text)
	location := &Location{Config: &entity.LocationConfig{Ignore: rules}}
	require.True(t, location.Ignored("logs/current", false))
	require.False(t, location.Ignored("logs-other", false))
	for _, invalid := range []string{"", "paths", "unknown"} {
		_, err := NormalizeIgnoreRules(&entity.IgnoreRules{Format: invalid})
		require.Error(t, err, invalid)
	}

	// Name changes preserve verification; exclusions invalidate access but retain the index.
	ctx := context.Background()
	_, l := newTestLibrary(t)
	s := locationTestSource(t, l)
	s, err = l.PublishAnalyzed(ctx, s.ID, observedTestManifest(observedTestEntry("x", "")), nil, nil)
	require.NoError(t, err)
	s.Name = "renamed"
	s, err = l.UpdateLocation(ctx, s)
	require.NoError(t, err)
	s.Config.Ignore = &entity.IgnoreRules{Format: "gitignore", Text: "/future"}
	s, err = l.UpdateLocation(ctx, s)
	require.NoError(t, err)
	rows, err := l.LocationOriginalsPage(ctx, s.ID, nil, 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

func TestLocationConfigurationKeepsTrackingEvidence(t *testing.T) {
	// Recorded evidence survives a configuration change. It only ever confirms: an observation
	// that disagrees with it, including one taken under a different root, stops confirming
	// instead of being assumed, so dropping it can only unconfirm Files the operator still has.
	ctx := context.Background()
	_, l := newTestLibrary(t)
	s := locationTestSource(t, l)
	position := observedTestEntry("x.txt", "content")
	position.TrackingKeys = []*FileTrackingKey{{Kind: TrackingNative, Scope: "local/fs/1", KeyValue: []byte("42")}}
	s, err := l.PublishAnalyzed(ctx, s.ID, observedTestManifest(position), nil, nil)
	require.NoError(t, err)
	rows, err := l.LocationOriginalsPage(ctx, s.ID, nil, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	fileID := rows[0].FileID
	tracking, err := l.ReadFileTrackingKeys(ctx, []int64{fileID})
	require.NoError(t, err)
	before := tracking[fileID]
	require.Len(t, before, 1)

	// Both a rule change and a root change keep the evidence and the association.
	s.RootPath = filepath.Join(t.TempDir(), "moved")
	s.Config.Ignore = &entity.IgnoreRules{Format: "gitignore", Text: "/future"}
	updated, err := l.UpdateLocation(ctx, s)
	require.NoError(t, err)
	require.Equal(t, s.RootPath, updated.RootPath)
	require.Equal(t, "/future", updated.Config.Ignore.Text)
	tracking, err = l.ReadFileTrackingKeys(ctx, []int64{fileID})
	require.NoError(t, err)
	after := tracking[fileID]
	require.Len(t, after, 1)
	require.Equal(t, before[0].KeyValue, after[0].KeyValue)
	remaining, err := l.LocationOriginalsPage(ctx, s.ID, nil, 10)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
}

func TestLocationImportRestoresEvidenceOfMissingOriginals(t *testing.T) {
	// A positively missing original keeps its File's evidence, and a complete group import restores it.
	ctx := context.Background()
	_, l := newTestLibrary(t)
	s := locationTestSource(t, l)
	entry := observedTestEntry("x.txt", "content")
	entry.TrackingKeys = []*FileTrackingKey{{Kind: TrackingNative, Scope: "local/fs/1", KeyValue: []byte("42")}}
	publishComplete(t, l, s.ID, entry)
	rows, err := l.LocationOriginalsPage(ctx, s.ID, nil, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	fileID := rows[0].FileID
	publishComplete(t, l, s.ID)
	remaining, err := l.LocationOriginalsPage(ctx, s.ID, nil, 10)
	require.NoError(t, err)
	require.Empty(t, remaining)

	var backup bytes.Buffer
	require.NoError(t, l.Export(ctx, &backup, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE,
		entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_LOCATION, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE_LOCATION,
		entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE_TRACKING_KEY}))
	_, target := newTestLibrary(t)
	require.NoError(t, target.Import(ctx, &backup, false))
	tracking, err := target.ReadFileTrackingKeys(ctx, []int64{fileID})
	require.NoError(t, err)
	require.Len(t, tracking[fileID], 1)
	require.Equal(t, []byte("42"), tracking[fileID][0].KeyValue)
}

func TestIgnoreConfigurationHasOneTypedFormat(t *testing.T) {
	// Missing configuration initializes an explicitly typed empty rule set.
	empty, err := NormalizeIgnoreRules(nil)
	require.NoError(t, err)
	require.Equal(t, "gitignore", empty.Format)
	require.Empty(t, empty.Text)

	// Validation does not rewrite comments, ordering, duplicates or escaped trailing spaces.
	input := &entity.IgnoreRules{Format: "gitignore", Text: "# note\n\n*.tmp\n!keep.tmp\n/root\\ \n*.tmp\n"}
	actual, err := NormalizeIgnoreRules(input)
	require.NoError(t, err)
	require.True(t, proto.Equal(input, actual))
	actual.Text = "changed"
	require.NotEqual(t, input.Text, actual.Text)
	for _, text := range []string{"a\x00b", string([]byte{0xff})} {
		_, err := NormalizeIgnoreRules(&entity.IgnoreRules{Format: "gitignore", Text: text})
		require.Error(t, err)
	}
}

func TestLocationImportPreservesAuthoredIgnore(t *testing.T) {
	for name, text := range map[string]string{"empty": "", "whitespace": " \n\t", "custom": "private/\n"} {
		t.Run(name, func(t *testing.T) {
			// Save an operator edit, including deliberately removing every default rule.
			ctx := context.Background()
			_, source := newTestLibrary(t)
			location := locationTestSource(t, source)
			location.Config = &entity.LocationConfig{Ignore: &entity.IgnoreRules{Format: "gitignore", Text: text}, UseMmap: true}
			_, err := source.UpdateLocation(ctx, location)
			require.NoError(t, err)

			// Import preserves the saved configuration while issuing a fresh local revision.
			var backup bytes.Buffer
			types := []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE,
				entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_LOCATION, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE_LOCATION}
			require.NoError(t, source.Export(ctx, &backup, types))
			_, target := newTestLibrary(t)
			require.NoError(t, target.Import(ctx, &backup, false))
			imported, err := target.GetLocation(ctx, location.ID)
			require.NoError(t, err)
			require.True(t, proto.Equal(location.Config, imported.Config))
			require.Greater(t, imported.Revision, int64(0))
		})
	}
}

func TestLocationConfigRoundTripAndLegacyIDReplacement(t *testing.T) {
	// Export a complete online reference group and import it as it stands.
	ctx := context.Background()
	_, l := newTestLibrary(t)
	s := locationTestSource(t, l)
	s.Config.UseMmap = true
	s.Config.Ignore = &entity.IgnoreRules{Format: "gitignore", Text: "private/\n"}
	_, err := l.UpdateLocation(ctx, s)
	require.NoError(t, err)
	s, err = l.PublishAnalyzed(ctx, s.ID, observedTestManifest(observedTestEntry("folder/file", "abc")), nil, nil)
	require.NoError(t, err)
	var backup bytes.Buffer
	types := []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_LOCATION, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE_LOCATION}
	require.NoError(t, l.Export(ctx, &backup, types))
	_, target := newTestLibrary(t)
	require.NoError(t, target.Import(ctx, bytes.NewReader(backup.Bytes()), false))
	imported, err := target.GetLocation(ctx, s.ID)
	require.NoError(t, err)
	require.True(t, imported.Config.GetUseMmap())
	require.Equal(t, "private/\n", imported.Config.GetIgnore().GetText())
	positions, err := target.LocationOriginalsPage(ctx, s.ID, nil, 10)
	require.NoError(t, err)
	require.Len(t, positions, 1)
	_, err = target.Trim(ctx, true, true, false)
	require.NoError(t, err)
	_, err = target.GetFile(ctx, positions[0].FileID)
	require.NoError(t, err)

	// A legacy File-only replacement must not inherit the previous numeric-ID online association.
	legacy := fmt.Sprintf(`{"files":[{"id":%d,"name":"replacement","mode":420}]}`, positions[0].FileID)
	require.NoError(t, target.Import(ctx, bytes.NewBufferString(legacy), false))
	positions, err = target.LocationOriginalsPage(ctx, s.ID, nil, 10)
	require.NoError(t, err)
	require.Empty(t, positions)
	if _, err := target.GetLocation(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
}

func TestLocationConflictsDoNotMoveOrganizedNodes(t *testing.T) {
	// Occupy the import-directory name with a tagged logical file.
	ctx := context.Background()
	_, l := newTestLibrary(t)
	old := &File{Name: "Unforged", Mode: uint32(fs.FileMode(0644)), Note: "keep"}
	require.NoError(t, l.SaveFile(ctx, old))
	s := locationTestSource(t, l)

	// Import uses a suffixed directory without changing or trashing the existing node.
	_, err := l.PublishAnalyzed(ctx, s.ID, observedTestManifest(observedTestEntry("x", "content")), nil, nil)
	require.NoError(t, err)
	actual, err := l.GetFile(ctx, old.ID)
	require.NoError(t, err)
	require.Equal(t, old.ID, actual.ID)
	require.Equal(t, old.Name, actual.Name)
	require.Equal(t, old.Note, actual.Note)
	directory, err := l.GetByName(ctx, 0, "Unforged.1")
	require.NoError(t, err)
	require.True(t, fs.FileMode(directory.Mode).IsDir())
}

func TestLocationV5InvalidReferencesRollbackAcrossBatches(t *testing.T) {
	// Export a source group whose complete file manifest exceeds the import batch size.
	ctx := context.Background()
	_, original := newTestLibrary(t)
	source := locationTestSource(t, original)
	_, err := original.PublishAnalyzed(ctx, source.ID, func(_ context.Context, yield func(*ObservedEntry) error) error {
		for i := 0; i < 230; i++ {
			if err := yield(observedTestEntry(fmt.Sprintf("folder/%04d", i), fmt.Sprint(i))); err != nil {
				return err
			}
		}
		return nil
	}, nil, nil)
	require.NoError(t, err)
	types := []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_LOCATION, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE_LOCATION}
	var backup bytes.Buffer
	require.NoError(t, original.Export(ctx, &backup, types))
	_, target := newTestLibrary(t)
	kept := locationTestSource(t, target)
	_, err = target.PublishAnalyzed(ctx, kept.ID, observedTestManifest(observedTestEntry("keep", "organized old content")), nil, nil)
	require.NoError(t, err)
	var before bytes.Buffer
	require.NoError(t, target.Export(ctx, &before, types))

	// Reference and path failures after all rows have been loaded still roll back the whole group.
	for _, replacement := range []string{`"location_id":0`, `"location_id":9999999`} {
		broken := strings.Replace(backup.String(), fmt.Sprintf(`"location_id":%d`, source.ID), replacement, 1)
		require.Error(t, target.Import(ctx, strings.NewReader(broken), false))
		var after bytes.Buffer
		require.NoError(t, target.Export(ctx, &after, types))
		require.Equal(t, before.String(), after.String())
	}
	require.Error(t, target.Export(ctx, &bytes.Buffer{}, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_LOCATION}))
}

func TestLocationFileSearchUsesPublishedLocations(t *testing.T) {
	// Registered accessibility is irrelevant to location-based search and Trim protection.
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	source := locationTestSource(t, lib)
	source, err := lib.PublishAnalyzed(ctx, source.ID, observedTestManifest(observedTestEntry("one", "first"), observedTestEntry("two", "second")), nil, nil)
	require.NoError(t, err)
	for _, query := range []string{fmt.Sprintf("location:%d", source.ID), "has:original", "has:original AND NOT has:archive"} {
		page, err := lib.ListFileRows(ctx, 0, entity.FileScope_FILE_SCOPE_ALL, true, query, "", 100)
		require.NoError(t, err)
		require.Len(t, page.Files, 2, query)
	}
	for _, query := range []string{"location:0", "location:unknown", "has:backup"} {
		_, err := lib.ListFileRows(ctx, 0, entity.FileScope_FILE_SCOPE_ALL, true, query, "", 100)
		require.Error(t, err)
	}
}

func TestLocationLongNamesOnlySuffixNewNodes(t *testing.T) {
	// Full ordinary filename lengths remain supported, including UTF-8 names that need a suffix.
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	source := locationTestSource(t, lib)
	name := strings.Repeat("日", 80) + ".txt"
	source = publishComplete(t, lib, source.ID, observedTestEntry(name, "old"))

	// The File's original now lives at another path, so a new entry at its Library path needs a suffix.
	require.NoError(t, lib.PublishFileOperation(ctx, &FileOperation{LocationID: source.ID, Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE,
		SourcePath: name, TargetPath: "elsewhere.txt"}))
	_, err := lib.AdmitObservations(ctx, source.ID, []*ObservedEntry{observedTestEntry(name, "new")})
	require.NoError(t, err)
	page, err := lib.ListFileRows(ctx, 0, entity.FileScope_FILE_SCOPE_ALL, true, "type:file", "", 100)
	require.NoError(t, err)
	require.Len(t, page.Files, 2)
	for _, row := range page.Files {
		require.LessOrEqual(t, len(row.Name), 256)
	}
}
