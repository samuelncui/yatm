package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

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

// tarTestFrames walks the frames of a Tape file's bytes; it stops at truncation.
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

func TestTarWriteFramesMembers(t *testing.T) {
	text := tarTestText(64<<10, 1)
	members := []struct {
		name       string
		data       []byte
		compressed bool // the rule compresses the member when Compression is on
	}{
		{"notes.txt", text, true},
		{"small.txt", []byte("below the four KiB minimum"), false},
		{"photo.JPG", text[:20000], false},
		{"empty", nil, false},
		{"large.log", tarTestText(compression.MinFrameBytes+5000, 2), true},
	}
	for _, algorithm := range tarTestChoices {
		for _, fixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fixed=%t", tarChoiceName(algorithm), fixed), func(t *testing.T) {
				d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
				options := tarChoiceOptions(t, fixed, 16<<10, algorithm)
				s, err := newTarTestWriteSession(d, options)
				require.NoError(t, err)
				for _, member := range members {
					writeTarTestMember(t, s, member.name, member.data, nil)
				}
				result, err := s.Finalize(context.Background(), nil)
				require.NoError(t, err)
				files := tarTestCompleted(t, s, result)
				require.Len(t, files, len(members))

				// Members follow each other, each from its first frame's start to its last frame's end, stored in
				// Raw frames or compressed as the rule decides. Compression off writes Zstandard frames.
				data := tarTestBytes(d)
				frames, truncated := tarTestFrames(t, data)
				require.False(t, truncated)
				format := algorithm
				if format == "" {
					format = compression.Zstd
				}
				starts := make(map[uint64]compression.FrameInfo)
				for _, frame := range frames[:len(frames)-1] {
					require.Equal(t, format, frame.Algorithm)
					starts[frame.Offset] = frame
				}
				previous := uint64(0)
				for i, member := range members {
					require.Equal(t, previous, files[i].start(), "members are contiguous")
					require.Contains(t, starts, files[i].start(), "member %d starts a frame", i)
					require.Contains(t, starts, files[i].end(), "member %d ends at a frame boundary", i)
					previous = files[i].end()
					want := ""
					if algorithm != "" && member.compressed {
						want = string(algorithm)
					}
					require.Equal(t, want, files[i].Storage.Metadata.GetCompression(), member.name)
					if len(member.data) != 0 && len(member.data) < 100<<10 {
						extent := data[files[i].start():files[i].end()]
						require.Equal(t, want == "", bytes.Contains(extent, member.data), "member %s", member.name)
					}
				}

				// The end blocks have a frame of their own, and a skippable frame fills the last record.
				require.Zero(t, len(data)%(16<<10))
				end, last := starts[previous], frames[len(frames)-1]
				require.EqualValues(t, 1024, end.ContentSize)
				require.Equal(t, last.Offset, end.Offset+end.Size)
				require.True(t, last.Skippable)
				require.Equal(t, uint64(len(data)), last.Offset+last.Size)

				// Decoding the whole Tape file yields the archive the public tools read.
				decoded := tarStreamMembers(t, data)
				require.Len(t, decoded, len(members))
				for i, member := range members {
					require.Equal(t, member.name, decoded[i].name)
					require.True(t, bytes.Equal(member.data, decoded[i].data))
				}
			})
		}
	}
}

