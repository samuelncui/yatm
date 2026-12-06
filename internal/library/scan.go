package library

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// ScanAction is what applying a Media Scan's result does to one copy.
type ScanAction int32

const (
	// ScanAdd records a new copy at a path the Media had no record of.
	ScanAdd ScanAction = iota + 1
	// ScanReplace makes a copy's record take the content and facts the Scan read.
	ScanReplace
	// ScanUpdate makes a copy's record take the mode and mtime the Scan observed.
	ScanUpdate
	// ScanMove makes a copy's record take the path, placement and facts where the Scan found it.
	ScanMove
	// ScanRemove deletes the record of a copy the Media no longer has.
	ScanRemove
	// ScanCheck changes only a copy's health.
	ScanCheck
)

// ScanApplication is one decided change. Entry holds the facts the read observed, and is nil for a
// copy it did not find or could not read. A kept record still takes the placement the read
// observed. Health, when set, is the copy's health afterwards; an unset Health keeps the recorded
// one, except that a new or replaced copy is healthy.
type ScanApplication struct {
	Action     ScanAction
	PositionID int64
	Entry      *entity.ScanEntry
	Health     entity.PositionHealth
	// Detail is the health detail the change records, when it is not the check the apply makes: a
	// pending changed copy's carries what the read found, and resolving a pending difference keeps
	// the check that found it.
	Detail *entity.PositionHealthDetail
}

// ScanApplications yields a Scan's decided changes. ApplyScan reads it twice: first without
// additions and then with only additions, so a path a move or removal frees can take a new copy.
type ScanApplications func(ctx context.Context, additions bool, yield func(*ScanApplication) error) error

// ApplyScan atomically applies one Media Scan's decided changes to a recorded Media.
func (l *Library) ApplyScan(ctx context.Context, mediaID, jobID int64, source ScanApplications) (*Media, error) {
	if source == nil {
		return nil, fmt.Errorf("apply Scan failed, source is nil")
	}
	return l.applyScan(ctx, mediaID, jobID, true, func(*gorm.DB) ScanApplications { return source })
}

