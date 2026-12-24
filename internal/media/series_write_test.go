package media

import (
	"bytes"
	"context"
	"encoding/json"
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

func TestSeriesMemberLayout(t *testing.T) {
	// The third member of a 2+2 series carries two parity shards; the same files go to every kind.
	payloads := [][]byte{randomTarBytes(300_000, 1), randomTarBytes(70_000, 2)}
	files := map[string][]byte{"photos/a.txt": tarTestText(200_000, 3), "photos/b.jpg": randomTarBytes(90_000, 4), "empty": nil}
	objects := make(map[string][][]byte)
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		m := newSeriesMember(medium, 3, payloads...)
		published := m.writeAll(t, tarTestCompression(compression.Zstd), files)
		require.EqualValues(t, len(payloads[0])+len(payloads[1]), m.written, "parity progress")

		// Header, parity shards and data object take their places in order.
		var want []*entity.SeriesPlace
		header := &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: ".yatm/header.tar.zst"}}
		if medium.tape {
			header = &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{}}
			offset := uint64(len(medium.stored(t, header)))
			for file := uint64(1); file <= 3; file++ {
				place := &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{TapeFile: file}, OffsetBytes: offset}
				want = append(want, place)
				offset += uint64(len(medium.stored(t, place)))
			}
		} else {
			for _, path := range []string{".yatm/parity/1-2.tar.zst", ".yatm/parity/2-1.tar.zst", ".yatm/data/1.tar.zst"} {
				want = append(want, &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: path}})
			}
		}
		for index, place := range append(m.places, m.objects()[0].Place) {
			require.True(t, proto.Equal(want[index], place), "object %d at %v, not %v", index, place, want[index])
		}
		for _, file := range published {
			locator := file.storage.Metadata.GetTar()
			require.Equal(t, want[2].GetPath(), locator.ObjectPath)
			require.Equal(t, want[2].GetTapeFile(), locator.TapeFile)
			require.Equal(t, entity.TarStorageOrder(locator), file.storage.Order)
		}

		// A person reads the Media header with zstd, tar and a text viewer.
		members := tarStreamMembers(t, medium.stored(t, header))
		require.Len(t, members, 1)
		require.Equal(t, "yatm/series/header.json", members[0].name)
		var facts map[string]any
		require.NoError(t, json.Unmarshal(members[0].data, &facts))
		require.Contains(t, string(members[0].data), "\n  \"series_number\": \"3\",\n")
		require.Equal(t, map[string]any{"id": "7", "name": "photos", "k": 2.0, "m": 2.0, "shard_size_bytes": "4194304",
			"code": "SERIES_CODE_CAUCHY_REED_SOLOMON_GF256", "created_at_ns": "1700000000000000000"}, facts["series"])
		require.Equal(t, medium.kind.String(), facts["media_kind"])
		require.Equal(t, m.media.Identity, facts["media_identity"])
		require.Equal(t, []any{map[string]any{"group": "1", "index": 2.0, "series_number": "3"}, map[string]any{"group": "2", "index": 1.0, "series_number": "3"}}, facts["parity_shards"])
		require.Equal(t, "1700000000123456789", facts["written_at_ns"])
		if medium.tape {
			require.Equal(t, map[string]any{"record_mode": "TAPE_RECORD_MODE_FIXED", "record_bytes": 65536.0}, facts["tar"])
		} else {
			require.NotContains(t, facts, "tar")
		}
		require.NotContains(t, string(members[0].data), "secret", "the Media header holds no key")

		// The data object is an ordinary tar of the files.
		members = tarStreamMembers(t, medium.stored(t, want[2]))
		require.Len(t, members, len(files))
		for index, name := range sortedNames(files) {
			require.Equal(t, name, members[index].name)
			require.True(t, bytes.Equal(files[name], members[index].data))
		}
		for _, place := range want {
			objects[t.Name()] = append(objects[t.Name()], medium.stored(t, place))
		}

		// Nothing but the objects is on a Media with files.
		if !medium.tape {
			var paths []string
			require.NoError(t, filepath.WalkDir(medium.root, func(path string, entry os.DirEntry, err error) error {
				if err == nil && !entry.IsDir() {
					relative, _ := filepath.Rel(medium.root, path)
					paths = append(paths, relative)
				}
				return err
			}))
			require.Equal(t, []string{".yatm/data/1.tar.zst", ".yatm/header.tar.zst", ".yatm/parity/1-2.tar.zst", ".yatm/parity/2-1.tar.zst"}, paths)
		}
	})

	// Apart from the frame that fills a Tape file's last record, every kind holds the same bytes.
	reference := objects[t.Name()+"/Volume"]
	require.Len(t, reference, 3)
	for name, others := range objects {
		for index, other := range others {
			fill := other[len(reference[index]):]
			require.True(t, bytes.Equal(reference[index], other[:len(reference[index])]), "%s object %d", name, index)
			if strings.Contains(name, "tar_Tape") {
				require.Equal(t, compression.AppendPadding(nil, len(fill)), fill)
			} else {
				require.Empty(t, fill)
			}
		}
	}
}

