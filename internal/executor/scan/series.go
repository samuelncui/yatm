package scan

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
)

// errOtherFacts marks a Media header or parity shard that reads well but states other facts than the
// Library records.
var errOtherFacts = errors.New("it differs from the Library's record")

// seriesCheck checks what a recorded Media series member holds besides its files: its Media header and the
// parity shards the Library records on it. It records findings and repairs nothing.
type seriesCheck struct {
	runner  *runner
	config  *Config
	session mediapkg.ReadSession
	media   *library.Media
	series  *library.MediaSeries
	// shards are the Media's parity shards in Media order. findings holds one entry for each the read
	// finished, so it is a prefix of shards.
	shards   []*library.ParityShard
	findings []entity.ScanFinding
	// result is what config.Media reports of the check so far.
	result *entity.ScanSeriesResult
}

// openSeries reads the Media header, the first object of a Media series member, before the Media is
// listed. It returns the check of a recorded member and nil for any other Media. A Media that holds its own
// Media header without being recorded as a member is reported: its listing has only the files of its data
// area, and recovering the series from it is not a Scan's work. An error ends the read.
func (r *runner) openSeries(ctx context.Context, config *Config, session mediapkg.ReadSession) (*seriesCheck, error) {
	media := config.Media
	if media.GetProfile().GetSeries() == nil {
		// Whatever else lies in the header's place, unreadable bytes included, is the listing's to report.
		header, err := mediapkg.ReadSeriesHeader(ctx, session)
		if err != nil || header.GetMediaKind() != media.GetProfile().MediaKind() || header.GetMediaIdentity() != media.GetIdentity() {
			return nil, nil
		}
		r.logger.WithFields(logrus.Fields{"job_id": r.job.ID, "series_id": header.Series.GetId(), "series": header.Series.GetName(),
			"series_number": header.SeriesNumber}).Warn("The Media carries series data that the Library does not record; the Scan covers only its files")
		return nil, r.saveSeriesResult(ctx, config, &entity.ScanSeriesResult{Unrecorded: true})
	}

	// Take the recorded facts, with the parity shards in the order the member holds them.
	check := &seriesCheck{runner: r, config: config, session: session}
	var err error
	if check.media, err = r.exe.Lib().GetMedia(ctx, media.MediaId); err != nil {
		return nil, err
	}
	if check.series, err = r.exe.Lib().GetSeries(ctx, *check.media.SeriesID); err != nil {
		return nil, err
	}
	if check.shards, err = r.exe.Lib().ListParityShards(ctx, library.ParityShardFilter{MediaID: check.media.ID}); err != nil {
		return nil, err
	}
	slices.SortStableFunc(check.shards, func(a, b *library.ParityShard) int {
		return cmp.Compare(a.Place.GetTapeFile(), b.Place.GetTapeFile())
	})
	check.result = &entity.ScanSeriesResult{
		MediaHeader: entity.ScanFinding_SCAN_FINDING_NOT_CHECKED, UnreadParityShardCount: int64(len(check.shards)),
	}
	if err := r.saveSeriesResult(ctx, config, check.result); err != nil {
		return nil, err
	}
	return check, check.checkHeader(ctx)
}

// saveSeriesResult records what the check of a Media series member found so far in the identified Media,
// which progress reports.
func (r *runner) saveSeriesResult(ctx context.Context, config *Config, result *entity.ScanSeriesResult) error {
	media := proto.Clone(config.Media).(*entity.ScanMedia)
	media.Series = proto.Clone(result).(*entity.ScanSeriesResult)
	if err := r.db.WithContext(context.WithoutCancel(ctx)).Model(config).Update("media", media).Error; err != nil {
		return err
	}
	config.Media = media
	return nil
}

