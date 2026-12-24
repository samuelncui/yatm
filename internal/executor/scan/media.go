package scan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	discmedia "github.com/samuelncui/yatm/internal/device/disc"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// deviceName is a Media Scan's device as the user named it: a drive path or a Hard disk's by-id path.
func deviceName(spec *entity.ScanJobSpec) string {
	return spec.GetTarget().GetDevice()
}

// recordMediaScan appends the Scan's line to the Job's Media record when the Scan's read ends, on any
// outcome. It is deferred directly, so a panic is the Scan's error: it is recorded and then continues.
func (r *runner) recordMediaScan(ctx context.Context, config *Config, scope *Scope, returnErr *error) {
	recovered := recover()
	if recovered != nil {
		*returnErr = fmt.Errorf("panic: %v", recovered)
	}

	// The line is built from what the Scan established, and a Scan that failed early has less.
	ctx = context.WithoutCancel(ctx)
	target := config.Spec.GetTarget()
	name := config.Media.GetName()
	if name == "" {
		name = config.Media.GetIdentity()
	}
	record := executor.MediaRecord{
		Operation: "scan", Kind: target.GetKind(), Device: target.GetDevice(),
		Identity: config.Media.GetIdentity(), Name: name, MediaID: config.Media.GetMediaId(),
		Skipped: int64(len(scope.Skipped)), Err: *returnErr,
	}
	if record.MediaID > 0 {
		if stored, err := r.exe.Lib().GetMedia(ctx, record.MediaID); err == nil {
			record.Name = stored.Name
		}
	}
	counts, err := r.countManifest(ctx)
	if err != nil {
		r.logResult("Scan Media record could not count the files it read", time.Time{}, err, logrus.Fields{})
	}
	record.Files, record.Bytes = counts.processed.Files, counts.processed.Bytes
	r.exe.RecordMedia(ctx, r.job.ID, r.logger, record)
	if recovered != nil {
		panic(recovered)
	}
}

// identify holds a Media Scan's device and identifies the medium it holds, which selects the
// Library record the observation is compared with. A medium without a record is described by its
// Backend from what it reported and the profile the user gave. The identified medium is written to
// the bundle before the read.
func (r *runner) identify(ctx context.Context, config *Config) (*entity.ReadMediaTarget, string, *devicepkg.Identification, error) {
	target := proto.Clone(config.Spec.GetTarget()).(*entity.ReadMediaTarget)
	kind, device := target.Kind, target.Device
	identified, err := r.exe.IdentifyDevice(ctx, r.job.ID, kind, device, r.mediaWait, r.logger)
	if err != nil {
		return nil, "", nil, err
	}
	identity := identified.Identity

	// The record of the identity, if any, is what the observation is compared with.
	stored, err := r.exe.Lib().GetMediaByIdentity(ctx, kind, identity)
	if err != nil {
		return nil, "", nil, err
	}
	media := &entity.ScanMedia{Identity: identity}
	// The Scan's Media record names the identity even when the medium cannot be described.
	config.Media = media
	name := identity
	if stored != nil {
		media.MediaId, media.Identity, media.Profile, name = stored.ID, stored.Identity, proto.Clone(stored.Profile).(*entity.MediaProfile), stored.Name
		// The record decides how the medium is read; a profile given for a medium without one is not used,
		// though it stays in the Scan's spec as given.
		if target.GetProfile() != nil {
			r.logInfo("The Media has a Library record, so the profile given for a medium without one is not used", logrus.Fields{"identity": stored.Identity})
		}
	} else if media.Profile, err = r.exe.DescribeUnrecordedMedia(kind, identified, target.GetProfile()); err != nil {
		return nil, "", nil, fmt.Errorf("Media %q has no Library record; %w", identity, err)
	} else {
		media.Name = identified.DefaultName()
		// A Disc's name is its volume label, so a suggestion that is no valid label is none.
		if kind == entity.MediaKind_MEDIA_KIND_DISC && discmedia.ValidateLabel(media.Name) != nil {
			media.Name = identified.Identity
		}
		name = media.Name
	}
	if err := r.db.WithContext(ctx).Model(config).Update("media", media).Error; err != nil {
		return nil, "", nil, err
	}
	r.logInfo("Scan identified its medium", logrus.Fields{"kind": kind.String(), "identity": media.Identity, "media_id": media.MediaId})
	target.ExpectedMediaId, target.ExpectedIdentity, target.ExpectedProfile = media.MediaId, media.Identity, media.Profile
	return target, name, identified, nil
}