func TestSeriesFirstMemberAndClosingMediaHaveOnlyTheirParts(t *testing.T) {
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		// The first member has no parity area, and one that receives no file stays registered.
		m := newSeriesMember(medium, 1)
		session, err := m.open(t, nil)
		require.NoError(t, err)
		published, result, err := m.finish(t, session, nil)
		require.NoError(t, err)
		require.Empty(t, published)
		require.Nil(t, result.DataObject)
		require.NotNil(t, m.media)
		require.Empty(t, m.places)

		// A member that takes no data, as a closing Media, refuses every file and holds its parity shards.
		m = newSeriesMember(medium, 4, randomTarBytes(5000, 1), randomTarBytes(6000, 2))
		m.data = 0
		session, err = m.open(t, nil)
		require.NoError(t, err)
		_, err = m.add(t, session, "refused", []byte("x"))
		require.ErrorIs(t, err, ErrTargetNoSpace)
		_, result, err = m.finish(t, session, err)
		require.NoError(t, err)
		require.ErrorIs(t, result.Stop, ErrTargetNoSpace)
		require.Nil(t, result.DataObject)
		read := medium.read(t, m.media)
		for index, place := range m.places {
			header, err := CheckParityShard(t.Context(), read, place, nil)
			require.NoError(t, err)
			require.EqualValues(t, index+2, header.Group)
		}
		require.NoError(t, finalizeErr(read.Finalize(t.Context(), nil)))
	})
}

func TestSeriesAppendAddsObjects(t *testing.T) {
	for _, kind := range seriesTestKinds {
		if kind.name == "Disc" {
			continue // a Disc is burned once
		}
		t.Run(kind.name, func(t *testing.T) {
			medium := kind.make(t)
			m := newSeriesMember(medium, 2, randomTarBytes(1000, 1))
			first := m.writeAll(t, tarTestCompression(compression.LZ4), map[string][]byte{"a": tarTestText(9000, 1)})

			// A write that publishes nothing leaves no recorded object: a file of it goes, a Tape file stays.
			session, err := m.open(t, nil)
			require.NoError(t, err)
			target, err := session.Target("gone", 5000)
			require.NoError(t, err)
			writer, err := target.Content.Open(t.Context(), transfer.ContentMetadata{Info: tarTestInfo{name: "gone", size: 5000}})
			require.NoError(t, err)
			require.ErrorIs(t, writer.Finish(nil, fmt.Errorf("%w, gone", transfer.ErrSourceRead)), transfer.ErrMemberSettled)
			_, result, err := m.finish(t, session, nil)
			require.NoError(t, err)
			require.Nil(t, result.DataObject)

			second := m.writeAll(t, nil, map[string][]byte{"b": tarTestText(9000, 2)})
			require.Len(t, m.objects(), 2)
			if medium.tape {
				require.EqualValues(t, 2, m.objects()[0].Place.GetTapeFile())
				require.EqualValues(t, 4, m.objects()[1].Place.GetTapeFile())
			} else {
				require.Equal(t, ".yatm/data/1.tar.lz4", m.objects()[0].Place.GetPath())
				require.Equal(t, ".yatm/data/2.tar.zst", m.objects()[1].Place.GetPath())
			}

			// Both copies read, each from its own object.
			read := medium.read(t, m.media)
			for _, file := range append(first, second...) {
				readPositionMember(t, read, file.request(), file.data)
			}
			require.NoError(t, finalizeErr(read.Finalize(t.Context(), nil)))
		})
	}
}

