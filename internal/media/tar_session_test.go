package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"testing"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/transfer/framedtar"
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
		if _, err := writeContent(w, []byte("x")); err != nil {
			t.Fatal(err)
		}
		if err := w.Finish(nil, nil); err != nil {
			t.Fatal(err)
		}
		result, err := s.Finalize(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		file := tarTestCompleted(t, s, result)[0]
		read, _ := newTarTestReadSession(d, options)
		source, _ := read.Source(file.request())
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
				options := tarChoiceOptions(t, fixed, 4096, "")
				cleanups := 0
				options.Release = func(context.Context) error { cleanups++; return nil }
				s, err := newTarTestWriteSession(d, options)
				require.NoError(t, err)
				writeTarTestMember(t, s, "first", make([]byte, 2048), nil)
				_, w, err := openTarTestMember(t, context.Background(), s, "tail", 8<<20)
				require.NoError(t, err)

				// Settle the submitted record, stop admission and discard every provisional publication.
				_, cause := writeContent(w, make([]byte, 8<<20))
				require.ErrorIs(t, cause, tc.err)
				require.Error(t, w.Finish(nil, cause))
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

func TestTarEndBlocksWarningStopsFurtherWrites(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		// Only the end of the archive forces this record; a qualified EW still proves the member.
		d := &tarTestDevice{warningAt: 1}
		s, err := newTarTestWriteSession(d, tarTestOptions(t, fixed, 4096))
		if err != nil {
			t.Fatal(err)
		}
		writeTarTestMember(t, s, "first", []byte("saved"), nil)
		s.settle()
		if d.writes != 0 {
			t.Fatal("fixture wrote before the end blocks")
		}
		result, err := s.Finalize(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(tarTestCompleted(t, s, result)) != 1 || d.writes != 1 || d.marks != 1 {
			t.Fatalf("end blocks warning completion writes=%d marks=%d", d.writes, d.marks)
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

func TestTarCancelAfterHeaderWritesOnlyTheFilemark(t *testing.T) {
	// Cancellation after a header admits neither the payload nor the buffered suffix or end blocks, and a
	// source failure that follows it voids nothing.
	for _, cause := range []error{nil, fmt.Errorf("%w, stopped", transfer.ErrSourceRead)} {
		d := &tarTestDevice{}
		s, err := newTarTestWriteSession(d, tarTestOptions(t, false, 4096))
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		_, w, err := openTarTestMember(t, ctx, s, "cancelled", 1)
		require.NoError(t, err)
		cancel()
		cause = errors.Join(context.Canceled, cause)
		err = w.Finish(nil, cause)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, transfer.ErrMemberSettled)

		// Cancellation writes only the closing filemark; the interrupted member is never confirmed.
		result, err := s.Finalize(context.Background(), cause)
		require.NoError(t, err)
		require.ErrorIs(t, result.Stop, context.Canceled)
		require.Empty(t, tarTestCompleted(t, s, result))
		require.Zero(t, d.writes)
		require.Equal(t, 1, d.marks)
	}
}

func TestTarReadCountsNoMemberBeforeItsTrailerVerifies(t *testing.T) {
	for _, algorithm := range tarTestChoices {
		t.Run(tarChoiceName(algorithm), func(t *testing.T) {
			// The last frame of a member longer than one holds its trailer. Damage there leaves every content byte
			// readable but fails the member, by its Read and by its Close.
			d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
			options := tarChoiceOptions(t, false, 64<<10, algorithm)
			s, err := newTarTestWriteSession(d, options)
			require.NoError(t, err)
			content := tarTestText(compression.MinFrameBytes-1536, 70) // the trailer starts the second frame
			writeTarTestMember(t, s, "file.txt", content, nil)
			writeTarTestMember(t, s, "next.txt", []byte("next"), nil)
			result, err := s.Finalize(context.Background(), nil)
			require.NoError(t, err)
			files := tarTestCompleted(t, s, result)
			require.Len(t, files, 2)
			tarFlipByte(d, files[0].end()-1)

			read, err := newTarTestReadSession(d, options)
			require.NoError(t, err)
			source, err := read.Source(files[0].request())
			require.NoError(t, err)
			r, err := source.Content.Open(context.Background())
			require.NoError(t, err)
			actual := make([]byte, len(content))
			_, err = io.ReadFull(r, actual)
			require.NoError(t, err)
			require.True(t, bytes.Equal(content, actual))
			_, err = r.Read(make([]byte, 1))
			require.ErrorIs(t, err, compression.ErrCorrupt)
			require.ErrorIs(t, err, transfer.ErrMemberSettled)
			require.True(t, IsDecodeFailure(err))
			var damage *framedtar.DamageError
			require.ErrorAs(t, err, &damage)
			require.Equal(t, *files[0].StoredSize, int64(damage.Frame.End), "the failure names the damaged frame")
			err = r.Close()
			require.ErrorIs(t, err, transfer.ErrMemberSettled)

			// The lane goes on to the next member.
			readPositionMember(t, read, files[1].request(), []byte("next"))
		})
	}
}

func TestTarReadRefusesAVoidedMember(t *testing.T) {
	// No record addresses a voided member; a locator that does stops the lane instead of returning zeros.
	d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
	options := tarTestOptions(t, false, 4096)
	s, err := newTarTestWriteSession(d, options)
	require.NoError(t, err)
	_, w, err := openTarTestMember(t, context.Background(), s, "bad", 600)
	require.NoError(t, err)
	require.ErrorIs(t, w.Finish(nil, fmt.Errorf("%w, gone", transfer.ErrSourceRead)), transfer.ErrMemberSettled)
	extent, ok := s.last.Extent()
	require.True(t, ok)
	_, err = s.Finalize(context.Background(), nil)
	require.NoError(t, err)

	read, err := newTarTestReadSession(d, options)
	require.NoError(t, err)
	stored := int64(extent.Size())
	source, err := read.Source(ReadRequest{Path: "bad", Storage: tarStorage(1, extent.Start), StoredSize: &stored})
	require.NoError(t, err)
	r, err := source.Content.Open(context.Background())
	require.NoError(t, err)
	_, err = io.ReadAll(r)
	require.NoError(t, err)
	err = r.Close()
	require.ErrorContains(t, err, "voided")
	require.NotErrorIs(t, err, transfer.ErrMemberSettled)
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

func (t *tarMetadataTarget) WriteOwned(p []byte, release func()) error {
	defer release()
	_, err := t.Write(p)
	return err
}

func (t *tarMetadataTarget) Finish(_ []byte, cause error) error {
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