// openSession identifies the medium and opens its read Session from what it identified.
func (r *runner) openSession(ctx context.Context, config *Config) (mediapkg.ReadSession, error) {
	target, name, identified, err := r.identify(ctx, config)
	if err != nil {
		return nil, err
	}
	session, err := r.exe.OpenReadSession(ctx, r.job.ID, r.logger, r.mediaWait, target, name, identified)
	if err != nil {
		return nil, err
	}
	if err := r.recordCapacity(ctx, config, session); err != nil {
		_, finalizeErr := session.Finalize(context.WithoutCancel(ctx), err)
		return nil, errors.Join(err, finalizeErr)
	}
	return session, nil
}

// recordCapacity writes the capacity of the medium the Session reports into the identified Media,
// which a record the Scan creates takes. A Volume's is the size of its mounted filesystem; a Tape's
// and a Disc's is what identification reported, zero when it reported none.
func (r *runner) recordCapacity(ctx context.Context, config *Config, session mediapkg.ReadSession) error {
	capacity := session.Media().CapacityBytes
	if capacity <= 0 || capacity == config.Media.GetCapacityBytes() {
		return nil
	}
	media := proto.Clone(config.Media).(*entity.ScanMedia)
	media.CapacityBytes = capacity
	if err := r.db.WithContext(ctx).Model(config).Update("media", media).Error; err != nil {
		return err
	}
	config.Media = media
	return nil
}

// finalizeMedia finalizes the Session and, once the medium is unmounted, loads the extents of the
// Index its filesystem captured into the entries the Index lists, as Archive records the extents of
// what it wrote. An entry the Index does not list or the read never observed, and a Session whose
// Index is missing, unreadable or unparsable, leave the entry without extents; the Scan continues,
// and an Index that fails midway leaves no extents at all.
func (r *runner) finalizeMedia(ctx context.Context, session mediapkg.ReadSession, cause error) error {
	index, err := session.Finalize(ctx, cause)
	if err != nil {
		return err
	}
	if index == nil {
		return nil
	}
	if err = r.loadCapturedExtents(ctx, index); err != nil {
		r.logResult("The captured LTFS Index is unusable, so the result carries no extents", time.Time{}, err, logrus.Fields{})
	}
	return nil
}

// loadCapturedExtents records the extents of the captured Index in one transaction, so a failure
// leaves none.
func (r *runner) loadCapturedExtents(ctx context.Context, index mediapkg.FinalInventory) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		extents := make(map[string]*entity.LtfsMetadata, batchSize)
		flush := func() error {
			if len(extents) == 0 {
				return nil
			}
			paths := make([]string, 0, len(extents))
			for path := range extents {
				paths = append(paths, path)
			}
			var rows []*Entry
			if err := tx.Select("id", "path", "observed_detail").Where("location_id = 0 AND path IN ?", paths).Find(&rows).Error; err != nil {
				return err
			}
			for _, row := range rows {
				if row.ObservedDetail == nil {
					continue
				}
				metadata := &entity.StorageMetadata{}
				if stored := row.ObservedDetail.Storage; stored != nil {
					metadata = proto.Clone(stored).(*entity.StorageMetadata)
				}
				metadata.Backend = &entity.StorageMetadata_Ltfs{Ltfs: extents[row.Path]}
				row.ObservedDetail.Storage = metadata
				if err := tx.Model(&Entry{ID: row.ID}).Updates(map[string]any{"observed_detail": row.ObservedDetail}).Error; err != nil {
					return err
				}
			}
			clear(extents)
			return nil
		}
		if err := index(ctx, func(file *mediapkg.CompletedFile) error {
			if ltfs := file.Storage.GetMetadata().GetLtfs(); ltfs != nil {
				extents[file.Path] = ltfs
			}
			if len(extents) == batchSize {
				return flush()
			}
			return nil
		}); err != nil {
			return fmt.Errorf("load the captured LTFS index failed, %w", err)
		}
		return flush()
	})
}

