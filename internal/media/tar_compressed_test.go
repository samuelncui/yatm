package media

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"syscall"
	"testing"
	"time"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

var tarTestAlgorithms = []compression.Algorithm{compression.Zstd, compression.LZ4}

// tarCompressedOptions writes a compressed Tape file with the built-in exclusions.
func tarCompressedOptions(t *testing.T, fixed bool, recordBytes int, algorithm compression.Algorithm) TarSessionOptions {
	t.Helper()
	options := tarTestOptions(t, fixed, recordBytes)
	options.Compression = &Compression{
		Rule:   compression.NewRule(algorithm, true, compression.BuiltinExclusions(), nil),
		Stream: compression.StreamOptions{Algorithm: algorithm, Workers: 2},
	}
	return options
}

// tarTestText returns deterministic compressible text.
func tarTestText(n int, seed uint64) []byte {
	words := []string{"tape ", "archive ", "frame ", "record ", "member ", "library ", "restore\n"}
	rng := rand.New(rand.NewPCG(seed, 0))
	text := make([]byte, 0, n+8)
	for len(text) < n {
		text = append(text, words[rng.IntN(len(words))]...)
	}
	return text[:n]
}

// tarTestFrames walks the frames of a compressed Tape file's bytes; it stops at truncation.
func tarTestFrames(t *testing.T, data []byte) (frames []compression.FrameInfo, truncated bool) {
	t.Helper()
	r := compression.NewFrameReader(bytes.NewReader(data))
	for {
		_, err := r.Next()
		if err == io.EOF {
			return frames, false
		}
		if errors.Is(err, compression.ErrTruncated) {
			return frames, true
		}
		require.NoError(t, err)
		info, err := r.Skip()
		if errors.Is(err, compression.ErrTruncated) {
			return frames, true
		}
		require.NoError(t, err)
		frames = append(frames, info)
	}
}

// tarTestDecoded decodes a complete compressed Tape file and parses it with the standard reader.
func tarTestDecoded(t *testing.T, data []byte) []tarStreamMember {
	t.Helper()
	plain, err := io.ReadAll(compression.NewStreamReader(bytes.NewReader(data)))
	require.NoError(t, err)
	reader := tar.NewReader(bytes.NewReader(plain))
	var members []tarStreamMember
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return members
		}
		require.NoError(t, err)
		content, err := io.ReadAll(reader)
		require.NoError(t, err)
		_, void := header.PAXRecords[tarVoidRecord]
		members = append(members, tarStreamMember{name: header.Name, size: header.Size, data: content, void: void, pax: header.PAXRecords})
	}
}

func TestTarCompressedWriteFramesMembers(t *testing.T) {
	text := tarTestText(64<<10, 1)
	members := []struct {
		name string
		data []byte
		raw  bool // content stored in Raw frames, visible verbatim on Tape
	}{
		{"notes.txt", text, false},
		{"small.txt", []byte("below the four KiB minimum"), true},
		{"photo.JPG", text[:20000], true},
		{"empty", nil, true},
		{"large.log", tarTestText(compression.ChunkBytes+5000, 2), false},
	}
	for _, algorithm := range tarTestAlgorithms {
		for _, fixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fixed=%t", algorithm, fixed), func(t *testing.T) {
				d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
				options := tarCompressedOptions(t, fixed, 16<<10, algorithm)
				s, err := newTarTestWriteSession(d, options)
				require.NoError(t, err)
				for _, member := range members {
					writeTarTestMember(t, s, member.name, member.data, nil)
				}
				result, err := s.Finalize(context.Background(), nil)
				require.NoError(t, err)
				files := tarTestCompleted(t, s, result)
				require.Len(t, files, len(members))

				// Every member's extent starts and ends at frame boundaries, contiguously, and its stored
				// size is that extent; the Tape file ends with a full record after a padding frame.
				data := tarTestBytes(d)
				require.Zero(t, len(data)%(16<<10))
				frames, truncated := tarTestFrames(t, data)
				require.False(t, truncated)
				starts := make(map[uint64]bool)
				for _, frame := range frames {
					starts[frame.Offset] = true
				}
				previous := uint64(0)
				for i, target := range s.targets {
					locator := files[i].Storage.Metadata.GetTar()
					require.Equal(t, previous, locator.OffsetBytes, "members are contiguous")
					require.True(t, starts[locator.OffsetBytes], "member %d starts a frame", i)
					require.True(t, starts[locator.EndOffsetBytes], "member %d ends at a frame boundary", i)
					require.Equal(t, int64(locator.EndOffsetBytes-locator.OffsetBytes), *storedOf(target.ref))
					require.Equal(t, string(algorithm), files[i].Storage.Metadata.GetCompression(), "member %d names the Tape file's algorithm", i)
					previous = locator.EndOffsetBytes
				}
				last := frames[len(frames)-1]
				require.True(t, last.Skippable)
				require.Equal(t, uint64(len(data)), last.Offset+last.Size)
				require.Equal(t, compression.Algorithm(algorithm), frames[0].Algorithm)

				// Excluded and small content is stored as is; the header chain and other content are compressed.
				for i, member := range members {
					if len(member.data) == 0 {
						continue
					}
					locator := files[i].Storage.Metadata.GetTar()
					extent := data[locator.OffsetBytes:locator.EndOffsetBytes]
					require.Equal(t, member.raw, bytes.Contains(extent, member.data), "member %s", member.name)
					// Byte 4 of both formats' frame headers flags the content checksum only compressed frames carry.
					require.NotZero(t, extent[4]&4, "member %s header chain is compressed", member.name)
				}

				// Decoding the whole Tape file yields the original tar stream, end blocks included.
				decoded := tarTestDecoded(t, data)
				require.Len(t, decoded, len(members))
				for i, member := range members {
					require.Equal(t, member.name, decoded[i].name)
					require.Equal(t, len(member.data), len(decoded[i].data))
					require.True(t, bytes.Equal(member.data, decoded[i].data))
				}
			})
		}
	}
}

