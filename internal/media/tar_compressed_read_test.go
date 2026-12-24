package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type tarCompressedMember struct {
	name  string
	data  []byte
	attrs map[string][]byte
}

// writeTarTestFile appends one Tape file to d with the real writer and returns its published members
// and their stored sizes. Compression nil writes plain tar.
func writeTarTestFile(t *testing.T, d *tarTestDevice, file uint64, recordBytes int, compressed *Compression,
	members []tarCompressedMember,
) ([]*CompletedFile, []*int64) {
	t.Helper()
	options := tarTestOptions(t, false, recordBytes)
	options.TapeFile, options.Compression = file, compressed
	_, options.Offset = d.fileStart(file)
	s, err := newTarTestWriteSession(d, options)
	require.NoError(t, err)
	for _, member := range members {
		writeTarTestMember(t, s, member.name, member.data, member.attrs)
	}
	result, err := s.Finalize(context.Background(), nil)
	require.NoError(t, err)
	files := tarTestCompleted(t, s, result)
	require.Len(t, files, len(members))
	stored := make([]*int64, len(s.targets))
	for i, target := range s.targets {
		stored[i] = storedOf(target.ref)
	}
	return files, stored
}

func tarTestCompression(algorithm compression.Algorithm) *Compression {
	return &Compression{Rule: compression.NewRule(algorithm, true, compression.BuiltinExclusions(), nil),
		Stream: compression.StreamOptions{Algorithm: algorithm, Workers: 2}}
}

func tarInventory(t *testing.T, session ReadSession) []*InventoryEntry {
	t.Helper()
	var entries []*InventoryEntry
	require.NoError(t, session.WalkInventory(context.Background(), func(entry *InventoryEntry) error {
		entries = append(entries, entry)
		return nil
	}))
	return entries
}

func TestTarCompressedRoundTrip(t *testing.T) {
	members := []tarCompressedMember{
		{name: "notes.txt", data: tarTestText(64<<10, 20), attrs: map[string][]byte{"user.empty": {}, "user.binary": {0, '\n', 255}}},
		{name: "small.txt", data: []byte("small")},
		{name: "photo.jpg", data: randomTarBytes(20000, 21)},
		{name: "empty", data: nil},
		{name: "large.log", data: tarTestText(compression.ChunkBytes+70000, 22)},
	}
	for _, algorithm := range tarTestAlgorithms {
		for _, fixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fixed=%t", algorithm, fixed), func(t *testing.T) {
				d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
				options := tarCompressedOptions(t, fixed, 16<<10, algorithm)
				s, err := newTarTestWriteSession(d.tarTestDevice, options)
				require.NoError(t, err)
				for _, member := range members {
					writeTarTestMember(t, s, member.name, member.data, member.attrs)
				}
				result, err := s.Finalize(context.Background(), nil)
				require.NoError(t, err)
				files := tarTestCompleted(t, s, result)
				require.Len(t, files, len(members))

				// Selected reads in any order, with LOCATE and with the sequential ladder, decode the
				// member and verify that its frames end at its locator.
				for _, navigator := range []bool{true, false} {
					read := options
					if navigator {
						read.Navigator = d
					}
					session, err := newTarTestReadSession(d, read)
					require.NoError(t, err)
					for _, index := range []int{2, 0, 4, 1, 3, 0} {
						metadata := readPositionMember(t, session, ReadRequest{Path: files[index].Path, Storage: files[index].Storage}, members[index].data)
						for name, value := range members[index].attrs {
							require.Equal(t, value, metadata.Xattrs[name], "attribute %s", name)
						}
					}
					require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))
				}

				// Inventory without Library records finds the same extents and stored sizes.
				session, err := newTarTestReadSession(d, options)
				require.NoError(t, err)
				entries := tarInventory(t, session)
				require.Len(t, entries, len(members))
				for i, entry := range entries {
					require.Equal(t, files[i].Path, entry.Path)
					require.True(t, proto.Equal(files[i].Storage, entry.Storage), "member %d", i)
					require.Equal(t, storedOf(s.targets[i].ref), entry.StoredSize)
					require.Equal(t, int64(len(members[i].data)), entry.Info.Size())
				}
			})
		}
	}
}

