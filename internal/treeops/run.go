package treeops

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
)

func (e *Engine) Roots(ctx context.Context) ([]Root, error) {
	// The operation service admits at most 1000 sources, and each source plans at most one root.
	var roots []Root
	err := e.db.WithContext(ctx).Order("id").Find(&roots).Error
	return roots, err
}

// Totals counts planned results; a Purge root plans none, so the caller counts its subtree.
func (e *Engine) Totals(ctx context.Context) (int64, int64, error) {
	var summary struct{ Count, Size int64 }
	err := e.db.WithContext(ctx).Model(&step{}).Select("COUNT(*) AS count, COALESCE(SUM(size), 0) AS size").Scan(&summary).Error
	return summary.Count, summary.Size, err
}

// PurgeBatch bounds the Purge entries one store commit deletes. On a WAL Catalog such a commit
// holds the writer for tens of milliseconds; four times larger batches saved under 3% of a
// million-entry deletion.
const PurgeBatch = 4096

// CopyBatch bounds the Copy entries one store commit creates; each new file is several rows.
const CopyBatch = 1000

func (e *Engine) Run(ctx context.Context, emit func(Result) error) error {
	// Every primitive settles individually and reports its outcome as it settles.
	roots, err := e.Roots(ctx)
	if err != nil {
		return err
	}

	// A Purge root's entries are numbered after the planned ones, in the order they are walked.
	var last int64
	if err := e.db.WithContext(ctx).Model(&step{}).Select("COALESCE(MAX(id), 0)").Scan(&last).Error; err != nil {
		return err
	}
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if root.Purge {
			if err := e.purgeRoot(ctx, root, &last, emit); err != nil {
				return err
			}
			continue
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
			// A root that ran through has reported every entry.
			err := e.runRoot(ctx, &root, settled)
			if err == nil {
				continue
			}
			root.Error = usertext.Describe(err)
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
	// copies share one commit per batch.
	var pending []step
	copyPending := func() error {
		if len(pending) == 0 {
			return nil
		}
		batch := pending
		pending = pending[:0]
		return e.applyCopies(ctx, batch, settled)
	}
	if err := e.each(ctx, root.ID, func(item step) error {
		if item.Kind != Copy {
			if err := copyPending(); err != nil {
				return err
			}
			return e.apply(ctx, item, settled)
		}
		if pending = append(pending, item); len(pending) < CopyBatch {
			return nil
		}
		return copyPending()
	}); err != nil {
		return err
	}
	return copyPending()
}

// applyCopies commits one batch and then records and reports each of its entries. A failed commit
// leaves the whole batch uncreated.
func (e *Engine) applyCopies(ctx context.Context, items []step, settled func(step) error) error {
	primitives := make([]Primitive, 0, len(items))
	for _, item := range items {
		primitives = append(primitives, Primitive{ID: item.ID, Kind: item.Kind, Source: item.Source, Target: item.Target})
	}

	// Once admitted, a batch settles its commit and receipts before stopping.
	ctx = context.WithoutCancel(ctx)
	receipts, applyErr := e.store.Copy(ctx, primitives)
	for index := range items {
		item := &items[index]
		if applyErr != nil {
			item.Outcome = Failed
			item.Error = usertext.Describe(fmt.Errorf("%s %q to %q failed: %w", item.Kind, item.Source.Path, item.Target.Path, applyErr))
			continue
		}
		item.Result, item.Outcome = receipts[index].Node, Succeeded
	}
	if err := e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error { return tx.Save(&items).Error }); err != nil {
		return err
	}
	for _, item := range items {
		if err := settled(item); err != nil {
			return err
		}
	}
	return applyErr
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
		item.Error = usertext.Describe(fmt.Errorf("%s %q to %q failed: %w", item.Kind, item.Source.Path, item.Target.Path, applyErr))
	}
	if err := e.db.WithContext(ctx).Save(&item).Error; err != nil {
		return err
	}
	if err := settled(item); err != nil {
		return err
	}
	return applyErr
}

// purgeRoot deletes a Purge root's subtree as it walks it, descendants first, one store commit per
// batch, so every committed batch leaves a valid tree. Like any deleted entry, a purged entry reports
// itself as its result once its batch settles; after a failed batch the rest of the walk is reported
// as not executed. A walk that cannot read further reports what it walked as not executed and the
// root as failed, so later roots still run; only shutdown stops the request.
func (e *Engine) purgeRoot(ctx context.Context, root Root, last *int64, emit func(Result) error) error {
	var pending []Node
	var failed string
	report := func(node Node, result Result) error {
		*last++
		result.ID, result.Source = *last, node
		return emit(result)
	}
	purge := func() error {
		if len(pending) == 0 {
			return nil
		}

		// Once admitted, a batch settles its commit and receipts before stopping.
		result := Result{Outcome: Succeeded}
		if err := e.store.Purge(context.WithoutCancel(ctx), pending); err != nil {
			failed = usertext.Describe(fmt.Errorf("%s %q and %d more entries failed: %w", Delete, pending[0].Path, len(pending)-1, err))
			result = Result{Outcome: Failed, Error: failed}
		}
		for _, node := range pending {
			if result.Outcome == Succeeded {
				result.Target, result.FileID = node, node.FileID
			}
			if err := report(node, result); err != nil {
				return err
			}
		}
		pending = pending[:0]
		return nil
	}
	walkErr := e.purgeTree(ctx, root.Source, 0, func(node Node) error {
		if failed != "" {
			return report(node, Result{Outcome: Unprocessed, Error: "not executed: " + failed})
		}
		if pending = append(pending, node); len(pending) < PurgeBatch {
			return nil
		}
		return purge()
	})
	if walkErr == nil {
		return purge()
	}
	if ctx.Err() != nil {
		return walkErr
	}
	// The root is visited last, so a walk that failed has not reported it yet.
	for _, node := range pending {
		if err := report(node, Result{Outcome: Unprocessed, Error: usertext.Describe(fmt.Errorf("not executed: %w", walkErr))}); err != nil {
			return err
		}
	}
	pending = pending[:0]
	return report(root.Source, Result{Outcome: Failed, Error: usertext.Describe(walkErr)})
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
