package library

import (
	"context"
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
// additions and then with only additions, so a path a move or removal frees can take a new copy. Changes are
// read a page at a time, so each is a value of its own.
type ScanApplications func(ctx context.Context, additions bool, yield func(*ScanApplication) error) error

// ApplyScan atomically applies one Media Scan's decided changes to a recorded Media.
func (l *Library) ApplyScan(ctx context.Context, mediaID, jobID int64, source ScanApplications) (*Media, error) {
	if source == nil {
		return nil, fmt.Errorf("apply Scan failed, source is nil")
	}
	return l.applyScan(ctx, mediaID, jobID, func(*gorm.DB) ScanApplications { return source })
}

// scanEffect is what applying one change leaves for the rest of the apply to do.
type scanEffect int

const (
	// scanEffectRecord changed at most the copy's own health, placement, mode and mtime.
	scanEffectRecord scanEffect = iota
	// scanEffectInventory changed which copies the Media has, or a path, content or size of one, from which
	// the directories, version coverage and written bytes follow.
	scanEffectInventory
	// scanEffectHealthy found a copy healthy and nothing else; its health is still to be written.
	scanEffectHealthy
)

// scanApply is the transaction that applies one Media Scan's changes.
type scanApply struct {
	tx    *gorm.DB
	media *Media
	// checked is the health detail of a copy this apply checks.
	checked *entity.PositionHealthDetail
	tree    *pathTree
	// vacated are the directories that copies left.
	vacated []int64
}

// applyScan applies the changes source decides on the transaction it is given, which a source that
// reads the Library reads through. Unless a change alters the inventory, version coverage and written
// bytes stay.
func (l *Library) applyScan(ctx context.Context, mediaID, jobID int64, source func(tx *gorm.DB) ScanApplications) (*Media, error) {
	// Keep the record changes, their health and the directories atomic without touching the Media.
	checked := &entity.PositionHealthDetail{CheckedAtNs: time.Now().UnixNano(), JobId: jobID}
	var applied *Media
	if err := resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		stored := new(Media)
		if err := lockRow(tx).First(stored, mediaID).Error; err != nil {
			return fmt.Errorf("read scanned Media failed, media_id=%d, %w", mediaID, err)
		}
		apply := &scanApply{tx: tx, media: stored, checked: checked, tree: newPathTree(tx, positionTable, mediaID)}

		// A copy that is only found healthy takes the same values as every other one, so they are written
		// together, one page of copies at a time.
		var healthy []int64
		writeHealthy := func() error {
			if len(healthy) == 0 {
				return nil
			}
			if err := tx.Model(&Position{}).Where("id IN ?", healthy).Updates(map[string]any{
				"health_status": entity.PositionHealth_POSITION_HEALTH_HEALTHY, "health_detail": checked,
			}).Error; err != nil {
				return fmt.Errorf("record healthy copies failed, media_id=%d, %w", mediaID, err)
			}
			healthy = healthy[:0]
			return nil
		}

		changed := false
		changes := source(tx)
		for _, additions := range []bool{false, true} {
			if err := eachScanChange(ctx, tx, mediaID, changes, additions, func(application *ScanApplication, recorded *Position) error {
				effect, err := apply.apply(application, recorded)
				if err != nil {
					return err
				}
				switch effect {
				case scanEffectInventory:
					changed = true
				case scanEffectHealthy:
					healthy = append(healthy, application.PositionID)
				}
				if len(healthy) < positionBatchSize {
					return nil
				}
				return writeHealthy()
			}); err != nil {
				return fmt.Errorf("apply Scan entries failed, media_id=%d, %w", mediaID, err)
			}
		}

		if err := writeHealthy(); err != nil {
			return err
		}

		applied = stored
		if !changed {
			return nil
		}

		// Drop the directories that nothing is below any more, and derive the written bytes from the same
		// Positions; a copy with a stored size occupies it and any other its size.
		if _, err := positionTable.removeEmpty(tx, apply.vacated); err != nil {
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

// apply applies one change to the recorded copy it aims at.
func (a *scanApply) apply(application *ScanApplication, stored *Position) (scanEffect, error) {
	tx, media, checked := a.tx, a.media, a.checked
	if application.Detail != nil {
		checked = application.Detail
	}
	if application.Action == ScanAdd {
		entry := application.Entry
		if err := validateScanEntry(media, entry); err != nil {
			return scanEffectRecord, err
		}
		if err := a.tree.ensure([]string{entry.Path}); err != nil {
			return scanEffectRecord, err
		}
		position := positionFromScan(media.ID, checked, entry)
		position.ParentID, position.Name = a.tree.place(position.Path)
		if err := tx.Create(position).Error; err != nil {
			return scanEffectRecord, fmt.Errorf("create scanned Media Position failed, path=%q, %w", entry.Path, err)
		}
		return scanEffectInventory, nil
	}

	// Every other action changes one recorded regular copy of this Media.
	if stored == nil {
		return scanEffectRecord, missingScanPosition(application)
	}
	if err := validateScanApplication(media, stored, application); err != nil {
		return scanEffectRecord, err
	}
	// A changed copy whose observation the Library refuses, such as one that is no longer a regular
	// file, has no content to take later: it is damaged instead of pending. A copy in a data object is
	// damaged or missing instead of pending whatever Media it is on, because nothing inside an object
	// changes in place, so the difference is no edit of the owner to decide on.
	packed := stored.StorageMetadata.GetTar().GetObjectPath() != ""
	observed := application.Detail.GetObserved()
	switch {
	case packed && application.Health == entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED:
		application.Health = entity.PositionHealth_POSITION_HEALTH_MISSING
	case packed && application.Health == entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED,
		observed != nil && validateScanEntry(media, observedEntry(stored.Path, observed)) != nil:
		application.Health = entity.PositionHealth_POSITION_HEALTH_DAMAGED
		checked = &entity.PositionHealthDetail{CheckedAtNs: checked.GetCheckedAtNs(), JobId: checked.GetJobId()}
	}
	updates, effect := map[string]any{}, scanEffectRecord
	switch application.Action {
	case ScanReplace, ScanMove:
		effect = scanEffectInventory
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
		updates["signature"], updates["size"] = observed.Signature, observed.Size
		updates["mode"], updates["mtime_ns"] = observed.Mode, observed.MtimeNS
		updates["stored_size"], updates["storage_metadata"] = observed.StoredSize, observed.StorageMetadata
		if application.Action == ScanMove {
			if err := a.tree.ensure([]string{observed.Path}); err != nil {
				return scanEffectRecord, err
			}
			updates["path"] = observed.Path
			updates["parent_id"], updates["name"] = a.tree.place(observed.Path)
			a.vacated = append(a.vacated, stored.ParentID)
		} else {
			updates["written_at_ns"] = observed.WrittenAtNS
			updates["health_status"], updates["health_detail"] = observed.HealthStatus, observed.HealthDetail
		}
	case ScanUpdate, ScanCheck:
		if application.Action == ScanUpdate {
			mode, mtimeNS := application.Entry.GetMode(), application.Entry.GetMtimeNs()
			if mode != stored.Mode || mtimeNS != stored.MtimeNS {
				updates["mode"], updates["mtime_ns"] = mode, mtimeNS
			}
		}
		if entry := application.Entry; entry != nil {
			observed := keepRecordedStoredSignature(keepRecordedExtents(entry.Storage.GetMetadata(), stored.StorageMetadata), stored.StorageMetadata)
			if !proto.Equal(observed, stored.StorageMetadata) || !sameStoredSize(entry.StoredSizeBytes, stored.StoredSize) {
				updates["storage_metadata"], updates["stored_size"] = observed, entry.StoredSizeBytes
				if !sameStoredSize(entry.StoredSizeBytes, stored.StoredSize) {
					effect = scanEffectInventory
				}
			}
		}
	case ScanRemove:
		if err := tx.Delete(stored).Error; err != nil {
			return scanEffectRecord, fmt.Errorf("delete scanned Media Position failed, path=%q, %w", stored.Path, err)
		}
		a.vacated = append(a.vacated, stored.ParentID)
		return scanEffectInventory, nil
	default:
		return scanEffectRecord, fmt.Errorf("unsupported Scan action, action=%d", application.Action)
	}
	// The check of this apply finding a copy healthy, with no other change, is left to the caller to write.
	if len(updates) == 0 && application.Health == entity.PositionHealth_POSITION_HEALTH_HEALTHY && application.Detail == nil {
		return scanEffectHealthy, nil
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
		return effect, nil
	}
	if err := tx.Model(stored).Updates(updates).Error; err != nil {
		return scanEffectRecord, fmt.Errorf("update scanned Media Position failed, path=%q, %w", stored.Path, err)
	}
	return effect, nil
}

// eachScanChange yields the changes of one pass with the recorded copy each aims at, which it reads one page of
// changes at a time. An addition has none, and neither has a change to a copy the Media does not record.
func eachScanChange(ctx context.Context, db *gorm.DB, mediaID int64, source ScanApplications, additions bool,
	yield func(application *ScanApplication, stored *Position) error) error {
	page := make([]*ScanApplication, 0, positionBatchSize)
	flush := func() error {
		// The IDs alone are the condition, because an index of the Media could be read for all of its copies.
		ids := make([]int64, 0, len(page))
		for _, application := range page {
			ids = append(ids, application.PositionID)
		}
		var positions []*Position
		if err := db.Where("id IN ?", ids).Find(&positions).Error; err != nil {
			return fmt.Errorf("read scanned Positions failed, media_id=%d, %w", mediaID, err)
		}
		stored := make(map[int64]*Position, len(positions))
		for _, position := range positions {
			if position.MediaID == mediaID && !position.IsDir {
				stored[position.ID] = position
			}
		}

		for _, application := range page {
			if err := yield(application, stored[application.PositionID]); err != nil {
				return err
			}
		}
		page = page[:0]
		return nil
	}

	if err := source(ctx, additions, func(application *ScanApplication) error {
		if (application.Action == ScanAdd) != additions {
			return fmt.Errorf("Scan application is out of its pass, action=%d", application.Action)
		}
		if additions {
			return yield(application, nil)
		}
		if page = append(page, application); len(page) < positionBatchSize {
			return nil
		}
		return flush()
	}); err != nil {
		return err
	}
	if len(page) == 0 {
		return nil
	}
	return flush()
}

// missingScanPosition is the error of a change to a copy the Media does not record.
func missingScanPosition(application *ScanApplication) error {
	return fmt.Errorf("scanned Position is missing, position_id=%d", application.PositionID)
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
		if err := eachScanChange(ctx, db, mediaID, source, additions, func(application *ScanApplication, stored *Position) error {
			index++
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
			var err error
			if stored == nil {
				err = missingScanPosition(application)
			} else {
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
	return validateStorageMetadata(media.Profile, entry.Storage.GetMetadata(), entry.StoredSizeBytes)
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
		Mode: entry.Mode, MtimeNS: entry.MtimeNs,
		StorageMetadata: entry.Storage.GetMetadata(),
		HealthStatus:    entity.PositionHealth_POSITION_HEALTH_HEALTHY, HealthDetail: checked,
	}
}
