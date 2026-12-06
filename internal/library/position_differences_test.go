package library

import (
	"context"
	"crypto/sha256"
	"io/fs"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const (
	healthPendingChanged  = entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED
	healthPendingVanished = entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED
)

// pendingFixture is a Volume whose copies a Scan left pending: two changed and two vanished.
type pendingFixture struct {
	lib      *Library
	media    *Media
	ids      map[string]int64
	observed map[string]*entity.PositionObservation
}

func newPendingFixture(t *testing.T) *pendingFixture {
	t.Helper()
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	modified := time.Unix(10, 0)
	hash := sha256.Sum256([]byte("old"))
	media, err := lib.CommitMedia(ctx, &Media{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "55555555-5555-5555-5555-555555555555",
		Profile: entity.NewVolumeProfile("", false),
	}, mediaFileSource(
		&MediaFile{Path: "a-changed.txt", Size: 3, Mode: 0o644, ModTime: modified, Hash: hash[:]},
		&MediaFile{Path: "b-changed.txt", Size: 3, Mode: 0o644, ModTime: modified, Hash: hash[:]},
		&MediaFile{Path: "c-gone.txt", Size: 3, Mode: 0o644, ModTime: modified, Hash: hash[:]},
		&MediaFile{Path: "d-gone.txt", Size: 3, Mode: 0o644, ModTime: modified, Hash: hash[:]},
		&MediaFile{Path: "e-healthy.txt", Size: 3, Mode: 0o644, ModTime: modified, Hash: hash[:]},
		&MediaFile{Path: "sub/f-changed.txt", Size: 3, Mode: 0o644, ModTime: modified, Hash: hash[:]},
	))
	require.NoError(t, err)
	f := &pendingFixture{lib: lib, media: media, ids: positionIDs(t, lib, media.ID), observed: map[string]*entity.PositionObservation{}}

	// The read found new content at the changed paths and none at the vanished ones.
	var applications []*ScanApplication
	for path, size := range map[string]int64{"a-changed.txt": 9, "b-changed.txt": 4, "sub/f-changed.txt": 5} {
		entry := scanEntry(path, size, 0o600, time.Unix(20, 0), []byte(path))
		f.observed[path] = &entity.PositionObservation{Signature: entry.Signature, SizeBytes: entry.SizeBytes, Mode: entry.Mode, MtimeNs: entry.MtimeNs}
		if path == "a-changed.txt" {
			// Only this copy was compressed.
			f.observed[path].StoredSizeBytes = proto.Int64(2)
			f.observed[path].Storage = &entity.StorageMetadata{Compression: "zstd"}
		}
		applications = append(applications, &ScanApplication{Action: ScanCheck, PositionID: f.ids[path], Health: healthPendingChanged,
			Detail: &entity.PositionHealthDetail{CheckedAtNs: 111, JobId: 5, Observed: f.observed[path]}})
	}
	for _, path := range []string{"c-gone.txt", "d-gone.txt"} {
		applications = append(applications, &ScanApplication{Action: ScanCheck, PositionID: f.ids[path], Health: healthPendingVanished,
			Detail: &entity.PositionHealthDetail{CheckedAtNs: 111, JobId: 5}})
	}
	_, err = lib.ApplyScan(ctx, media.ID, 9, scanApplications(applications...))
	require.NoError(t, err)
	return f
}

func (f *pendingFixture) position(t *testing.T, path string) *Position {
	t.Helper()
	position, err := readTestPosition(f.lib, f.ids[path])
	require.NoError(t, err)
	return position
}

func TestApplyScanStoresThePendingDetailAndKeepsTheRecord(t *testing.T) {
	f := newPendingFixture(t)
	old := sha256.Sum256([]byte("old"))

	changed := f.position(t, "a-changed.txt")
	require.Equal(t, healthPendingChanged, changed.HealthStatus)
	require.True(t, proto.Equal(f.observed["a-changed.txt"], changed.HealthDetail.GetObserved()))
	require.Equal(t, int64(111), changed.HealthDetail.GetCheckedAtNs())
	require.Equal(t, int64(5), changed.HealthDetail.GetJobId())
	require.Equal(t, old[:], contentHash(changed.Signature), "a pending copy keeps its recorded content")
	require.Equal(t, int64(3), changed.Size)

	vanished := f.position(t, "c-gone.txt")
	require.Equal(t, healthPendingVanished, vanished.HealthStatus)
	require.Nil(t, vanished.HealthDetail.GetObserved())
}

func TestAnObservationTheLibraryRefusesMakesTheCopyDamaged(t *testing.T) {
	// A changed copy whose observation the Library refuses has no content to take later, so it is
	// damaged instead of pending; the check passes it through rather than setting it aside.
	ctx := context.Background()
	f := newPendingFixture(t)
	for _, observed := range []*entity.PositionObservation{
		{SizeBytes: 4, Mode: uint32(fs.ModeDir | 0o755)},
		{SizeBytes: -1, Mode: 0o644},
	} {
		application := func() *ScanApplication {
			return &ScanApplication{Action: ScanCheck, PositionID: f.ids["a-changed.txt"], Health: healthPendingChanged,
				Detail: &entity.PositionHealthDetail{CheckedAtNs: 7, JobId: 9, Observed: observed}}
		}
		_, aside, err := f.lib.CheckScan(ctx, f.media.ID, scanApplications(application()))
		require.NoError(t, err)
		require.Empty(t, aside)
		_, err = f.lib.ApplyScan(ctx, f.media.ID, 1, scanApplications(application()))
		require.NoError(t, err)
		damaged := f.position(t, "a-changed.txt")
		require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, damaged.HealthStatus)
		require.Nil(t, damaged.HealthDetail.GetObserved())
		require.Equal(t, int64(9), damaged.HealthDetail.GetJobId())
	}
}