// seriesFinding classifies the outcome of checking a Media header or a parity shard. A lost device, an
// unavailable Session and a cancellation say nothing about the object: they are returned to end the read.
func seriesFinding(ctx context.Context, err error) (entity.ScanFinding, error) {
	switch {
	case err == nil:
		return entity.ScanFinding_SCAN_FINDING_MATCH, nil
	case ctx.Err() != nil || errors.Is(err, context.Canceled) || deviceGone(err) != nil:
		return entity.ScanFinding_SCAN_FINDING_NOT_CHECKED, err
	case errors.Is(err, fs.ErrNotExist):
		return entity.ScanFinding_SCAN_FINDING_MISSING, nil
	case errors.Is(err, errOtherFacts) || mediapkg.IsDecodeFailure(err):
		return entity.ScanFinding_SCAN_FINDING_MISMATCH, nil
	}
	return entity.ScanFinding_SCAN_FINDING_UNREADABLE, nil
}

// checkHeader compares the Media header with the Library's facts.
func (c *seriesCheck) checkHeader(ctx context.Context) error {
	header, err := mediapkg.ReadSeriesHeader(ctx, c.session)
	switch {
	case err != nil:
	case header == nil:
		err = fmt.Errorf("the Media has no Media header, %w", fs.ErrNotExist)
	default:
		err = c.compareHeader(header)
	}
	finding, stop := seriesFinding(ctx, err)
	if stop != nil {
		return stop
	}
	c.runner.logResult("Scan checked the Media header", time.Time{}, err, logrus.Fields{"series_id": c.series.ID, "series_number": *c.media.SeriesNumber})
	c.result.MediaHeader = finding
	if err != nil {
		c.result.MediaHeaderDetail = usertext.Describe(err)
	}
	return c.runner.saveSeriesResult(ctx, c.config, c.result)
}

func (c *seriesCheck) compareHeader(header *entity.SeriesMediaHeader) error {
	found, recorded := header.Series, c.series.ToEntity()
	return compareFacts([]seriesFact{
		{"series ID", found.GetId(), recorded.Id}, {"series number", header.SeriesNumber, *c.media.SeriesNumber},
		{"k", found.GetK(), recorded.K}, {"m", found.GetM(), recorded.M},
		{"shard size", found.GetShardSizeBytes(), recorded.ShardSizeBytes}, {"code", found.GetCode(), recorded.Code},
		{"Media kind", header.MediaKind, c.media.Kind}, {"Media identity", header.MediaIdentity, c.media.Identity},
	})
}

// compareShard compares a shard header with the parity shard the Library records.
func (c *seriesCheck) compareShard(header *entity.ParityShardHeader, shard *library.ParityShard) error {
	recorded := shard.DataShards.GetDataShards()
	facts := []seriesFact{
		{"series ID", header.Series.GetId(), shard.SeriesID}, {"group", header.Group, shard.GroupNumber}, {"index", int(header.Index), shard.ShardIndex},
		{"payload length", header.PayloadBytes, shard.PayloadBytes}, {"payload SHA-256", header.PayloadSha256, hex.EncodeToString(shard.SHA256)},
		{"number of data shards", len(header.DataShards), len(recorded)},
	}
	for i := range min(len(header.DataShards), len(recorded)) {
		found, want := header.DataShards[i], recorded[i]
		facts = append(facts,
			seriesFact{"data shard's series number", found.SeriesNumber, want.SeriesNumber}, seriesFact{"data shard's index", found.Index, want.Index},
			seriesFact{"data shard's valid length", found.ValidLengthBytes, want.ValidLengthBytes}, seriesFact{"data shard's coefficient", found.Coefficient, want.Coefficient})
	}
	return compareFacts(facts)
}

// seriesFact is one fact as the Media states it and as the Library records it, of one type.
type seriesFact struct {
	name            string
	found, recorded any
}

func compareFacts(facts []seriesFact) error {
	for _, fact := range facts {
		if fact.found != fact.recorded {
			return fmt.Errorf("the %s is %v, not %v, %w", fact.name, fact.found, fact.recorded, errOtherFacts)
		}
	}
	return nil
}

