package treeops

import (
	"context"
	"fmt"

	"gorm.io/gorm"
)

func (e *Engine) Roots(ctx context.Context) ([]Root, error) {
	// The operation service admits at most 1000 sources, and each source plans at most one root.
	var roots []Root
	err := e.db.WithContext(ctx).Order("id").Find(&roots).Error
	return roots, err
}

// Totals counts planned results.
func (e *Engine) Totals(ctx context.Context) (int64, int64, error) {
	var summary struct{ Count, Size int64 }
	err := e.db.WithContext(ctx).Model(&step{}).Select("COUNT(*) AS count, COALESCE(SUM(size), 0) AS size").Scan(&summary).Error
	return summary.Count, summary.Size, err
}

// PurgeBatch bounds the Purge entries one store commit deletes. On a WAL Catalog such a commit
// holds the writer for tens of milliseconds; four times larger batches saved under 3% of a
// million-entry deletion.
const PurgeBatch = 4096

func (e *Engine) Run(ctx context.Context, emit func(Result) error) error {
	// Every primitive settles individually and reports its outcome as it settles.
	roots, err := e.Roots(ctx)
	if err != nil {
		return err
	}
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		var emittedThrough int64
		if root.Error == "" {
			settled := func(item step) error {
				if err := emit(stepResult(item, "")); err != nil {
					return err
				}
				emittedThrough = item.ID
				return nil
			}
			if err := e.runRoot(ctx, &root, settled); err != nil {
				root.Error = err.Error()
			}
		}

		// Entries left after a failure or cancellation are reported as not processed.
		if err := e.each(ctx, root.ID, func(item step) error {
			if item.ID <= emittedThrough {
				return nil
			}
			return emit(stepResult(item, root.Error))
		}); err != nil {
			return err
		}
	}
	return nil
}

func stepResult(item step, rootError string) Result {
	outcome := item.Outcome
	if outcome == "" {
		outcome = Unprocessed
	}
	errText := item.Error
	if outcome == Unprocessed && rootError != "" {
		errText = "not executed: " + rootError
	}
	var fileID int64
	if outcome == Succeeded {
		fileID = item.Result.FileID
	}
	target := item.Target
	if item.Result.Ref != "" {
		target = item.Result
	}
	return Result{ID: item.ID, Source: item.Source, Target: target, FileID: fileID, Outcome: outcome, Error: errText}
}

func (e *Engine) runRoot(ctx context.Context, root *Root, settled func(step) error) error {
	// Ordered primitives preserve their actual per-entry result before proceeding; consecutive
	// Purge entries settle together.
	var purge []step
	if err := e.each(ctx, root.ID, func(item step) error {
		if item.Kind == Delete && item.Source.Deletion == Purge {
			if purge = append(purge, item); len(purge) < PurgeBatch {
				return nil
			}
			return e.purge(ctx, &purge, settled)
		}
		if err := e.purge(ctx, &purge, settled); err != nil {
			return err
		}
		return e.apply(ctx, item, settled)
	}); err != nil {
		return err
	}
	return e.purge(ctx, &purge, settled)
}

func (e *Engine) apply(ctx context.Context, item step, settled func(step) error) error {
	receipt := Receipt{Node: item.Target}
	if receipt.Node.FileID == 0 {
		receipt.Node.FileID = item.Source.FileID
	}

	// Once admitted, a primitive settles its change and receipt before stopping.
	ctx = context.WithoutCancel(ctx)
	var applyErr error
	if item.Kind != "" {
		receipt, applyErr = e.store.ApplyPrimitive(ctx, Primitive{ID: item.ID, Kind: item.Kind, Source: item.Source, Target: item.Target})
	}
	item.Result, item.Outcome = receipt.Node, Succeeded
	if applyErr != nil {
		item.Outcome = Failed
		if receipt.PublicationPending {
			item.Outcome = PublicationPending
		}
		item.Error = fmt.Sprintf("%s %q to %q failed: %v", item.Kind, item.Source.Path, item.Target.Path, applyErr)
	}
	if err := e.db.WithContext(ctx).Save(&item).Error; err != nil {
		return err
	}
	if err := settled(item); err != nil {
		return err
	}
	return applyErr
}

// purge deletes the pending Purge entries in one store commit and records their outcome together.
// Like any deleted entry, a purged entry reports itself as its result.
func (e *Engine) purge(ctx context.Context, pending *[]step, settled func(step) error) error {
	items := *pending
	if len(items) == 0 {
		return nil
	}
	*pending = nil
	nodes := make([]Node, 0, len(items))
	for _, item := range items {
		nodes = append(nodes, item.Source)
	}

	// Once admitted, a batch settles its commit and receipts before stopping.
	ctx = context.WithoutCancel(ctx)
	outcome := map[string]any{"outcome": Succeeded, "result": gorm.Expr("source")}
	purgeErr := e.store.Purge(ctx, nodes)
	if purgeErr != nil {
		purgeErr = fmt.Errorf("%s %q and %d more entries failed: %w", Delete, items[0].Source.Path, len(items)-1, purgeErr)
		outcome = map[string]any{"outcome": Failed, "error": purgeErr.Error()}
	}
	first, last := items[0], items[len(items)-1]
	if err := e.db.WithContext(ctx).Model(&step{}).Where("root_id = ? AND id BETWEEN ? AND ?", first.RootID, first.ID, last.ID).
		Updates(outcome).Error; err != nil {
		return err
	}
	for _, item := range items {
		item.Outcome, item.Result = Succeeded, item.Source
		if purgeErr != nil {
			item.Outcome, item.Result, item.Error = Failed, Node{}, purgeErr.Error()
		}
		if err := settled(item); err != nil {
			return err
		}
	}
	return purgeErr
}

func (e *Engine) each(ctx context.Context, rootID int64, use func(step) error) error {
	var after int64
	for {
		var rows []step
		if err := e.db.WithContext(ctx).Where("root_id = ? AND id > ?", rootID, after).Order("id").Limit(PageSize).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, item := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := use(item); err != nil {
				return err
			}
			after = item.ID
		}
	}
}