func TestTarCompressedPaddingFrame(t *testing.T) {
	// Compressed content of varying size moves the end blocks' frame across a 512-byte record; the
	// padding frame fills the record, through one more record when fewer than eight bytes remain.
	for _, algorithm := range tarTestAlgorithms {
		t.Run(string(algorithm), func(t *testing.T) {
			seen := map[string]bool{}
			for size := 5000; size < 9000 && len(seen) < 3; size++ {
				d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
				s, err := newTarTestWriteSession(d, tarCompressedOptions(t, true, 512, algorithm))
				require.NoError(t, err)
				writeTarTestMember(t, s, "notes.txt", tarTestText(size, uint64(size)), nil)
				_, err = s.Finalize(context.Background(), nil)
				require.NoError(t, err)
				data := tarTestBytes(d)
				require.Zero(t, len(data)%512)
				frames, _ := tarTestFrames(t, data)
				last := frames[len(frames)-1]
				if !last.Skippable {
					// The end blocks' frame happened to fill the record.
					require.Zero(t, (last.Offset+last.Size)%512)
					seen["none"] = true
					continue
				}
				fill := 512 - last.Offset%512
				switch {
				case fill < compression.MinPaddingBytes:
					require.Equal(t, fill+512, last.Size)
					seen["next record"] = true
				default:
					require.Equal(t, fill, last.Size)
					seen["same record"] = true
				}
				require.Equal(t, uint64(len(data)), last.Offset+last.Size)
			}
			require.True(t, seen["next record"] && seen["same record"], "cases seen: %v", seen)
		})
	}
}

// tarGateDevice holds every record write until release is closed.
type tarGateDevice struct {
	*tarTestDevice
	entered chan struct{}
	release chan struct{}
}

func newTarGateDevice() *tarGateDevice {
	return &tarGateDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}},
		entered: make(chan struct{}, 1024), release: make(chan struct{})}
}

func (d *tarGateDevice) Write(ctx context.Context, data []byte) (tape.RecordResult, error) {
	d.entered <- struct{}{}
	<-d.release
	return d.tarTestDevice.Write(ctx, data)
}

func TestTarCompressedFinishQueuesAndStorageWaits(t *testing.T) {
	// Finish returns while the member's frames wait for the drive; its storage is known once they are written.
	d := newTarGateDevice()
	s, err := newTarTestWriteSession(d, tarCompressedOptions(t, false, 4096, compression.Zstd))
	require.NoError(t, err)
	writeTarTestMember(t, s, "first.bin", randomTarBytes(20000, 3), nil)
	writeTarTestMember(t, s, "second.bin", randomTarBytes(9000, 4), nil)
	<-d.entered
	storage := make(chan int64, 1)
	go func() { storage <- *storedOf(s.targets[1].ref) }()
	select {
	case <-storage:
		t.Fatal("storage was reported before the member's last frame was written")
	case <-time.After(50 * time.Millisecond):
	}
	close(d.release)
	require.Positive(t, <-storage)
	result, err := s.Finalize(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, tarTestCompleted(t, s, result), 2)
}

func randomTarBytes(n int, seed uint64) []byte {
	rng := rand.New(rand.NewPCG(seed, 0))
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	return data
}

