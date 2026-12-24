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

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// seriesTestMember writes a member with one parity shard and two files a write, in two writes where the
// medium can be appended to.
func seriesTestMember(t *testing.T, medium *seriesTestMedia) (*seriesMember, []*seriesTestFile) {
	t.Helper()
	m := newSeriesMember(medium, 2, randomTarBytes(300_000, 1))
	files := m.writeAll(t, nil, map[string][]byte{"a/one.txt": tarTestText(150_000, 2), "a/two.jpg": randomTarBytes(200_000, 3)})
	if medium.kind != entity.MediaKind_MEDIA_KIND_DISC {
		files = append(files, m.writeAll(t, tarTestCompression(compression.Zstd), map[string][]byte{"b/one.txt": tarTestText(170_000, 4), "b/two.jpg": randomTarBytes(120_000, 5)})...)
	}
	return m, files
}

// unrecorded is the medium as a Media Scan describes it without a Library record.
func (m *seriesMember) unrecorded() *Descriptor {
	media := &Descriptor{Kind: m.media.Kind, Identity: m.media.Identity, Name: m.media.Identity, Profile: proto.Clone(m.media.Profile).(*entity.MediaProfile)}
	media.Profile.Series = nil
	return media
}

func closeSeriesRead(t *testing.T, session ReadSession) {
	t.Helper()
	require.NoError(t, finalizeErr(session.Finalize(t.Context(), nil)))
}

func TestSeriesDataAreaRangesReadTheRightBytes(t *testing.T) {
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		m, _ := seriesTestMember(t, medium)
		read := medium.read(t, m.media)
		length := int64(len(m.area))
		first := m.objects()[0].LengthBytes
		ranges := [][2]int64{{0, length}, {0, 1}, {length - 1, 1}, {first - 100, min(200, length-first+100)}, {seriesTestRecord - 1, 2}, {5, 0}}
		for seed := range int64(20) {
			offset := seed * 7919 * 13 % length
			ranges = append(ranges, [2]int64{offset, min(seed*5003, length-offset)})
		}
		for _, at := range ranges {
			pieces, err := m.media.Profile.Series.DataAreaRange(at[0], at[1])
			require.NoError(t, err)
			var got []byte
			for _, piece := range pieces {
				reader, err := ReadDataArea(t.Context(), read, piece)
				require.NoError(t, err)
				content, err := io.ReadAll(reader)
				require.NoError(t, err)
				require.NoError(t, reader.Close())
				got = append(got, content...)
			}
			require.True(t, bytes.Equal(m.area[at[0]:at[0]+at[1]], got), at)
		}

		// A piece longer than its object shows an object that lost its end.
		piece := entity.DataAreaPiece{Place: m.objects()[0].Place, Offset: first - 10, Length: 11}
		reader, err := ReadDataArea(t.Context(), read, piece)
		require.NoError(t, err)
		_, err = io.ReadAll(reader)
		require.True(t, IsDecodeFailure(err))
		require.NoError(t, reader.Close())
		closeSeriesRead(t, read)
	})
}

