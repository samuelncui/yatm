package media

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

type tarStreamMember struct {
	name string
	size int64
	data []byte
	void bool
	pax  map[string]string
}

// tarStreamMembers parses the content Tape file with the standard reader, as a public extractor would.
func tarStreamMembers(t *testing.T, d *tarTestDevice) []tarStreamMember {
	t.Helper()
	reader := tar.NewReader(bytes.NewReader(tarTestBytes(d)))
	var members []tarStreamMember
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return members
		}
		require.NoError(t, err)
		data, err := io.ReadAll(reader)
		require.NoError(t, err)
		_, void := header.PAXRecords[tarVoidRecord]
		members = append(members, tarStreamMember{name: header.Name, size: header.Size, data: data, void: void, pax: header.PAXRecords})
	}
}

func tarInventoryPaths(t *testing.T, session ReadSession) []string {
	t.Helper()
	var paths []string
	require.NoError(t, session.WalkInventory(context.Background(), func(entry *InventoryEntry) error {
		paths = append(paths, entry.Path)
		return nil
	}))
	return paths
}

func TestTarSourceFailurePadsAndVoidsOnlyItsMember(t *testing.T) {
	sourceErr := fmt.Errorf("%w, %w", transfer.ErrSourceRead, syscall.EIO)
	for _, fixed := range []bool{false, true} {
		for _, tc := range []struct {
			name    string
			written int
			cause   error
			want    error
		}{
			{"source error", 1000, sourceErr, syscall.EIO},
			{"source close error after payload", 3000, sourceErr, syscall.EIO},
		} {
			t.Run(fmt.Sprintf("fixed=%t/%s", fixed, tc.name), func(t *testing.T) {
				// GNU tar style: the failed member keeps its declared size, then a same-name marker voids it.
				d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
				options := tarTestOptions(t, fixed, 4096)
				s, err := newTarTestWriteSession(d, options)
				require.NoError(t, err)
				writeTarTestMember(t, s, "first", []byte("first"), nil)
				ref, err := s.Target("bad", 3000)
				require.NoError(t, err)
				w, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarTestInfo{name: "bad", size: 3000}})
				require.NoError(t, err)
				_, err = w.Write(bytes.Repeat([]byte("x"), tc.written))
				require.NoError(t, err)
				err = w.Finish(tc.cause)
				require.ErrorIs(t, err, transfer.ErrMemberSettled)
				require.ErrorIs(t, err, tc.want)
				require.Nil(t, storageOf(ref), "a voided member is never published")

				// The archive continues: the next member and the trailer are written normally.
				writeTarTestMember(t, s, "next", []byte("next"), nil)
				result, err := s.Finalize(context.Background(), nil)
				require.NoError(t, err)
				require.NoError(t, result.Stop)
				files := tarTestCompleted(t, s, result)
				require.Len(t, files, 2)
				require.Equal(t, "first", files[0].Path)
				require.Equal(t, "next", files[1].Path)
				require.Equal(t, 1, d.marks)

				members := tarStreamMembers(t, d)
				require.Len(t, members, 4)
				bad := "bad"
				padded := append(bytes.Repeat([]byte("x"), tc.written), make([]byte, 3000-tc.written)...)
				require.Equal(t, tarStreamMember{name: bad, size: 3000, data: padded}, tarStreamMember{name: members[1].name, size: members[1].size, data: members[1].data})
				require.False(t, members[1].void)
				require.Equal(t, bad, members[2].name)
				require.Zero(t, members[2].size)
				require.Equal(t, "1", members[2].pax[tarVoidRecord])
				require.False(t, members[3].void)

				// Inventory drops the padded member and its marker; the next member reads by its own locator.
				read, err := newTarTestReadSession(d, options)
				require.NoError(t, err)
				require.Equal(t, []string{files[0].Path, files[1].Path}, tarInventoryPaths(t, read))
				readPositionMember(t, read, ReadRequest{Path: files[1].Path, Storage: files[1].Storage}, []byte("next"))
				require.NoError(t, finalizeErr(read.Finalize(context.Background(), nil)))
			})
		}
	}
}

