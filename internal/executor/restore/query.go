package restore

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

func (a *jobRestoreRunner) queryMedia(ctx context.Context, param *entity.ListRestoreJobMediaRequest) (*entity.ListRestoreJobMediaResponse, error) {
	type mediaCount struct {
		MediaID int64
		Total   int64
		Rebuild int64
		Pending int64
	}

	// Resolve one bounded page request shared by every Job manifest listing.
	page, err := executor.NewJobResultPage(param.Limit, param.Cursor, param.Order, param.Offset, param.IncludeTotal)
	if err != nil {
		return nil, err
	}
	after, hasCursor, err := executor.JobResultCursorID(page.Cursor)
	if err != nil {
		return nil, err
	}

	// Resolve the public filter into the two valid Restore copy states.
	includePending := len(param.FilterStatus) == 0
	includeCompleted := len(param.FilterStatus) == 0
	for _, status := range param.FilterStatus {
		if status == entity.CopyStatus_COPY_STATUS_PENDING {
			includePending = true
		}
		if status == entity.CopyStatus_COPY_STATUS_COMPLETED {
			includeCompleted = true
		}
	}
	if !includePending && !includeCompleted {
		return &entity.ListRestoreJobMediaResponse{}, nil
	}

	// Aggregate the flat copy table without joining a logical-item table. A Media whose part of every
	// rebuild is held has nothing left to read.
	const pendingCount = "sum(CASE WHEN status = ? AND held = ? THEN 1 ELSE 0 END)"
	groups := func() *gorm.DB {
		query := a.db.WithContext(ctx).Model(&Copy{}).Where("media_id <> 0").Group("media_id")
		if includePending && !includeCompleted {
			query = query.Having(pendingCount+" > 0", entity.CopyStatus_COPY_STATUS_PENDING, false)
		}
		if includeCompleted && !includePending {
			query = query.Having(pendingCount+" = 0", entity.CopyStatus_COPY_STATUS_PENDING, false)
		}
		return query
	}
	reply := &entity.ListRestoreJobMediaResponse{}
	if page.IncludeTotal {
		var total int64
		if err := a.db.WithContext(ctx).Table("(?) AS groups", groups().Select("media_id")).Count(&total).Error; err != nil {
			return nil, fmt.Errorf("count Restore Media failed, %w", err)
		}
		reply.TotalMediaCount = proto.Int64(total)
	}
	query := groups().Select("media_id, count(id) AS total, sum(CASE WHEN rebuild = ? THEN 1 ELSE 0 END) AS rebuild, "+pendingCount+" AS pending",
		true, entity.CopyStatus_COPY_STATUS_PENDING, false)
	if hasCursor {
		query = query.Where("media_id "+page.Comparison()+" ?", after)
	}

	// Hydrate only the selected Media page from the Library fact source.
	var counts []mediaCount
	if err := query.Order("media_id " + page.Direction()).Limit(page.SentinelLimit()).Offset(int(page.Offset)).Scan(&counts).Error; err != nil {
		return nil, fmt.Errorf("query Restore Media failed, %w", err)
	}
	reply.HasMore = len(counts) > page.Limit
	if reply.HasMore {
		counts = counts[:page.Limit]
	}
	mediaIDs := make([]int64, 0, len(counts))
	for _, count := range counts {
		mediaIDs = append(mediaIDs, count.MediaID)
	}
	stored, err := a.exe.Lib().MGetMedia(ctx, mediaIDs...)
	if err != nil {
		return nil, fmt.Errorf("query Library Media failed, %w", err)
	}

	// Translate the aggregate into the bounded RPC response.
	results := make([]*entity.RestoreMedia, 0, len(counts))
	for _, count := range counts {
		media := stored[count.MediaID]
		if media == nil {
			return nil, usertext.With(fmt.Errorf("Restore Media is no longer in Library, media_id=%d; restore its catalog metadata before continuing", count.MediaID), "A Media that this Restore needs is not in the Library. Create the Restore again.")
		}
		status := entity.CopyStatus_COPY_STATUS_PENDING
		if count.Pending == 0 {
			status = entity.CopyStatus_COPY_STATUS_COMPLETED
		}
		results = append(results, &entity.RestoreMedia{
			MediaId: media.ID, Identity: media.Identity, FileCount: count.Total, RebuildFileCount: count.Rebuild, Status: status,
		})
	}
	reply.Media = results
	return reply, nil
}

