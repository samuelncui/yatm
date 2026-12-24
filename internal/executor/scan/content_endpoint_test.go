package scan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

type endpointReadSession struct {
	mediapkg.MountedFiles
	mediapkg.RandomAccessOrder
	source   transfer.ContentSource
	requests []mediapkg.ReadRequest
}

func (*endpointReadSession) Capabilities() mediapkg.Capabilities {
	return mediapkg.Capabilities{Read: mediapkg.AccessSequential}
}

func (*endpointReadSession) Media() *mediapkg.Descriptor { return &mediapkg.Descriptor{ID: 1} }

func (s *endpointReadSession) Source(request mediapkg.ReadRequest) (mediapkg.SourceRef, error) {
	s.requests = append(s.requests, request)
	return mediapkg.SourceRef{Content: s.source}, nil
}

func (*endpointReadSession) Finalize(context.Context, error) (mediapkg.FinalInventory, error) {
	return nil, nil
}

type scanEndpointSource struct {
	content         []byte
	info            os.FileInfo
	opens           int
	openErr         error
	openFileOnError bool
	statErr         error
	attrs           map[string][]byte
	attrsErr        error
	closeErr        error
	closes          int
}

func (s *scanEndpointSource) Open(context.Context) (fs.File, error) {
	s.opens++
	if s.openErr != nil && !s.openFileOnError {
		return nil, s.openErr
	}
	return &scanEndpointFile{Reader: bytes.NewReader(s.content), source: s}, s.openErr
}

type scanEndpointFile struct {
	*bytes.Reader
	source *scanEndpointSource
}

func (f *scanEndpointFile) Stat() (fs.FileInfo, error) { return f.source.info, f.source.statErr }
func (f *scanEndpointFile) Xattrs() (map[string][]byte, error) {
	return f.source.attrs, f.source.attrsErr
}
func (f *scanEndpointFile) Close() error { f.source.closes++; return f.source.closeErr }

func TestScanEndpointReadsActualFactsWithoutNativePath(t *testing.T) {
	// The Media's display path deliberately differs from every real filesystem path.
	r := newProgressRunner(t)
	content := []byte("observed endpoint content")
	root := t.TempDir()
	metadataFile := filepath.Join(root, "metadata")
	require.NoError(t, os.WriteFile(metadataFile, content, 0640))
	stamp := time.Unix(1700000000, 0)
	require.NoError(t, os.Chtimes(metadataFile, stamp, stamp))
	info, err := os.Stat(metadataFile)
	require.NoError(t, err)
	storage := &entity.StoragePosition{Order: []byte{1, 2, 3}}
	// The record of the path states other content than the medium holds.
	recorded := &entity.ObservedEntry{SizeBytes: 999, Mode: uint32(info.Mode()), MtimeNs: stamp.UnixNano(), Signature: testSignature(make([]byte, 32), 999)}
	entry := &Entry{Path: "endpoint-display/member.txt", ObservedOrder: storage.Order,
		ObservedSize: 999, ObservedDetail: &entity.ScanObservedDetail{MtimeNs: stamp.UnixNano()}, ObservedUnread: true,
		MatchedDetail: &entity.ScanMatchedDetail{PositionId: 1, Prior: recorded}}
	require.NoError(t, r.db.Create(entry).Error)
	source := &scanEndpointSource{content: content, info: info}
	session := &endpointReadSession{source: source}
	config := tapeScanConfig()

	// The content page binds the endpoint from the observed storage and the real engine writes the read facts.
	require.NoError(t, r.readContent(testAttemptContext(context.Background()), config, &Scope{}, r.mediaSource(config, session), nil))
	var stored Entry
	require.NoError(t, r.db.First(&stored, entry.ID).Error)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED, stored.MatchedFinding, "the read records facts and decides no finding")
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_UNSPECIFIED, stored.MatchedChange, "the read relates nothing to the record")
	require.NoError(t, r.compareMedia(context.Background(), config, &Scope{}))
	require.NoError(t, r.db.First(&stored, entry.ID).Error)

	// Actual bytes and source metadata come from the read alone, with no persisted native path.
	expectedHash := sha256.Sum256(content)
	require.Equal(t, 1, source.opens)
	require.Len(t, session.requests, 1)
	require.Equal(t, entry.Path, session.requests[0].Path)
	require.Equal(t, storage, session.requests[0].Storage)
	require.Empty(t, stored.ObservedDetail.GetSourcePath())
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_CHANGED, stored.MatchedChange, "other content of another size")
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED, stored.MatchedFinding)
	require.EqualValues(t, len(content), stored.ObservedSize)
	require.Equal(t, expectedHash[:], signatureHash(stored.ObservedSignature))
	require.Equal(t, uint32(info.Mode()), stored.ObservedDetail.GetMode())
	require.Equal(t, stamp.UnixNano(), stored.ObservedDetail.GetMtimeNs())
	require.NotZero(t, stored.ObservedDetail.GetCheckedAtNs(), "a Media read stamps the content it read")
	require.EqualValues(t, 999, stored.MatchedDetail.GetPrior().SizeBytes)
	require.Equal(t, testSignature(make([]byte, 32), 999), stored.MatchedDetail.GetPrior().Signature)
	require.False(t, stored.ObservedUnread)
}