func TestSeriesReadsAreInterleaved(t *testing.T) {
	// Copies, raw ranges, headers and payload ranges share one Session in any order, as a rebuild reads them.
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		m, files := seriesTestMember(t, medium)
		read := medium.read(t, m.media)
		require.Equal(t, AccessSequential, read.Capabilities().Read)
		require.False(t, read.Capabilities().Mutable)
		require.False(t, read.Capabilities().SignatureCache)
		for _, file := range []*seriesTestFile{files[1], files[0], files[len(files)-1], files[1]} {
			header, err := ReadSeriesHeader(t.Context(), read)
			require.NoError(t, err)
			require.Equal(t, "photos", header.Series.Name)
			require.EqualValues(t, 2, header.SeriesNumber)
			require.True(t, namesMedia(header, m.media))
			require.NoError(t, readSeriesCopy(t, read, file))

			object, err := read.OpenObject(t.Context(), m.objects()[0].Place, 100)
			require.NoError(t, err)
			got := make([]byte, 50)
			_, err = io.ReadFull(object, got)
			require.NoError(t, err)
			require.Equal(t, m.area[100:150], got)
			if medium.tape {
				_, err = read.OpenObject(t.Context(), m.places[0], 0)
				require.ErrorContains(t, err, "lane is unavailable")
			}
			require.NoError(t, object.Close())

			shard, err := OpenParityShard(t.Context(), read, m.places[0])
			require.NoError(t, err)
			payload, err := shard.Payload(t.Context(), 1000, 2000)
			require.NoError(t, err)
			content, err := io.ReadAll(payload)
			require.NoError(t, err)
			require.Equal(t, randomTarBytes(300_000, 1)[1000:3000], content)
			require.NoError(t, payload.Close())
		}
		closeSeriesRead(t, read)
	})
}

func TestSeriesSmallCopiesShareOneReadAhead(t *testing.T) {
	// A Media with files reads each byte of an object once, however many copies lie in it, and holds no file
	// open once the Session ends.
	medium := newSeriesVolume(t)
	m := newSeriesMember(medium, 1)
	files := make(map[string][]byte)
	for index := range 50 {
		files[fmt.Sprintf("file-%02d", index)] = randomTarBytes(5000, uint64(index))
	}
	published := m.writeAll(t, nil, files)
	read := medium.read(t, m.media)
	lane := read.(*volumeReadSession).lane
	require.Nil(t, lane.kept)
	var object *openObject
	for index, file := range published {
		require.NoError(t, readSeriesCopy(t, read, file))
		if index == 0 {
			object = lane.kept
		}
		require.Same(t, object, lane.kept)
		offset, err := object.file.Seek(0, io.SeekCurrent)
		require.NoError(t, err)
		require.EqualValues(t, m.objects()[0].LengthBytes, offset, "the first read reached the end, and none went back")
	}
	require.NoError(t, readSeriesCopy(t, read, published[3]), "an earlier copy is read again")
	closeSeriesRead(t, read)
	require.Nil(t, lane.kept)
	require.ErrorIs(t, object.file.Close(), os.ErrClosed)
}

func TestSeriesInventory(t *testing.T) {
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		// The last write is not recorded, as after a crash before the Library commit.
		m, files := seriesTestMember(t, medium)
		var lost []*seriesTestFile
		if medium.kind != entity.MediaKind_MEDIA_KIND_DISC {
			lost = m.writeAll(t, nil, map[string][]byte{"c": []byte("c")})
			series := m.media.Profile.Series
			series.DataObjects = series.DataObjects[:len(series.DataObjects)-1]
		}
		for name, media := range map[string]*Descriptor{"recorded": m.media, "unrecorded": m.unrecorded()} {
			// Neither lists a Media header, a parity shard or an object; only the record knows what it holds.
			want := files
			if name == "unrecorded" {
				want = append(files[:len(files):len(files)], lost...)
			}
			read := medium.read(t, media)
			require.Equal(t, AccessSequential, read.Capabilities().Read)
			var entries []*InventoryEntry
			require.NoError(t, read.WalkInventory(t.Context(), nil, func(entry *InventoryEntry) error {
				entries = append(entries, entry)
				return nil
			}))
			require.Len(t, entries, len(want), name)
			for index, entry := range entries {
				require.NoError(t, entry.Err)
				require.Equal(t, want[index].name, entry.Path)
				require.EqualValues(t, len(want[index].data), entry.Info.Size())
				require.True(t, proto.Equal(want[index].storage, entry.Storage), entry.Path)
				require.Equal(t, want[index].stored, entry.StoredSize)
			}
			for index := range entries {
				require.NoError(t, readSeriesCopy(t, read, &seriesTestFile{name: entries[index].Path, data: want[index].data,
					storage: entries[index].Storage, stored: entries[index].StoredSize}))
			}
			closeSeriesRead(t, read)
		}
	})
}