func TestSeriesObjectsNeverReplaceUnrecordedOnes(t *testing.T) {
	// An object the Library does not know may be the only copy of its files, as after a restored backup. The
	// temporary file of an interrupted write never held a published one. The configured work directory, below
	// which the Media is mounted, can have any name.
	root := t.TempDir()
	for _, work := range []string{"work", "work [1]", "work ["} {
		t.Run(work, func(t *testing.T) {
			require.NoError(t, os.Mkdir(filepath.Join(root, work), 0o755))
			t.Setenv("TMPDIR", filepath.Join(root, work))
			medium := newSeriesVolume(t)
			m := newSeriesMember(medium, 1)
			m.writeAll(t, nil, map[string][]byte{"a": []byte("a")})
			stray := &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: ".yatm/data/2.tar.lz4"}}
			medium.change(t, stray, []byte("unrecorded"))
			medium.change(t, &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: ".yatm/data/.tmp_1"}}, []byte("interrupted"))
			m.writeAll(t, nil, map[string][]byte{"b": []byte("b")})
			require.Equal(t, ".yatm/data/3.tar.zst", m.objects()[1].Place.GetPath())
			require.Equal(t, "unrecorded", string(medium.stored(t, stray)))
			require.NoFileExists(t, filepath.Join(medium.root, ".yatm/data/.tmp_1"))
		})
	}
}

func TestParityShardObject(t *testing.T) {
	// The payload takes 16 MiB Raw frames whatever the write's Compression choice is.
	payload := bytes.Repeat([]byte("compressible "), 40<<20/13)
	for _, kind := range seriesTestKinds[1:3] {
		t.Run(kind.name, func(t *testing.T) {
			medium := kind.make(t)
			m := newSeriesMember(medium, 2, payload)
			m.writeAll(t, tarTestCompression(compression.LZ4), map[string][]byte{"a": []byte("a")})
			object := medium.stored(t, m.places[0])
			members := tarStreamMembers(t, object)
			require.Len(t, members, 3)
			require.Equal(t, "yatm/series/parity/1-1/header.json", members[0].name)
			require.Equal(t, "yatm/series/parity/1-1/payload", members[1].name)
			require.Equal(t, "yatm/series/parity/1-1/files.jsonl", members[2].name)
			require.True(t, bytes.Equal(payload, members[1].data))
			require.Equal(t, `{"type":"position","data":{"path":"group-1/file-0"}}
{"type":"position","data":{"path":"group-1/file-1"}}
{"type":"position","data":{"path":"group-1/file-2"}}
`, string(members[2].data))
			var facts map[string]any
			require.NoError(t, json.Unmarshal(members[0].data, &facts))
			require.Equal(t, map[string]any{"group": "1", "index": 2.0, "series_number": "3"}, facts["other_parity_shards"].([]any)[0])
			require.Equal(t, m.parity[0].Header.PayloadSha256, facts["payload_sha256"])
			source := facts["data_shards"].([]any)[0].(map[string]any)
			require.Equal(t, "0b5a", source["media_identity"])
			require.Len(t, source["data_objects"], 1)

			// Its frames have the size a payload offset is computed with.
			frames, _ := tarTestFrames(t, object)
			full := 0
			for _, frame := range frames {
				require.False(t, !frame.Skippable && frame.Algorithm != compression.Zstd, "a parity shard is Zstandard throughout")
				if frame.ContentSize == parityFrameBytes {
					full++
				}
			}
			require.Equal(t, 2, full)

			read := medium.read(t, m.media)
			shard, err := OpenParityShard(t.Context(), read, m.places[0])
			require.NoError(t, err)
			require.True(t, proto.Equal(m.parity[0].Header, shard.Header()))
			for _, at := range [][2]int64{{0, 10}, {parityFrameBytes - 2000, 5000}, {2*parityFrameBytes + 77, 1 << 20}, {int64(len(payload)) - 9, 9}, {4, 0}} {
				reader, err := shard.Payload(t.Context(), at[0], at[1])
				require.NoError(t, err)
				got, err := io.ReadAll(reader)
				require.NoError(t, err)
				require.True(t, bytes.Equal(payload[at[0]:at[0]+at[1]], got), at)
				require.NoError(t, reader.Close())
			}
			_, err = shard.Payload(t.Context(), int64(len(payload))-9, 10)
			require.Error(t, err)
			var checked int64
			_, err = CheckParityShard(t.Context(), read, m.places[0], func(bytes int64) { checked += bytes })
			require.NoError(t, err)
			require.EqualValues(t, len(payload), checked)
			require.NoError(t, finalizeErr(read.Finalize(t.Context(), nil)))
		})
	}
}

