package library

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestPositionHealthPublishesCompletedObservations(t *testing.T) {
	// Store one inventory entry; a later observation changes its health, never its content.
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	position := &Position{MediaID: 1, Path: "file", Signature: []byte("opaque"), Mode: 0644, Size: 7}
	require.NoError(t, lib.db.Create(position).Error)
	observation := &PositionHealthObservation{PositionID: position.ID, Health: entity.PositionHealth_POSITION_HEALTH_HEALTHY, CheckedAtNS: 100, JobID: 2}

	// The completed result changes health without changing its content baseline.
	require.NoError(t, lib.PublishPositionHealth(ctx, observation))
	observation.Health, observation.CheckedAtNS = entity.PositionHealth_POSITION_HEALTH_DAMAGED, 200
	require.NoError(t, lib.PublishPositionHealth(ctx, observation))
	stored, err := readTestPosition(lib, position.ID)
	require.NoError(t, err)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, stored.HealthStatus)
	require.Equal(t, []byte("opaque"), stored.Signature)
}

func TestPositionHealthConcurrentIndependentPublications(t *testing.T) {
	// A concurrent-capable GORM handle lets independent checks reach write callbacks together.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	const checks = 8
	positions := make([]*Position, checks)
	for i := range positions {
		positions[i] = &Position{MediaID: 1, Path: fmt.Sprintf("file-%d", i)}
		require.NoError(t, lib.db.Create(positions[i]).Error)
	}
	lib = New(db.Session(&gorm.Session{SkipDefaultTransaction: true}))
	publicationCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	arrived := make(chan struct{}, checks)
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	require.NoError(t, db.Callback().Update().Before("gorm:before_update").Register("test:position_health_concurrent", func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Table == "positions" {
			arrived <- struct{}{}
			<-release
		}
	}))

	// Release all updates together, then check each independently published result.
	errors := make(chan error, checks)
	for _, position := range positions {
		go func() {
			errors <- lib.PublishPositionHealth(publicationCtx, &PositionHealthObservation{
				PositionID: position.ID, Health: entity.PositionHealth_POSITION_HEALTH_HEALTHY,
				CheckedAtNS: 100, JobID: 2,
			})
		}()
	}
	for range positions {
		select {
		case <-arrived:
		case <-publicationCtx.Done():
			t.Fatal("concurrent Position updates did not reach the GORM callback")
		}
	}
	close(release)
	released = true
	for range positions {
		select {
		case err := <-errors:
			require.NoError(t, err)
		case <-publicationCtx.Done():
			t.Fatal("concurrent Position updates did not finish")
		}
	}
	for _, position := range positions {
		stored, err := readTestPosition(lib, position.ID)
		require.NoError(t, err)
		require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, stored.HealthStatus)
	}
}

func TestScanPreservesHealthOnlyForUnchangedContent(t *testing.T) {
	// Publish one copy through Media commit and record a completed damaged check.
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	hash := sha256.Sum256([]byte("saved"))
	media, err := lib.CommitMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "11111111-1111-1111-1111-111111111111", Profile: entity.NewVolumeProfile("", false)},
		func(_ context.Context, yield func(*MediaFile) error) error {
			return yield(&MediaFile{Path: "file", Hash: hash[:], Size: 5, Mode: 0644, ModTime: time.Unix(1, 0), WriteTime: time.Unix(1, 0)})
		})
	require.NoError(t, err)
	positions, err := lib.ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 1)
	position := positions[0]
	require.NoError(t, lib.PublishPositionHealth(ctx, &PositionHealthObservation{PositionID: position.ID,
		Health: entity.PositionHealth_POSITION_HEALTH_DAMAGED, CheckedAtNS: 100, JobID: 2}))

	// A metadata update without a health observation retains the bad check.
	signature, err := entity.NewFileSignature(hash[:], 5)
	require.NoError(t, err)
	_, err = lib.ApplyScan(ctx, media.ID, 1, scanApplications(&ScanApplication{Action: ScanUpdate, PositionID: position.ID,
		Entry: &entity.ScanEntry{Path: "file", Mode: 0644, MtimeNs: time.Unix(2, 0).UnixNano(), SizeBytes: 5, Signature: signature}}))
	require.NoError(t, err)
	stored, err := readTestPosition(lib, position.ID)
	require.NoError(t, err)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, stored.HealthStatus)
	require.Equal(t, int64(100), stored.HealthDetail.GetCheckedAtNs())

	// A record that takes the content the read found is a new healthy copy checked by the applying
	// Job, rather than transferring the old health to another content identity.
	changed := sha256.Sum256([]byte("other"))
	changedSignature, err := entity.NewFileSignature(changed[:], 5)
	require.NoError(t, err)
	before := time.Now().UnixNano()
	_, err = lib.ApplyScan(ctx, media.ID, 3, scanApplications(&ScanApplication{Action: ScanReplace, PositionID: position.ID,
		Entry: &entity.ScanEntry{Path: "file", Mode: 0644, MtimeNs: time.Unix(3, 0).UnixNano(), SizeBytes: 5, Signature: changedSignature}}))
	require.NoError(t, err)
	stored, err = readTestPosition(lib, position.ID)
	require.NoError(t, err)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, stored.HealthStatus)
	require.GreaterOrEqual(t, stored.HealthDetail.GetCheckedAtNs(), before)
	require.Equal(t, int64(3), stored.HealthDetail.GetJobId())
}

