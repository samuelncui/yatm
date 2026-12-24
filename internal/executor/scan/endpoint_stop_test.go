package scan

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

// endpointInventory lists files of a directory like a tar Media: sequential reads whose members
// are content endpoints, and no signature cache.
type endpointInventory struct {
	inventoryFixture
	sources map[string]*scanEndpointSource
	// finalized and cause record the Session's Finalize call.
	finalized bool
	cause     error
}

func (s *endpointInventory) Finalize(ctx context.Context, cause error) (mediapkg.FinalInventory, error) {
	s.finalized, s.cause = true, cause
	return s.inventoryFixture.Finalize(ctx, cause)
}

func (*endpointInventory) Capabilities() mediapkg.Capabilities {
	return mediapkg.Capabilities{Read: mediapkg.AccessSequential}
}

func (s *endpointInventory) Source(request mediapkg.ReadRequest) (mediapkg.SourceRef, error) {
	return mediapkg.SourceRef{Content: s.sources[request.Path]}, nil
}

// runEndpointScan runs a Media Scan of members a, b and c over content endpoints, where the named
// member's Open fails the way a tar member that fails its session does: not settled for its member.
func runEndpointScan(t *testing.T, failing string) (map[string]*Entry, bool, error) {
	t.Helper()
	cause := errors.New("tar member header does not match its locator")
	var source *scanEndpointSource
	rows, session, err := runEndpointScanWith(t, func(sources map[string]*scanEndpointSource) {
		source = sources[failing]
		source.openErr = cause
	})
	require.Equal(t, 1, source.opens)
	return rows, session.finalized, err
}

// runEndpointScanWith runs a Media Scan of members a, b and c over content endpoints after change
// has adjusted their sources.
func runEndpointScanWith(t *testing.T, change func(map[string]*scanEndpointSource)) (rows map[string]*Entry, session *endpointInventory, err error) {
	t.Helper()
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	modified := time.Unix(10, 0)
	var files []*library.MediaFile
	sources := map[string]*scanEndpointSource{}
	for _, name := range []string{"a", "b", "c"} {
		hash := sha256.Sum256([]byte(name))
		files = append(files, &library.MediaFile{Path: name, Size: 1, Mode: 0o644, ModTime: modified, Hash: hash[:]})
		writeScanFile(t, volume.Root, name, []byte(name), 0o644, modified)
		info, err := os.Stat(filepath.Join(volume.Root, name))
		require.NoError(t, err)
		sources[name] = &scanEndpointSource{content: []byte(name), info: info}
	}
	change(sources)
	commitScanPositions(t, exe, media, files...)

	id, _ := createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING))
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = scanMedia(media)
	require.NoError(t, r.db.Model(&config).Update("media", config.Media).Error)
	session = &endpointInventory{
		inventoryFixture: inventoryFixture{checkSession: checkSession{root: volume.Root, media: media},
			paths: []string{"a", "b", "c"}, storage: &entity.StoragePosition{Order: []byte{1}}},
		sources: sources,
	}
	err = r.readMediaScope(testAttemptContext(ctx), &config, &Scope{}, session)

	var stored []*Entry
	require.NoError(t, r.db.Order("path").Find(&stored).Error)
	rows = map[string]*Entry{}
	for _, row := range stored {
		rows[row.Path] = row
	}
	return rows, session, err
}

func TestMediaScanAppliesWhatItReadWhenAMemberFailureEndsTheRead(t *testing.T) {
	// A content endpoint failure that is not settled for its member ends the read, as a tar
	// Session that cannot serve a later member does. The Scan applies what it read and fails: the
	// failing member has its own finding, and the members the engine never started stay unread.
	rows, finalized, err := runEndpointScan(t, "b")
	require.ErrorIs(t, err, mediapkg.ErrReadUnavailable)
	require.True(t, finalized, "the Session still confirms the medium before the result counts")
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_MATCH, rows["a"].MatchedFinding)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNREADABLE, rows["b"].MatchedFinding)
	require.NotZero(t, rows["b"].ObservedDetail.GetCheckedAtNs())
	require.True(t, unreadResult(rows["c"].MatchedChange, rows["c"].MatchedFinding))
	require.True(t, rows["c"].ObservedUnread)
}