func TestSeriesInventoryOfAnUnrecordedClosingMedia(t *testing.T) {
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		m := newSeriesMember(medium, 5, randomTarBytes(200_000, 1), randomTarBytes(1000, 2))
		session, err := m.open(t, nil)
		require.NoError(t, err)
		_, _, err = m.finish(t, session, nil)
		require.NoError(t, err)
		read := medium.read(t, m.unrecorded())
		require.Empty(t, tarInventoryPaths(t, read))
		header, err := ReadSeriesHeader(t.Context(), read)
		require.NoError(t, err)
		require.Len(t, header.ParityShards, 2)
		closeSeriesRead(t, read)
	})
}

func TestMediaOutsideASeriesNeverListSeriesFiles(t *testing.T) {
	// A copy of another member's objects on a Media outside a series is no inventory of it.
	member := newSeriesVolume(t)
	m, _ := seriesTestMember(t, member)
	copyObjects := func(t *testing.T, root string) {
		require.NoError(t, os.CopyFS(filepath.Join(root, ".yatm"), os.DirFS(filepath.Join(member.root, ".yatm"))))
		require.NoError(t, os.WriteFile(filepath.Join(root, "plain.txt"), []byte("plain"), 0o600))
	}
	for _, header := range []string{"another member's", "garbage"} {
		t.Run(header, func(t *testing.T) {
			root := t.TempDir()
			copyObjects(t, root)
			if header == "garbage" {
				require.NoError(t, os.WriteFile(filepath.Join(root, seriesHeaderPath), []byte("not frames"), 0o600))
			}
			for _, id := range []int64{0, 5} {
				media := &Descriptor{ID: id, Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "another", Profile: entity.NewVolumeProfile("", false)}
				files, capabilities, err := openMountedFiles(t.Context(), root, media, volumeCapabilities(false))
				require.NoError(t, err)
				require.Equal(t, volumeCapabilities(false), capabilities)
				session := &volumeReadSession{sessionInfo: sessionInfo{Descriptor: media}, MountedFiles: files}
				require.Equal(t, []string{"plain.txt"}, tarInventoryPaths(t, session))
				found, err := ReadSeriesHeader(t.Context(), session)
				if header == "garbage" {
					require.True(t, IsDecodeFailure(err))
					continue
				}
				require.NoError(t, err)
				require.Equal(t, m.media.Identity, found.MediaIdentity, "the caller can say what the Media carries")
			}
		})
	}

	// On a tar Tape a file of that name is a file, unless it is this Tape's own Media header.
	own, err := seriesJSON(&entity.SeriesMediaHeader{Series: seriesTestSeries(), SeriesNumber: 1, MediaKind: entity.MediaKind_MEDIA_KIND_TAPE, MediaIdentity: "ABC001"})
	require.NoError(t, err)
	other := bytes.ReplaceAll(own, []byte("ABC001"), []byte("ABC002"))
	for name, tc := range map[string]struct {
		files  [][2]string
		listed []string
	}{
		"another member's Media header": {[][2]string{{seriesHeaderName, string(other)}}, []string{seriesHeaderName}},
		"other content":                 {[][2]string{{seriesHeaderName, "hello"}}, []string{seriesHeaderName}},
		"beside other files":            {[][2]string{{seriesHeaderName, string(own)}, {"z", "z"}}, []string{seriesHeaderName, "z"}},
		"behind other files":            {[][2]string{{"a", "a"}, {seriesHeaderName, string(own)}}, []string{"a", seriesHeaderName}},
	} {
		t.Run(name, func(t *testing.T) {
			medium := newSeriesTape(t, 0)
			for range 2 {
				var stored *Descriptor
				if len(medium.records()) > 0 {
					stored = &Descriptor{ID: 1, Kind: medium.kind, Identity: "ABC001", Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, seriesTestRecord), "")}
				}
				session, err := medium.write(t, nil, stored, nil)
				require.NoError(t, err)
				for _, file := range tc.files {
					writeTarTestMember(t, session, file[0], []byte(file[1]), nil)
				}
				_, err = session.Finalize(t.Context(), nil)
				require.NoError(t, err)
			}
			read := medium.read(t, &Descriptor{Kind: medium.kind, Identity: "ABC001", Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, seriesTestRecord), "")})
			require.Equal(t, append(tc.listed, tc.listed...), tarInventoryPaths(t, read))
			closeSeriesRead(t, read)
		})
	}
	read := newSeriesTape(t, 64).read(t, &Descriptor{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ABC001", Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, seriesTestRecord), "")})
	header, err := ReadSeriesHeader(t.Context(), read)
	require.NoError(t, err, "a blank Tape has no Media header")
	require.Nil(t, header)
	require.Empty(t, tarInventoryPaths(t, read))
}

func TestSeriesFlippedByteDamagesOnlyWhatHoldsIt(t *testing.T) {
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		m, files := seriesTestMember(t, medium)
		flip := func(place *entity.SeriesPlace, offset int) {
			content := bytes.Clone(medium.stored(t, place))
			content[offset] ^= 0x40
			medium.change(t, place, content)
		}

		// One byte of the second file's content fails that copy and no other.
		locator := files[1].storage.Metadata.GetTar()
		start := locator.OffsetBytes
		if medium.tape {
			start -= m.objects()[0].Place.OffsetBytes
		}
		flip(m.objects()[0].Place, int(start)+50_000)
		read := medium.read(t, m.media)
		err := readSeriesCopy(t, read, files[1])
		require.True(t, IsDecodeFailure(err), err)
		require.ErrorIs(t, err, transfer.ErrMemberSettled)
		require.False(t, IsReadIOError(err))
		for index, file := range files {
			if index != 1 {
				require.NoError(t, readSeriesCopy(t, read, file))
			}
		}

		// A raw range has no checksum of its own and returns what is there.
		reader, err := ReadDataArea(t.Context(), read, entity.DataAreaPiece{Place: m.objects()[0].Place, Offset: int64(start) + 50_000, Length: 1})
		require.NoError(t, err)
		content, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.Equal(t, m.area[int(start)+50_000]^0x40, content[0])
		require.NoError(t, reader.Close())
		closeSeriesRead(t, read)

		// In a parity shard it fails the check and the ranges its frame holds, wherever it is.
		frames, _ := tarTestFrames(t, medium.stored(t, m.places[0]))
		length := len(medium.stored(t, m.places[0]))
		if fill := frames[len(frames)-1]; fill.Skippable {
			length = int(fill.Offset)
		}
		for _, offset := range []int{100, 150_000, length - 100} {
			flip(m.places[0], offset)
			read = medium.read(t, m.media)
			_, err = CheckParityShard(t.Context(), read, m.places[0], nil)
			require.True(t, IsDecodeFailure(err), "offset=%d err=%v", offset, err)
			require.False(t, IsReadUnavailable(err))
			shard, err := OpenParityShard(t.Context(), read, m.places[0])
			if offset == 100 {
				require.True(t, IsDecodeFailure(err), err)
			} else {
				require.NoError(t, err)
				payload, err := shard.Payload(t.Context(), 0, 10)
				require.NoError(t, err)
				_, err = io.ReadAll(payload)
				require.Equal(t, offset == 150_000, IsDecodeFailure(err), "offset=%d err=%v", offset, err)
				require.NoError(t, payload.Close())
			}
			require.NoError(t, readSeriesCopy(t, read, files[0]), "the Session reads on")
			closeSeriesRead(t, read)
			flip(m.places[0], offset)
		}

		// A damaged Media header is an error, not an absent one.
		header := m.headerPlace()
		flip(header, 60)
		read = medium.read(t, m.media)
		_, err = ReadSeriesHeader(t.Context(), read)
		require.True(t, IsDecodeFailure(err), err)
		closeSeriesRead(t, read)
	})
}

