package archive

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
)

// capacityTolerance is the part of the capacity a series' shard size assumes by which a member may
// differ without a warning: cartridges of one generation differ by a few percent.
const capacityTolerance = 20

// memberWrite is what one Media operation does for a Media series besides copying files: it holds the
// series, writes the parity area of a new member and keeps the local data shards equal to the Media.
// Its zero value is a write outside a series.
type memberWrite struct {
	runner *jobArchiveRunner
	hold   *executor.SeriesHold
	// fresh marks a write that starts a member, and closing a closing Media, which has no data area, so
	// area stays nil.
	fresh, closing bool
	number         int64
	// parity are the open local parity shards a new member carries, until it is registered.
	parity  []*executor.LocalParityShard
	writing bool // reports the phase that writes them
	area    *executor.DataArea
	// media is the recorded member, nil until a new one is registered.
	media *library.Media
}

// active reports a write to a Media series member.
func (m *memberWrite) active() bool { return m != nil && m.hold != nil }

// start prepares the next member of the target's series before any device is held: it seals the member
// before it and waits for the parity group that this completes, whose first parity shard the new member
// carries. Whatever can refuse the write without that refuses it first.
func (m *memberWrite) start(ctx context.Context, target *entity.ArchiveMediaTarget) (*mediapkg.SeriesWrite, error) {
	if err := m.open(ctx, *target.SeriesId, target, target.Profile); err != nil {
		return nil, err
	}
	number, shards, err := m.hold.NextMember(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.wait(ctx, executor.MediaOperationWaitingForParity, entity.JobPhase_JOB_PHASE_WAITING_FOR_PARITY, shards); err != nil {
		return nil, err
	}

	// The computation just freed the data shards of its group, so the space is checked after it.
	if m.area, err = m.hold.OpenDataArea(ctx, 0); err != nil {
		return nil, err
	}
	series, err := m.newMember(ctx, int64(number), shards)
	if err != nil {
		return nil, err
	}
	series.Write, series.DataBytes = 1, m.hold.DataAreaBytes()
	series.Accepted, series.AcceptedTurn = m.area.Append, m.area.Turn()
	return series, nil
}

// resume continues a registered member, which only the last member of its series allows, and only until
// it is sealed or lost.
func (m *memberWrite) resume(ctx context.Context, target *entity.ArchiveMediaTarget, media *mediapkg.Descriptor) (*mediapkg.SeriesWrite, error) {
	facts := media.Profile.GetSeries()
	switch {
	case facts.Closing:
		return nil, usertext.With(fmt.Errorf("Media %q is a closing Media of its series and holds only parity shards", media.Name), "This Media holds only parity data of its series. Write the files to another Media.")
	case facts.Lost:
		return nil, usertext.With(fmt.Errorf("Media %q is marked lost and takes no more data", media.Name), "This Media is marked lost. Write the files to another Media.")
	case facts.WriteState != entity.SeriesWriteState_SERIES_WRITE_STATE_WRITING:
		return nil, usertext.With(fmt.Errorf("Media %q is sealed in its series and takes no more data", media.Name), "This Media is sealed in its series and takes no more files. Write the files to another Media.")
	}
	stored, err := m.runner.exe.Lib().GetMedia(ctx, media.ID)
	if err != nil {
		return nil, err
	}
	if err := m.open(ctx, *stored.SeriesID, target, media.Profile); err != nil {
		return nil, err
	}
	if m.area, err = m.hold.OpenDataArea(ctx, media.ID); err != nil {
		return nil, err
	}
	m.media, m.number = stored, *stored.SeriesNumber
	return &mediapkg.SeriesWrite{
		Write: uint64(len(stored.Profile.Series.DataObjects)) + 1, DataBytes: m.hold.DataAreaBytes() - m.area.Recorded(),
		Accepted: m.area.Append, AcceptedTurn: m.area.Turn(),
	}, nil
}

// open holds the series for the attempt, and refuses a write that would end at its first file because no
// member of the series takes it.
func (m *memberWrite) open(ctx context.Context, seriesID int64, target *entity.ArchiveMediaTarget, profile *entity.MediaProfile) (err error) {
	a := m.runner
	if m.hold, err = a.exe.HoldSeries(ctx, a.job.ID, seriesID); err != nil {
		return err
	}
	first, err := a.firstToCopy(ctx)
	if err != nil || first == nil {
		return err
	}
	return m.hold.CheckFile(ctx, target.Compression, profile, first.TargetPath, first.Size)
}

// firstToCopy returns the first pending item that this operation copies: with a target Media count, not
// one whose known content already reached it. It is nil when none is left.
func (a *jobArchiveRunner) firstToCopy(ctx context.Context) (*Item, error) {
	config, err := a.config(ctx)
	if err != nil {
		return nil, err
	}
	target, skipped := config.Spec.GetTargetMediaCount(), make(map[string]int64)
	for cursor := ""; ; {
		var items []*Item
		if err := a.db.WithContext(ctx).Where("status = ? AND target_path > ?", entity.CopyStatus_COPY_STATUS_PENDING, cursor).
			Order("target_path").Limit(batchSize).Find(&items).Error; err != nil {
			return nil, fmt.Errorf("query pending Archive items failed, cursor=%q, %w", cursor, err)
		}
		if len(items) == 0 {
			return nil, nil
		}
		cursor = items[len(items)-1].TargetPath
		if target != 0 {
			if items, err = a.skipReachedContent(ctx, items, target, skipped); err != nil {
				return nil, err
			}
		}
		if len(items) > 0 {
			return items[0], nil
		}
	}
}

// wait waits until the parity shards are computed, reporting the computation as phase meanwhile.
func (m *memberWrite) wait(ctx context.Context, state executor.MediaOperationState, phase entity.JobPhase, shards []parity.ParityShard) error {
	a, waiting := m.runner, false
	for _, shard := range shards {
		var transitionErr error
		if err := m.hold.Wait(ctx, shard.Group, func(progress executor.SeriesProgress) {
			// The phase has its first sample before anyone sees it.
			a.progress.SampleParity(phase, progress.DoneBytes, progress.TotalBytes)
			if !waiting {
				waiting = true
				a.logger.WithContext(ctx).Infof("wait for parity shards, series_id=%d group=%d bytes=%d", m.hold.Series.ID, progress.Group, progress.TotalBytes)
				transitionErr = a.state.Transition(state)
			}
		}); err != nil || transitionErr != nil {
			return errors.Join(err, transitionErr)
		}
	}
	if !waiting {
		return nil
	}
	return a.state.Transition(executor.MediaOperationPreparingMedia)
}

// newMember opens the computed parity shards that the next member carries and describes its Media header
// and parity area.
func (m *memberWrite) newMember(ctx context.Context, number int64, shards []parity.ParityShard) (*mediapkg.SeriesWrite, error) {
	m.fresh, m.number = true, number
	write := &mediapkg.SeriesWrite{
		Header: &entity.SeriesMediaHeader{
			Series: m.hold.Series.ToEntity(), SeriesNumber: number, Closing: m.closing, WrittenAtNs: time.Now().UnixNano(),
		},
		Register: m.register,
	}
	var total, done int64
	for _, shard := range shards {
		local, err := m.hold.OpenParityShard(ctx, shard, m.closing)
		if err != nil {
			return nil, err
		}
		m.parity = append(m.parity, local)
		total += local.Size()
		write.Parity = append(write.Parity, mediapkg.ParityShardWrite{
			Header: local.Header, Payload: local.Payload(ctx),
			Files: func(ctx context.Context, yield func([]byte) error) error {
				return m.hold.WalkShardFiles(ctx, local.Record, yield)
			},
		})
	}
	write.ParityWritten = func(bytes int64) {
		done += bytes
		m.runner.progress.SampleParity(entity.JobPhase_JOB_PHASE_WRITING_PARITY, done, total)
		m.enterWriting()
	}
	return write, nil
}

// enterWriting reports the phase that writes the parity area, which begins inside the Backend.
func (m *memberWrite) enterWriting() {
	if m.writing {
		return
	}
	m.writing = true
	if err := m.runner.state.Transition(executor.MediaOperationWritingParity); err != nil {
		m.runner.logger.WithError(err).Warn("archive parity phase transition failed")
	}
}

// register records the new member with the parity shards it holds, whose local copies then go. The Media
// is written, so a cancellation does not stop it.
func (m *memberWrite) register(ctx context.Context, media *mediapkg.Descriptor, places []*entity.SeriesPlace) (*mediapkg.Descriptor, error) {
	if len(places) != len(m.parity) {
		return nil, fmt.Errorf("Media has %d parity shards, not %d", len(places), len(m.parity))
	}
	value, err := libraryMedia(media)
	if err != nil {
		return nil, err
	}
	value.Profile = proto.Clone(media.Profile).(*entity.MediaProfile)
	value.Profile.Series = &entity.SeriesMemberProfile{Closing: m.closing}
	value.SeriesID, value.SeriesNumber = &m.hold.Series.ID, &m.number
	records := make([]*library.ParityShard, 0, len(places))
	for index, local := range m.parity {
		local.Record.Place = places[index]
		records = append(records, local.Record)
	}
	if m.media, err = m.hold.RegisterMember(context.WithoutCancel(ctx), value, records); err != nil {
		return nil, err
	}
	if m.area != nil {
		m.area.Bind(m.media.ID)
	}
	m.runner.logger.WithContext(ctx).Infof("Media series member registered, series_id=%d series_number=%d media_id=%d parity_shards=%d closing=%t",
		m.hold.Series.ID, m.number, m.media.ID, len(records), m.closing)
	registered := *media
	registered.ID, registered.Profile = m.media.ID, m.media.Profile
	return &registered, nil
}

// warn logs what the user may not expect of a new Media in its series. The write continues.
func (m *memberWrite) warn(ctx context.Context, media *mediapkg.Descriptor) {
	if !m.active() || !m.fresh || media == nil {
		return
	}
	logger, series := m.runner.logger.WithContext(ctx), m.hold.Series
	members, err := m.runner.exe.Lib().ListSeriesMembers(ctx, series.ID)
	if err != nil {
		logger.WithError(err).Warn("compare the Media with its series failed")
		return
	}

	// Compare it with the members that still count.
	encrypted := func(profile *entity.MediaProfile) bool { return profile.GetTape().GetEncryptionKey() != "" }
	kinds, exposes := make(map[entity.MediaKind]bool), false
	for _, member := range members {
		if member.Identity == media.Identity || member.Profile.GetSeries().GetLost() {
			continue
		}
		kinds[member.Kind] = kinds[member.Kind] || member.Kind != media.Kind
		exposes = exposes || encrypted(member.Profile) && !encrypted(media.Profile)
	}
	for kind, other := range kinds {
		if other {
			logger.Warnf("Media series %q mixes Media kinds, this %s and a %s: every member has the same shard size, so their capacities should match", series.Name, media.Kind, kind)
		}
	}
	if exposes {
		logger.Warnf("this Media is not encrypted and exposes data that the encrypted Tapes of Media series %q protect", series.Name)
	}

	// The shard size assumes members of k + m shards.
	params := series.Params()
	assumed := int64(params.K+params.M) * params.ShardSize
	if difference := media.CapacityBytes - assumed; media.CapacityBytes > 0 && max(difference, -difference) > assumed/capacityTolerance {
		logger.Warnf("this Media holds %d bytes, while the shard size of Media series %q assumes %d", media.CapacityBytes, series.Name, assumed)
	}
}

// finish settles the data area with what the finished write left on the Media, and returns the recorded
// member for the publication that follows. A write that publishes a file records its data object; any
// other counts as never written. full seals the member, because its data area or its Media takes no more.
func (m *memberWrite) finish(ctx context.Context, object *entity.SeriesDataObject, full bool) (*library.Media, error) {
	var staged int64
	if err := m.runner.db.WithContext(ctx).Model(&Item{}).Where("status = ?", entity.CopyStatus_COPY_STATUS_STAGED).Count(&staged).Error; err != nil {
		return nil, fmt.Errorf("count staged Archive items failed, %w", err)
	}
	if object == nil && staged > 0 {
		return nil, fmt.Errorf("the write to Media series %q reports no data object", m.hold.Series.Name)
	}

	// The local data shards end where the Media does, and are safe before the Library says so.
	if staged > 0 {
		if err := m.area.Truncate(m.area.Recorded() + object.LengthBytes); err != nil {
			return nil, err
		}
		media, err := m.area.Record(ctx, object.Place, full)
		if err != nil {
			return nil, err
		}
		m.media = media
	} else if err := m.closeArea(); err != nil {
		return nil, err
	} else if full {
		if err := m.hold.Seal(ctx); err != nil {
			return nil, err
		}
	}
	m.runner.logger.WithContext(ctx).Infof("Media series member written, series_id=%d series_number=%d files=%d data_object_bytes=%d sealed=%t",
		m.hold.Series.ID, m.number, staged, object.GetLengthBytes(), full)
	return m.media, nil
}

// closeArea closes the local data shards at the length the Library records.
func (m *memberWrite) closeArea() (err error) {
	if m.area == nil {
		return nil
	}
	if m.area.Length() > m.area.Recorded() {
		err = m.area.Truncate(m.area.Recorded())
	}
	err = errors.Join(err, m.area.Close())
	m.area = nil
	return err
}

// close ends the write's use of the scratch directories, whatever ended the operation. What it cannot cut
// back is cut when the series opens again. The attempt's end releases the series.
func (m *memberWrite) close() {
	err := m.closeArea()
	for _, shard := range m.parity {
		err = errors.Join(err, shard.Close())
	}
	m.parity = nil
	if err != nil {
		m.runner.logger.WithError(err).Warn("close the local shards of a Media series failed")
	}
}
