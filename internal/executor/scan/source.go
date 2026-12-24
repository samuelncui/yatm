package scan

import (
	"context"
	"errors"
	"iter"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/media/readplan"
	"github.com/samuelncui/yatm/internal/transfer"
)

// contentSource is the side of one scope's content read that differs between original files,
// Archive companions and a Media: runScope chooses it once, and the read takes everything it varies
// on from here instead of asking which flow it serves.
type contentSource struct {
	// hash is the engine's content policy for the scope's reads.
	hash transfer.HashPolicy
	// session tells what the Session of a Media reads as; it is empty for originals.
	session mediapkg.Capabilities
	// options are the engine's options for the source device.
	options []transfer.Option
	// bind resolves the source of one manifest row.
	bind func(*contentItem) (mediapkg.SourceRef, error)
	// stamps tells whether a read that was not answered from a signature cache entry stamps its
	// check time on the row.
	stamps bool
	// stop returns the error that ends the read for a failed result the engine reported, and nil when the
	// read continues. It is applied in the results callback: a lost device is no file's finding,
	// while a content endpoint member that ends the read keeps its own finding.
	stop func(item *contentItem, cause error) error
	// byStorage pages the manifest in storage order instead of ID order.
	byStorage bool
	// plan plans the scope's complete read order over the spans of its unread files, or returns
	// no sequence when the source has none.
	plan func(ctx context.Context, spans func(mediapkg.ReadOrderProvider) iter.Seq2[readplan.Span, error]) (*readplan.Sequence, error)
	// items turns the bound rows of one page into transfer items.
	items func(ctx context.Context, rows []*contentItem) ([]transfer.Item, error)
}

// plainItems hands the bound rows of a page to the engine as they are.
func plainItems(_ context.Context, rows []*contentItem) ([]transfer.Item, error) {
	items := make([]transfer.Item, len(rows))
	for i, row := range rows {
		items[i] = row
	}
	return items, nil
}

// withDevice returns the transfer options for a source device, none when it has no options of its own.
func withDevice(device []transfer.DeviceOption) []transfer.Option {
	if len(device) == 0 {
		return nil
	}
	return []transfer.Option{transfer.SetFromDevice(device...)}
}

// boundPath is the native path a row's observation step already froze on it.
func boundPath(item *contentItem) (mediapkg.SourceRef, error) {
	return mediapkg.SourceRef{Path: item.ObservedDetail.GetSourcePath()}, nil
}

// originalHash is the content policy of an original file: it observes its own content, and a read
// refreshes its signature cache unless the Job chose not to write one.
func originalHash(config *Config) transfer.HashPolicy {
	if refreshesCache(config) {
		return transfer.HashReadRefresh
	}
	return transfer.HashRead
}

// refreshesCache tells whether the Job writes signature cache entries; an unset choice refreshes.
func refreshesCache(config *Config) bool {
	return config.Spec.WriteSignatureCache == nil || *config.Spec.WriteSignatureCache
}

// mediaHash is the content policy of a Media: one without a signature cache is read completely
// and never given one; with one, a read reuses a stored hash unless the Job forces a read.
func mediaHash(config *Config, session mediapkg.ReadSession) transfer.HashPolicy {
	switch {
	case !session.Capabilities().SignatureCache:
		return transfer.HashRead
	case config.Spec.SignaturePolicy == entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ:
		return originalHash(config)
	case refreshesCache(config):
		return transfer.HashCachedOrReadRefresh
	}
	return transfer.HashCachedOrRead
}

// locationSource reads the original files of a Location, with the source device's options.
func locationSource(config *Config, device ...transfer.DeviceOption) *contentSource {
	return &contentSource{
		hash: originalHash(config), options: withDevice(device), bind: boundPath,
		stop: func(*contentItem, error) error { return nil },
		plan: noReadOrder, items: plainItems,
	}
}

// indexedSource reads the originals an Archive's companion Scan lists, from every Location they
// are in. Each item takes the read mode of its own original's Location.
func (r *runner) indexedSource(config *Config) *contentSource {
	reads := &indexedReads{runner: r, modes: make(map[int64]transfer.ReadMode)}
	return &contentSource{
		hash: originalHash(config), bind: boundPath,
		stop: func(*contentItem, error) error { return nil },
		plan: noReadOrder, items: reads.items,
	}
}

func noReadOrder(context.Context, func(mediapkg.ReadOrderProvider) iter.Seq2[readplan.Span, error]) (*readplan.Sequence, error) {
	return nil, nil
}