func (a *jobRestoreRunner) queryFiles(ctx context.Context, param *entity.ListRestoreJobFilesRequest) (*entity.ListRestoreJobFilesResponse, error) {
	// Resolve one bounded page request shared by every Job manifest listing.
	page, err := executor.NewJobResultPage(param.Limit, param.Cursor, param.Order, param.Offset, param.IncludeTotal)
	if err != nil {
		return nil, err
	}
	mediaID, itemID, hasCursor, err := executor.JobResultCursorPair(page.Cursor)
	if err != nil {
		return nil, err
	}

	// Apply the optional Media filter and bounded pagination to the flat table.
	filtered := func() *gorm.DB {
		query := a.db.WithContext(ctx).Model(&Copy{})
		if param.MediaId != nil {
			query = query.Where("media_id = ?", *param.MediaId)
		}
		if len(param.FilterStatus) > 0 {
			query = query.Where("status IN ?", param.FilterStatus)
		}
		return query
	}
	reply := &entity.ListRestoreJobFilesResponse{}
	if page.IncludeTotal {
		var total int64
		if err := filtered().Count(&total).Error; err != nil {
			return nil, fmt.Errorf("count restore files failed, %w", err)
		}
		reply.TotalFileCount = proto.Int64(total)
	}

	// One composite (media_id, id) key spans every Media in a single sequence.
	query := filtered()
	if hasCursor {
		if page.Descending() {
			query = query.Where("(media_id, id) < (?, ?)", mediaID, itemID)
		} else {
			query = query.Where("(media_id, id) > (?, ?)", mediaID, itemID)
		}
	}
	var copies []*Copy
	if err := query.Order("media_id " + page.Direction() + ", id " + page.Direction()).Limit(page.SentinelLimit()).Offset(int(page.Offset)).Find(&copies).Error; err != nil {
		return nil, fmt.Errorf("query restore files failed, %w", err)
	}
	reply.HasMore = len(copies) > page.Limit
	if reply.HasMore {
		copies = copies[:page.Limit]
	}
	ids := make([]int64, 0, len(copies))
	for _, copy := range copies {
		ids = append(ids, copy.ItemID)
	}
	var outputs []File
	if err := a.db.WithContext(ctx).Where("item_id IN ?", ids).Find(&outputs).Error; err != nil {
		return nil, fmt.Errorf("query Restore outcomes failed, %w", err)
	}
	byID := make(map[int64]File, len(outputs))
	for _, output := range outputs {
		byID[output.ItemID] = output
	}

	// Translate storage rows into the public Media view.
	items := make([]*entity.RestoreItem, 0, len(copies))
	for _, copy := range copies {
		output := byID[copy.ItemID]
		candidate := newCopyCandidate(copy, &output)
		items = append(items, &entity.RestoreItem{
			Id: copy.ID, Status: copy.Status, SizeBytes: candidate.Size,
			ResultFileId: output.ResultDetail.GetResultFileId(), Linked: output.ResultLinked, Damaged: output.ResultDamaged,
			ActualSha256: signatureHash(output.ResultDetail.GetActualSignature()), ActualSizeBytes: output.ResultDetail.GetActualSize(),
			ResultMessage: output.ResultDetail.GetMessage(), Source: restoreSourceOf(copy, output.Rebuild), Failed: output.ResultFailed,
			File: &entity.RestoreFile{
				FileId: candidate.FileID, FileVersionId: candidate.FileVersionID, Sha256: signatureHash(candidate.Signature), TargetPath: candidate.TargetPath,
			},
			Candidate: &entity.RestoreCandidate{
				Id: copy.ID, MediaId: copy.MediaID, MediaPath: copy.PlacementPath,
			},
		})
	}
	reply.Items = items
	return reply, nil
}

// restoreSummary are the per-item result counters a progress reply reports. A Restore Media attempt
// counts them before its first checkpoint and every checkpoint advances them, so a progress request
// never aggregates the manifest.
type restoreSummary struct {
	verified, damaged, unlinked, failed, pending int64
}