func TestValidateResolution(t *testing.T) {
	const (
		unsetContent  = entity.ScanContentChoice_SCAN_CONTENT_CHOICE_UNSPECIFIED
		unsetVanished = entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_UNSPECIFIED
	)
	require.NoError(t, ValidateResolution(entity.ScanContentChoice_SCAN_CONTENT_CHOICE_TAKE_CURRENT, unsetVanished))
	require.NoError(t, ValidateResolution(unsetContent, entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_MARK_MISSING))
	require.Error(t, ValidateResolution(unsetContent, unsetVanished))
	require.Error(t, ValidateResolution(entity.ScanContentChoice(99), unsetVanished))
	require.Error(t, ValidateResolution(unsetContent, entity.ScanVanishedChoice(99)))
}

func TestResolveDifferencesAppliesEachChoice(t *testing.T) {
	ctx := context.Background()
	f := newPendingFixture(t)
	written := func() int64 {
		media, err := f.lib.GetMedia(ctx, f.media.ID)
		require.NoError(t, err)
		return media.WrittenBytes
	}
	require.Equal(t, int64(6*3), written())

	// Take-current alone resolves the changed copies and leaves the vanished ones pending.
	count, err := f.lib.ResolveDifferences(ctx, f.media.ID, entity.ScanContentChoice_SCAN_CONTENT_CHOICE_TAKE_CURRENT, entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_UNSPECIFIED)
	require.NoError(t, err)
	require.Equal(t, int64(3), count)
	for _, path := range []string{"a-changed.txt", "b-changed.txt", "sub/f-changed.txt"} {
		position := f.position(t, path)
		observed := f.observed[path]
		require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, position.HealthStatus, path)
		require.Equal(t, observed.Signature, position.Signature, path)
		require.Equal(t, observed.SizeBytes, position.Size, path)
		require.Equal(t, observed.Mode, position.FileDetail.GetMode(), path)
		require.Equal(t, observed.MtimeNs, position.FileDetail.GetMtimeNs(), path)
		require.Equal(t, observed.StoredSizeBytes, position.StoredSize, path)
		require.Equal(t, observed.GetStorage().GetCompression(), position.StorageMetadata.GetCompression(), path)
		require.Equal(t, int64(111), position.HealthDetail.GetCheckedAtNs(), "the copy keeps the check that found the difference")
		require.Equal(t, int64(5), position.HealthDetail.GetJobId())
		require.Nil(t, position.HealthDetail.GetObserved())
	}
	require.Equal(t, healthPendingVanished, f.position(t, "c-gone.txt").HealthStatus)
	require.Equal(t, int64(2+4+5+3+3+3), written(), "written bytes follow the taken content and its stored size")

	// Remove deletes the vanished copy record; a repeated resolution finds nothing pending.
	count, err = f.lib.ResolveDifferences(ctx, f.media.ID, entity.ScanContentChoice_SCAN_CONTENT_CHOICE_UNSPECIFIED, entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE)
	require.NoError(t, err)
	require.Equal(t, int64(2), count)
	_, err = readTestPosition(f.lib, f.ids["c-gone.txt"])
	require.Error(t, err)
	require.Equal(t, int64(2+4+5+3), written(), "written bytes drop the removed copies")
	count, err = f.lib.ResolveDifferences(ctx, f.media.ID, entity.ScanContentChoice_SCAN_CONTENT_CHOICE_TAKE_CURRENT, entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE)
	require.NoError(t, err)
	require.Zero(t, count)
}