// mediaSource reads the files of a Media Session.
func (r *runner) mediaSource(config *Config, session mediapkg.ReadSession) *contentSource {
	return &contentSource{
		hash:      mediaHash(config, session),
		session:   session.Capabilities(),
		options:   withDevice(mediapkg.DeviceOptions(session.Capabilities().Read)),
		bind:      func(item *contentItem) (mediapkg.SourceRef, error) { return bindMedia(session, item) },
		stamps:    true,
		stop:      mediaStop,
		byStorage: session.Capabilities().Read == mediapkg.AccessSequential,
		plan: func(ctx context.Context, spans func(mediapkg.ReadOrderProvider) iter.Seq2[readplan.Span, error]) (*readplan.Sequence, error) {
			// The complete route over the Media's unread files is frozen before the feed can open
			// its first source.
			provider, _, err := session.ReadOrder(ctx)
			if err != nil || provider == nil {
				return nil, err
			}
			return executor.PlanReadOrder(ctx, r.logger, "Scan", r.exe.Paths().Work, session, provider, spans(provider))
		},
		items: plainItems,
	}
}

// bindMedia returns the source of one row. A native path already frozen on the row stays; a Media
// binds the recorded path and storage at submission.
func bindMedia(session mediapkg.ReadSession, item *contentItem) (mediapkg.SourceRef, error) {
	if path := item.ObservedDetail.GetSourcePath(); path != "" {
		return mediapkg.SourceRef{Path: path}, nil
	}
	source, err := session.Source(mediapkg.ReadRequest{Path: item.Path, Storage: item.storage(), StoredSize: item.ObservedStoredSize})
	if err == nil {
		err = source.Validate()
	}
	if err != nil {
		return mediapkg.SourceRef{}, err
	}
	item.observed().SourcePath = source.Path
	return source, nil
}

// deviceGone returns the read failure that shows the device is gone, and nil for a file's own. EIO
// cannot tell a bad sector from a lost device, so the I/O failure limit and Finalize's presence
// check settle that.
func deviceGone(cause error) error {
	if mediapkg.IsReadUnavailable(cause) {
		return cause
	}
	return nil
}

// mediaStop is a Media's rule for a failed result: the device is gone, or a content endpoint
// failed in a way that was not settled for its member. The engine ends the read at such a failure, and
// the endpoint's Session cannot serve a later member, so the failure is a stop for the read
// that leaves the member its own finding.
func mediaStop(item *contentItem, cause error) error {
	if err := deviceGone(cause); err != nil {
		return err
	}
	if cause != nil && item.ContentSource() != nil && !errors.Is(cause, transfer.ErrMemberSettled) {
		return errors.Join(mediapkg.ErrReadUnavailable, cause)
	}
	return nil
}

// isFileReadFailure decides whether a read failure of an original file or of a file a Media
// reported describes only its own file. The I/O failure limit is the stop the engine hands to the files
// it could not start, so it is never a file's own failure.
func isFileReadFailure(cause error) bool {
	return !errors.Is(cause, mediapkg.ErrReadFailureLimit)
}

// indexedReads gives each companion entry the read mode of its original's Location.
type indexedReads struct {
	runner *runner
	modes  map[int64]transfer.ReadMode
}

// items resolves the read modes of a whole page by one Library read.
func (i *indexedReads) items(ctx context.Context, rows []*contentItem) ([]transfer.Item, error) {
	ids := make([]int64, len(rows))
	for n, row := range rows {
		ids[n] = row.MatchedFileID
	}
	facts, err := i.runner.exe.Lib().ReadFileFacts(ctx, ids, false, false)
	if err != nil {
		return nil, err
	}
	items := make([]transfer.Item, len(rows))
	for n, row := range rows {
		var locationID int64
		if original := facts[row.MatchedFileID].Original; original != nil {
			locationID = original.LocationID
		}
		mode, err := i.readMode(ctx, locationID)
		if err != nil {
			return nil, err
		}
		items[n] = &indexedContentItem{contentItem: row, mode: mode}
	}
	return items, nil
}

func (i *indexedReads) readMode(ctx context.Context, locationID int64) (transfer.ReadMode, error) {
	if locationID <= 0 {
		return transfer.ReadBuffered, nil
	}
	if mode, ok := i.modes[locationID]; ok {
		return mode, nil
	}
	location, err := i.runner.exe.Lib().GetLocation(ctx, locationID)
	if err != nil {
		return transfer.ReadBuffered, err
	}
	mode := transfer.ReadBuffered
	if location.Config.GetUseMmap() {
		mode = transfer.ReadMapped
	}
	i.modes[locationID] = mode
	return mode, nil
}