func TestTarCompressedAndPlainTapeFilesShareATape(t *testing.T) {
	// APPEND may write plain and compressed Tape files in any order; each is read by its own first bytes.
	d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
	content := func(file int) []tarCompressedMember {
		return []tarCompressedMember{
			{name: "a.txt", data: tarTestText(5000+file, uint64(30+file))},
			{name: "b.bin", data: randomTarBytes(3000, uint64(40+file))},
		}
	}
	var files []*CompletedFile
	var stored []*int64
	var data [][]byte
	for file, compressed := range []*Compression{nil, tarTestCompression(compression.LZ4), nil, tarTestCompression(compression.Zstd)} {
		written, sizes := writeTarTestFile(t, d.tarTestDevice, uint64(file+1), 1024, compressed, content(file))
		files, stored = append(files, written...), append(stored, sizes...)
		for _, member := range content(file) {
			data = append(data, member.data)
		}
	}
	for i, size := range stored {
		require.Equal(t, i/2%2 == 1, size != nil, "member %d", i)
	}

	// Without LOCATE, SPACE over records reaches a later Tape file and REWIND then SPACE an earlier one;
	// LOCATE reaches each directly. Either way only the selected member's own Tape file is read, although
	// compressed members start inside records.
	for _, navigator := range []bool{false, true} {
		options := tarTestOptions(t, false, 1024)
		if navigator {
			options.Navigator = d
		}
		session, err := newTarTestReadSession(d, options)
		require.NoError(t, err)
		d.trace = nil
		for _, index := range []int{7, 2, 5, 0, 3, 6} {
			traced := len(d.trace)
			readPositionMember(t, session, ReadRequest{Path: files[index].Path, Storage: files[index].Storage}, data[index])
			tarReadsInside(t, d, traced, files[index].Storage.Metadata.GetTar().TapeFile)
		}
		motion := strings.Join(d.trace, ",")
		require.Equal(t, navigator, !strings.Contains(motion, "SPACE"))
		require.Equal(t, navigator, strings.Contains(motion, "LOCATE"))
		require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))
	}

	session, err := newTarTestReadSession(d, tarTestOptions(t, false, 1024))
	require.NoError(t, err)
	entries := tarInventory(t, session)
	require.Len(t, entries, len(files))
	for i, entry := range entries {
		require.True(t, proto.Equal(files[i].Storage, entry.Storage))
		require.Equal(t, stored[i], entry.StoredSize)
	}
}

func TestTarCompressedInventoryVoidAndTruncatedTail(t *testing.T) {
	for _, algorithm := range tarTestAlgorithms {
		t.Run(string(algorithm), func(t *testing.T) {
			// A voided member and its marker drop out, and so does a tail cut at early warning.
			write := func(warningAt int) (*tarTestDevice, *tarTestWriteSession) {
				d := &tarTestDevice{records: []tarTestRecord{{mark: true}}, warningAt: warningAt}
				s, err := newTarTestWriteSession(d, tarCompressedOptions(t, false, 4096, algorithm))
				require.NoError(t, err)
				writeTarTestMember(t, s, "first.txt", tarTestText(6000, 50), nil)
				ref, err := s.Target("bad.txt", 9000)
				require.NoError(t, err)
				w, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarTestInfo{name: "bad.txt", size: 9000}})
				require.NoError(t, err)
				_, err = w.Write(tarTestText(5000, 51))
				require.NoError(t, err)
				require.ErrorIs(t, w.Finish(fmt.Errorf("%w, %w", transfer.ErrSourceRead, syscall.EIO)), transfer.ErrMemberSettled)
				writeTarTestMember(t, s, "next.txt", tarTestText(7000, 52), nil)
				ref, err = s.Target("tail.bin", 100000)
				require.NoError(t, err)
				w, err = ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarTestInfo{name: "tail.bin", size: 100000}})
				require.NoError(t, err)
				_, err = w.Write(randomTarBytes(100000, 53))
				err = errors.Join(err, w.Finish(err))
				result, finalizeErr := s.Finalize(context.Background(), err)
				require.NoError(t, finalizeErr)
				if warningAt != 0 {
					require.ErrorIs(t, result.Stop, ErrTargetNoSpace)
				}
				return d, s
			}

			// Cut inside the tail member, a few records after its first frame.
			_, complete := write(0)
			tail := storageOf(complete.targets[3].ref).Metadata.GetTar()
			d, s := write(int(tail.OffsetBytes/4096) + 3)
			cut := storageOf(s.targets[3].ref).Metadata.GetTar()
			require.Greater(t, cut.EndOffsetBytes, uint64(len(tarTestBytes(d))), "the tail member was cut")

			session, err := newTarTestReadSession(d, tarCompressedOptions(t, false, 4096, algorithm))
			require.NoError(t, err)
			entries := tarInventory(t, session)
			require.Equal(t, []string{"first.txt", "next.txt"},
				[]string{entries[0].Path, entries[len(entries)-1].Path})
			require.Len(t, entries, 2)
			for _, entry := range entries {
				locator := entry.Storage.Metadata.GetTar()
				require.Equal(t, int64(locator.EndOffsetBytes-locator.OffsetBytes), *entry.StoredSize)
			}
			readPositionMember(t, session, ReadRequest{Path: entries[1].Path, Storage: entries[1].Storage}, tarTestText(7000, 52))
		})
	}
}