func TestTarCompressedCapacityReservesBoundAndReleases(t *testing.T) {
	for _, algorithm := range tarTestAlgorithms {
		t.Run(string(algorithm), func(t *testing.T) {
			// A member reserves the most its frames can occupy and releases the rest at its last frame.
			d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
			options := tarCompressedOptions(t, false, 4096, algorithm)
			options.Capacity = tarCapacityTestOptions(10 << 20)
			s, err := newTarTestWriteSession(d, options)
			require.NoError(t, err)
			data := tarTestText(100000, 5)
			ref, err := s.Target("notes.txt", int64(len(data)))
			require.NoError(t, err)
			w, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "notes.txt", size: int64(len(data))}}})
			require.NoError(t, err)
			reserved := func() uint64 {
				s.capacity.mu.Lock()
				defer s.capacity.mu.Unlock()
				return s.capacity.reservedBytes
			}
			require.Greater(t, reserved(), uint64(len(data)+512))
			_, err = w.Write(data)
			require.NoError(t, err)
			require.NoError(t, w.Finish(nil))
			stored := storedOf(ref)
			require.NotNil(t, stored)
			require.Less(t, *stored, int64(len(data))/2)
			require.Equal(t, uint64(*stored), reserved(), "the unused bound is released")
			_, err = s.Finalize(context.Background(), nil)
			require.NoError(t, err)
		})
	}
}

func TestTarCompressedCapacityWaitsForQueuedReleases(t *testing.T) {
	// The second member's bound fits only after the first member's frames are written and release
	// their unused bound, so admission waits for them before refusing.
	for _, fits := range []bool{true, false} {
		t.Run(fmt.Sprintf("fits=%t", fits), func(t *testing.T) {
			d := newTarGateDevice()
			options := tarCompressedOptions(t, false, 4096, compression.Zstd)
			first, second := tarTestText(200000, 6), tarTestText(150000, 7)
			if !fits {
				second = tarTestText(400000, 7)
			}
			bound := func(size int) uint64 {
				header := uint64(1536) // generous for a short PAX header chain
				return compression.Bound(compression.Zstd, header) + compression.Bound(compression.Zstd, uint64(size+511)/512*512)
			}
			// Room for the completion reserve, the first bound and a little more; after its release, room
			// for the second unless it must not fit.
			budget, err := newTarCapacityBudget(&TarCapacityOptions{}, options.Mode, options.Compression)
			require.NoError(t, err)
			remaining := budget.closure + bound(len(first)) + 64<<10
			if !fits {
				remaining = budget.closure + bound(len(first)) + 4096
			}
			options.Capacity = &TarCapacityOptions{Initial: tarCapacityTestSample(remaining, tape.CapacityEstimate)}
			s, err := newTarTestWriteSession(d, options)
			require.NoError(t, err)
			writeTarTestMember(t, s, "first.txt", first, nil)
			<-d.entered
			opened := make(chan error, 1)
			ref, err := s.Target("second.txt", int64(len(second)))
			require.NoError(t, err)
			go func() {
				w, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "second.txt", size: int64(len(second))}}})
				if err == nil {
					if _, err = w.Write(second); err == nil {
						err = w.Finish(nil)
					}
				}
				opened <- err
			}()
			select {
			case err := <-opened:
				t.Fatalf("admission settled while the first member's frames were queued: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			close(d.release)
			err = <-opened
			if fits {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrTargetNoSpace)
				require.ErrorIs(t, err, ErrCapacityBoundary)
			}
			result, err := s.Finalize(context.Background(), nil)
			require.NoError(t, err)
			files := tarTestCompleted(t, s, result)
			require.Len(t, files, map[bool]int{true: 2, false: 1}[fits])
		})
	}
}