func TestSeriesMissingObjects(t *testing.T) {
	for _, kind := range seriesTestKinds {
		t.Run(kind.name, func(t *testing.T) {
			medium := kind.make(t)
			m, files := seriesTestMember(t, medium)
			if medium.tape {
				// A Tape loses nothing but its end; what lies behind it is not there.
				read := medium.read(t, m.media)
				last := m.objects()[1].Place
				_, err := read.OpenObject(t.Context(), last, uint64(m.objects()[1].LengthBytes))
				require.ErrorIs(t, err, fs.ErrNotExist)
				require.NoError(t, readSeriesCopy(t, read, files[0]))
				closeSeriesRead(t, read)
				return
			}
			for _, place := range append(m.places, m.headerPlace(), m.objects()[0].Place) {
				medium.change(t, place, nil)
			}
			read := medium.read(t, m.media)
			header, err := ReadSeriesHeader(t.Context(), read)
			require.NoError(t, err)
			require.Nil(t, header)
			_, err = CheckParityShard(t.Context(), read, m.places[0], nil)
			require.ErrorIs(t, err, fs.ErrNotExist)
			_, err = OpenParityShard(t.Context(), read, m.places[0])
			require.ErrorIs(t, err, fs.ErrNotExist)
			_, err = ReadDataArea(t.Context(), read, entity.DataAreaPiece{Place: m.objects()[0].Place, Length: 1})
			require.ErrorIs(t, err, fs.ErrNotExist)
			err = readSeriesCopy(t, read, files[0])
			require.ErrorIs(t, err, fs.ErrNotExist)
			require.ErrorIs(t, err, transfer.ErrMemberSettled, "other objects can still be read")

			// Its copies are gone from the inventory; those of the other object stay.
			var want []string
			for _, file := range files[2:] {
				want = append(want, file.name)
			}
			require.Equal(t, want, tarInventoryPaths(t, read))
			closeSeriesRead(t, read)

			// An object cut short lists what is whole, and one whose frames cannot be followed is an entry that
			// could not be read.
			if len(m.objects()) < 2 {
				return
			}
			object := medium.stored(t, m.objects()[1].Place)
			medium.change(t, m.objects()[1].Place, object[:len(object)-60_000])
			read = medium.read(t, m.media)
			require.Equal(t, want[:1], tarInventoryPaths(t, read))
			require.True(t, IsDecodeFailure(readSeriesCopy(t, read, files[3])))
			closeSeriesRead(t, read)
			medium.change(t, m.objects()[1].Place, append(bytes.Clone(object[:int(*files[2].stored)]), []byte("no frame here")...))
			read = medium.read(t, m.media)
			var failed *InventoryEntry
			require.NoError(t, read.WalkInventory(t.Context(), nil, func(entry *InventoryEntry) error {
				if entry.Err != nil {
					failed = entry
				}
				return nil
			}))
			require.NotNil(t, failed)
			require.Equal(t, m.objects()[1].Place.GetPath(), failed.Path)
			require.Nil(t, failed.Info)
			require.True(t, IsDecodeFailure(failed.Err))
			closeSeriesRead(t, read)
		})
	}
}