func TestScanRawDeviceFailureDoesNotInventFindings(t *testing.T) {
	for name, cause := range map[string]error{
		"uncertain command": tape.ErrUncertain,
		"unknown ownership": tape.ErrOwnershipUnknown,
		"external holder":   tape.ErrBusy,
		"stopped read lane": errors.Join(mediapkg.ErrReadUnavailable, os.ErrPermission),
		"no medium": errors.Join(mediapkg.ErrReadUnavailable, &tape.CommandError{
			Response: tape.Response{Completed: true, Status: 2}, Sense: tape.Sense{Key: 2, ASC: 0x3a},
		}),
	} {
		t.Run(name, func(t *testing.T) {
			// A raw drive failure leaves every observed candidate unexamined, rather than corrupt.
			r := newProgressRunner(t)
			for _, path := range []string{"first", "later"} {
				require.NoError(t, r.db.Create(&Entry{Path: path, ObservedUnread: true, MatchedFinding: entity.ScanFinding_SCAN_FINDING_NOT_CHECKED}).Error)
			}
			session := &endpointReadSession{source: &scanEndpointSource{openErr: cause}}
			config := tapeScanConfig()

			// The real engine returns the device cause; its result writer must not publish file findings.
			err := r.readContent(testAttemptContext(context.Background()), config, &Scope{}, r.mediaSource(config, session), nil)
			require.ErrorIs(t, err, cause)
			var rows []Entry
			require.NoError(t, r.db.Order("id").Find(&rows).Error)
			require.Len(t, rows, 2)
			for _, row := range rows {
				require.Equal(t, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED, row.MatchedFinding)
				require.Zero(t, row.ObservedDetail.GetCheckedAtNs())
				require.True(t, row.ObservedUnread)
			}
		})
	}
}

func TestScanLogicalEndpointStopFindsOnlyActuallyOpenedMember(t *testing.T) {
	// A definite first-member error may be a finding, but the engine's copied soft-stop cause cannot examine later rows.
	r := newProgressRunner(t)
	for index, path := range []string{"first", "later"} {
		require.NoError(t, r.db.Create(&Entry{Path: path, ObservedOrder: []byte{byte(index + 1)}, ObservedUnread: true, MatchedFinding: entity.ScanFinding_SCAN_FINDING_NOT_CHECKED}).Error)
	}
	cause := errors.New("first member header is corrupt")
	source := &scanEndpointSource{openErr: cause}
	session := &endpointReadSession{source: source}
	config := tapeScanConfig()
	err := r.readContent(testAttemptContext(context.Background()), config, &Scope{}, r.mediaSource(config, session), nil)
	require.ErrorIs(t, err, cause)
	require.Equal(t, 1, source.opens)

	// The original failing read remains visible; an unopened copy stays unexamined and pending.
	var rows []Entry
	require.NoError(t, r.db.Order("id").Find(&rows).Error)
	require.Len(t, rows, 2)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNREADABLE, rows[0].MatchedFinding)
	require.NotZero(t, rows[0].ObservedDetail.GetCheckedAtNs())
	require.False(t, rows[0].ObservedUnread)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED, rows[1].MatchedFinding)
	require.Zero(t, rows[1].ObservedDetail.GetCheckedAtNs())
	require.True(t, rows[1].ObservedUnread)
}