// add adds one item's contribution n times: a pending item, or a completed item with its optional
// output row.
func (s *restoreSummary) add(pending bool, output *File, n int64) {
	if pending {
		s.pending += n
		return
	}
	if output != nil && output.ResultFailed {
		s.failed += n
		return
	}
	if output != nil && output.ResultDamaged {
		s.damaged += n
	} else {
		s.verified += n
	}
	if output == nil || !output.ResultLinked {
		s.unlinked += n
	}
}

func (s restoreSummary) toEntity() *entity.RestoreSummary {
	return &entity.RestoreSummary{VerifiedFiles: s.verified, DamagedFiles: s.damaged, UnlinkedFiles: s.unlinked, FailedFiles: s.failed, PendingFiles: s.pending}
}

// resultSummary returns the maintained counters. A runner that no attempt has counted yet, such as
// a reopened idle Job, counts its manifest once.
func (a *jobRestoreRunner) resultSummary(ctx context.Context) (*entity.RestoreSummary, error) {
	a.lock.Lock()
	defer a.lock.Unlock()
	if !a.summaryKnown {
		summary, err := a.countSummary(ctx)
		if err != nil {
			return nil, err
		}
		a.summary, a.summaryKnown = summary, true
	}
	return a.summary.toEntity(), nil
}

// recountSummary counts the summary on the work path, before its checkpoints advance it.
func (a *jobRestoreRunner) recountSummary(ctx context.Context) error {
	summary, err := a.countSummary(ctx)
	if err != nil {
		return err
	}
	a.lock.Lock()
	a.summary, a.summaryKnown = summary, true
	a.lock.Unlock()
	return nil
}

// advanceSummary applies one committed checkpoint. Unknown counters stay unknown.
func (a *jobRestoreRunner) advanceSummary(d restoreSummary) {
	a.lock.Lock()
	defer a.lock.Unlock()
	if !a.summaryKnown {
		return
	}
	a.summary.verified += d.verified
	a.summary.damaged += d.damaged
	a.summary.unlinked += d.unlinked
	a.summary.failed += d.failed
	a.summary.pending += d.pending
}

func (a *jobRestoreRunner) countSummary(ctx context.Context) (restoreSummary, error) {
	// Completed items remain authoritative for migrated legacy manifests without modern output provenance.
	items := a.db.Model(&Copy{}).Select("item_id").Where("status = ?", entity.CopyStatus_COPY_STATUS_COMPLETED).Group("item_id")
	var counts struct {
		VerifiedFiles int64
		DamagedFiles  int64
		UnlinkedFiles int64
		FailedFiles   int64
	}
	if err := a.db.WithContext(ctx).Table("(?) AS completed", items).Joins("LEFT JOIN files ON files.item_id = completed.item_id").
		Select("COALESCE(SUM(CASE WHEN COALESCE(result_damaged, ?) = ? AND COALESCE(result_failed, ?) = ? THEN 1 ELSE 0 END), 0) AS verified_files, "+
			"COALESCE(SUM(CASE WHEN result_damaged = ? THEN 1 ELSE 0 END), 0) AS damaged_files, "+
			"COALESCE(SUM(CASE WHEN COALESCE(result_linked, ?) = ? AND COALESCE(result_failed, ?) = ? THEN 1 ELSE 0 END), 0) AS unlinked_files, "+
			"COALESCE(SUM(CASE WHEN result_failed = ? THEN 1 ELSE 0 END), 0) AS failed_files",
			false, false, false, false, true, false, false, false, false, true).
		Scan(&counts).Error; err != nil {
		return restoreSummary{}, fmt.Errorf("query Restore result summary failed, %w", err)
	}

	// Pending candidates share completion state, but count only distinct restore items.
	var pending int64
	if err := a.db.WithContext(ctx).Model(&Copy{}).Where("status = ?", entity.CopyStatus_COPY_STATUS_PENDING).
		Distinct("item_id").Count(&pending).Error; err != nil {
		return restoreSummary{}, fmt.Errorf("query pending Restore summary failed, %w", err)
	}
	return restoreSummary{verified: counts.VerifiedFiles, damaged: counts.DamagedFiles,
		unlinked: counts.UnlinkedFiles, failed: counts.FailedFiles, pending: pending}, nil
}