// failingObjects fails every object with err after a number of bytes.
type failingObjects struct {
	ReadSession
	after int64
	err   error
}

func (f failingObjects) OpenObject(ctx context.Context, place *entity.SeriesPlace, offset uint64) (io.ReadCloser, error) {
	object, err := f.ReadSession.OpenObject(ctx, place, offset)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(io.LimitReader(object, f.after), errorReader{f.err}), object}, nil
}

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

func TestSeriesIOErrorsKeepTheirClass(t *testing.T) {
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		m, files := seriesTestMember(t, medium)
		if medium.tape {
			// Each read meets the drive's medium error and leaves the Session able to position again.
			medium := tarCommandError(tape.Sense{Key: 3, ASC: 0x11})
			read := m.medium.read(t, m.media)
			drive := read.(*tarReadSession).ahead.tarRecordDevice.(*seriesDrive)
			next := func() { drive.readFailure, drive.readErr = drive.reads+2, medium }
			check := func(err error) {
				t.Helper()
				require.True(t, IsReadIOError(err), err)
				require.False(t, IsReadUnavailable(err))
				require.False(t, IsDecodeFailure(err))
				require.NoError(t, readSeriesCopy(t, read, files[0]))
			}
			next()
			check(readSeriesCopy(t, read, files[1]))
			next()
			_, err := CheckParityShard(t.Context(), read, m.places[0], nil)
			check(err)
			next()
			object, err := ReadDataArea(t.Context(), read, entity.DataAreaPiece{Place: m.objects()[0].Place, Length: 200_000})
			require.NoError(t, err)
			_, err = io.ReadAll(object)
			require.NoError(t, object.Close())
			check(err)
			shard, err := OpenParityShard(t.Context(), read, m.places[0])
			require.NoError(t, err)
			next()
			payload, err := shard.Payload(t.Context(), 0, 200_000)
			require.NoError(t, err)
			_, err = io.ReadAll(payload)
			require.NoError(t, payload.Close())
			check(err)
			drive.readFailure = drive.reads + 1
			_, err = ReadSeriesHeader(t.Context(), read)
			check(err)
			closeSeriesRead(t, read)
			return
		}

		read := medium.read(t, m.media)
		for cause, unavailable := range map[error]bool{syscall.EIO: false, syscall.ENODEV: true} {
			failing := failingObjects{ReadSession: read, after: 150_000, err: &os.PathError{Op: "read", Path: "object", Err: cause}}
			check := func(err error) {
				t.Helper()
				require.ErrorIs(t, err, cause)
				require.Equal(t, unavailable, IsReadUnavailable(err))
				require.False(t, IsDecodeFailure(err))
			}
			_, err := CheckParityShard(t.Context(), failing, m.places[0], nil)
			check(err)
			object, err := ReadDataArea(t.Context(), failing, entity.DataAreaPiece{Place: m.objects()[0].Place, Length: 200_000})
			require.NoError(t, err)
			_, err = io.ReadAll(object)
			require.NoError(t, object.Close())
			check(err)
			shard, err := OpenParityShard(t.Context(), read, m.places[0])
			require.NoError(t, err)
			shard.session = failing
			payload, err := shard.Payload(t.Context(), 0, 200_000)
			require.NoError(t, err)
			_, err = io.ReadAll(payload)
			require.NoError(t, payload.Close())
			check(err)
			check(walkObject(t.Context(), failing, m.objects()[0].Place.GetPath(), nil, func(*InventoryEntry) error { return nil }))

			// A failed copy ends alone unless the whole device is gone.
			source, err := read.Source(files[1].request())
			require.NoError(t, err)
			source.Content.(*memberSource).open = func(ctx context.Context) (io.ReadCloser, error) {
				return failing.OpenObject(ctx, m.objects()[0].Place, files[1].storage.Metadata.GetTar().OffsetBytes)
			}
			opened, err := source.Content.Open(t.Context())
			require.NoError(t, err)
			_, err = io.ReadAll(opened)
			check(err)
			require.Equal(t, !unavailable, errors.Is(err, transfer.ErrMemberSettled))
			require.Equal(t, !unavailable, errors.Is(opened.Close(), transfer.ErrMemberSettled))
			failing.after = 10
			_, err = ReadSeriesHeader(t.Context(), failing)
			check(err)
		}
		closeSeriesRead(t, read)
	})
}

