package library

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

const (
	// tapeRewriteLimitPercent is the share of rewritten data sets above which HP recommends to act (LTO
	// Ultrium Technical Reference, volume 2, RWW retry counts).
	tapeRewriteLimitPercent = 5
	// minJudgedTapeBytes is the least data a write needs for a verdict: in a shorter one a single bad spot
	// exceeds the limit.
	minJudgedTapeBytes = 10_000_000_000

	defaultTapeWritePage = 50
	maxTapeWritePage     = 200
)

// TapeWriteVerdict is what one write says by itself.
type TapeWriteVerdict struct {
	// RewrittenPercent is the share of the data sets the drive wrote again; nil when unknown.
	RewrittenPercent *float64
	// ExtraCapacityPercent is the capacity taken beyond the data, as a share of the data; nil when unknown. A
	// drive may report the last data late, so less capacity than data counts as none.
	ExtraCapacityPercent *float64
	Quality              entity.TapeWriteQuality
}

// JudgeTapeWrite rates one write by the data sets the drive could not write, which none may be, and by those it
// rewrote or, when it does not report them, by the capacity the write took beyond its data.
func JudgeTapeWrite(write *entity.TapeWrite) TapeWriteVerdict {
	verdict := TapeWriteVerdict{Quality: entity.TapeWriteQuality_TAPE_WRITE_QUALITY_UNKNOWN}
	if written := write.GetWrittenDataSets(); written != 0 && write.RewrittenDataSets != nil {
		share := float64(write.GetRewrittenDataSets()) / float64(written) * 100
		verdict.RewrittenPercent = &share
	}
	if data := write.GetDataBytes(); data != 0 && write.UsedBytes != nil {
		share := max(0, float64(write.GetUsedBytes())-float64(data)) / float64(data) * 100
		verdict.ExtraCapacityPercent = &share
	}

	share := cmp.Or(verdict.RewrittenPercent, verdict.ExtraCapacityPercent)
	switch {
	case write.GetFailedDataSets() != 0:
		verdict.Quality = entity.TapeWriteQuality_TAPE_WRITE_QUALITY_ABOVE_LIMIT
	case share == nil || write.GetDataBytes() < minJudgedTapeBytes:
	case *share > tapeRewriteLimitPercent:
		verdict.Quality = entity.TapeWriteQuality_TAPE_WRITE_QUALITY_ABOVE_LIMIT
	default:
		verdict.Quality = entity.TapeWriteQuality_TAPE_WRITE_QUALITY_GOOD
	}
	return verdict
}

// AddTapeWrite keeps what the drive reported at the end of a write to a registered Tape.
func (l *Library) AddTapeWrite(ctx context.Context, mediaID int64, write *entity.TapeWrite) error {
	return resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		media := new(Media)
		if err := lockRow(tx).First(media, mediaID).Error; err != nil {
			return fmt.Errorf("read Media for its write record failed, media_id=%d, %w", mediaID, err)
		}
		if media.Profile.GetTape() == nil {
			return fmt.Errorf("a write record needs a Tape, media_id=%d kind=%s", mediaID, media.Kind)
		}
		media.Profile.TapeWrites = append(media.Profile.TapeWrites, write)
		if err := tx.Model(&Media{ID: mediaID}).Update("profile", media.Profile).Error; err != nil {
			return fmt.Errorf("store Tape write record failed, media_id=%d, %w", mediaID, err)
		}
		return nil
	})
}

// ListTapeWrites returns one page of the write records of a Tape, newest first, and whether more follow.
func (l *Library) ListTapeWrites(ctx context.Context, mediaID, limit, offset int64) ([]*entity.TapeWrite, bool, error) {
	if limit == 0 {
		limit = defaultTapeWritePage
	}
	if limit < 0 || limit > maxTapeWritePage || offset < 0 {
		return nil, false, fmt.Errorf("%w, Tape write limit=%d offset=%d", ErrInvalidPage, limit, offset)
	}
	media, err := l.GetMedia(ctx, mediaID)
	if err != nil {
		return nil, false, err
	}

	writes := media.Profile.GetTapeWrites()
	slices.Reverse(writes)
	start := min(offset, int64(len(writes)))
	end := min(start+limit, int64(len(writes)))
	return writes[start:end], end < int64(len(writes)), nil
}
