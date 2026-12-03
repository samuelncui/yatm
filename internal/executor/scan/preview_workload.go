package scan

import (
	"bytes"
	"context"

	"github.com/samuelncui/yatm/entity"
)

func (r *runner) previewWorkload(ctx context.Context, config *Config, scope *Scope) (int64, error) {
	// Stream content groups, including prior results, without retaining a file-sized set or issuing row lookups.
	columns := []string{"id", "location_id", "observed_detail", "observed_signature", "observed_size", "matched_change"}
	query := r.db.WithContext(ctx).Model(&Entry{}).Select(columns).
		Where(r.scopeQuery(ctx, scope)).
		Order("observed_signature, id")
	rows, err := query.Rows()
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	// Only one content group's classification is retained; the store answers once per group.
	var signature []byte
	var total int64
	var candidate bool
	finish := func() error {
		if !candidate {
			return nil
		}
		// Content this attempt already generated or failed is shared, never decoded again.
		if r.previewSettled(signature) {
			return nil
		}
		if config.Spec.PreviewPolicy == entity.PreviewPolicy_PREVIEW_POLICY_REGENERATE_ALL {
			total++
			return nil
		}
		exists, err := r.exe.Previews().Exists(signature)
		if err != nil {
			return err
		}
		if !exists {
			total++
		}
		return nil
	}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var row Entry
		if err := r.db.ScanRows(rows, &row); err != nil {
			return 0, err
		}
		if len(signatureHash(row.ObservedSignature)) != 32 {
			continue
		}
		if !bytes.Equal(signature, row.ObservedSignature) {
			if err := finish(); err != nil {
				return 0, err
			}
			signature = append(signature[:0], row.ObservedSignature...)
			candidate = false
		}
		if !candidate && row.MatchedChange != entity.ScanChange_SCAN_CHANGE_REMOVED && r.previewEligible(config, &row) {
			candidate = true
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := finish(); err != nil {
		return 0, err
	}
	return total, nil
}

// previewEligible reports whether one observed entry has usable, supported content for a Preview.
// Preview overlaps the read and follows the content it read, whatever the comparison later decides
// about it. An entry without a content identity has nothing to ask the store about.
func (r *runner) previewEligible(config *Config, row *Entry) bool {
	return len(signatureHash(row.ObservedSignature)) == 32 && r.exe.Previews().Supports(row.ObservedDetail.GetSourcePath(), config.PreviewJobSettings)
}