// mediaChange classifies one observed copy against the record of its path by content alone:
// unchanged when its signature equals the record, whatever its mode and mtime, and otherwise
// changed, which is likely damage when the size and mtime are unchanged. Without both signatures
// there is no content to compare, as when the read used no cache entry under KNOWN_ONLY or the
// Library never recorded the copy's content: an unchanged size and mtime count as unchanged, and
// the finding says the copy could not be verified.
func mediaChange(row *Entry) (entity.ScanChange, entity.ScanFinding) {
	before := row.MatchedDetail.GetPrior()
	sameStat := before.GetSizeBytes() == row.ObservedSize && before.GetMtimeNs() == row.ObservedDetail.GetMtimeNs()
	switch {
	case len(row.ObservedSignature) == 0 || len(before.GetSignature()) == 0:
		if sameStat {
			return entity.ScanChange_SCAN_CHANGE_UNCHANGED, entity.ScanFinding_SCAN_FINDING_UNVERIFIABLE
		}
		return entity.ScanChange_SCAN_CHANGE_CHANGED, entity.ScanFinding_SCAN_FINDING_UNVERIFIABLE
	case bytes.Equal(before.GetSignature(), row.ObservedSignature):
		// The read stamps the content it read; a cache entry leaves the stamp unset.
		if row.ObservedDetail.GetCheckedAtNs() > 0 {
			return entity.ScanChange_SCAN_CHANGE_UNCHANGED, entity.ScanFinding_SCAN_FINDING_MATCH
		}
		return entity.ScanChange_SCAN_CHANGE_UNCHANGED, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED
	case sameStat:
		// Other content behind an unchanged size and mtime is likely damage.
		return entity.ScanChange_SCAN_CHANGE_CHANGED, entity.ScanFinding_SCAN_FINDING_MISMATCH
	default:
		return entity.ScanChange_SCAN_CHANGE_CHANGED, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED
	}
}

// compareMedia relates the observation of a medium to its Library record after the read. Each
// recorded copy is matched with the entry of its path, a recorded copy a complete listing did not
// find becomes a vanished entry, every entry is classified, and a vanished copy whose signature the
// read found at a new path becomes that entry's move. An entry the read did not reach is unread, and
// so is a recorded copy an incomplete listing did not reach and each entry the listing skipped, which
// makes the result incomplete. It writes only the columns it decides, because Preview may still be
// writing the same rows.
func (r *runner) compareMedia(ctx context.Context, config *Config, scope *Scope) (returnErr error) {
	started := time.Now()
	defer func() {
		r.logResult("Scan comparison finished", started, returnErr, logrus.Fields{"media_id": config.Media.GetMediaId()})
	}()
	if mediaID := config.Media.GetMediaId(); mediaID > 0 {
		if err := r.matchRecordedCopies(ctx, mediaID, !scope.Unlisted); err != nil {
			return err
		}
	}
	if err := r.addSkippedEntries(ctx, scope.Skipped); err != nil {
		return err
	}
	if err := r.classifyMediaEntries(ctx); err != nil {
		return err
	}
	if err := r.pairMovedCopies(ctx, config.Media.GetMediaId()); err != nil {
		return err
	}
	return r.recountResults(ctx)
}

// matchRecordedCopies reads the medium's recorded copies in bounded pages and relates each to the
// entry of its path, or adds an entry for it: vanished after a complete listing, unread otherwise.
func (r *runner) matchRecordedCopies(ctx context.Context, mediaID int64, listed bool) error {
	page := make([]*library.Position, 0, batchSize)
	flush := func() error {
		if len(page) == 0 {
			return nil
		}
		paths := make([]string, len(page))
		for i, position := range page {
			paths[i] = position.Path
		}
		var rows []*Entry
		if err := r.db.WithContext(ctx).Select("id", "path", "observed_signature", "observed_size", "observed_detail").Where("location_id = 0 AND path IN ?", paths).Find(&rows).Error; err != nil {
			return err
		}
		observed := make(map[string]*Entry, len(rows))
		for _, row := range rows {
			observed[row.Path] = row
		}
		err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var absent []*Entry
			for _, position := range page {
				prior := &entity.ObservedEntry{Path: position.Path, SizeBytes: position.Size, Mode: position.FileDetail.GetMode(),
					MtimeNs: position.FileDetail.GetMtimeNs(), Signature: position.Signature}
				if row, ok := observed[position.Path]; ok {
					updates := map[string]any{}
					prior = comparedAsStored(position, prior, row, updates)
					if len(updates) != 0 {
						if err := tx.Model(&Entry{ID: row.ID}).Updates(updates).Error; err != nil {
							return err
						}
					}
					row.MatchedDetail = &entity.ScanMatchedDetail{PositionId: position.ID, Prior: prior}
					continue
				}
				entry := &Entry{Path: position.Path, MatchedChange: entity.ScanChange_SCAN_CHANGE_REMOVED,
					MatchedDetail: &entity.ScanMatchedDetail{PositionId: position.ID, Prior: prior}}
				if !listed {
					entry.MatchedChange, entry.ObservedUnread = entity.ScanChange_SCAN_CHANGE_UNSPECIFIED, true
				}
				absent = append(absent, entry)
			}
			if err := resource.UpdateRows(tx, rows, "id", "matched_detail"); err != nil {
				return err
			}
			return tx.CreateInBatches(absent, batchSize).Error
		})
		page = page[:0]
		return err
	}
	if err := r.exe.Lib().SnapshotMediaPositions(ctx, mediaID, func(position *library.Position) error {
		page = append(page, position)
		if len(page) == batchSize {
			return flush()
		}
		return nil
	}); err != nil {
		return err
	}
	return flush()
}

