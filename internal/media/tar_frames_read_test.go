package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/transfer/framedtar"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type tarTestContent struct {
	name  string
	data  []byte
	attrs map[string][]byte
}

// writeTarTestFile appends one Tape file to d with the real writer and returns its published members.
func writeTarTestFile(t *testing.T, d *tarTestDevice, file uint64, recordBytes int, choice *Compression, members []tarTestContent) []*tarTestFile {
	t.Helper()
	options := tarTestOptions(t, false, recordBytes)
	options.TapeFile, options.Compression = file, choice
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
	return files
}

func tarInventory(t *testing.T, session ReadSession) []*InventoryEntry {
	t.Helper()
	var entries []*InventoryEntry
	require.NoError(t, session.WalkInventory(context.Background(), nil, func(entry *InventoryEntry) error {
		entries = append(entries, entry)
		return nil
	}))
	return entries
}

func TestTarRoundTrip(t *testing.T) {
	members := []tarTestContent{
		{name: "notes.txt", data: tarTestText(64<<10, 20), attrs: map[string][]byte{"user.empty": {}, "user.binary": {0, '\n', 255}}},
		{name: "small.txt", data: []byte("small")},
		{name: "photo.jpg", data: randomTarBytes(20000, 21)},
		{name: "empty", data: nil},
		{name: "large.log", data: tarTestText(compression.MinFrameBytes+70000, 22)},
	}
	for _, algorithm := range tarTestChoices {
		for _, fixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fixed=%t", tarChoiceName(algorithm), fixed), func(t *testing.T) {
				d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
				options := tarChoiceOptions(t, fixed, 16<<10, algorithm)
				s, err := newTarTestWriteSession(d.tarTestDevice, options)
				require.NoError(t, err)
				for _, member := range members {
					writeTarTestMember(t, s, member.name, member.data, member.attrs)
				}
				result, err := s.Finalize(context.Background(), nil)
				require.NoError(t, err)
				files := tarTestCompleted(t, s, result)
				require.Len(t, files, len(members))

				// Selected reads in any order, with LOCATE and with the sequential ladder, decode the member and
				// verify that its frames end at its stored size.
				for _, navigator := range []bool{true, false} {
					read := options
					if navigator {
						read.Navigator = d
					}
					session, err := newTarTestReadSession(d, read)
					require.NoError(t, err)
					for _, index := range []int{2, 0, 4, 1, 3, 0} {
						metadata := readPositionMember(t, session, files[index].request(), members[index].data)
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
					require.Equal(t, files[i].StoredSize, entry.StoredSize)
					require.Equal(t, int64(len(members[i].data)), entry.Info.Size())
				}
			})
		}
	}
}

func TestTarTapeFilesOfEveryChoiceShareATape(t *testing.T) {
	// Each APPEND has its own Compression choice; a member is read by the format of its own frames.
	d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
	content := func(file int) []tarTestContent {
		return []tarTestContent{
			{name: "a.txt", data: tarTestText(5000+file, uint64(30+file))},
			{name: "b.bin", data: randomTarBytes(3000, uint64(40+file))},
		}
	}
	var files []*tarTestFile
	var data [][]byte
	for file, choice := range []*Compression{nil, tarTestCompression(compression.LZ4), nil, tarTestCompression(compression.Zstd)} {
		files = append(files, writeTarTestFile(t, d.tarTestDevice, uint64(file+1), 1024, choice, content(file))...)
		for _, member := range content(file) {
			data = append(data, member.data)
		}
	}

	// Without LOCATE, SPACE over records reaches a later Tape file and REWIND then SPACE an earlier one;
	// LOCATE reaches each directly. Either way only the selected member's own Tape file is read, although
	// members start inside records.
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
			readPositionMember(t, session, files[index].request(), data[index])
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
		require.Equal(t, files[i].StoredSize, entry.StoredSize)
	}
}