func TestPositionHealthRejectsMissingDirectoryAndInvalidObservations(t *testing.T) {
	// A health observation belongs to an existing regular Position, never a derived directory.
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	directory := &Position{MediaID: 1, Path: "folder/", IsDir: true}
	require.NoError(t, lib.db.Create(directory).Error)
	observation := &PositionHealthObservation{PositionID: directory.ID, Health: entity.PositionHealth_POSITION_HEALTH_HEALTHY, CheckedAtNS: 10}
	require.ErrorContains(t, lib.PublishPositionHealth(ctx, observation), "regular Position")
	observation.PositionID++
	require.ErrorContains(t, lib.PublishPositionHealth(ctx, observation), "regular Position")

	// An unspecified health is no observation and cannot overwrite a completed one through this API.
	observation.Health = entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED
	require.Error(t, lib.PublishPositionHealth(ctx, observation))
	require.True(t, PositionRestoreEligible(entity.PositionHealth_POSITION_HEALTH_HEALTHY))
	for _, health := range []entity.PositionHealth{entity.PositionHealth_POSITION_HEALTH_DAMAGED, entity.PositionHealth_POSITION_HEALTH_MISSING, entity.PositionHealth_POSITION_HEALTH_UNREADABLE} {
		require.False(t, PositionRestoreEligible(health))
	}
}

func TestCommitMediaRecordsACopyJustWrittenAsHealthy(t *testing.T) {
	for _, checkedAt := range []int64{0, 1234} {
		t.Run(fmt.Sprint(checkedAt), func(t *testing.T) {
			// A copy just written has nothing to compare with and is healthy.
			ctx := context.Background()
			_, lib := newTestLibrary(t)
			hash := sha256.Sum256([]byte("content"))
			media, err := lib.CommitMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
				Identity: "11111111-1111-1111-1111-111111111111", Profile: entity.NewVolumeProfile("", false)},
				func(_ context.Context, yield func(*MediaFile) error) error {
					return yield(&MediaFile{Path: "file", Hash: hash[:], Size: 7, CheckedAtNS: checkedAt, HealthJobID: 42})
				})
			require.NoError(t, err)

			positions, err := lib.ListMediaFilePositions(ctx, media.ID, "", 10)
			require.NoError(t, err)
			require.Len(t, positions, 1)
			require.Equal(t, int64(42), positions[0].HealthDetail.GetJobId())
			require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, positions[0].HealthStatus)
			require.Equal(t, checkedAt, positions[0].HealthDetail.GetCheckedAtNs())
		})
	}
}