func TestTarTargetFailureStillStopsArchive(t *testing.T) {
	sourceErr := fmt.Errorf("%w, %w", transfer.ErrSourceRead, syscall.EIO)
	writeErr := errors.New("injected device write error")
	for _, kind := range []string{"device write error", "cancellation", "unsourced failure", "short write without a cause"} {
		t.Run(kind, func(t *testing.T) {
			// A failure on the Tape side, a cancellation, an untagged cause or a member that ends early
			// without one still ends the archive.
			d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
			if kind == "device write error" {
				d.writeErrorAt, d.writeErr = 4, writeErr // after the three-block PAX header chain
			}
			s, err := newTarTestWriteSession(d, tarTestOptions(t, false, 512))
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ref, err := s.Target("bad", 3000)
			require.NoError(t, err)
			w, err := ref.Content.Open(ctx, transfer.ContentMetadata{Info: tarTestInfo{name: "bad", size: 3000}})
			require.NoError(t, err)
			cause := sourceErr
			switch kind {
			case "device write error":
				_, cause = w.Write(make([]byte, 1000))
				require.ErrorIs(t, cause, writeErr)
				cause = errors.Join(cause, sourceErr)
			case "cancellation":
				cancel()
			case "unsourced failure":
				cause = errors.New("hash failed")
			case "short write without a cause":
				_, err = w.Write(make([]byte, 1000))
				require.NoError(t, err)
				cause = nil
			}
			want := cause
			if cause == nil {
				want = io.ErrUnexpectedEOF
			}
			err = w.Finish(cause)
			require.ErrorIs(t, err, want)
			require.Error(t, err)
			require.NotErrorIs(t, err, transfer.ErrMemberSettled)
			require.Nil(t, storageOf(ref))

			// Admission stays closed and no marker or trailer follows the interrupted member.
			ref, err = s.Target("later", 1)
			require.NoError(t, err)
			_, err = ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarTestInfo{name: "later", size: 1}})
			require.Error(t, err)
			require.NotErrorIs(t, err, transfer.ErrMemberSettled)
			result, err := s.Finalize(context.Background(), cause)
			if kind == "device write error" {
				require.ErrorIs(t, err, ErrFinalizeUnusable)
				return
			}
			require.NoError(t, err)
			require.ErrorIs(t, result.Stop, want)
			require.Empty(t, tarTestCompleted(t, s, result))
			require.Equal(t, 1, d.marks)
			for _, record := range d.records {
				require.NotContains(t, string(record.data), tarVoidRecord)
			}
		})
	}
}

func TestTarVoidMarkerReservationFailureStops(t *testing.T) {
	// The member's own reservation fits exactly; the marker's header chain does not.
	d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
	options := tarTestOptions(t, false, 4096)
	options.Capacity = tarCapacityTestOptions(4992 + 1088)
	s, err := newTarTestWriteSession(d, options)
	require.NoError(t, err)
	ref, err := s.Target("bad", 1)
	require.NoError(t, err)
	w, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "bad", size: 1}}})
	require.NoError(t, err)
	cause := fmt.Errorf("%w, %w", transfer.ErrSourceRead, syscall.EIO)
	err = w.Finish(cause)
	require.ErrorIs(t, err, cause)
	require.ErrorIs(t, err, ErrTargetNoSpace)
	require.NotErrorIs(t, err, transfer.ErrMemberSettled)
	require.Nil(t, storageOf(ref))

	// The stop discards the buffered padded member instead of completing it without a marker.
	result, err := s.Finalize(context.Background(), nil)
	require.NoError(t, err)
	require.ErrorIs(t, result.Stop, cause)
	require.Empty(t, tarTestCompleted(t, s, result))
	require.Zero(t, d.writes)
	require.Equal(t, 1, d.marks)
}

func TestTarHeaderRefusalEndsOnlyItsMember(t *testing.T) {
	file := tarTestInfo{name: "file"}
	for _, tc := range []struct {
		name string
		open func(*tarTestWriteSession) (transfer.ContentWriter, error)
	}{
		{"unsupported path", func(s *tarTestWriteSession) (transfer.ContentWriter, error) {
			target := &tarContentTarget{session: s.tarWriteSession, path: "bad\x00name"}
			return target.Open(context.Background(), transfer.ContentMetadata{Info: file})
		}},
		{"xattr name", func(s *tarTestWriteSession) (transfer.ContentWriter, error) {
			ref, err := s.Target("xattr", 0)
			require.NoError(t, err)
			return ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: file, Xattrs: map[string][]byte{"bad=name": {}}})
		}},
		{"header envelope", func(s *tarTestWriteSession) (transfer.ContentWriter, error) {
			ref, err := s.Target("large", 0)
			require.NoError(t, err)
			return ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: file, Xattrs: map[string][]byte{"user.huge": make([]byte, 1<<20+1)}})
		}},
		{"non-regular metadata", func(s *tarTestWriteSession) (transfer.ContentWriter, error) {
			ref, err := s.Target("missing", 0)
			require.NoError(t, err)
			return ref.Content.Open(context.Background(), transfer.ContentMetadata{})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A refusal before the first header byte leaves the archive open for the next member.
			d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
			options := tarTestOptions(t, false, 4096)
			s, err := newTarTestWriteSession(d, options)
			require.NoError(t, err)
			_, err = tc.open(s)
			require.ErrorIs(t, err, transfer.ErrMemberSettled)
			writeTarTestMember(t, s, "next", []byte("next"), nil)
			result, err := s.Finalize(context.Background(), nil)
			require.NoError(t, err)
			files := tarTestCompleted(t, s, result)
			require.Len(t, files, 1)
			read, err := newTarTestReadSession(d, options)
			require.NoError(t, err)
			require.Equal(t, []string{files[0].Path}, tarInventoryPaths(t, read))
		})
	}

	// A capacity refusal closes admission instead of settling the member.
	s, err := newTarTestWriteSession(&tarTestDevice{}, func() TarSessionOptions {
		options := tarTestOptions(t, false, 4096)
		options.Capacity = tarCapacityTestOptions(1344)
		return options
	}())
	require.NoError(t, err)
	ref, err := s.Target("full", 1)
	require.NoError(t, err)
	_, err = ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "full", size: 1}}})
	require.ErrorIs(t, err, ErrTargetNoSpace)
	require.NotErrorIs(t, err, transfer.ErrMemberSettled)
}