func TestTarCompressedEarlyWarningCutoff(t *testing.T) {
	// Members spanning several frames and records; every early-warning record keeps exactly the
	// members whose frames end within the accepted records.
	for _, algorithm := range tarTestAlgorithms {
		for _, fixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fixed=%t", algorithm, fixed), func(t *testing.T) {
				contents := [][]byte{tarTestText(3000, 8), randomTarBytes(9000, 9), tarTestText(30000, 10), randomTarBytes(2500, 11)}
				insideMember, insideFrame := false, false
				for warningAt := 1; ; warningAt++ {
					d := &tarTestDevice{records: []tarTestRecord{{mark: true}}, warningAt: warningAt}
					s, err := newTarTestWriteSession(d, tarCompressedOptions(t, fixed, 1024, algorithm))
					require.NoError(t, err)
					var stop error
					for i, data := range contents {
						name := fmt.Sprintf("member-%d.bin", i)
						ref, err := s.Target(name, int64(len(data)))
						require.NoError(t, err)
						w, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarTestInfo{name: name, size: int64(len(data))}})
						if err != nil {
							stop = err
							break
						}
						_, err = w.Write(data)
						if err = errors.Join(err, w.Finish(err)); err != nil {
							stop = err
							break
						}
					}
					result, err := s.Finalize(context.Background(), stop)
					require.NoError(t, err)
					if d.writes < warningAt {
						// The whole Tape file fit before this warning record.
						require.NoError(t, result.Stop)
						break
					}
					require.ErrorIs(t, result.Stop, ErrTargetNoSpace)
					accepted := uint64(warningAt * 1024)
					require.Len(t, d.records, 1+warningAt+1, "nothing follows the warning record but the filemark")
					data := tarTestBytes(d)
					frames, truncated := tarTestFrames(t, data)
					if truncated {
						insideFrame = true
					}
					kept := map[string]bool{}
					for _, file := range tarTestCompleted(t, s, result) {
						kept[file.Path] = true
						require.LessOrEqual(t, file.Storage.Metadata.GetTar().EndOffsetBytes, accepted)
					}
					for _, target := range s.targets {
						storage := storageOf(target.ref)
						if storage == nil {
							continue
						}
						locator := storage.Metadata.GetTar()
						survives := locator.EndOffsetBytes <= accepted
						require.Equal(t, survives, kept[target.path], "member %s", target.path)
						if locator.OffsetBytes < accepted && !survives {
							insideMember = true
						}
					}
					_ = frames
				}
				require.True(t, insideMember && insideFrame, "cut inside a member=%t, inside a frame=%t", insideMember, insideFrame)
			})
		}
	}
}

func TestTarCompressedSourceFailureVoidsItsMember(t *testing.T) {
	sourceErr := fmt.Errorf("%w, %w", transfer.ErrSourceRead, syscall.EIO)
	for _, algorithm := range tarTestAlgorithms {
		t.Run(string(algorithm), func(t *testing.T) {
			// The failed member is padded through the codec, and the marker starts frames of its own.
			d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
			s, err := newTarTestWriteSession(d, tarCompressedOptions(t, false, 4096, algorithm))
			require.NoError(t, err)
			writeTarTestMember(t, s, "first.txt", tarTestText(6000, 12), nil)
			ref, err := s.Target("bad.txt", 9000)
			require.NoError(t, err)
			w, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarTestInfo{name: "bad.txt", size: 9000}})
			require.NoError(t, err)
			_, err = w.Write(tarTestText(5000, 13))
			require.NoError(t, err)
			err = w.Finish(sourceErr)
			require.ErrorIs(t, err, transfer.ErrMemberSettled)
			require.Nil(t, storageOf(ref))
			require.Nil(t, storedOf(ref))
			writeTarTestMember(t, s, "next.txt", []byte("next"), nil)
			result, err := s.Finalize(context.Background(), nil)
			require.NoError(t, err)
			files := tarTestCompleted(t, s, result)
			require.Len(t, files, 2)

			data := tarTestBytes(d)
			decoded := tarTestDecoded(t, data)
			require.Len(t, decoded, 4)
			require.Equal(t, append(tarTestText(5000, 13), make([]byte, 4000)...), decoded[1].data)
			require.True(t, decoded[2].void)
			require.Equal(t, decoded[1].name, decoded[2].name)

			// The voided member and its marker lie between the published members' frames.
			frames, _ := tarTestFrames(t, data)
			starts := map[uint64]bool{}
			for _, frame := range frames {
				starts[frame.Offset] = true
			}
			first, next := files[0].Storage.Metadata.GetTar(), files[1].Storage.Metadata.GetTar()
			require.Less(t, first.EndOffsetBytes, next.OffsetBytes)
			require.True(t, starts[first.EndOffsetBytes] && starts[next.OffsetBytes])
		})
	}
}

func TestTarCompressedWriteFailureWithholdsQueuedMembers(t *testing.T) {
	// A device failure met while writing queued frames leaves no usable result.
	d := &tarTestDevice{records: []tarTestRecord{{mark: true}}, unknownAt: 2}
	s, err := newTarTestWriteSession(d, tarCompressedOptions(t, false, 1024, compression.Zstd))
	require.NoError(t, err)
	writeTarTestMember(t, s, "first.bin", randomTarBytes(5000, 14), nil)
	require.Equal(t, uint64(math.MaxUint64), storageOf(s.targets[0].ref).Metadata.GetTar().EndOffsetBytes,
		"a member whose last frame was never written ends past every record")
	require.Nil(t, storedOf(s.targets[0].ref))
	result, err := s.Finalize(context.Background(), nil)
	require.ErrorIs(t, err, ErrFinalizeUnusable)
	require.Nil(t, result)
}
