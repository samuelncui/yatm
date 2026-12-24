package media

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"testing"

	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type tarSpecialModeInfo struct {
	tarTestInfo
	mode fs.FileMode
}

func (i tarSpecialModeInfo) Mode() fs.FileMode { return i.mode }

func TestTarSpecialPermissionMetadataRoundTrip(t *testing.T) {
	// Archive permission metadata survives standard framing and the actual selected-read endpoint.
	for _, special := range []fs.FileMode{fs.ModeSetuid, fs.ModeSetgid, fs.ModeSticky, fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky} {
		d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
		options := tarTestOptions(t, false, 4096)
		s, err := newTarTestWriteSession(d, options)
		if err != nil {
			t.Fatal(err)
		}
		ref, _ := s.Target("special", 1)
		mode := fs.FileMode(0640) | special
		w, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarSpecialModeInfo{tarTestInfo{name: "special", size: 1}, mode}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		if err := w.Finish(nil); err != nil {
			t.Fatal(err)
		}
		result, err := s.Finalize(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		file := tarTestCompleted(t, s, result)[0]
		read, _ := newTarTestReadSession(d, options)
		source, _ := read.Source(ReadRequest{Path: file.Path, Storage: file.Storage})
		r, err := source.Content.Open(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		metadata := tarTestMetadata(t, r)
		data, err := io.ReadAll(r)
		if err != nil || string(data) != "x" || metadata.Info.Mode() != mode {
			t.Fatalf("mode=%v expected=%v data=%q err=%v", metadata.Info.Mode(), mode, data, err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		if err := finalizeErr(read.Finalize(context.Background(), nil)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTarInterruptedWritePublishesOnlySettledPrefix(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		for _, tc := range []struct {
			name    string
			err     error
			zero    bool
			settled bool
		}{
			{"accepted cancel", errors.Join(context.Canceled), false, true},
			{"accepted deadline", errors.Join(context.DeadlineExceeded), false, true},
			{"unissued cancel", context.Canceled, true, true},
			{"unissued deadline", context.DeadlineExceeded, true, true},
			{"uncertain cancel", errors.Join(context.Canceled, tape.ErrUncertain), false, false},
			{"hardware cancel", errors.Join(context.Canceled, errors.New("hardware failure")), false, false},
		} {
			t.Run(map[bool]string{false: "variable", true: "fixed"}[fixed]+"/"+tc.name, func(t *testing.T) {
				// Only a WRITE that ended by cancellation alone leaves a boundary the filemark can close.
				d := &tarTestDevice{writeErrorAt: 2, writeErr: tc.err, rejectWrite: tc.zero}
				options := tarTestOptions(t, fixed, 4096)
				cleanups := 0
				options.Release = func(context.Context) error { cleanups++; return nil }
				s, err := newTarTestWriteSession(d, options)
				require.NoError(t, err)
				writeTarTestMember(t, s, "first", make([]byte, 2048), nil)
				ref, err := s.Target("tail", 8192)
				require.NoError(t, err)
				w, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarTestInfo{name: "tail", size: 8192}})
				require.NoError(t, err)

				// Settle the submitted record, stop admission and discard every provisional publication.
				_, cause := w.Write(make([]byte, 8192))
				require.ErrorIs(t, cause, tc.err)
				require.Error(t, w.Finish(cause))
				result, err := s.Finalize(context.Background(), cause)
				require.Equal(t, 2, d.writes)
				require.Equal(t, 1, cleanups)
				if tc.settled {
					require.NoError(t, err)
					require.ErrorIs(t, result.Stop, tc.err)
					require.Equal(t, 1, d.marks)
				} else {
					require.Nil(t, result)
					require.ErrorIs(t, err, ErrFinalizeUnusable)
					require.ErrorIs(t, err, tc.err)
					require.Zero(t, d.marks)
				}
				records := 2
				if tc.zero {
					records--
				}
				if tc.settled {
					records++ // the closing filemark
				}
				require.Len(t, d.records, records)
			})
		}
	}
}

func TestTarTrailerWarningStopsFurtherWrites(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		// Only the normal final trailer forces this record; a qualified EW still proves the member.
		d := &tarTestDevice{warningAt: 1}
		s, err := newTarTestWriteSession(d, tarTestOptions(t, fixed, 4096))
		if err != nil {
			t.Fatal(err)
		}
		writeTarTestMember(t, s, "first", []byte("saved"), nil)
		if d.writes != 0 {
			t.Fatal("fixture wrote before trailer")
		}
		result, err := s.Finalize(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(tarTestCompleted(t, s, result)) != 1 || d.writes != 1 || d.marks != 1 {
			t.Fatalf("trailer warning completion writes=%d marks=%d", d.writes, d.marks)
		}
	}
}

func TestTarFilemarkWarningCompletionGate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		usable bool
	}{
		{"proven warning", tape.ErrEarlyWarning, true},
		{"uncertain", tape.ErrUncertain, false},
		{"mixed warning", errors.Join(tape.ErrEarlyWarning, tape.ErrUncertain), false},
		{"wrapped warning", errors.Join(tape.ErrEarlyWarning), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Only the canonical result proves the provider completed the requested physical boundary.
			d := &tarTestDevice{completionErr: tc.err}
			options := tarTestOptions(t, false, 4096)
			released := false
			options.Release = func(context.Context) error { released = true; return nil }
			s, err := newTarTestWriteSession(d, options)
			if err != nil {
				t.Fatal(err)
			}
			writeTarTestMember(t, s, "first", []byte("saved"), nil)
			result, err := s.Finalize(context.Background(), nil)
			if !tc.usable {
				if result != nil || !errors.Is(err, ErrFinalizeUnusable) || !errors.Is(err, tc.err) {
					t.Fatalf("unproven completion accepted: result=%v err=%v", result, err)
				}
			} else {
				if err != nil || len(tarTestCompleted(t, s, result)) != 1 {
					t.Fatalf("proven completion refused: %v", err)
				}
				// A completed boundary remains usable while the caller retains its no-space reason.
				require.ErrorIs(t, result.Stop, ErrTargetNoSpace)
				require.ErrorIs(t, result.Stop, tape.ErrEarlyWarning)
			}
			require.True(t, released)
			if d.writes != 1 || tc.usable && d.marks != 1 {
				t.Fatalf("completion retried: writes=%d marks=%d", d.writes, d.marks)
			}
		})
	}
}

func TestTarFilemarkLogReportsTheEndOfArchive(t *testing.T) {
	// The closing filemark of a finished write is logged with whether the end-of-archive blocks preceded it.
	var out bytes.Buffer
	logger := logrus.New()
	logger.SetOutput(&out)
	options := tarTestOptions(t, false, 4096)
	options.Logger = logger
	s, err := newTarTestWriteSession(&tarTestDevice{}, options)
	require.NoError(t, err)
	writeTarTestMember(t, s, "first", []byte("saved"), nil)
	_, err = s.Finalize(context.Background(), nil)
	require.NoError(t, err)
	require.Contains(t, out.String(), "tar Tape file completed, end_of_archive=true filemark=written")
}

func TestTarEmptyCompletionAndPreHeaderFailure(t *testing.T) {
	// Successful empty FORMAT completion returns its descriptor without an independent member inventory.
	d := &tarTestDevice{}
	s, err := newTarTestWriteSession(d, tarTestOptions(t, false, 4096))
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.Finalize(context.Background(), nil)
	if err != nil || result == nil || result.Media == nil || result.Inventory != nil {
		t.Fatalf("empty completion unusable: %v", err)
	}
	if len(tarTestCompleted(t, s, result)) != 0 || d.writes != 0 || d.marks != 0 {
		t.Fatal("a Session without a member wrote an archive end, padding or filemark")
	}

	// A per-file rejection before its header does not discard later complete buffered members.
	d = &tarTestDevice{}
	s, err = newTarTestWriteSession(d, tarTestOptions(t, true, 16384))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := s.Target("invalid", 0)
	require.NoError(t, err)
	_, err = ref.Content.Open(context.Background(), transfer.ContentMetadata{})
	require.Error(t, err)
	writeTarTestMember(t, s, "after-gap", []byte("saved"), nil)
	result, err = s.Finalize(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tarTestCompleted(t, s, result)) != 1 {
		t.Fatal("pre-header source error discarded later member")
	}
}

func TestTarCancelStopsAndCloseValidatesPadding(t *testing.T) {
	// Cancellation after a header admits neither the payload nor the buffered suffix/trailer.
	d := &tarTestDevice{}
	s, err := newTarTestWriteSession(d, tarTestOptions(t, false, 4096))
	if err != nil {
		t.Fatal(err)
	}
	ref, _ := s.Target("cancelled", 1)
	ctx, cancel := context.WithCancel(context.Background())
	w, err := ref.Content.Open(ctx, transfer.ContentMetadata{Info: tarTestInfo{name: "cancelled", size: 1}})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	_, cause := w.Write([]byte("x"))
	_ = w.Finish(cause)

	// Cancellation writes only the closing filemark; the interrupted member is never confirmed.
	result, err := s.Finalize(context.Background(), cause)
	require.NoError(t, err)
	require.ErrorIs(t, result.Stop, context.Canceled)
	require.Empty(t, tarTestCompleted(t, s, result))
	require.Zero(t, d.writes)
	require.Equal(t, 1, d.marks)

	// Padding failure remains a content-source Close error even when all expected payload bytes read.
	d = &tarTestDevice{records: []tarTestRecord{{mark: true}}}
	options := tarTestOptions(t, false, 4096)
	s, err = newTarTestWriteSession(d, options)
	if err != nil {
		t.Fatal(err)
	}
	writeTarTestMember(t, s, "file", []byte("x"), nil)
	result, err = s.Finalize(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	file := tarTestCompleted(t, s, result)[0]

	// PAX chain ends at 1536, followed by the byte payload and its padding.
	reader := tar.NewReader(bytes.NewReader(d.records[1].data))
	header, err := reader.Next()
	if err != nil {
		t.Fatal(err)
	}
	if header.Size != 1 {
		t.Fatal("unexpected fixture header")
	}
	memberReader := &tarRecordReader{device: d, ctx: context.Background(), buffer: make([]byte, 4096)}
	d.cursor = 1
	member, err := nextTarMember(memberReader)
	if err != nil {
		t.Fatal(err)
	}
	d.records[1].data[memberReader.offset+1] = 1
	read, _ := newTarTestReadSession(d, options)
	source, _ := read.Source(ReadRequest{Path: file.Path, Storage: file.Storage})
	r, err := source.Content.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err == nil {
		t.Fatal("bad padding produced successful Close")
	}
	_ = member
}

type tarMetadataTarget struct {
	bytes.Buffer
	metadata transfer.ContentMetadata
	finishes int
	cause    error
	session  *tarReadSession
}

func (t *tarMetadataTarget) Open(_ context.Context, metadata transfer.ContentMetadata) (transfer.ContentWriter, error) {
	t.metadata = metadata
	return t, nil
}

func (t *tarMetadataTarget) Finish(cause error) error {
	t.finishes++
	t.cause = cause
	if t.session.active {
		return errors.New("target Finish preceded tar source Close")
	}
	return nil
}

func TestTarReadPreservesObservedMetadataThroughTransfer(t *testing.T) {
	// Independent public tar framing exposes every raw PAX attribute, including managed-looking keys.
	ctx := context.Background()
	content := []byte("actual tar member content")
	attrs := map[string]string{
		"user.empty": "", "user.binary": string([]byte{0, 255, '\n'}),
		"acp.signature": "foreign cache", "user.acp.signature": "foreign namespaced cache",
	}
	device, options, members := tarPositionFixture(t, false, 1024, []tarPositionMember{{name: "member", data: content, attrs: attrs}})
	session, err := newTarTestReadSession(device, options)
	require.NoError(t, err)
	ref, err := session.Source(tarPositionRequest(members[0]))
	require.NoError(t, err)
	source := ref.Content
	target := &tarMetadataTarget{session: session.(*tarReadSession)}

	// The engine observes the wrapped file, filters its ordinary snapshot, and hashes the actual bytes.
	var results []transfer.Result
	engine, err := transfer.NewStream(ctx, func(values []transfer.Result) error { results = append(results, values...); return nil },
		transfer.WithHashPolicy(transfer.HashRead), transfer.SetFromDevice(DeviceOptions(AccessSequential)...), transfer.SetToDevice(DeviceOptions(AccessSequential)...))
	require.NoError(t, err)
	require.NoError(t, engine.Submit(&tarPipelineItem{source: members[0].name, content: source, target: target}))
	require.NoError(t, engine.Close())
	require.NoError(t, engine.Wait())
	require.Len(t, results, 1)
	require.NoError(t, results[0].Err)
	require.Len(t, results[0].Targets, 1)
	require.NoError(t, results[0].Targets[0].Err)
	hash := sha256.Sum256(content)
	require.Equal(t, hash[:], results[0].SHA256)
	require.Equal(t, content, target.Bytes())
	require.EqualValues(t, len(content), target.metadata.Info.Size())
	require.EqualValues(t, 0640, target.metadata.Info.Mode().Perm())
	require.EqualValues(t, 1000, target.metadata.Info.ModTime().Unix())
	require.Equal(t, map[string][]byte{"user.empty": {}, "user.binary": {0, 255, '\n'}}, target.metadata.Xattrs)

	// Successful settlement follows real tar payload/padding Close and the sole target Finish.
	require.Equal(t, 1, target.finishes)
	require.NoError(t, target.cause)
	require.False(t, target.session.active)
	require.Equal(t, members[0].end, target.session.records.offset)
	require.NoError(t, finalizeErr(session.Finalize(ctx, nil)))
}