func TestTarInventoryRejectsOrphanVoidMarker(t *testing.T) {
	marker := func(name string, size int64) *tar.Header {
		return &tar.Header{Name: name, Typeflag: tar.TypeReg, Format: tar.FormatPAX, Size: size, Mode: 0640,
			PAXRecords: map[string]string{tarVoidRecord: "1"}}
	}
	member := &tar.Header{Name: "a", Typeflag: tar.TypeReg, Format: tar.FormatPAX, Size: 1, Mode: 0640}
	for _, tc := range []struct {
		name    string
		headers []*tar.Header
	}{
		{"first member", []*tar.Header{marker("a", 0)}},
		{"different name", []*tar.Header{member, marker("b", 0)}},
		{"repeated marker", []*tar.Header{member, marker("a", 0), marker("a", 0)}},
		{"nonzero size", []*tar.Header{member, marker("a", 1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A marker voids only the member immediately before it; any other placement is a framing error.
			var archive bytes.Buffer
			writer := tar.NewWriter(&archive)
			for _, header := range tc.headers {
				require.NoError(t, writer.WriteHeader(header))
				_, err := writer.Write(make([]byte, header.Size))
				require.NoError(t, err)
			}
			require.NoError(t, writer.Close())
			record := append(archive.Bytes(), make([]byte, 16<<10-archive.Len())...)
			d := &tarTestDevice{records: []tarTestRecord{{mark: true}, {data: record}, {mark: true}}}
			read, err := newTarTestReadSession(d, tarTestOptions(t, false, 16<<10))
			require.NoError(t, err)
			emitted := 0
			err = read.WalkInventory(context.Background(), func(*InventoryEntry) error { emitted++; return nil })
			require.ErrorContains(t, err, "void marker")
			require.Zero(t, emitted)
		})
	}
}

// tarStreamItem is a transfer item with one target; a nil content target selects a native path.
type tarStreamItem struct {
	source, name string
	content      transfer.ContentSource
	target       transfer.ContentTarget
}

func (i *tarStreamItem) Source() string                        { return i.source }
func (i *tarStreamItem) Targets() []string                     { return []string{i.name} }
func (i *tarStreamItem) ContentSource() transfer.ContentSource { return i.content }
func (i *tarStreamItem) ContentTargets() []transfer.ContentTarget {
	return []transfer.ContentTarget{i.target}
}

// tarGatedTarget opens its member only once open is closed. Members run one at a time, so it keeps
// every later member unread until then.
type tarGatedTarget struct {
	transfer.ContentTarget
	open <-chan struct{}
}

func (t tarGatedTarget) Open(ctx context.Context, metadata transfer.ContentMetadata) (transfer.ContentWriter, error) {
	<-t.open
	return t.ContentTarget.Open(ctx, metadata)
}

func tarStreamResults(t *testing.T, engine *transfer.StreamCopyer, results map[string]transfer.Result, items ...*tarStreamItem) {
	t.Helper()
	for _, item := range items {
		require.NoError(t, engine.Submit(item))
	}
	require.NoError(t, engine.Close())
	require.NoError(t, engine.Wait())
	require.Len(t, results, len(items))
}

func tarResultErr(result transfer.Result) error {
	err := result.Err
	for _, target := range result.Targets {
		err = errors.Join(err, target.Err)
	}
	return err
}

func TestTarWriteStreamContinuesAfterNativeSourceFailure(t *testing.T) {
	// The second original shrinks after the engine observed its size, so its read ends short of the header.
	ctx := context.Background()
	d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
	options := tarTestOptions(t, false, 4096)
	s, err := newTarTestWriteSession(d, options)
	require.NoError(t, err)
	root := t.TempDir()
	// The first original fills the buffer memory, so the second is not read ahead of its target.
	content := map[string][]byte{"first": make([]byte, transfer.MinBufferMemory+1), "second": bytes.Repeat([]byte("s"), 3000), "third": []byte("third")}
	var items []*tarStreamItem
	for _, name := range []string{"first", "second", "third"} {
		path := filepath.Join(root, name)
		require.NoError(t, os.WriteFile(path, content[name], 0600))
		ref, err := s.Target(name, int64(len(content[name])))
		require.NoError(t, err)
		items = append(items, &tarStreamItem{source: path, name: name, target: ref.Content})
	}
	second := items[1].source
	// The first member opens only after the second original shrinks, so the second cannot be read
	// before that, while Submit has already recorded its full size.
	open := make(chan struct{})
	items[0].target = tarGatedTarget{ContentTarget: items[0].target, open: open}

	results := make(map[string]transfer.Result)
	engine, err := transfer.NewStream(ctx, func(values []transfer.Result) error {
		for _, value := range values {
			results[value.Job.Source()] = value
		}
		return nil
	}, transfer.WithHashPolicy(transfer.HashRead), transfer.SetToDevice(DeviceOptions(AccessSequential)...), transfer.WithBufferMemory(transfer.MinBufferMemory))
	require.NoError(t, err)
	for _, item := range items {
		require.NoError(t, engine.Submit(item))
	}
	require.NoError(t, os.Truncate(second, 1000))
	close(open)
	require.NoError(t, engine.Close())
	require.Len(t, results, len(items))
	require.NoError(t, tarResultErr(results[items[0].source]))
	failed := tarResultErr(results[second])
	require.ErrorIs(t, failed, transfer.ErrSourceRead)
	require.ErrorIs(t, failed, transfer.ErrMemberSettled)
	require.NoError(t, tarResultErr(results[items[2].source]))

	// The third member is published after the padded, voided second member.
	result, err := s.Finalize(ctx, nil)
	require.NoError(t, err)
	files := tarTestCompleted(t, s, result)
	require.Len(t, files, 2)
	require.Equal(t, "third", files[1].Path)
	members := tarStreamMembers(t, d)
	require.Len(t, members, 4)
	require.Equal(t, append(bytes.Repeat([]byte("s"), 1000), make([]byte, 2000)...), members[1].data)
	require.True(t, members[2].void)
	require.Equal(t, content["third"], members[3].data)
	read, err := newTarTestReadSession(d, options)
	require.NoError(t, err)
	require.Equal(t, []string{files[0].Path, files[1].Path}, tarInventoryPaths(t, read))
}

func TestTarReadStreamContinuesPastMediumErrorMember(t *testing.T) {
	// A medium error inside the first member's payload ends that member; the engine still restores the others.
	ctx := context.Background()
	d, options, members := tarPositionFixture(t, false, 512, []tarPositionMember{
		{name: "a", data: bytes.Repeat([]byte("a"), 1200)}, {name: "b", data: []byte("bb")}, {name: "c", data: []byte("ccc")}})
	medium := tarCommandError(tape.Sense{Key: 3, ASC: 0x11})
	d.readFailure, d.readErr = 3, medium
	session, err := newTarTestReadSession(d, options)
	require.NoError(t, err)
	root := t.TempDir()
	var items []*tarStreamItem
	for _, member := range members {
		ref, err := session.Source(tarPositionRequest(member))
		require.NoError(t, err)
		items = append(items, &tarStreamItem{source: member.name, name: filepath.Join(root, filepath.Base(member.name)), content: ref.Content})
	}
	results := make(map[string]transfer.Result)
	engine, err := transfer.NewStream(ctx, func(values []transfer.Result) error {
		for _, value := range values {
			results[value.Job.Source()] = value
		}
		return nil
	}, transfer.WithHashPolicy(transfer.HashRead), transfer.SetFromDevice(DeviceOptions(AccessSequential)...))
	require.NoError(t, err)
	tarStreamResults(t, engine, results, items...)

	failed := tarResultErr(results[members[0].name])
	require.ErrorIs(t, failed, transfer.ErrSourceRead)
	require.ErrorIs(t, failed, transfer.ErrMemberSettled)
	require.ErrorIs(t, failed, medium)
	require.True(t, tape.IsMediumError(failed))
	_, err = os.Stat(items[0].name)
	require.ErrorIs(t, err, fs.ErrNotExist)
	for i, member := range members[1:] {
		require.NoError(t, tarResultErr(results[member.name]))
		data, err := os.ReadFile(items[i+1].name)
		require.NoError(t, err)
		require.Equal(t, member.data, data)
	}
	require.Equal(t, []uint64{tarPositionObject(options, members[1].start)}, d.locates)
	require.NoError(t, finalizeErr(session.Finalize(ctx, nil)))
}