func TestTarInventoryVoidAndTruncatedTailThenAppend(t *testing.T) {
	for _, algorithm := range tarTestChoices {
		for _, fixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fixed=%t", tarChoiceName(algorithm), fixed), func(t *testing.T) {
				// A voided member drops out of the inventory, and so does a tail cut at early warning.
				write := func(warningAt int) (*tarTestDevice, *tarTestWriteSession, []*tarTestFile) {
					d := &tarTestDevice{records: []tarTestRecord{{mark: true}}, warningAt: warningAt}
					s, err := newTarTestWriteSession(d, tarChoiceOptions(t, fixed, 4096, algorithm))
					require.NoError(t, err)
					writeTarTestMember(t, s, "first.txt", tarTestText(6000, 50), nil)
					_, w, err := openTarTestMember(t, context.Background(), s, "bad.txt", 9000)
					require.NoError(t, err)
					_, err = writeContent(w, tarTestText(5000, 51))
					require.NoError(t, err)
					require.ErrorIs(t, w.Finish(nil, fmt.Errorf("%w, %w", transfer.ErrSourceRead, syscall.EIO)), transfer.ErrMemberSettled)
					writeTarTestMember(t, s, "next.txt", tarTestText(7000, 52), nil)
					_, w, err = openTarTestMember(t, context.Background(), s, "tail.bin", 100000)
					require.NoError(t, err)
					_, err = writeContent(w, randomTarBytes(100000, 53))
					err = errors.Join(err, w.Finish(nil, err))
					result, finalizeErr := s.Finalize(context.Background(), err)
					require.NoError(t, finalizeErr)
					if warningAt != 0 {
						require.ErrorIs(t, result.Stop, ErrTargetNoSpace)
					}
					return d, s, tarTestCompleted(t, s, result)
				}

				// Cut inside the tail member, a few records after its first frame.
				_, complete, _ := write(0)
				tail := storageOf(complete.targets[3].ref).Metadata.GetTar()
				d, s, files := write(int(tail.OffsetBytes/4096) + 3)
				if stored := storedOf(s.targets[3].ref); stored != nil {
					// The lane had queued the tail member whole before it met the warning.
					require.Greater(t, *stored, int64(len(tarTestBytes(d))), "the tail member was cut")
				}
				require.Len(t, files, 2)

				// APPEND proves the first record of Tape file 0 and starts after the cut Tape file's filemark.
				d.warningAt = 0
				appended := writeTarTestFile(t, d, 2, 4096, tarTestCompression(algorithm), []tarTestContent{{name: "later.txt", data: tarTestText(9000, 54)}})
				files = append(files, appended...)

				session, err := newTarTestReadSession(d, tarChoiceOptions(t, fixed, 4096, algorithm))
				require.NoError(t, err)
				entries := tarInventory(t, session)
				require.Len(t, entries, len(files))
				contents := [][]byte{tarTestText(6000, 50), tarTestText(7000, 52), tarTestText(9000, 54)}
				for i, entry := range entries {
					require.Equal(t, files[i].Path, entry.Path)
					require.True(t, proto.Equal(files[i].Storage, entry.Storage))
					require.Equal(t, files[i].StoredSize, entry.StoredSize)
					readPositionMember(t, session, entryRequest(entry), contents[i])
				}
			})
		}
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