func TestResolveDifferencesMarksCopiesDamagedAndMissing(t *testing.T) {
	ctx := context.Background()
	f := newPendingFixture(t)
	old := sha256.Sum256([]byte("old"))

	count, err := f.lib.ResolveDifferences(ctx, f.media.ID, entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED, entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_MARK_MISSING)
	require.NoError(t, err)
	require.Equal(t, int64(5), count)
	for path, health := range map[string]entity.PositionHealth{
		"a-changed.txt": entity.PositionHealth_POSITION_HEALTH_DAMAGED, "sub/f-changed.txt": entity.PositionHealth_POSITION_HEALTH_DAMAGED,
		"c-gone.txt": entity.PositionHealth_POSITION_HEALTH_MISSING, "d-gone.txt": entity.PositionHealth_POSITION_HEALTH_MISSING,
		"e-healthy.txt": entity.PositionHealth_POSITION_HEALTH_HEALTHY,
	} {
		position := f.position(t, path)
		require.Equal(t, health, position.HealthStatus, path)
		require.Equal(t, old[:], contentHash(position.Signature), path)
		if path != "e-healthy.txt" {
			require.Equal(t, int64(111), position.HealthDetail.GetCheckedAtNs(), path)
			require.Equal(t, int64(5), position.HealthDetail.GetJobId(), path)
			require.Nil(t, position.HealthDetail.GetObserved(), path)
		}
	}
}

func TestResolveDifferencesRejectsInvalidChoices(t *testing.T) {
	ctx := context.Background()
	f := newPendingFixture(t)
	_, err := f.lib.ResolveDifferences(ctx, f.media.ID, entity.ScanContentChoice_SCAN_CONTENT_CHOICE_UNSPECIFIED, entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_UNSPECIFIED)
	require.Error(t, err)
	_, err = f.lib.ResolveDifferences(ctx, f.media.ID, entity.ScanContentChoice(99), entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_UNSPECIFIED)
	require.Error(t, err)
	require.Equal(t, healthPendingChanged, f.position(t, "a-changed.txt").HealthStatus)
}