// addSkippedEntries adds an unread entry, with the reason, for each entry the listing skipped, so the
// result shows what the listing did not cover. The entry has no record, so applying never adds or
// changes a copy for it. A skipped path a recorded copy has is that copy's unread entry, which takes
// the reason as its detail.
func (r *runner) addSkippedEntries(ctx context.Context, skipped []SkippedEntry) error {
	for start := 0; start < len(skipped); start += batchSize {
		rows := make([]*Entry, 0, batchSize)
		for _, entry := range skipped[start:min(start+batchSize, len(skipped))] {
			rows = append(rows, &Entry{Path: entry.Path, ObservedUnread: true, ObservedDetail: &entity.ScanObservedDetail{Failure: entry.Reason}})
		}
		if err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "location_id"}, {Name: "path"}},
			DoUpdates: clause.AssignmentColumns([]string{"observed_detail"}),
		}).Create(&rows).Error; err != nil {
			return err
		}
	}
	return nil
}

// comparedAsStored decides the comparison of a compressed copy read as is, because its marker is
// missing or its Media has none. Such a read observed the stored bytes, so it is compared with the
// signature recorded for them. Stored bytes equal to the recorded ones are the record's own content,
// so the entry takes the recorded copy's facts and reports it unchanged, and any other read is
// compared with the recorded stored signature and size, which finds the likely damage. A copy recorded
// without a stored signature keeps its plaintext record, which stored bytes never equal.
//
// A copy that was not read, as under KNOWN_ONLY, has only its size and mtime: equal to the recorded
// stored size and mtime, it takes the recorded facts without a signature and is unchanged but
// unverifiable. A change to the observed group is written through updates.
func comparedAsStored(position *library.Position, prior *entity.ObservedEntry, row *Entry, updates map[string]any) *entity.ObservedEntry {
	if position.StorageMetadata.GetCompression() == "" || row.ObservedDetail == nil || row.ObservedDetail.GetStorage().GetCompression() != "" {
		return prior
	}
	stored := position.StorageMetadata.GetStoredSignature()
	switch {
	case len(row.ObservedSignature) == 0:
		if row.ObservedSize != *position.StoredSize || row.ObservedDetail.GetMtimeNs() != prior.MtimeNs {
			return prior
		}
	case len(stored) == 0:
		return prior
	case !bytes.Equal(row.ObservedSignature, stored):
		return &entity.ObservedEntry{Path: prior.Path, SizeBytes: *position.StoredSize, Mode: prior.Mode, MtimeNs: prior.MtimeNs, Signature: stored}
	default:
		updates["observed_signature"] = position.Signature
	}
	takeRecordedCopy(position, row, updates)
	return prior
}

// takeRecordedCopy makes an entry that read the stored bytes of a recorded compressed copy describe the
// copy's own content: its storage, size and stored size.
func takeRecordedCopy(position *library.Position, row *Entry, updates map[string]any) {
	row.ObservedDetail.Storage = position.StorageMetadata
	updates["observed_size"], updates["observed_stored_size"], updates["observed_detail"] = position.Size, position.StoredSize, row.ObservedDetail
}