func TestSeriesDataAreaEqualsTheAcceptedBytes(t *testing.T) {
	// finish compares the medium's data area with the bytes the write accepted, cut to the reported length.
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		// The object's place matters to the comparison, its frames only to the codec.
		choices := seriesChoices()
		if !medium.tape {
			choices = []*Compression{tarTestCompression(compression.Zstd)}
		}
		for _, choice := range choices {
			// A normal end after a voided file.
			m := newSeriesMember(medium, 1)
			session, err := m.open(t, choice)
			require.NoError(t, err)
			_, err = m.add(t, session, "a.txt", tarTestText(100_000, 1))
			require.NoError(t, err)
			target, err := session.Target("void", 50_000)
			require.NoError(t, err)
			writer, err := target.Content.Open(t.Context(), transfer.ContentMetadata{Info: tarTestInfo{name: "void", size: 50_000}})
			require.NoError(t, err)
			_, err = writeContent(writer, make([]byte, 700))
			require.NoError(t, err)
			require.ErrorIs(t, writer.Finish(nil, fmt.Errorf("%w, gone", transfer.ErrSourceRead)), transfer.ErrMemberSettled)
			_, err = m.add(t, session, "b.jpg", randomTarBytes(70_000, 2))
			require.NoError(t, err)
			published, result, err := m.finish(t, session, nil)
			require.NoError(t, err)
			require.NoError(t, result.Stop)
			require.Len(t, published, 2)
		}
	})
}

func TestSeriesCancellationKeepsCompleteFiles(t *testing.T) {
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		m := newSeriesMember(medium, 1)
		m.data = 64 << 20
		session, err := m.open(t, tarTestCompression(""))
		require.NoError(t, err)
		first, err := m.add(t, session, "first", randomTarBytes(3*compression.MinFrameBytes, 1))
		require.NoError(t, err)
		first.target.Position()
		settleSink(session.(*tarWriteSession).sink)

		// The second file is cut inside its content.
		ctx, cancel := context.WithCancel(t.Context())
		target, err := session.Target("cut", 40<<20)
		require.NoError(t, err)
		writer, err := target.Content.Open(ctx, transfer.ContentMetadata{Info: tarTestInfo{name: "cut", size: 40 << 20}})
		require.NoError(t, err)
		_, _ = writeContent(writer, make([]byte, 20<<20))
		cancel()
		published, result, err := m.finish(t, session, context.Canceled)
		if medium.kind == entity.MediaKind_MEDIA_KIND_DISC {
			require.ErrorContains(t, err, "not burned")
			require.Nil(t, m.media, "a Disc that is not burned is no member")
			return
		}
		require.NoError(t, err)
		require.Len(t, published, 1)
		require.NotNil(t, result.DataObject)
	})
}

func TestSeriesDataAreaLimitStopsLikeAFullMedia(t *testing.T) {
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		m := newSeriesMember(medium, 1)
		m.data = 1 << 20
		session, err := m.open(t, nil)
		require.NoError(t, err)
		stopped := false
		for index := range 20 {
			if _, err = m.add(t, session, fmt.Sprintf("file-%02d", index), randomTarBytes(150_000, uint64(index))); err != nil {
				stopped = true
				break
			}
		}
		require.True(t, stopped)
		require.ErrorIs(t, err, ErrTargetNoSpace)
		require.ErrorIs(t, err, ErrCapacityBoundary)
		require.ErrorContains(t, err, "data area")
		published, result, err := m.finish(t, session, err)
		require.NoError(t, err)
		require.True(t, IsTargetNoSpace(result.Stop))
		require.Len(t, published, 6)
		require.LessOrEqual(t, result.DataObject.LengthBytes, m.data)
		tarStreamMembers(t, medium.stored(t, result.DataObject.Place)) // the object ends as a whole archive
	})
}