func TestListMediaPositionsByHealth(t *testing.T) {
	ctx := context.Background()
	f := newPendingFixture(t)
	health := []entity.PositionHealth{healthPendingChanged, healthPendingVanished}

	// Five pending file copies in path order; directory rows and healthy copies never appear.
	var paths []string
	after := ""
	pages := 0
	for {
		page, more, err := f.lib.ListMediaPositionsByHealth(ctx, f.media.ID, health, after, 2)
		require.NoError(t, err)
		pages++
		for _, position := range page {
			require.False(t, position.IsDir)
			paths = append(paths, position.Path)
		}
		if !more {
			break
		}
		require.Len(t, page, 2)
		after = page[len(page)-1].Path
	}
	require.Equal(t, 3, pages)
	require.Equal(t, []string{"a-changed.txt", "b-changed.txt", "c-gone.txt", "d-gone.txt", "sub/f-changed.txt"}, paths)

	page, more, err := f.lib.ListMediaPositionsByHealth(ctx, f.media.ID, []entity.PositionHealth{healthPendingVanished}, "", 10)
	require.NoError(t, err)
	require.False(t, more)
	require.Len(t, page, 2)
	_, _, err = f.lib.ListMediaPositionsByHealth(ctx, f.media.ID, health, "", 0)
	require.Error(t, err)
}

func TestPendingCopiesAreNeverRestoreCandidatesOrCounted(t *testing.T) {
	ctx := context.Background()
	f := newPendingFixture(t)
	for _, pending := range []entity.PositionHealth{healthPendingChanged, healthPendingVanished} {
		require.False(t, PositionRestoreEligible(pending))
		require.NotContains(t, RestoreCandidateHealth(false), pending)
		require.NotContains(t, RestoreCandidateHealth(true), pending)

		observation := &PositionHealthObservation{PositionID: f.ids["e-healthy.txt"], Health: pending, CheckedAtNS: 1}
		require.Error(t, f.lib.PublishPositionHealth(ctx, observation))
	}

	// Only the healthy copy's content counts; the pending copies share the other content.
	pending := f.position(t, "a-changed.txt")
	media, err := f.lib.ContentMedia(ctx, [][]byte{pending.Signature})
	require.NoError(t, err)
	require.Equal(t, []int64{f.media.ID}, media[string(pending.Signature)], "the healthy copy holds the same content")
	require.NoError(t, f.lib.db.Model(ModelPosition).Where("id = ?", f.ids["e-healthy.txt"]).
		Update("health_status", entity.PositionHealth_POSITION_HEALTH_MISSING).Error)
	media, err = f.lib.ContentMedia(ctx, [][]byte{pending.Signature})
	require.NoError(t, err)
	require.Empty(t, media)
	reached, err := f.lib.CountReachedContent(ctx, []*FileLocation{{Signature: pending.Signature}}, 1)
	require.NoError(t, err)
	require.Zero(t, reached)
}

func TestAnUnchangedOrMovedCopyClearsItsPendingDifference(t *testing.T) {
	// A later Scan that finds a pending copy unchanged, or moved, leaves no difference, whether or not
	// it read the content, as when a signature cache entry answered it.
	ctx := context.Background()
	f := newPendingFixture(t)
	unchanged := scanEntry("a-changed.txt", 3, 0o644, time.Unix(10, 0), []byte("old"))
	moved := scanEntry("moved/c-gone.txt", 3, 0o644, time.Unix(10, 0), []byte("old"))
	_, err := f.lib.ApplyScan(ctx, f.media.ID, 12, scanApplications(
		&ScanApplication{Action: ScanUpdate, PositionID: f.ids["a-changed.txt"], Entry: unchanged},
		&ScanApplication{Action: ScanMove, PositionID: f.ids["c-gone.txt"], Entry: moved},
	))
	require.NoError(t, err)
	for _, path := range []string{"a-changed.txt", "c-gone.txt"} {
		position := f.position(t, path)
		require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, position.HealthStatus, path)
		require.Nil(t, position.HealthDetail.GetObserved(), path)
		require.Equal(t, int64(12), position.HealthDetail.GetJobId(), path)
	}
	require.Equal(t, healthPendingChanged, f.position(t, "b-changed.txt").HealthStatus, "other pending copies stay")
}