func TestContentMediaCountsDistinctRestoreCandidateMedia(t *testing.T) {
	// One content has two copies on Media 1, one on Media 2, and excluded copies elsewhere.
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	for id := int64(1); id <= 7; id++ {
		media := &Media{ID: id, Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: fmt.Sprintf("TAPE%02d", id), Profile: entity.NewTapeProfile(nil, "")}
		require.NoError(t, lib.db.Create(media).Error)
	}
	content, other := []byte("content"), []byte("other")
	positions := []*Position{
		{MediaID: 1, Path: "a", Signature: content},
		{MediaID: 1, Path: "b", Signature: content, HealthStatus: entity.PositionHealth_POSITION_HEALTH_HEALTHY},
		{MediaID: 2, Path: "a", Signature: content},
		{MediaID: 3, Path: "a", Signature: content, HealthStatus: entity.PositionHealth_POSITION_HEALTH_DAMAGED},
		{MediaID: 4, Path: "a", Signature: content, HealthStatus: entity.PositionHealth_POSITION_HEALTH_MISSING},
		{MediaID: 5, Path: "a", Signature: content, HealthStatus: entity.PositionHealth_POSITION_HEALTH_UNREADABLE},
		{MediaID: 6, Path: "dir/", Signature: content, IsDir: true},
		{MediaID: 7, Path: "a", Signature: other},
	}
	for _, position := range positions {
		require.NoError(t, lib.db.Create(position).Error)
	}

	// Same-Media copies count once; damaged, missing, unreadable and directory rows never count.
	media, err := lib.ContentMedia(ctx, [][]byte{content, other, []byte("absent")})
	require.NoError(t, err)
	require.Equal(t, map[string][]int64{string(content): {1, 2}, string(other): {7}}, media)
	empty, err := lib.ContentMedia(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, empty)
}

func TestReadsOfAContentUseItsIndex(t *testing.T) {
	// Nearly all copies are healthy, so an index that starts with the Media or the health names nearly all of them.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	const count = 3000
	files := make([]*MediaFile, 0, count)
	for index := range count {
		hash := sha256.Sum256(fmt.Append(nil, index))
		files = append(files, &MediaFile{Path: fmt.Sprintf("album %02d/file %04d", index/100, index), Size: 1, Mode: 0o644, Hash: hash[:]})
	}
	var signatures [][]byte
	var missing []byte
	for index := range 3 {
		stored, err := lib.CommitMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: fmt.Sprintf("00000000-0000-0000-0000-%012d", index+1),
			Profile: entity.NewVolumeProfile("", false)}, mediaFileSource(files...))
		require.NoError(t, err)
		if index > 0 {
			continue
		}
		page, err := lib.ListMediaFilePositions(ctx, stored.ID, "", 101)
		require.NoError(t, err)
		for _, position := range page[:100] {
			signatures = append(signatures, position.Signature)
		}
		missing = page[100].Signature
		_, err = lib.ImportArchivePositions(ctx, []int64{page[0].ID, page[100].ID})
		require.NoError(t, err)
	}
	require.NoError(t, db.Model(&Position{}).Where("signature = ?", missing).
		Update("health_status", entity.PositionHealth_POSITION_HEALTH_MISSING).Error)

	// The statistics of the table must not change the choice.
	plans := resourcetest.RecordPlans(t, db)
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			require.NoError(t, db.Exec("ANALYZE").Error)
		}
		media, err := lib.ContentMedia(ctx, signatures)
		require.NoError(t, err)
		require.Len(t, media, len(signatures))
		require.Len(t, media[string(signatures[0])], 3)
		copies, _, err := lib.ListContentCopies(ctx, signatures[0], 0, 10)
		require.NoError(t, err)
		require.Len(t, copies, 3)
		inspected, err := lib.InspectSelection(ctx, &entity.SelectionInspection{Restore: true, Selections: []*entity.FileSelection{{
			Target: &entity.FileSelection_Library{Library: &entity.LibrarySelection{}}, Scope: entity.FileScope_FILE_SCOPE_ALL}}})
		require.NoError(t, err)
		require.EqualValues(t, 2, inspected.FileCount)
		require.EqualValues(t, 1, inspected.MissingCopyCount)

		reads := 0
		for _, step := range strings.Split(strings.Join(plans(), "\n"), "\n") {
			if strings.Contains(step, " positions") || strings.Contains(step, " p ") {
				reads++
				require.Contains(t, step, "idx_positions_signature (signature=?", "analyzed=%t", analyzed)
			}
		}
		if db.Dialector.Name() == "sqlite" {
			require.GreaterOrEqual(t, reads, 3)
		}
	}
}