func TestSeriesCapacityCoversTheParityArea(t *testing.T) {
	payload := randomTarBytes(400_000, 1)
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		if medium.kind == entity.MediaKind_MEDIA_KIND_TAPE && !medium.tape {
			t.Skip("LTFS reports the room of the test's own filesystem")
		}
		// Room for the parity area and two files, but not for three.
		m := newSeriesMember(medium, 2, payload)
		medium.room = 900_000
		if medium.kind == entity.MediaKind_MEDIA_KIND_DISC {
			medium.room += discFixedOverhead
		}
		session, err := m.open(t, nil)
		require.NoError(t, err)
		for _, name := range []string{"a", "b"} {
			_, err = m.add(t, session, name, randomTarBytes(100_000, 3))
			require.NoError(t, err)
		}
		_, err = m.add(t, session, "c", randomTarBytes(300_000, 4))
		require.ErrorIs(t, err, ErrTargetNoSpace)
		published, result, err := m.finish(t, session, err)
		require.NoError(t, err)
		require.True(t, IsTargetNoSpace(result.Stop))
		require.Len(t, published, 2)

		// A Media too small for its parity area fails the FORMAT and is never registered.
		m = newSeriesMember(medium, 2, payload)
		medium.room -= 600_000
		_, err = m.open(t, nil)
		require.ErrorIs(t, err, ErrTargetNoSpace)
		require.ErrorContains(t, err, "write parity shard 1 of group 1 failed")
		require.Nil(t, m.media)
	})
}

func TestSeriesTapeKeepsTheRecordsBeforeEarlyWarning(t *testing.T) {
	// Frames of a file cross the records; the drive warns inside the third one's.
	medium := newSeriesTape(t, 64)
	m := newSeriesMember(medium, 2, randomTarBytes(1000, 1))
	session, err := m.open(t, nil)
	require.NoError(t, err)
	device := session.(*tarWriteSession).object.(*tapeObject).device.(*seriesDrive)
	device.warningAt = device.writes + 20
	var failure error
	for index := range 10 {
		if _, failure = m.add(t, session, fmt.Sprintf("file-%d", index), randomTarBytes(500_000, uint64(index))); failure != nil {
			break
		}
	}
	published, result, err := m.finish(t, session, failure)
	require.NoError(t, err)
	require.True(t, IsTargetNoSpace(result.Stop))
	require.Len(t, published, 2)
	require.EqualValues(t, 20*seriesTestRecord, result.DataObject.LengthBytes, "the cut tail belongs to the data area")
}

// fullFilesystem takes room bytes and then has no space, or fails.
type fullFilesystem struct {
	io.Writer
	room int
	err  error
}

func (f *fullFilesystem) Write(p []byte) (int, error) {
	n, _ := f.Writer.Write(p[:min(len(p), f.room)])
	f.room -= n
	if n < len(p) {
		return n, &os.PathError{Op: "write", Path: "object", Err: f.err}
	}
	return n, nil
}

func TestSeriesFilesKeepEverythingBeforeAFullFilesystem(t *testing.T) {
	for name, causes := range map[string][]error{"Volume": {syscall.ENOSPC, syscall.EDQUOT, syscall.EIO}, "LTFS": {syscall.ENOSPC}} {
		for _, cause := range causes {
			t.Run(name+"/"+cause.Error(), func(t *testing.T) {
				open := newSeriesLTFS
				if name == "Volume" {
					open = newSeriesVolume
				}
				medium := open(t)
				m := newSeriesMember(medium, 1)
				session, err := m.open(t, nil)
				require.NoError(t, err)
				first, err := m.add(t, session, "first", randomTarBytes(100_000, 1))
				require.NoError(t, err)
				first.target.Position()
				settleSink(session.(*tarWriteSession).sink)
				object := session.(*tarWriteSession).object.(*fileObject)
				object.file = &fullFilesystem{Writer: object.output.File, room: 250_000, err: cause}
				_, err = m.add(t, session, "second", randomTarBytes(2<<20, 2))
				for index := 0; err == nil && index < 100; index++ {
					_, err = m.add(t, session, fmt.Sprintf("later-%d", index), randomTarBytes(1000, 3))
				}
				require.ErrorIs(t, err, cause)
				if cause == syscall.EIO {
					// What such a filesystem holds is unknown, so nothing is published and the object goes.
					_, _, err = m.finish(t, session, err)
					require.ErrorIs(t, err, syscall.EIO)
					require.NoFileExists(t, filepath.Join(medium.root, object.path))
					require.Empty(t, m.area)
					return
				}
				published, result, err := m.finish(t, session, err)
				require.NoError(t, err)
				require.True(t, IsTargetNoSpace(result.Stop))
				require.Len(t, published, 1)
				require.Greater(t, result.DataObject.LengthBytes, int64(250_000), "the cut tail stays in the object")
			})
		}
	}
}