// tarFlipByte changes one byte of a device's recorded data at a byte offset from BOT.
func tarFlipByte(d *tarTestDevice, offset uint64) {
	for i := range d.records {
		if size := uint64(len(d.records[i].data)); offset < size {
			d.records[i].data[offset] ^= 0x5a
			return
		} else {
			offset -= size
		}
	}
}

func TestTarCompressedDecodeFailureEndsOnlyItsMember(t *testing.T) {
	for _, algorithm := range tarTestAlgorithms {
		for _, layout := range []string{"LOCATE", "same Tape file without LOCATE", "later Tape file without LOCATE"} {
			t.Run(fmt.Sprintf("%s/%s", algorithm, layout), func(t *testing.T) {
				// A damaged frame fails only its member; the next member is reached by its own locator.
				d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
				members := []tarCompressedMember{
					{name: "a.txt", data: tarTestText(20000, 60)},
					{name: "b.txt", data: tarTestText(80000, 61)},
					{name: "c.txt", data: tarTestText(20000, 62)},
				}
				files, _ := writeTarTestFile(t, d.tarTestDevice, 1, 1024, tarTestCompression(algorithm), members)
				if layout == "later Tape file without LOCATE" {
					later, _ := writeTarTestFile(t, d.tarTestDevice, 2, 1024, tarTestCompression(algorithm), members[2:])
					files[2] = later[0]
				}
				damaged := files[1].Storage.Metadata.GetTar()
				tarFlipByte(d.tarTestDevice, (damaged.OffsetBytes+damaged.EndOffsetBytes)/2)

				options := tarTestOptions(t, false, 1024)
				if layout == "LOCATE" {
					options.Navigator = d
				}
				session, err := newTarTestReadSession(d, options)
				require.NoError(t, err)
				readPositionMember(t, session, ReadRequest{Path: files[0].Path, Storage: files[0].Storage}, members[0].data)

				source, err := session.Source(ReadRequest{Path: files[1].Path, Storage: files[1].Storage})
				require.NoError(t, err)
				reader, err := source.Content.Open(context.Background())
				if err == nil {
					_, err = io.ReadAll(reader)
					err = errors.Join(err, reader.Close())
				}
				require.ErrorIs(t, err, compression.ErrCorrupt)
				require.ErrorIs(t, err, transfer.ErrMemberSettled)
				require.False(t, tape.IsMediumError(err))
				require.NotErrorIs(t, err, syscall.EIO)
				require.NotErrorIs(t, err, ErrReadUnavailable)

				readPositionMember(t, session, ReadRequest{Path: files[2].Path, Storage: files[2].Storage}, members[2].data)
				require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))
			})
		}
	}
}

func TestTarCompressedEarlierFileDamageSparesTheSelectedMember(t *testing.T) {
	// Frame damage in an earlier Tape file belongs to no selected member: SPACE passes over that file
	// without reading it and the member in the later file still reads.
	for _, algorithm := range tarTestAlgorithms {
		t.Run(string(algorithm), func(t *testing.T) {
			d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
			earlier := []tarCompressedMember{{name: "a.txt", data: tarTestText(20000, 90)}, {name: "b.txt", data: tarTestText(20000, 91)}}
			first, _ := writeTarTestFile(t, d.tarTestDevice, 1, 1024, tarTestCompression(algorithm), earlier)
			later := []tarCompressedMember{{name: "c.txt", data: tarTestText(20000, 92)}}
			second, _ := writeTarTestFile(t, d.tarTestDevice, 2, 1024, tarTestCompression(algorithm), later)
			tarFlipByte(d.tarTestDevice, first[1].Storage.Metadata.GetTar().OffsetBytes)

			session, err := newTarTestReadSession(d, tarTestOptions(t, false, 1024))
			require.NoError(t, err)
			readPositionMember(t, session, ReadRequest{Path: second[0].Path, Storage: second[0].Storage}, later[0].data)
			require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))
		})
	}
}

