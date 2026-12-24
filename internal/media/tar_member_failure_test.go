package media

import (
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

func tarInventoryPaths(t *testing.T, session ReadSession) []string {
	t.Helper()
	var paths []string
	require.NoError(t, session.WalkInventory(context.Background(), nil, func(entry *InventoryEntry) error {
		paths = append(paths, entry.Path)
		return nil
	}))
	return paths
}

func TestTarSourceFailureVoidsOnlyItsMember(t *testing.T) {
	sourceErr := fmt.Errorf("%w, %w", transfer.ErrSourceRead, syscall.EIO)
	for _, algorithm := range tarTestChoices {
		for _, fixed := range []bool{false, true} {
			for _, tc := range []struct {
				name    string
				written int
			}{
				{"source error", 5000},
				{"source close error after payload", 9000},
			} {
				t.Run(fmt.Sprintf("%s/fixed=%t/%s", tarChoiceName(algorithm), fixed, tc.name), func(t *testing.T) {
					// The failed member keeps its declared size, with zeros for what could not be read, and its trailer
					// voids it.
					d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
					options := tarChoiceOptions(t, fixed, 4096, algorithm)
					s, err := newTarTestWriteSession(d, options)
					require.NoError(t, err)
					writeTarTestMember(t, s, "first.txt", tarTestText(6000, 12), nil)
					ref, w, err := openTarTestMember(t, context.Background(), s, "bad.txt", 9000)
					require.NoError(t, err)
					_, err = writeContent(w, tarTestText(tc.written, 13))
					require.NoError(t, err)
					err = w.Finish(nil, sourceErr)
					require.ErrorIs(t, err, transfer.ErrMemberSettled)
					require.ErrorIs(t, err, syscall.EIO)
					require.Nil(t, storageOf(ref), "a voided member is never published")
					require.Nil(t, storedOf(ref))

					// The archive continues: the next member and the end blocks are written normally.
					writeTarTestMember(t, s, "next.txt", []byte("next"), nil)
					result, err := s.Finalize(context.Background(), nil)
					require.NoError(t, err)
					require.NoError(t, result.Stop)
					files := tarTestCompleted(t, s, result)
					require.Len(t, files, 2)
					require.Equal(t, "first.txt", files[0].Path)
					require.Equal(t, "next.txt", files[1].Path)
					require.Greater(t, files[1].start(), files[0].end(), "the voided member lies between them")
					require.Equal(t, 1, d.marks)

					padded := append(tarTestText(tc.written, 13), make([]byte, 9000-tc.written)...)
					require.Equal(t, []tarStreamMember{
						{name: "first.txt", size: 6000, data: tarTestText(6000, 12)},
						{name: "bad.txt", size: 9000, data: padded, void: true},
						{name: "next.txt", size: 4, data: []byte("next")},
					}, tarStreamMembers(t, tarTestBytes(d)))

					// Inventory drops the voided member; the next member reads by its own locator.
					read, err := newTarTestReadSession(d, options)
					require.NoError(t, err)
					require.Equal(t, []string{"first.txt", "next.txt"}, tarInventoryPaths(t, read))
					readPositionMember(t, read, files[1].request(), []byte("next"))
					require.NoError(t, finalizeErr(read.Finalize(context.Background(), nil)))
				})
			}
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
				d.writeErrorAt, d.writeErr = 4, writeErr
			}
			s, err := newTarTestWriteSession(d, tarChoiceOptions(t, false, 512, ""))
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ref, w, err := openTarTestMember(t, ctx, s, "bad", 8<<20)
			require.NoError(t, err)
			cause := sourceErr
			switch kind {
			case "device write error":
				_, cause = writeContent(w, make([]byte, 8<<20))
				require.ErrorIs(t, cause, writeErr)
				cause = errors.Join(cause, sourceErr)
			case "cancellation":
				cancel()
			case "unsourced failure":
				cause = errors.New("hash failed")
			case "short write without a cause":
				_, err = writeContent(w, make([]byte, 1000))
				require.NoError(t, err)
				cause = nil
			}
			want := cause
			if cause == nil {
				want = io.ErrUnexpectedEOF
			}
			err = w.Finish(nil, cause)
			require.ErrorIs(t, err, want)
			require.Error(t, err)
			require.NotErrorIs(t, err, transfer.ErrMemberSettled)
			require.Nil(t, storageOf(ref))

			// Admission stays closed and nothing follows the interrupted member.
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
		})
	}
}

func TestTarVoidFitsTheMemberReservation(t *testing.T) {
	// A member reserves enough to be voided at any point, so a source failure on a full Tape still leaves an
	// archive that the closing reserve completes.
	for _, algorithm := range tarTestChoices {
		t.Run(tarChoiceName(algorithm), func(t *testing.T) {
			d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
			options := tarChoiceOptions(t, false, 4096, algorithm)
			const size = 3<<20 + 77
			options.Capacity = tarCapacityTestOptions(tarTestClosure(options) + tarTestBound(t, options, "bad.bin", size))
			s, err := newTarTestWriteSession(d, options)
			require.NoError(t, err)
			_, w, err := openTarTestMember(t, context.Background(), s, "bad.bin", size)
			require.NoError(t, err)
			_, err = writeContent(w, randomTarBytes(1<<20+5, 9))
			require.NoError(t, err)
			require.ErrorIs(t, w.Finish(nil, fmt.Errorf("%w, %w", transfer.ErrSourceRead, syscall.EIO)), transfer.ErrMemberSettled)
			result, err := s.Finalize(context.Background(), nil)
			require.NoError(t, err)
			require.NoError(t, result.Stop)
			require.Empty(t, tarTestCompleted(t, s, result))
			members := tarStreamMembers(t, tarTestBytes(d))
			require.Len(t, members, 1)
			require.True(t, members[0].void)
		})
	}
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
		options.Capacity = tarCapacityTestOptions(tarTestClosure(options) + tarTestBound(t, options, "full", 1) - 1)
		return options
	}())
	require.NoError(t, err)
	ref, err := s.Target("full", 1)
	require.NoError(t, err)
	_, err = ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "full", size: 1}}})
	require.ErrorIs(t, err, ErrTargetNoSpace)
	require.NotErrorIs(t, err, transfer.ErrMemberSettled)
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

	// The third member is published after the voided second member.
	result, err := s.Finalize(ctx, nil)
	require.NoError(t, err)
	files := tarTestCompleted(t, s, result)
	require.Len(t, files, 2)
	require.Equal(t, "third", files[1].Path)
	members := tarStreamMembers(t, tarTestBytes(d))
	require.Len(t, members, 3)
	require.Equal(t, append(bytes.Repeat([]byte("s"), 1000), make([]byte, 2000)...), members[1].data)
	require.True(t, members[1].void)
	require.Equal(t, content["third"], members[2].data)
	read, err := newTarTestReadSession(d, options)
	require.NoError(t, err)
	require.Equal(t, []string{files[0].Path, files[1].Path}, tarInventoryPaths(t, read))
}

func TestTarReadStreamContinuesPastMediumErrorMember(t *testing.T) {
	// A medium error inside the first member's payload ends that member; the engine still restores the others.
	ctx := context.Background()
	d, options, members := tarPositionFixture(t, false, 64<<10, []tarPositionMember{
		{name: "a", data: bytes.Repeat([]byte("a"), 300<<10), raw: true}, {name: "b", data: []byte("bb")}, {name: "c", data: []byte("ccc")}})
	medium := tarCommandError(tape.Sense{Key: 3, ASC: 0x11})
	d.readFailure, d.readErr = 4, medium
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