func TestSeriesLocalCopyFailureWithholdsTheWrite(t *testing.T) {
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		m := newSeriesMember(medium, 1)
		session, err := m.open(t, nil)
		require.NoError(t, err)
		_, err = m.add(t, session, "a", randomTarBytes(200_000, 1))
		require.NoError(t, err)
		m.tapErr = errors.New("scratch disk failed")
		_, _, err = m.finish(t, session, nil)
		require.ErrorIs(t, err, m.tapErr)
		if medium.kind == entity.MediaKind_MEDIA_KIND_DISC {
			require.Nil(t, m.media)
			return
		}

		// The member stays, and the medium takes the next write; a Tape's failed Tape file ended normally.
		require.NotNil(t, m.media)
		m.tapErr = nil
		m.writeAll(t, nil, map[string][]byte{"a": randomTarBytes(200_000, 1)})
		if medium.tape {
			require.EqualValues(t, 2, m.objects()[0].Place.GetTapeFile())
		} else {
			require.Equal(t, ".yatm/data/1.tar.zst", m.objects()[0].Place.GetPath())
		}
	})
}

func TestSeriesLTFSKeepsWhatTheIndexLists(t *testing.T) {
	// The Index ends the object inside the second file, whose copy is then dropped.
	medium := newSeriesLTFS(t)
	m := newSeriesMember(medium, 2, randomTarBytes(1000, 1))
	session, err := m.open(t, nil)
	require.NoError(t, err)
	require.Nil(t, m.media, "an LTFS member is recorded after the unmount")
	first, err := m.add(t, session, "first", randomTarBytes(100_000, 1))
	require.NoError(t, err)
	_, err = m.add(t, session, "second", randomTarBytes(100_000, 2))
	require.NoError(t, err)
	_, stored := first.target.Position()
	short := *stored + 5000
	require.NoError(t, os.WriteFile(medium.root+".short", fmt.Appendf(nil, ".yatm/data/1.tar.zst %d", short), 0o600))
	published, result, err := m.finish(t, session, nil)
	require.NoError(t, err)
	require.NoError(t, result.Stop, "the caller reports the files that a normal end lost")
	require.Len(t, published, 1)
	require.Equal(t, short, result.DataObject.LengthBytes)

	// A parity area the Index does not hold whole makes no member.
	m = newSeriesMember(medium, 2, randomTarBytes(1000, 1))
	require.NoError(t, os.WriteFile(medium.root+".short", []byte(".yatm/parity/1-1.tar.zst 100"), 0o600))
	session, err = m.open(t, nil)
	require.NoError(t, err)
	_, err = m.add(t, session, "a", []byte("a"))
	require.NoError(t, err)
	_, _, err = m.finish(t, session, nil)
	require.ErrorContains(t, err, "does not hold object")
	require.Nil(t, m.media)
}

func TestSeriesDiscReadBack(t *testing.T) {
	medium := newSeriesDisc(t)
	medium.readBack = true
	write := func(t *testing.T, damage string) (*seriesMember, []*seriesTestFile, *WriteResult, error) {
		m := newSeriesMember(medium, 2, randomTarBytes(50_000, 1))
		_ = os.Remove(medium.drive + ".damage")
		if damage != "" {
			require.NoError(t, os.WriteFile(medium.drive+".damage", []byte(damage), 0o600))
		}
		session, err := m.open(t, nil)
		require.NoError(t, err)
		_, err = m.add(t, session, "a", randomTarBytes(100_000, 1))
		require.NoError(t, err)
		_, err = m.add(t, session, "b", randomTarBytes(100_000, 2))
		require.NoError(t, err)
		require.Nil(t, m.media, "a Disc is recorded after its burn")
		files := m.files
		m.files = nil
		result, err := session.Finalize(t.Context(), nil)
		for _, file := range files {
			if err == nil {
				staged, stored := file.target.Position()
				file.storage, err = result.FinalizeStorage(staged, stored)
				require.NoError(t, err)
				file.stored = stored
			}
		}
		return m, files, result, err
	}

	// The read-back Session reads the copies of the burned object, on one lane.
	m, files, result, err := write(t, "")
	require.NoError(t, err)
	require.NotNil(t, m.media)
	require.Equal(t, AccessSequential, result.ReadBack.Capabilities().Read)
	for _, file := range files {
		readPositionMember(t, result.ReadBack, file.request(), file.data)
	}
	require.NoError(t, finalizeErr(result.ReadBack.Finalize(t.Context(), nil)))

	// A copy the disc damaged fails its read-back alone; the object keeps its whole length.
	m, files, result, err = write(t, ".yatm/data/1.tar.zst 50000")
	require.NoError(t, err)
	require.True(t, IsDecodeFailure(readSeriesCopy(t, result.ReadBack, files[0])))
	require.NoError(t, readSeriesCopy(t, result.ReadBack, files[1]))
	require.NoError(t, finalizeErr(result.ReadBack.Finalize(t.Context(), nil)))
	require.EqualValues(t, len(m.area), result.DataObject.LengthBytes)

	// A damaged parity shard makes no member, since its local copy goes with the registration.
	m, _, _, err = write(t, ".yatm/parity/1-1.tar.zst 20000")
	require.ErrorIs(t, err, ErrFinalizeUnusable)
	require.True(t, IsDecodeFailure(err))
	require.Nil(t, m.media)

	// Neither does a burn that gives the Disc another identity than its Media header.
	require.NoError(t, os.WriteFile(medium.drive+".identity", []byte("2020-01-01-00-00-00-00"), 0o600))
	m, _, _, err = write(t, "")
	require.ErrorContains(t, err, "as its Media header says")
	require.Nil(t, m.media)
}