func TestTarCompressedReadThroughTransferContinuesPastDamage(t *testing.T) {
	// The engine restores every member but the damaged one, which fails as damage rather than an I/O error.
	ctx := context.Background()
	d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
	members := []tarCompressedMember{
		{name: "a.txt", data: tarTestText(30000, 70)}, {name: "b.txt", data: tarTestText(30000, 71)}, {name: "c.txt", data: []byte("c")},
	}
	files, _ := writeTarTestFile(t, d.tarTestDevice, 1, 4096, tarTestCompression(compression.Zstd), members)
	damaged := files[0].Storage.Metadata.GetTar()
	tarFlipByte(d.tarTestDevice, damaged.OffsetBytes+(damaged.EndOffsetBytes-damaged.OffsetBytes)*3/4)
	options := tarTestOptions(t, false, 4096)
	options.Navigator = d
	session, err := newTarTestReadSession(d, options)
	require.NoError(t, err)
	root := t.TempDir()
	var items []*tarStreamItem
	for _, file := range files {
		ref, err := session.Source(ReadRequest{Path: file.Path, Storage: file.Storage})
		require.NoError(t, err)
		items = append(items, &tarStreamItem{source: file.Path, name: filepath.Join(root, filepath.Base(file.Path)), content: ref.Content})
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
	failed := tarResultErr(results[files[0].Path])
	require.ErrorIs(t, failed, compression.ErrCorrupt)
	require.ErrorIs(t, failed, transfer.ErrMemberSettled)
	require.False(t, tape.IsMediumError(failed))
	for i, member := range members[1:] {
		require.NoError(t, tarResultErr(results[files[i+1].Path]))
		data, err := os.ReadFile(items[i+1].name)
		require.NoError(t, err)
		require.Equal(t, member.data, data)
	}
	require.NoError(t, finalizeErr(session.Finalize(ctx, nil)))
}

func TestTarCompressedReaderRequiresFramesToEndAtTheLocator(t *testing.T) {
	d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
	members := []tarCompressedMember{
		{name: "a.txt", data: tarTestText(9000, 80)}, {name: "b.txt", data: tarTestText(9000, 81)}, {name: "c.txt", data: tarTestText(9000, 82)},
	}
	files, _ := writeTarTestFile(t, d.tarTestDevice, 1, 1024, tarTestCompression(compression.Zstd), members)
	options := tarTestOptions(t, false, 1024)
	options.Navigator = d
	read := func(session ReadSession, index int, end uint64) error {
		storage := proto.Clone(files[index].Storage).(*entity.StoragePosition)
		storage.Metadata.GetTar().EndOffsetBytes = end
		source, err := session.Source(ReadRequest{Path: files[index].Path, Storage: storage})
		require.NoError(t, err)
		reader, err := source.Content.Open(context.Background())
		if err != nil {
			return err
		}
		_, err = io.ReadAll(reader)
		return errors.Join(err, reader.Close())
	}

	// An end inside the member's last frame truncates it: the member fails alone.
	session, err := newTarTestReadSession(d, options)
	require.NoError(t, err)
	err = read(session, 1, files[1].Storage.Metadata.GetTar().EndOffsetBytes-1)
	require.ErrorIs(t, err, compression.ErrTruncated)
	require.ErrorIs(t, err, transfer.ErrMemberSettled)
	readPositionMember(t, session, ReadRequest{Path: files[2].Path, Storage: files[2].Storage}, members[2].data)

	// Frames that continue past the member's end disagree with the locator and stop the lane.
	session, err = newTarTestReadSession(d, options)
	require.NoError(t, err)
	err = read(session, 0, files[1].Storage.Metadata.GetTar().EndOffsetBytes)
	require.ErrorContains(t, err, "continue past its locator end")
	require.NotErrorIs(t, err, transfer.ErrMemberSettled)
	_, err = session.Source(ReadRequest{Path: files[2].Path, Storage: files[2].Storage})
	require.NoError(t, err)
	require.Error(t, read(session, 2, files[2].Storage.Metadata.GetTar().EndOffsetBytes))
}

func TestTarCompressedReadDetectsFormatAtEachMember(t *testing.T) {
	// A plain member's header and a compressed member's frame start are told apart by their first bytes.
	d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
	writeTarTestFile(t, d, 1, 512, nil, []tarCompressedMember{{name: "plain", data: []byte("plain")}})
	writeTarTestFile(t, d, 2, 512, tarTestCompression(compression.LZ4), []tarCompressedMember{{name: "packed", data: []byte("packed")}})
	start, _ := d.fileStart(1)
	r := &tarRecordReader{device: d, ctx: context.Background(), buffer: make([]byte, 512)}
	d.cursor = start
	framed, err := r.framed()
	require.NoError(t, err)
	require.False(t, framed)
	start, _ = d.fileStart(2)
	r = &tarRecordReader{device: d, ctx: context.Background(), buffer: make([]byte, 512)}
	d.cursor = start
	framed, err = r.framed()
	require.NoError(t, err)
	require.True(t, framed)
	r.pending = r.pending[len(r.pending)-3:]
	framed, err = r.framed()
	require.NoError(t, err)
	require.True(t, framed, "fewer than four bytes left in a record cannot start a tar header")
	_, offset := d.fileStart(2)
	require.True(t, bytes.HasPrefix(tarTestBytes(d)[offset:], []byte{0x04, 0x22, 0x4d, 0x18}))
}