// applyScan applies the changes source decides on the transaction it is given, which a source that
// reads the Library reads through. Changes that only set health leave paths, sizes and content as
// they are, so without structural changes the derived index, version coverage and written bytes stay.
func (l *Library) applyScan(ctx context.Context, mediaID, jobID int64, structural bool, source func(tx *gorm.DB) ScanApplications) (*Media, error) {
	// Keep the record changes, their health and the derived index atomic without touching the Media.
	checked := &entity.PositionHealthDetail{CheckedAtNs: time.Now().UnixNano(), JobId: jobID}
	var applied *Media
	if err := resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		stored := new(Media)
		if err := tx.First(stored, mediaID).Error; err != nil {
			return fmt.Errorf("read scanned Media failed, media_id=%d, %w", mediaID, err)
		}
		if structural {
			if err := tx.Where("media_id = ? AND is_dir = ?", mediaID, true).Delete(ModelPosition).Error; err != nil {
				return fmt.Errorf("clear scanned Media directories failed, media_id=%d, %w", mediaID, err)
			}
		}
		changes := source(tx)
		for _, additions := range []bool{false, true} {
			if err := changes(ctx, additions, func(application *ScanApplication) error {
				if (application.Action == ScanAdd) != additions {
					return fmt.Errorf("Scan application is out of its pass, action=%d", application.Action)
				}
				return applyScanAction(tx, stored, checked, application)
			}); err != nil {
				return fmt.Errorf("apply Scan entries failed, media_id=%d, %w", mediaID, err)
			}
		}

		applied = stored
		if !structural {
			return nil
		}

		// Rebuild the physical browsing index and derive capacity from the same committed Positions;
		// a compressed copy occupies its stored size and a copy stored as is its size.
		if err := rebuildMediaPositionIndex(ctx, tx, mediaID); err != nil {
			return err
		}
		if err := reconcileCoveredVersions(tx, tx.Where("file_locations.signature IN (?)",
			tx.Model(ModelPosition).Select("signature").Where("media_id = ? AND is_dir = ?", mediaID, false))); err != nil {
			return err
		}
		if err := tx.Model(ModelPosition).Where("media_id = ? AND is_dir = ?", mediaID, false).
			Select("COALESCE(SUM(COALESCE(stored_size, size)), 0)").Scan(&stored.WrittenBytes).Error; err != nil {
			return fmt.Errorf("sum scanned Media bytes failed, media_id=%d, %w", mediaID, err)
		}
		if err := tx.Model(stored).Update("written_bytes", stored.WrittenBytes).Error; err != nil {
			return fmt.Errorf("update scanned Media bytes failed, media_id=%d, %w", mediaID, err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return applied, nil
}

func applyScanAction(tx *gorm.DB, media *Media, checked *entity.PositionHealthDetail, application *ScanApplication) error {
	if application.Detail != nil {
		checked = application.Detail
	}
	if application.Action == ScanAdd {
		entry := application.Entry
		if err := validateScanEntry(media, entry); err != nil {
			return err
		}
		var existing int64
		if err := tx.Model(ModelPosition).Where("media_id = ? AND path = ?", media.ID, entry.Path).Count(&existing).Error; err != nil {
			return fmt.Errorf("read scanned Media Position failed, path=%q, %w", entry.Path, err)
		}
		if existing > 0 {
			return fmt.Errorf("added Scan path already exists, path=%q", entry.Path)
		}
		position := positionFromScan(media.ID, checked, entry)
		if err := tx.Create(position).Error; err != nil {
			return fmt.Errorf("create scanned Media Position failed, path=%q, %w", entry.Path, err)
		}
		return nil
	}

	// Every other action changes one recorded regular copy of this Media.
	stored, err := loadScanPosition(tx, media.ID, application.PositionID)
	if err != nil {
		return err
	}
	if err := validateScanApplication(media, stored, application); err != nil {
		return err
	}
	// A changed copy whose observation the Library refuses, such as one that is no longer a regular
	// file, has no content to take later: it is damaged instead of pending.
	if observed := application.Detail.GetObserved(); observed != nil && validateScanEntry(media, observedEntry(stored.Path, observed)) != nil {
		application.Health = entity.PositionHealth_POSITION_HEALTH_DAMAGED
		checked = &entity.PositionHealthDetail{CheckedAtNs: checked.GetCheckedAtNs(), JobId: checked.GetJobId()}
	}
	updates := map[string]any{}
	switch application.Action {
	case ScanReplace, ScanMove:
		observed := positionFromScan(media.ID, checked, application.Entry)
		if application.Action == ScanMove {
			// A moved copy has the content it recorded, so a read that did not hash its stored bytes
			// leaves their signature as recorded.
			observed.StorageMetadata = keepRecordedStoredSignature(observed.StorageMetadata, stored.StorageMetadata)
		}
		if application.Action == ScanReplace && len(stored.Signature) == 0 {
			// A copy recorded without content is the same copy: it takes the content the read found
			// and keeps its extents, as an unchanged copy does. Changed content has none to keep.
			observed.StorageMetadata = keepRecordedExtents(observed.StorageMetadata, stored.StorageMetadata)
		}
		updates["signature"], updates["file_detail"], updates["size"] = observed.Signature, observed.FileDetail, observed.Size
		updates["stored_size"], updates["storage_metadata"] = observed.StoredSize, observed.StorageMetadata
		if application.Action == ScanMove {
			updates["path"], updates["parent_path"] = observed.Path, positionParentPath(observed.Path)
		} else {
			updates["written_at_ns"] = observed.WrittenAtNS
			updates["health_status"], updates["health_detail"] = observed.HealthStatus, observed.HealthDetail
		}
	case ScanUpdate, ScanCheck:
		if application.Action == ScanUpdate {
			updates["file_detail"] = &entity.PositionFile{Mode: application.Entry.GetMode(), MtimeNs: application.Entry.GetMtimeNs()}
		}
		if entry := application.Entry; entry != nil {
			observed := keepRecordedStoredSignature(keepRecordedExtents(entry.Storage.GetMetadata(), stored.StorageMetadata), stored.StorageMetadata)
			if !proto.Equal(observed, stored.StorageMetadata) || !sameStoredSize(entry.StoredSizeBytes, stored.StoredSize) {
				updates["storage_metadata"], updates["stored_size"] = observed, entry.StoredSizeBytes
			}
		}
	case ScanRemove:
		if err := tx.Delete(stored).Error; err != nil {
			return fmt.Errorf("delete scanned Media Position failed, path=%q, %w", stored.Path, err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported Scan action, action=%d", application.Action)
	}
	if application.Health != entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED {
		updates["health_status"], updates["health_detail"] = application.Health, checked
	}
	if application.Health == entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED && (application.Action == ScanUpdate || application.Action == ScanMove) &&
		PendingDifference(stored.HealthStatus) {
		// An unchanged or moved copy has no difference left, whether or not the read returned its
		// content, so a pending one is healthy again.
		updates["health_status"] = entity.PositionHealth_POSITION_HEALTH_HEALTHY
		updates["health_detail"] = &entity.PositionHealthDetail{CheckedAtNs: checked.GetCheckedAtNs(), JobId: checked.GetJobId()}
	}
	if len(updates) == 0 {
		return nil
	}
	if err := tx.Model(stored).Updates(updates).Error; err != nil {
		return fmt.Errorf("update scanned Media Position failed, path=%q, %w", stored.Path, err)
	}
	return nil
}

// errScanPositionMissing marks a change aimed at a copy this Media does not record.
var errScanPositionMissing = errors.New("scanned Position is missing")

// loadScanPosition reads the recorded regular copy one change applies to.
func loadScanPosition(tx *gorm.DB, mediaID, positionID int64) (*Position, error) {
	stored := new(Position)
	err := tx.Where("id = ? AND media_id = ? AND is_dir = ?", positionID, mediaID, false).First(stored).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("%w, position_id=%d", errScanPositionMissing, positionID)
	}
	if err != nil {
		return nil, fmt.Errorf("read scanned Position failed, position_id=%d, %w", positionID, err)
	}
	return stored, nil
}

// validateScanApplication checks the observed facts a change to a recorded copy would write,
// including what a pending changed copy keeps until it is resolved.
func validateScanApplication(media *Media, stored *Position, application *ScanApplication) error {
	switch application.Action {
	case ScanReplace, ScanMove:
		return validateScanEntry(media, application.Entry)
	case ScanUpdate, ScanCheck:
		if entry := application.Entry; entry != nil {
			observed := keepRecordedStoredSignature(keepRecordedExtents(entry.Storage.GetMetadata(), stored.StorageMetadata), stored.StorageMetadata)
			if !proto.Equal(observed, stored.StorageMetadata) || !sameStoredSize(entry.StoredSizeBytes, stored.StoredSize) {
				return validateScanEntry(media, entry)
			}
		}
	}
	return nil
}

// ScanSetAside is one decided change that cannot be applied, with the path it concerns and why.
type ScanSetAside struct {
	Path   string
	Reason string
}

// CheckScan runs, before ApplyScan's transaction, the checks that transaction runs on each decided
// change, in its two passes: the copy a change aims at exists, the observed facts are valid and an
// added path is free once the moves and removals have taken effect. It returns the changes that pass
// and the ones that do not, with their reasons, so applying can leave the latter out.
func (l *Library) CheckScan(ctx context.Context, mediaID int64, source ScanApplications) (ScanApplications, []ScanSetAside, error) {
	if source == nil {
		return nil, nil, fmt.Errorf("check Scan failed, source is nil")
	}
	db := l.readDB().WithContext(ctx)
	media := new(Media)
	if err := db.First(media, mediaID).Error; err != nil {
		return nil, nil, fmt.Errorf("read scanned Media failed, media_id=%d, %w", mediaID, err)
	}
	var paths []string
	if err := db.Model(ModelPosition).Where("media_id = ? AND is_dir = ?", mediaID, false).Pluck("path", &paths).Error; err != nil {
		return nil, nil, fmt.Errorf("read scanned Media paths failed, media_id=%d, %w", mediaID, err)
	}
	held := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		held[path] = struct{}{}
	}

	// The passes replay the transaction in its order, so a path is held exactly when the copies
	// applied before it leave it so. A change is identified by its place in its pass.
	var aside []ScanSetAside
	skipped := [2]map[int]struct{}{{}, {}}
	for pass, additions := range []bool{false, true} {
		index := -1
		if err := source(ctx, additions, func(application *ScanApplication) error {
			index++
			if (application.Action == ScanAdd) != additions {
				return fmt.Errorf("Scan application is out of its pass, action=%d", application.Action)
			}
			setAside := func(path string, reason error) {
				skipped[pass][index] = struct{}{}
				aside = append(aside, ScanSetAside{Path: path, Reason: reason.Error()})
			}
			if additions {
				entry := application.Entry
				err := validateScanEntry(media, entry)
				if _, exists := held[entry.GetPath()]; err == nil && exists {
					err = fmt.Errorf("added Scan path already exists, path=%q", entry.Path)
				}
				if err != nil {
					setAside(entry.GetPath(), err)
					return nil
				}
				held[entry.Path] = struct{}{}
				return nil
			}
			stored, err := loadScanPosition(db, mediaID, application.PositionID)
			if err != nil && !errors.Is(err, errScanPositionMissing) {
				return err
			}
			if err == nil {
				err = validateScanApplication(media, stored, application)
			}
			if _, exists := held[application.Entry.GetPath()]; err == nil && application.Action == ScanMove &&
				exists && application.Entry.Path != stored.Path {
				err = fmt.Errorf("moved Scan path already exists, path=%q", application.Entry.Path)
			}
			if err != nil {
				path := application.Entry.GetPath()
				if stored != nil {
					path = stored.Path
				}
				setAside(path, err)
				return nil
			}
			switch application.Action {
			case ScanMove:
				delete(held, stored.Path)
				held[application.Entry.Path] = struct{}{}
			case ScanRemove:
				delete(held, stored.Path)
			}
			return nil
		}); err != nil {
			return nil, nil, fmt.Errorf("check Scan entries failed, media_id=%d, %w", mediaID, err)
		}
	}
	return func(ctx context.Context, additions bool, yield func(*ScanApplication) error) error {
		pass, index := 0, -1
		if additions {
			pass = 1
		}
		return source(ctx, additions, func(application *ScanApplication) error {
			index++
			if _, skip := skipped[pass][index]; skip {
				return nil
			}
			return yield(application)
		})
	}, aside, nil
}

// keepRecordedExtents is the storage an unchanged copy takes from a Scan's observation. A mounted
// LTFS reports no extents, so such an observation keeps the extents the record holds and takes the
// rest from the observation.
func keepRecordedExtents(observed, recorded *entity.StorageMetadata) *entity.StorageMetadata {
	if observed.GetLtfs() != nil || recorded.GetLtfs() == nil {
		return observed
	}
	kept := &entity.StorageMetadata{}
	if observed != nil {
		kept = proto.Clone(observed).(*entity.StorageMetadata)
	}
	kept.Backend = &entity.StorageMetadata_Ltfs{Ltfs: recorded.GetLtfs()}
	return kept
}

// keepRecordedStoredSignature is the storage an unchanged compressed copy takes from an observation
// that did not hash its stored bytes, as one answered from a cache entry: it keeps the recorded
// signature of a copy compressed with the same algorithm.
func keepRecordedStoredSignature(observed, recorded *entity.StorageMetadata) *entity.StorageMetadata {
	if len(observed.GetStoredSignature()) != 0 || len(recorded.GetStoredSignature()) == 0 ||
		observed.GetCompression() != recorded.GetCompression() {
		return observed
	}
	kept := proto.Clone(observed).(*entity.StorageMetadata)
	kept.StoredSignature = recorded.GetStoredSignature()
	return kept
}

func sameStoredSize(a, b *int64) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// validateScanEntry admits the observed facts of one regular file of a Media.
func validateScanEntry(media *Media, entry *entity.ScanEntry) error {
	if entry == nil {
		return fmt.Errorf("Scan entry is nil")
	}
	if err := entity.ValidateRelativePath(entry.Path); err != nil {
		return err
	}
	if entry.SizeBytes < 0 {
		return fmt.Errorf("invalid Scan size, path=%q size=%d", entry.Path, entry.SizeBytes)
	}
	if !fs.FileMode(entry.Mode).IsRegular() {
		return fmt.Errorf("Scan entry is not a regular file, path=%q mode=%#o", entry.Path, entry.Mode)
	}
	return validateStorageMetadata(media.Profile.GetTape(), entry.Storage.GetMetadata(), entry.StoredSizeBytes, false)
}

// observedEntry is the Scan entry a pending changed copy's observation states at the copy's path.
func observedEntry(path string, observed *entity.PositionObservation) *entity.ScanEntry {
	entry := &entity.ScanEntry{Path: path, Signature: observed.GetSignature(), SizeBytes: observed.GetSizeBytes(), Mode: observed.GetMode(),
		MtimeNs: observed.GetMtimeNs(), Storage: &entity.StoragePosition{Metadata: observed.GetStorage()}}
	if observed != nil {
		entry.StoredSizeBytes = observed.StoredSizeBytes
	}
	return entry
}

func positionFromScan(mediaID int64, checked *entity.PositionHealthDetail, entry *entity.ScanEntry) *Position {
	// A new or replaced copy has nothing to compare with and is healthy, checked when it is applied.
	return &Position{
		MediaID: mediaID, Path: entry.Path, WrittenAtNS: entry.MtimeNs,
		Size: entry.SizeBytes, StoredSize: entry.StoredSizeBytes, Signature: append([]byte(nil), entry.Signature...),
		FileDetail:      &entity.PositionFile{Mode: entry.Mode, MtimeNs: entry.MtimeNs},
		StorageMetadata: entry.Storage.GetMetadata(),
		HealthStatus:    entity.PositionHealth_POSITION_HEALTH_HEALTHY, HealthDetail: checked,
	}
}