func TestSeriesMemberTakesOneFileAtATime(t *testing.T) {
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		m := newSeriesMember(medium, 1)
		session, err := m.open(t, nil)
		require.NoError(t, err)
		require.Equal(t, 1, session.Capabilities().Write.Concurrency())
		require.False(t, session.Reservations().Open())
		target, err := session.Target("first", 10)
		require.NoError(t, err)
		writer, err := target.Content.Open(t.Context(), transfer.ContentMetadata{Info: tarTestInfo{name: "first", size: 10}})
		require.NoError(t, err)
		_, err = m.add(t, session, "second", []byte("b"))
		require.ErrorContains(t, err, "lane is unavailable")
		_, err = writeContent(writer, make([]byte, 10))
		require.NoError(t, err)
		require.NoError(t, finishTarTestMember(writer, make([]byte, 10)))
		_, err = m.add(t, session, "third", []byte("c"))
		require.NoError(t, err)
		_, _, err = m.finish(t, session, nil)
		require.NoError(t, err)
	})
}

func TestSeriesWritesMatchTheirMedia(t *testing.T) {
	member := &Descriptor{Profile: entity.NewVolumeProfile("", false)}
	member.Profile.Series = &entity.SeriesMemberProfile{}
	ordinary := &Descriptor{Profile: entity.NewVolumeProfile("", false)}
	start, extend := &SeriesWrite{Header: &entity.SeriesMediaHeader{}}, &SeriesWrite{}
	for _, tc := range []struct {
		name   string
		series *SeriesWrite
		format bool
		media  *Descriptor
		valid  bool
	}{
		{"FORMAT outside a series", nil, true, nil, true},
		{"APPEND outside a series", nil, false, ordinary, true},
		{"an unrecorded Volume outside a series", nil, false, nil, true},
		{"FORMAT of a member", start, true, nil, true},
		{"APPEND to a member", extend, false, member, true},
		{"plain files on a member", nil, false, member, false},
		{"a new member without its Media header", extend, true, nil, false},
		{"a Media header on an APPEND", start, false, member, false},
		{"a member write to a Media outside a series", extend, false, ordinary, false},
		{"a member write to an unrecorded Volume", extend, false, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.valid, (&Attempt{Series: tc.series}).checkSeries(t.Context(), tc.format, tc.media) == nil)
		})
	}
}

func TestSeriesAppendTakesItsFactsFromTheJob(t *testing.T) {
	// The Backend knows only from the record that an APPEND continues a member, and asks the Job then.
	ordinary := &Descriptor{ID: 7, Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Profile: entity.NewVolumeProfile("", false)}
	member := &Descriptor{ID: 8, Kind: ordinary.Kind, Profile: proto.Clone(ordinary.Profile).(*entity.MediaProfile)}
	member.Profile.Series = &entity.SeriesMemberProfile{}
	sealed := errors.New("sealed")
	for _, test := range []struct {
		media  *Descriptor
		format bool
		facts  *SeriesWrite
		err    error
		asked  int
	}{
		{member, false, &SeriesWrite{Write: 2}, nil, 1},
		{member, false, nil, sealed, 1},
		{ordinary, false, nil, nil, 0},
		{nil, false, nil, nil, 0},
		{nil, true, nil, nil, 0},
	} {
		asked := 0
		attempt := &Attempt{Continue: func(_ context.Context, media *Descriptor) (*SeriesWrite, error) {
			asked++
			require.Same(t, member, media)
			return test.facts, test.err
		}}
		require.ErrorIs(t, attempt.checkSeries(t.Context(), test.format, test.media), test.err)
		require.Same(t, test.facts, attempt.Series)
		require.Equal(t, test.asked, asked)
	}
}