func TestTarLastRecordIsFilledByASkippableFrame(t *testing.T) {
	// Compressed content of varying size moves the end blocks' frame across a 512-byte record; the
	// skippable frame fills the record, through one more record when fewer than eight bytes remain.
	for _, algorithm := range []compression.Algorithm{compression.Zstd, compression.LZ4} {
		for _, fixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fixed=%t", algorithm, fixed), func(t *testing.T) {
				seen := map[string]bool{}
				for size := 5000; size < 9000 && len(seen) < 3; size++ {
					d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
					s, err := newTarTestWriteSession(d, tarChoiceOptions(t, fixed, 512, algorithm))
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

func TestTarFinishQueuesAndStorageWaits(t *testing.T) {
	// Finish returns while the member's frames wait for the drive; its storage is known once they are written.
	d := newTarGateDevice()
	s, err := newTarTestWriteSession(d, tarChoiceOptions(t, false, 4096, compression.Zstd))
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

func TestTarCapacityReservesBoundAndReleases(t *testing.T) {
	for _, algorithm := range tarTestChoices {
		t.Run(tarChoiceName(algorithm), func(t *testing.T) {
			// A member reserves the most its frames can occupy and releases the rest at its last frame.
			d := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
			options := tarChoiceOptions(t, false, 4096, algorithm)
			options.Capacity = tarCapacityTestOptions(10 << 20)
			s, err := newTarTestWriteSession(d, options)
			require.NoError(t, err)
			data := tarTestText(100000, 5)
			ref, w, err := openTarTestMember(t, context.Background(), s, "notes.txt", len(data))
			require.NoError(t, err)
			reserved := func() uint64 {
				budget := s.tape().capacity
				budget.mu.Lock()
				defer budget.mu.Unlock()
				return budget.reservedBytes
			}
			require.Equal(t, tarTestBound(t, options, "notes.txt", len(data)), reserved())
			_, err = writeContent(w, data)
			require.NoError(t, err)
			require.NoError(t, w.Finish(nil, nil))
			stored := storedOf(ref)
			require.Equal(t, algorithm != "", *stored < int64(len(data))/2)
			require.Equal(t, uint64(*stored), reserved(), "the unused bound is released")
			_, err = s.Finalize(context.Background(), nil)
			require.NoError(t, err)
		})
	}
}

func TestTarCapacityWaitsForQueuedReleases(t *testing.T) {
	// The second member's bound fits only after the first member's frames are written and release
	// their unused bound, so admission waits for them before refusing.
	for _, fits := range []bool{true, false} {
		t.Run(fmt.Sprintf("fits=%t", fits), func(t *testing.T) {
			d := newTarGateDevice()
			options := tarChoiceOptions(t, false, 4096, compression.Zstd)
			first, second := tarTestText(200000, 6), tarTestText(150000, 7)
			if !fits {
				second = tarTestText(400000, 7)
			}
			// Room for the closing reserve, the first bound and a little more; after its release, room for the
			// second unless it must not fit.
			remaining := tarTestClosure(options) + tarTestBound(t, options, "first.txt", len(first)) + 4096
			options.Capacity = tarCapacityTestOptions(remaining)
			s, err := newTarTestWriteSession(d, options)
			require.NoError(t, err)
			writeTarTestMember(t, s, "first.txt", first, nil)
			<-d.entered
			opened := make(chan error, 1)
			go func() {
				_, w, err := openTarTestMember(t, context.Background(), s, "second.txt", len(second))
				if err == nil {
					if _, err = writeContent(w, second); err == nil {
						err = w.Finish(nil, nil)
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

func TestTarEarlyWarningCutoff(t *testing.T) {
	// Members spanning several frames and records; every early-warning record keeps exactly the
	// members whose frames end within the accepted records.
	for _, algorithm := range tarTestChoices {
		for _, fixed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fixed=%t", tarChoiceName(algorithm), fixed), func(t *testing.T) {
				contents := [][]byte{tarTestText(3000, 8), randomTarBytes(9000, 9), tarTestText(30000, 10), randomTarBytes(2500, 11)}
				insideMember, insideFrame := false, false
				for warningAt := 1; ; warningAt++ {
					d := &tarTestDevice{records: []tarTestRecord{{mark: true}}, warningAt: warningAt}
					s, err := newTarTestWriteSession(d, tarChoiceOptions(t, fixed, 1024, algorithm))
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
						_, err = writeContent(w, data)
						if err = errors.Join(err, w.Finish(nil, err)); err != nil {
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
					if _, truncated := tarTestFrames(t, data); truncated {
						insideFrame = true
					}
					kept := map[string]bool{}
					for _, file := range tarTestCompleted(t, s, result) {
						kept[file.Path] = true
						require.LessOrEqual(t, file.end(), accepted)
					}
					for _, target := range s.targets {
						storage, stored := target.ref.Position()
						if storage == nil {
							continue
						}
						start := storage.Metadata.GetTar().OffsetBytes
						survives := start+uint64(*stored) <= accepted
						require.Equal(t, survives, kept[target.path], "member %s", target.path)
						if start < accepted && !survives {
							insideMember = true
						}
					}
				}
				require.True(t, insideMember && insideFrame, "cut inside a member=%t, inside a frame=%t", insideMember, insideFrame)
			})
		}
	}
}

func TestTarWriteFailureWithholdsQueuedMembers(t *testing.T) {
	// A device failure met while writing queued frames leaves no usable result.
	d := &tarTestDevice{records: []tarTestRecord{{mark: true}}, unknownAt: 2}
	s, err := newTarTestWriteSession(d, tarChoiceOptions(t, false, 1024, compression.Zstd))
	require.NoError(t, err)
	writeTarTestMember(t, s, "first.bin", randomTarBytes(5000, 14), nil)
	require.EqualValues(t, math.MaxInt64, *storedOf(s.targets[0].ref),
		"a member whose last frame was never written reaches past every record")
	require.Zero(t, storageOf(s.targets[0].ref).Metadata.GetTar().OffsetBytes)
	result, err := s.Finalize(context.Background(), nil)
	require.ErrorIs(t, err, ErrFinalizeUnusable)
	require.Nil(t, result)
	require.Zero(t, d.marks, "no filemark follows a device failure")
}