func TestSeriesCopiesReadThroughTheEngine(t *testing.T) {
	// The engine reads a member's copies on one lane and goes on past a damaged one, on a Media with files too.
	medium := newSeriesVolume(t)
	m, files := seriesTestMember(t, medium)
	object := bytes.Clone(medium.stored(t, m.objects()[0].Place))
	object[files[1].storage.Metadata.GetTar().OffsetBytes+60_000] ^= 1
	medium.change(t, m.objects()[0].Place, object)
	read := medium.read(t, m.media)
	root, results := t.TempDir(), make(map[string]transfer.Result)
	engine, err := transfer.NewStream(t.Context(), func(values []transfer.Result) error {
		for _, value := range values {
			results[value.Job.Source()] = value
		}
		return nil
	}, transfer.WithHashPolicy(transfer.HashRead), transfer.SetFromDevice(DeviceOptions(read.Capabilities().Read)...))
	require.NoError(t, err)
	var items []*tarStreamItem
	for index, file := range files {
		ref, err := read.Source(file.request())
		require.NoError(t, err)
		require.NoError(t, ref.Validate())
		items = append(items, &tarStreamItem{source: file.name, name: filepath.Join(root, fmt.Sprint(index)), content: ref.Content})
	}
	tarStreamResults(t, engine, results, items...)
	for index, file := range files {
		if index == 1 {
			require.True(t, IsDecodeFailure(tarResultErr(results[file.name])))
			continue
		}
		require.NoError(t, tarResultErr(results[file.name]))
		content, err := os.ReadFile(filepath.Join(root, fmt.Sprint(index)))
		require.NoError(t, err)
		require.True(t, bytes.Equal(file.data, content))
	}
	closeSeriesRead(t, read)
}