func TestMediaScanAppliesWhatItReadWhenTheLastMemberFailureEndsTheRead(t *testing.T) {
	// With no member left behind the failure still ends the read, and the result is applied.
	rows, finalized, err := runEndpointScan(t, "c")
	require.ErrorIs(t, err, mediapkg.ErrReadUnavailable)
	require.True(t, finalized)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_MATCH, rows["a"].MatchedFinding)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_MATCH, rows["b"].MatchedFinding)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNREADABLE, rows["c"].MatchedFinding)
}

// unrepresentableTime reports a modification time outside the signed Unix nanosecond range.
type unrepresentableTime struct{ os.FileInfo }

func (unrepresentableTime) ModTime() time.Time { return time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC) }

func TestMediaScanContinuesPastAMemberItCannotRecord(t *testing.T) {
	// The member's read succeeded, so its Session can serve the next member; a modification time
	// the Scan cannot represent is that member's own failure, not a stop.
	rows, session, err := runEndpointScanWith(t, func(sources map[string]*scanEndpointSource) {
		sources["b"].info = unrepresentableTime{sources["b"].info}
	})
	require.NoError(t, err)
	require.True(t, session.finalized)
	require.NoError(t, session.cause, "the read did not stop")
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_MATCH, rows["a"].MatchedFinding)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNREADABLE, rows["b"].MatchedFinding)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_MATCH, rows["c"].MatchedFinding)
	require.False(t, rows["c"].ObservedUnread)
}

func TestMediaStopOnlyEndsTheReadForUnsettledEndpointFailures(t *testing.T) {
	cause := errors.New("member failed")
	endpoint := newContentItem(&Entry{})
	endpoint.bind(mediapkg.SourceRef{Content: &scanEndpointSource{}})
	native := newContentItem(&Entry{})
	native.bind(mediapkg.SourceRef{Path: "native"})

	// An endpoint failure settled for its member, and a native file's failure, are the file's own.
	require.NoError(t, mediaStop(endpoint, fmt.Errorf("%w, %w", transfer.ErrMemberSettled, cause)))
	require.NoError(t, mediaStop(native, cause))
	require.NoError(t, mediaStop(endpoint, nil))
	require.ErrorIs(t, mediaStop(endpoint, cause), mediapkg.ErrReadUnavailable)
	require.ErrorIs(t, mediaStop(endpoint, cause), cause)
	require.ErrorIs(t, mediaStop(native, mediapkg.ErrReadUnavailable), mediapkg.ErrReadUnavailable)
}

// panickingInventory fails its listing with a panic.
type panickingInventory struct{ inventoryFixture }

func (*panickingInventory) WalkInventory(context.Context, func(int), func(*mediapkg.InventoryEntry) error) error {
	panic("listing panicked")
}

func TestMediaScanFinalizesItsSessionWhenTheReadPanics(t *testing.T) {
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	id, _ := createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING))
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = scanMedia(media)

	finalizations := 0
	session := &panickingInventory{inventoryFixture{checkSession: checkSession{root: volume.Root, media: media,
		finalize: func(context.Context) error { finalizations++; return nil }}}}
	var returnErr error
	require.PanicsWithValue(t, "listing panicked", func() {
		// The Scan's line is recorded on the way out, as runMediaScope defers it.
		defer r.recordMediaScan(ctx, &config, &Scope{}, &returnErr)
		returnErr = r.readMediaScope(testAttemptContext(ctx), &config, &Scope{}, session)
	})
	require.Equal(t, 1, finalizations, "the Session is finalized exactly once")

	data, err := os.ReadFile(filepath.Join(exe.Paths().Work, "jobs", fmt.Sprint(id), "media.jsonl"))
	require.NoError(t, err)
	require.Contains(t, string(data), `"operation":"scan"`)
}