// readParityArea checks each recorded parity shard with one read in Media order, before the files are
// listed, because the parity area lies before the data area. One shard's failure is its own finding; what
// ends the read leaves the shards it did not finish without one. A nil check has nothing to read.
func (c *seriesCheck) readParityArea(ctx context.Context) (returnErr error) {
	if c == nil || len(c.shards) == 0 {
		return nil
	}
	started, read := time.Now(), int64(0)
	defer func() {
		c.runner.logResult("Scan parity area finished", started, returnErr, logrus.Fields{"parity_shards": len(c.findings), "bytes": read})
	}()
	var failures mediapkg.ReadFailures
	for _, shard := range c.shards {
		begun, bytes := time.Now(), int64(0)
		header, err := mediapkg.CheckParityShard(ctx, c.session, shard.Place, func(n int64) { bytes += n })
		read += bytes
		if err == nil {
			err = c.compareShard(header, shard)
		}
		finding, stop := seriesFinding(ctx, err)
		if stop != nil {
			return stop
		}
		c.runner.logResult("Scan checked a parity shard", begun, err, logrus.Fields{"group": shard.GroupNumber, "index": shard.ShardIndex, "bytes": bytes})
		if err := c.record(ctx, shard, finding, err); err != nil {
			return err
		}
		if err := failures.Next(err); err != nil {
			return err
		}
	}
	return nil
}

// record adds the finding of the next parity shard to the result.
func (c *seriesCheck) record(ctx context.Context, shard *library.ParityShard, finding entity.ScanFinding, cause error) error {
	c.findings = append(c.findings, finding)
	c.result.UnreadParityShardCount--
	switch finding {
	case entity.ScanFinding_SCAN_FINDING_MATCH:
		c.result.HealthyParityShardCount++
	case entity.ScanFinding_SCAN_FINDING_MISMATCH:
		c.result.DamagedParityShardCount++
	case entity.ScanFinding_SCAN_FINDING_MISSING:
		c.result.MissingParityShardCount++
	case entity.ScanFinding_SCAN_FINDING_UNREADABLE:
		c.result.UnreadableParityShardCount++
	}
	if cause != nil {
		c.result.UnhealthyParityShards = append(c.result.UnhealthyParityShards, &entity.ScanParityShard{
			Group: shard.GroupNumber, Index: uint32(shard.ShardIndex), Finding: finding, Detail: usertext.Describe(cause),
		})
	}
	return c.runner.saveSeriesResult(ctx, c.config, c.result)
}

// parityShardHealth is the health a finding records on a parity shard.
var parityShardHealth = map[entity.ScanFinding]entity.PositionHealth{
	entity.ScanFinding_SCAN_FINDING_MATCH:      entity.PositionHealth_POSITION_HEALTH_HEALTHY,
	entity.ScanFinding_SCAN_FINDING_MISMATCH:   entity.PositionHealth_POSITION_HEALTH_DAMAGED,
	entity.ScanFinding_SCAN_FINDING_MISSING:    entity.PositionHealth_POSITION_HEALTH_MISSING,
	entity.ScanFinding_SCAN_FINDING_UNREADABLE: entity.PositionHealth_POSITION_HEALTH_UNREADABLE,
}

// apply records the health of each parity shard the read finished, once the Session confirmed the Media,
// and then that a member that was lost when the read began is found, if its Media header is the recorded
// one. A nil check has nothing to record.
func (c *seriesCheck) apply(ctx context.Context) error {
	if c == nil {
		return nil
	}

	// Record what the read found of each parity shard.
	checked := time.Now().UnixNano()
	for i, finding := range c.findings {
		if err := c.runner.exe.Lib().SetParityShardHealth(ctx, c.shards[i].ID, parityShardHealth[finding], checked, c.runner.job.ID); err != nil {
			return err
		}
	}

	// The user may have deleted the member while it was read.
	if err := c.runner.exe.Lib().KeepMediaLost(ctx, c.media); err != nil {
		return err
	}

	// The mark goes last, so an interrupted apply leaves it for the next Scan.
	if !c.media.Profile.GetSeries().GetLost() || c.result.MediaHeader != entity.ScanFinding_SCAN_FINDING_MATCH {
		return nil
	}
	if err := c.runner.exe.Lib().MarkMediaFound(ctx, c.media.ID); err != nil {
		return err
	}
	c.runner.logInfo("The Media was marked lost and is found", logrus.Fields{"media_id": c.media.ID})
	return nil
}