func TestTarDecodeFailureEndsOnlyItsMember(t *testing.T) {
	for _, algorithm := range tarTestChoices {
		for _, layout := range []string{"LOCATE", "same Tape file without LOCATE", "later Tape file without LOCATE"} {
			t.Run(fmt.Sprintf("%s/%s", tarChoiceName(algorithm), layout), func(t *testing.T) {
				// A damaged frame fails only its member; the next member is reached by its own locator.
				d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
				members := []tarTestContent{
					{name: "a.txt", data: tarTestText(20000, 60)},
					{name: "b.txt", data: tarTestText(80000, 61)},
					{name: "c.txt", data: tarTestText(20000, 62)},
				}
				files := writeTarTestFile(t, d.tarTestDevice, 1, 1024, tarTestCompression(algorithm), members)
				if layout == "later Tape file without LOCATE" {
					later := writeTarTestFile(t, d.tarTestDevice, 2, 1024, tarTestCompression(algorithm), members[2:])
					files[2] = later[0]
				}
				tarFlipByte(d.tarTestDevice, (files[1].start()+files[1].end())/2)

				options := tarTestOptions(t, false, 1024)
				if layout == "LOCATE" {
					options.Navigator = d
				}
				session, err := newTarTestReadSession(d, options)
				require.NoError(t, err)
				readPositionMember(t, session, files[0].request(), members[0].data)

				source, err := session.Source(files[1].request())
				require.NoError(t, err)
				reader, err := source.Content.Open(context.Background())
				if err == nil {
					_, err = io.ReadAll(reader)
					err = errors.Join(err, reader.Close())
				}
				require.ErrorIs(t, err, compression.ErrCorrupt)
				require.ErrorIs(t, err, transfer.ErrMemberSettled)
				var damage *framedtar.DamageError
				require.ErrorAs(t, err, &damage)
				require.Equal(t, framedtar.Extent{End: uint64(*files[1].StoredSize)}, damage.Frame, "the failure names the damaged range")
				require.False(t, tape.IsMediumError(err))
				require.NotErrorIs(t, err, syscall.EIO)
				require.NotErrorIs(t, err, ErrReadUnavailable)

				readPositionMember(t, session, files[2].request(), members[2].data)
				require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))
			})
		}
	}
}

func TestTarEarlierFileDamageSparesTheSelectedMember(t *testing.T) {
	// Frame damage in an earlier Tape file belongs to no selected member: SPACE passes over that file
	// without reading it and the member in the later file still reads.
	for _, algorithm := range tarTestChoices {
		t.Run(tarChoiceName(algorithm), func(t *testing.T) {
			d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
			earlier := []tarTestContent{{name: "a.txt", data: tarTestText(20000, 90)}, {name: "b.txt", data: tarTestText(20000, 91)}}
			first := writeTarTestFile(t, d.tarTestDevice, 1, 1024, tarTestCompression(algorithm), earlier)
			later := []tarTestContent{{name: "c.txt", data: tarTestText(20000, 92)}}
			second := writeTarTestFile(t, d.tarTestDevice, 2, 1024, tarTestCompression(algorithm), later)
			tarFlipByte(d.tarTestDevice, first[1].start())

			session, err := newTarTestReadSession(d, tarTestOptions(t, false, 1024))
			require.NoError(t, err)
			readPositionMember(t, session, second[0].request(), later[0].data)
			require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))
		})
	}
}

func TestTarDamagedNameEndsOnlyItsMember(t *testing.T) {
	// The last byte of a long name changed on Tape. Only a PAX record holds it, which no checksum of tar
	// covers, and the frame's checksum follows a content that does not compress.
	d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
	name := fmt.Sprintf("%x", randomTarBytes(75, 50))
	members := []tarTestContent{{name: name, data: randomTarBytes(compression.MinFrameBytes, 51)}, {name: "next.txt", data: tarTestText(9000, 52)}}
	files := writeTarTestFile(t, d.tarTestDevice, 1, 4096, tarTestCompression(compression.Zstd), members)
	record := d.records[1].data
	end := bytes.Index(record, []byte(name[len(name)-20:]))
	require.Positive(t, end)
	record[end+19] ^= 1
	options := tarTestOptions(t, false, 4096)
	options.Navigator = d
	session, err := newTarTestReadSession(d, options)
	require.NoError(t, err)

	// The checksum of the frame tells: the member is damaged, and the next one is read.
	source, err := session.Source(files[0].request())
	require.NoError(t, err)
	_, err = source.Content.Open(context.Background())
	require.ErrorIs(t, err, compression.ErrCorrupt)
	require.ErrorIs(t, err, transfer.ErrMemberSettled)
	readPositionMember(t, session, files[1].request(), members[1].data)
	require.NoError(t, finalizeErr(session.Finalize(context.Background(), nil)))

	// An intact member of another name is no damage but a wrong position, which stops the lane.
	session, err = newTarTestReadSession(d, options)
	require.NoError(t, err)
	request := files[1].request()
	request.Path = "other.txt"
	source, err = session.Source(request)
	require.NoError(t, err)
	_, err = source.Content.Open(context.Background())
	require.ErrorContains(t, err, "path mismatch")
	require.NotErrorIs(t, err, transfer.ErrMemberSettled)
}