// classifyMediaEntries decides each observed entry's change and finding: a path without a record is
// added, a file whose own read failed keeps its finding without a change, and every other entry
// relates to the record of its path (mediaChange).
func (r *runner) classifyMediaEntries(ctx context.Context) error {
	var after int64
	for {
		var rows []*Entry
		if err := r.db.WithContext(ctx).Select("id", "matched_change", "matched_finding", "observed_signature", "observed_size", "observed_unread", "observed_detail", "matched_detail").
			Where("+location_id = 0 AND id > ? AND matched_change != ?", after, entity.ScanChange_SCAN_CHANGE_REMOVED).
			Order("id").Limit(batchSize).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		after = rows[len(rows)-1].ID
		var decided pageDecisions
		for _, row := range rows {
			change, finding, signature := row.MatchedChange, row.MatchedFinding, row.ObservedSignature
			switch {
			case readFailed(row):
				row.MatchedChange = entity.ScanChange_SCAN_CHANGE_UNSPECIFIED
			case row.ObservedUnread:
				// The read stopped before it reached this entry.
				row.MatchedChange, row.MatchedFinding = entity.ScanChange_SCAN_CHANGE_UNSPECIFIED, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED
			case row.MatchedDetail.GetPositionId() == 0 || row.MatchedDetail.GetPrior() == nil:
				row.MatchedChange, row.MatchedFinding = entity.ScanChange_SCAN_CHANGE_ADDED, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED
			default:
				row.MatchedChange, row.MatchedFinding = mediaChange(row)
			}
			decided.record(row, change, finding, signature)
		}
		if err := decided.apply(r.db.WithContext(ctx)); err != nil {
			return err
		}
	}
}

// pairMovedCopies turns each vanished copy whose signature the read found at a new path into that
// entry's move. A compressed copy read as is, because its marker is gone, is found by the signature
// recorded for its stored bytes and then takes the record's own facts. Vanished copies are taken in
// path order and each takes the first added entry of its signature in path order, so every copy moves
// at most once and the rest stay added or vanished.
func (r *runner) pairMovedCopies(ctx context.Context, mediaID int64) error {
	var after string
	for {
		var vanished []*Entry
		if err := r.db.WithContext(ctx).Select("id", "path", "matched_detail").
			Where("location_id = 0 AND matched_change = ? AND path > ?", entity.ScanChange_SCAN_CHANGE_REMOVED, after).
			Order("path").Limit(batchSize).Find(&vanished).Error; err != nil {
			return err
		}
		if len(vanished) == 0 {
			return nil
		}
		after = vanished[len(vanished)-1].Path
		var recorded map[int64]*library.Position
		for _, prior := range vanished {
			signature := prior.MatchedDetail.GetPrior().GetSignature()
			if len(signature) == 0 {
				continue
			}
			moved, err := r.addedCopy(ctx, signature)
			if err != nil {
				return err
			}
			updates := map[string]any{}
			if moved.ID == 0 {
				if recorded == nil {
					ids := make([]int64, len(vanished))
					for i, entry := range vanished {
						ids[i] = entry.MatchedDetail.GetPositionId()
					}
					if recorded, err = r.exe.Lib().ReadMediaPositions(ctx, mediaID, ids); err != nil {
						return err
					}
				}
				position := recorded[prior.MatchedDetail.GetPositionId()]
				if position == nil || position.StoredSize == nil || len(position.StorageMetadata.GetStoredSignature()) == 0 {
					continue
				}
				stored := position.StorageMetadata.GetStoredSignature()
				if moved, err = r.addedCopy(ctx, stored); err != nil {
					return err
				}
				if moved.ID == 0 || moved.ObservedDetail == nil {
					continue
				}
				updates["observed_signature"] = position.Signature
				takeRecordedCopy(position, &moved, updates)
			}
			finding := entity.ScanFinding_SCAN_FINDING_NOT_CHECKED
			if moved.ObservedDetail.GetCheckedAtNs() > 0 {
				finding = entity.ScanFinding_SCAN_FINDING_MATCH
			}
			updates["matched_change"], updates["matched_finding"], updates["matched_detail"] = entity.ScanChange_SCAN_CHANGE_MOVED, finding, prior.MatchedDetail
			if err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				if err := tx.Model(&Entry{ID: moved.ID}).Updates(updates).Error; err != nil {
					return err
				}
				return tx.Delete(&Entry{}, prior.ID).Error
			}); err != nil {
				return err
			}
		}
	}
}

// addedCopy returns the first added entry of a signature in path order, or an entry without an ID.
func (r *runner) addedCopy(ctx context.Context, signature []byte) (Entry, error) {
	// The unary plus keeps SQLite on the index of the signature, which names few entries: the path index has the
	// order but reads every entry before the first match.
	var added Entry
	err := r.db.WithContext(ctx).Select("id", "observed_detail").
		Where("+location_id = 0 AND +matched_change = ? AND observed_signature = ?", entity.ScanChange_SCAN_CHANGE_ADDED, signature).
		Order("path").Limit(1).Find(&added).Error
	return added, err
}