func TestMemberFileBytesIsTheLeastDataAreaOfAFile(t *testing.T) {
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		for _, choice := range seriesChoices() {
			recordBytes := uint32(0)
			if medium.tape {
				recordBytes = seriesTestRecord
			}
			name, data := "directory/file.bin", randomTarBytes(300_000, 5)
			need, err := MemberFileBytes(choice, recordBytes, name, int64(len(data)))
			require.NoError(t, err)

			// A header without the assumed time is at most one block chain shorter, so a member may take the
			// file with a little less, and always with this much.
			for _, test := range []struct {
				area int64
				fits bool
			}{{int64(need), true}, {int64(need) - 4<<10, false}} {
				m := newSeriesMember(medium, 1)
				m.data = test.area
				session, err := m.open(t, choice)
				require.NoError(t, err)
				_, err = m.add(t, session, name, data)
				require.Equal(t, test.fits, err == nil, "area=%d err=%v", test.area, err)
				_, _, err = m.finish(t, session, err)
				require.NoError(t, err)
			}
		}
	})
}

func TestSeriesFailedStartRegistersNothing(t *testing.T) {
	refused := errors.New("the Library refused")
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		// A payload that is not the one its header describes never becomes a parity shard.
		m := newSeriesMember(medium, 2, randomTarBytes(1000, 1))
		m.parity[0].Payload = bytes.NewReader(randomTarBytes(1000, 2))
		_, err := m.open(t, nil)
		require.ErrorContains(t, err, "differs from its recorded SHA-256")
		m = newSeriesMember(medium, 2, randomTarBytes(1000, 1))
		m.parity[0].Payload = bytes.NewReader(make([]byte, 999))
		_, err = m.open(t, nil)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.Nil(t, m.media)

		// Neither does a failed file list, nor does a member the Library refused take data.
		m = newSeriesMember(medium, 2, randomTarBytes(1000, 1))
		m.parity[0].Files = func(context.Context, func([]byte) error) error { return refused }
		_, err = m.open(t, nil)
		require.ErrorIs(t, err, refused)
		m = newSeriesMember(medium, 1)
		m.refused = refused
		session, err := m.open(t, nil)
		if err == nil {
			_, err = m.add(t, session, "a", []byte("a"))
			require.NoError(t, err)
			_, _, err = m.finish(t, session, nil)
		}
		require.ErrorIs(t, err, refused)
		require.Nil(t, m.media)
	})
}

// readSeriesCopy reads one published copy whole and returns its failure.
func readSeriesCopy(t *testing.T, session ReadSession, file *seriesTestFile) error {
	t.Helper()
	source, err := session.Source(file.request())
	require.NoError(t, err)
	require.Empty(t, source.Path)
	opened, err := source.Content.Open(t.Context())
	if err != nil {
		return err
	}
	content, err := io.ReadAll(opened)
	if err = errors.Join(err, opened.Close()); err == nil {
		require.True(t, bytes.Equal(file.data, content), file.name)
	}
	return err
}

func TestMediaOutsideASeriesKeepNoObjects(t *testing.T) {
	// Without series facts a write is the one it was; a Library folder with the name of a member's directory
	// is numbered on a Media whose inventory never lists that directory.
	forSeriesKinds(t, func(t *testing.T, medium *seriesTestMedia) {
		session, err := medium.write(t, nil, nil, nil)
		require.NoError(t, err)
		target, err := session.Target(".yatm/notes.txt", 5)
		require.NoError(t, err)
		if medium.tape {
			require.Equal(t, ".yatm/notes.txt", target.MediaPath)
			require.NotNil(t, target.Content)
			_, _ = session.Finalize(t.Context(), tape.ErrEarlyWarning)
			return
		}
		require.Equal(t, ".yatm.1/notes.txt", target.MediaPath)
		require.Nil(t, target.Content)
		result, err := session.Finalize(t.Context(), nil)
		require.NoError(t, err)
		require.Nil(t, result.DataObject)
		require.NoDirExists(t, filepath.Join(medium.root, ".yatm"))
	})
}
