package readplan

import (
	"context"
	"errors"
	"fmt"
	"iter"

	"github.com/samuelncui/yatm/internal/resource"
)

// Keyed is one selected member and the order key of its first block on the Media.
type Keyed struct {
	ID  int64
	Key []byte
}

type keyedRow struct {
	Seq    int64 `gorm:"primaryKey;autoIncrement:false"`
	CopyID int64 `gorm:"not null"`
	Key    []byte
}

func (keyedRow) TableName() string { return "read_keys" }

// Sort orders one complete selection by key, keeping the input order among equal keys, in a
// disposable index under root. Its Sequence keeps LOGICAL for reason and is never planned.
func Sort(ctx context.Context, root, reason string, input iter.Seq2[Keyed, error]) (_ *Sequence, rerr error) {
	stage, err := resource.OpenTemporaryDB(root, "read-order-")
	if err != nil {
		return nil, err
	}
	s := &Sequence{stage: stage, reason: reason}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, s.Close())
		}
	}()
	for _, statement := range []string{"PRAGMA synchronous = OFF", "PRAGMA journal_mode = MEMORY"} {
		if err := stage.DB.WithContext(ctx).Exec(statement).Error; err != nil {
			return nil, err
		}
	}
	if err := stage.DB.WithContext(ctx).AutoMigrate(&row{}, &keyedRow{}); err != nil {
		return nil, fmt.Errorf("create read execution index failed, %w", err)
	}

	// Keys arrive in bounded batches; one statement then ranks them in key order.
	rows := make([]keyedRow, 0, insertBatch)
	flush := func() error {
		if len(rows) == 0 {
			return nil
		}
		if err := stage.DB.WithContext(ctx).CreateInBatches(rows, 100).Error; err != nil {
			return fmt.Errorf("store read order keys failed, %w", err)
		}
		rows = rows[:0]
		return nil
	}
	count := int64(0)
	for value, err := range input {
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if value.ID <= 0 {
			return nil, errors.New("read sequence has an invalid identity")
		}
		count++
		rows = append(rows, keyedRow{Seq: count, CopyID: value.ID, Key: append([]byte{}, value.Key...)})
		if len(rows) == insertBatch {
			if err := flush(); err != nil {
				return nil, err
			}
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if err := stage.DB.WithContext(ctx).Exec(`INSERT INTO read_order (rank, copy_id, planned)
 SELECT ROW_NUMBER() OVER (ORDER BY key, seq), copy_id, 0 FROM read_keys`).Error; err != nil {
		return nil, fmt.Errorf("rank read order keys failed, %w", err)
	}
	return s, nil
}