func TestSeriesSourceRefusesForeignLocators(t *testing.T) {
	onTape, inObject, stored := tarStorage(1, 0), tarPosition(&entity.TarMetadata{ObjectPath: ".yatm/data/1.tar.zst"}), proto.Int64(100)
	_, err := newSeriesTape(t, 64).read(t, &Descriptor{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Profile: entity.NewTapeProfile(nil, "")}).Source(ReadRequest{Path: "a", Storage: inObject, StoredSize: stored})
	require.ErrorContains(t, err, "data object")
	_, err = MountedFiles{Root: t.TempDir()}.Source(ReadRequest{Path: "a", Storage: onTape, StoredSize: stored})
	require.ErrorContains(t, err, "no data object")
	_, err = MountedFiles{Root: t.TempDir()}.OpenObject(t.Context(), &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{TapeFile: 1}}, 0)
	require.ErrorContains(t, err, "holds no object")
	inObject.Order = tarStorage(2, 0).Order
	_, err = MountedFiles{Root: t.TempDir()}.Source(ReadRequest{Path: "a", Storage: inObject, StoredSize: stored})
	require.ErrorContains(t, err, "storage order")
}

func TestObjectDiscardSeeks(t *testing.T) {
	// A listing that reads no content passes over it in an object, also past what the reader holds.
	root, content := t.TempDir(), make([]byte, 3<<20)
	for i := range content {
		content[i] = byte(i / 1000)
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "object"), content, 0o600))
	object, err := MountedFiles{Root: root}.OpenObject(t.Context(), &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: "object"}}, 0)
	require.NoError(t, err)
	defer object.Close()
	source := contextReader{ctx: t.Context(), Reader: object}
	offset := 0
	for _, skip := range []int{100, 2 << 20} {
		passed, err := source.Discard(int64(skip))
		require.NoError(t, err)
		require.EqualValues(t, skip, passed)
		offset += skip
		part := make([]byte, 10)
		_, err = io.ReadFull(source, part)
		require.NoError(t, err)
		require.Equal(t, content[offset:offset+10], part)
		offset += 10
	}

	// The end of the object is reported as a read over it would.
	passed, err := source.Discard(int64(len(content)))
	require.ErrorIs(t, err, io.EOF)
	require.EqualValues(t, len(content)-offset, passed)
}