func TestTarReadThroughTransferContinuesPastDamage(t *testing.T) {
	// The engine restores every member but the damaged one, which fails as damage rather than an I/O error.
	ctx := context.Background()
	d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
	members := []tarTestContent{
		{name: "a.txt", data: tarTestText(30000, 70)}, {name: "b.txt", data: tarTestText(30000, 71)}, {name: "c.txt", data: []byte("c")},
	}
	files := writeTarTestFile(t, d.tarTestDevice, 1, 4096, tarTestCompression(compression.Zstd), members)
	tarFlipByte(d.tarTestDevice, files[0].start()+uint64(*files[0].StoredSize)*3/4)
	options := tarTestOptions(t, false, 4096)
	options.Navigator = d
	session, err := newTarTestReadSession(d, options)
	require.NoError(t, err)
	root := t.TempDir()
	var items []*tarStreamItem
	for _, file := range files {
		ref, err := session.Source(file.request())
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

func TestTarReaderRequiresFramesToEndAtTheStoredSize(t *testing.T) {
	d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
	members := []tarTestContent{
		{name: "a.txt", data: tarTestText(9000, 80)}, {name: "b.txt", data: tarTestText(9000, 81)}, {name: "c.txt", data: tarTestText(9000, 82)},
	}
	files := writeTarTestFile(t, d.tarTestDevice, 1, 1024, tarTestCompression(compression.Zstd), members)
	options := tarTestOptions(t, false, 1024)
	options.Navigator = d
	read := func(session ReadSession, index int, stored uint64) error {
		request := files[index].request()
		size := int64(stored)
		request.StoredSize = &size
		source, err := session.Source(request)
		require.NoError(t, err)
		reader, err := source.Content.Open(context.Background())
		if err != nil {
			return err
		}
		_, err = io.ReadAll(reader)
		return errors.Join(err, reader.Close())
	}

	// A stored size that ends inside the member's last frame truncates it: the member fails alone.
	session, err := newTarTestReadSession(d, options)
	require.NoError(t, err)
	err = read(session, 1, uint64(*files[1].StoredSize)-1)
	require.ErrorIs(t, err, compression.ErrTruncated)
	require.ErrorIs(t, err, transfer.ErrMemberSettled)
	readPositionMember(t, session, files[2].request(), members[2].data)

	// A member that ends before its stored size disagrees with its record and stops the lane.
	session, err = newTarTestReadSession(d, options)
	require.NoError(t, err)
	err = read(session, 0, files[1].end()-files[0].start())
	require.ErrorContains(t, err, "before its stored size")
	require.NotErrorIs(t, err, transfer.ErrMemberSettled)
	require.Error(t, read(session, 2, uint64(*files[2].StoredSize)))

	// A request without a stored size names no member.
	request := files[0].request()
	request.StoredSize = nil
	_, err = session.Source(request)
	require.ErrorContains(t, err, "stored size")
}

func TestTarInventoryListsAroundDamagedFrames(t *testing.T) {
	for _, algorithm := range tarTestChoices {
		for _, place := range []string{"header frame", "content frame", "trailer frame"} {
			t.Run(tarChoiceName(algorithm)+"/"+place, func(t *testing.T) {
				// The second member's three frames hold its header, only content and its trailer. Damage to one lists
				// the member as unreadable, or as whole when only its content is passed over, and never hides another.
				d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
				members := []tarTestContent{{name: "a.txt", data: tarTestText(5000, 1)},
					{name: "b.txt", data: tarTestText(2*compression.MinFrameBytes+5000, 2)}, {name: "c.txt", data: tarTestText(5000, 3)}}
				files := writeTarTestFile(t, d.tarTestDevice, 1, 64<<10, tarTestCompression(algorithm), members)
				frames, _ := tarTestFrames(t, tarTestBytes(d.tarTestDevice)[files[1].start():files[1].end()])
				require.Len(t, frames, 3)
				frame := frames[map[string]int{"header frame": 0, "content frame": 1, "trailer frame": 2}[place]]
				tarFlipByte(d.tarTestDevice, files[1].start()+frame.Offset+frame.Size-1) // its checksum

				options := tarTestOptions(t, false, 64<<10)
				options.Navigator = d
				session, err := newTarTestReadSession(d, options)
				require.NoError(t, err)
				entries := tarInventory(t, session)
				require.Len(t, entries, 3)
				for i, entry := range entries {
					require.Equal(t, files[i].Path, entry.Path)
					require.True(t, proto.Equal(files[i].Storage, entry.Storage))
					require.Equal(t, files[i].StoredSize, entry.StoredSize)
					if i != 1 || place == "content frame" {
						require.NoError(t, entry.Err)
						continue
					}
					require.ErrorIs(t, entry.Err, compression.ErrCorrupt)
					require.True(t, IsDecodeFailure(entry.Err))
					require.False(t, IsReadUnavailable(entry.Err) || IsReadIOError(entry.Err))
				}

				// A listing that reads content lists the same and hashes the whole members only.
				var read []*InventoryEntry
				require.NoError(t, session.WalkInventory(context.Background(), func(int) {}, func(entry *InventoryEntry) error {
					read = append(read, entry)
					return nil
				}))
				require.Len(t, read, 3)
				for i, entry := range read {
					require.Equal(t, entries[i].Err == nil, entry.Err == nil)
					if i == 1 {
						require.Nil(t, entry.SHA256, "a damaged member is left to a read of it")
						continue
					}
					sum := sha256.Sum256(members[i].data)
					require.Equal(t, sum[:], entry.SHA256)
				}

				// A read of the damaged member finds the damage wherever it lies, and the others still read.
				source, err := session.Source(entryRequest(entries[1]))
				require.NoError(t, err)
				reader, err := source.Content.Open(context.Background())
				if err == nil {
					_, err = io.ReadAll(reader)
					err = errors.Join(err, reader.Close())
				}
				require.ErrorIs(t, err, transfer.ErrMemberSettled)
				readPositionMember(t, session, entryRequest(entries[2]), members[2].data)
				readPositionMember(t, session, entryRequest(entries[0]), members[0].data)
			})
		}
	}
}

func TestTarDeviceFailureBehindDamageIsNotHidden(t *testing.T) {
	for _, medium := range []bool{true, false} {
		t.Run(fmt.Sprintf("medium=%t", medium), func(t *testing.T) {
			// The first compressed block of the member cannot be decoded, and the READ that fails lies in the rest of
			// the frame, which the reader passes over. It leaves the cursor untrusted, or stops the lane, although
			// the member had already failed.
			d := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}, bits: 64}
			choice := tarTestCompression(compression.Zstd)
			choice.Stream.FrameBytes = compression.ChunkBytes
			files := writeTarTestFile(t, d.tarTestDevice, 1, 4096, choice, []tarTestContent{{name: "a.bin", data: tarTestText(9<<20, 1)}, {name: "b", data: []byte("b")}})
			require.Greater(t, *files[0].StoredSize, int64(10*4096))
			for offset := range uint64(64) {
				tarFlipByte(d.tarTestDevice, files[0].start()+20+offset)
			}
			cause := tarCommandError(tape.Sense{Key: 4, ASC: 0x44})
			if medium {
				cause = tarCommandError(tape.Sense{Key: 3, ASC: 0x11})
			}
			d.readFailure, d.readErr = 7, cause
			options := tarTestOptions(t, false, 4096)
			options.Navigator = d
			session, err := newTarTestReadSession(d, options)
			require.NoError(t, err)
			source, err := session.Source(files[0].request())
			require.NoError(t, err)
			_, err = source.Content.Open(context.Background())
			require.ErrorIs(t, err, compression.ErrCorrupt)
			require.ErrorIs(t, err, cause)
			require.Equal(t, medium, errors.Is(err, transfer.ErrMemberSettled))

			next, err := session.Source(files[1].request())
			require.NoError(t, err)
			if !medium {
				_, err = next.Content.Open(context.Background())
				require.ErrorIs(t, err, ErrReadUnavailable)
				return
			}
			readPositionMember(t, session, files[1].request(), []byte("b"))
			require.Len(t, d.locates, 1, "the next member is reached by LOCATE")
		})
	}
}
