package scan

import (
	"bytes"
	"context"
	"slices"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// compareColumns are the manifest facts the comparison of one scope reads, so the columns it does not
// need stay undecoded: the observation and the prior record of an original or of an indexed
// companion's archived content.
var compareColumns = []string{"id", "matched_change", "matched_finding", "observed_signature", "observed_size", "observed_detail", "matched_detail"}

// compareLocation is the Job's step after the read of one Location. It relates the complete
// observation to what the Job knew, in bounded manifest pages, and writes only the columns it
// decides, because Preview may still be writing the same rows. A Location entry of a known original
// reports by the content its read returned, not by what its observation step expected before the
// read. Only a known original has something to relate, and KNOWN_ONLY read no content: its
// observation step already related every reused hash to the original by the same rule.
func (r *runner) compareLocation(ctx context.Context, config *Config, scope *Scope) error {
	if config.Spec.SignaturePolicy == entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY {
		return nil
	}
	return r.comparePages(ctx, scope, "matched_file_id != 0", compareOriginal)
}

// compareIndexed is the Job's step after the read of an Archive companion's originals: each
// decides whether its read still returned the archived content.
func (r *runner) compareIndexed(ctx context.Context, _ *Config, scope *Scope) error {
	return r.comparePages(ctx, scope, "", compareCompanion)
}

// comparePages decides every non-removed entry of the scope that matches where, an empty condition
// matching all, in bounded manifest pages. Each page's decisions are applied as one update per
// decided value, in one transaction.
func (r *runner) comparePages(ctx context.Context, scope *Scope, where string, decide func(*Entry)) (returnErr error) {
	started := time.Now()
	var compared int64
	defer func() {
		r.logResult("Scan comparison finished", started, returnErr, logrus.Fields{"location_id": scope.LocationID, "entries": compared})
	}()
	var after int64
	for {
		// The unary plus keeps SQLite from paging through the (location_id, path) index, which
		// would read and sort the whole scope again for every page; the ID range reads one page.
		query := r.db.WithContext(ctx).Where("+location_id = ? AND id > ? AND matched_change != ?", scope.LocationID, after, entity.ScanChange_SCAN_CHANGE_REMOVED)
		if where != "" {
			query = query.Where(where)
		}
		var rows []*Entry
		if err := query.Select(compareColumns).Order("id").Limit(batchSize).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		after = rows[len(rows)-1].ID
		var results resultCounts
		var decided pageDecisions
		for _, row := range rows {
			change, finding, signature := row.MatchedChange, row.MatchedFinding, row.ObservedSignature
			results.add(row, -1)
			decide(row)
			results.add(row, 1)
			decided.record(row, change, finding, signature)
		}
		if err := decided.apply(r.db.WithContext(ctx)); err != nil {
			return err
		}
		r.advanceResults(results)
		compared += int64(len(rows))
	}
}

// pageDecisions collects one page's changed columns: rows grouped by their new change or finding,
// and the rare rows that keep a prior signature.
type pageDecisions struct {
	changes    map[entity.ScanChange][]int64
	findings   map[entity.ScanFinding][]int64
	signatures []*Entry
}

func (d *pageDecisions) record(row *Entry, change entity.ScanChange, finding entity.ScanFinding, signature []byte) {
	if row.MatchedChange != change {
		if d.changes == nil {
			d.changes = make(map[entity.ScanChange][]int64)
		}
		d.changes[row.MatchedChange] = append(d.changes[row.MatchedChange], row.ID)
	}
	if row.MatchedFinding != finding {
		if d.findings == nil {
			d.findings = make(map[entity.ScanFinding][]int64)
		}
		d.findings[row.MatchedFinding] = append(d.findings[row.MatchedFinding], row.ID)
	}
	if !bytes.Equal(row.ObservedSignature, signature) {
		d.signatures = append(d.signatures, row)
	}
}

func (d *pageDecisions) apply(db *gorm.DB) error {
	if len(d.changes) == 0 && len(d.findings) == 0 && len(d.signatures) == 0 {
		return nil
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for change, ids := range d.changes {
			if err := tx.Model(&Entry{}).Where("id IN ?", ids).Update("matched_change", change).Error; err != nil {
				return err
			}
		}
		for finding, ids := range d.findings {
			if err := tx.Model(&Entry{}).Where("id IN ?", ids).Update("matched_finding", finding).Error; err != nil {
				return err
			}
		}
		for _, row := range d.signatures {
			if err := tx.Model(&Entry{}).Where("id = ?", row.ID).Update("observed_signature", row.ObservedSignature).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// compareCompanion relates one entry of an Archive companion to the archived content it lists.
func compareCompanion(row *Entry) {
	row.MatchedChange = entity.ScanChange_SCAN_CHANGE_UNCHANGED
	hash := signatureHash(row.ObservedSignature)
	if readFailed(row) || row.MatchedDetail.GetPrior() != nil && len(hash) == 32 &&
		!bytes.Equal(signatureHash(row.MatchedDetail.Prior.Signature), hash) {
		row.MatchedChange = entity.ScanChange_SCAN_CHANGE_CHANGED
	}
}

// compareOriginal relates one observed entry of a Location to what the Job knew. A known original
// reports by the content this attempt read or reused for it; one without known content keeps the
// change its observation decided.
func compareOriginal(row *Entry) {
	if row.MatchedDetail.GetPrior() != nil && len(signatureHash(row.ObservedSignature)) == 32 && !readFailed(row) {
		row.MatchedChange = originalChange(row)
	}
}

// originalChange relates an original's known content to its prior observation: it is unchanged only
// when its signature, mode and mtime all equal the original's, so an original whose content the
// Library never recorded changes once its content is known.
func originalChange(row *Entry) entity.ScanChange {
	before := row.MatchedDetail.GetPrior()
	if len(row.ObservedSignature) > 0 && bytes.Equal(before.GetSignature(), row.ObservedSignature) &&
		before.GetMode() == row.ObservedDetail.GetMode() && before.GetMtimeNs() == row.ObservedDetail.GetMtimeNs() {
		return entity.ScanChange_SCAN_CHANGE_UNCHANGED
	}
	return entity.ScanChange_SCAN_CHANGE_CHANGED
}

// readFailed reports a file whose own enumeration or read failed, which publication skips.
func readFailed(row *Entry) bool {
	return slices.Contains(unpublishedFindings, row.MatchedFinding)
}
