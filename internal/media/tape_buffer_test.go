package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"testing"
	"testing/synctest"
	"time"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/transfer/framedtar"
	"github.com/stretchr/testify/require"
)

const (
	pacedRecord = 4096
	// pacedTime is what the drive takes for one record while it streams.
	pacedTime = time.Millisecond
	// pacedBuffer holds 64 records, so it carries the Tape through a stop of 64 times pacedTime.
	pacedBuffer = 64 * pacedRecord
)

// pacedTape is a drive without a buffer of its own: a record that does not follow the last one at once
// finds the Tape stopped.
type pacedTape struct {
	*tarPositionDevice
	next  time.Time // when the Tape has passed the last record
	moved bool
	stops int
}

func (d *pacedTape) pass() {
	if d.moved && time.Now().After(d.next) {
		d.stops++
	}
	time.Sleep(pacedTime)
	d.next, d.moved = time.Now(), true
}

func (d *pacedTape) Write(ctx context.Context, data []byte) (tape.RecordResult, error) {
	d.pass()
	return d.tarPositionDevice.Write(ctx, data)
}

func (d *pacedTape) Read(ctx context.Context, data []byte) (tape.RecordResult, error) {
	d.pass()
	return d.tarPositionDevice.Read(ctx, data)
}

// pacedFiles are files of size bytes that take records records on a Tape without their headers.
func pacedFiles(size, records int) (files []testTarFile) {
	for index := range max(records*pacedRecord/size, 1) {
		files = append(files, testTarFile{name: fmt.Sprintf("file-%05d", index), data: randomTarBytes(size, uint64(index))})
	}
	return files
}

type testTarFile struct {
	name string
	data []byte
}

// TestTapeWriteKeepsStreaming writes files whose source stops for a while: neither large nor small ones
// stop the Tape while the buffer lasts.
func TestTapeWriteKeepsStreaming(t *testing.T) {
	for _, size := range []int{16 * pacedRecord, 2000, 100} {
		for _, test := range []struct {
			name  string
			stall time.Duration
			stops int
		}{
			{"within the buffer", 50 * pacedTime, 0},
			{"beyond the buffer", 400 * pacedTime, 1},
		} {
			t.Run(fmt.Sprintf("%d/%s", size, test.name), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					drive := &pacedTape{tarPositionDevice: &tarPositionDevice{tarTestDevice: &tarTestDevice{}}}
					options := tarTestOptions(t, false, pacedRecord)
					options.Buffer = pacedBuffer
					session, err := newTarTestWriteSession(drive, options)
					require.NoError(t, err)

					// The source is twice as fast as the Tape, but stops once.
					files := pacedFiles(size, 400)
					fed := 0
					pace := func(n int) {
						before := fed
						fed += n
						time.Sleep(time.Duration(n) * pacedTime / pacedRecord / 2)
						if half := 200 * pacedRecord; before < half && fed >= half {
							time.Sleep(test.stall)
						}
					}
					for _, file := range files {
						writePaced(t, session, file, pace)
					}
					result, err := session.Finalize(t.Context(), nil)
					require.NoError(t, err)
					require.Len(t, tarTestCompleted(t, session, result), len(files))
					require.Equal(t, test.stops, drive.stops)
				})
			})
		}
	}
}

// writePaced writes one file in parts of at most a record, calling pace for each.
func writePaced(t *testing.T, session WriteSession, file testTarFile, pace func(int)) {
	t.Helper()
	target, err := session.Target(file.name, int64(len(file.data)))
	require.NoError(t, err)
	writer, err := target.Content.Open(t.Context(), transfer.ContentMetadata{Info: tarTestInfo{name: file.name, size: int64(len(file.data))}})
	require.NoError(t, err)
	for data := file.data; len(data) > 0; {
		part := data[:min(len(data), pacedRecord)]
		pace(len(part))
		_, err = writeContent(writer, part)
		require.NoError(t, err)
		data = data[len(part):]
	}
	require.NoError(t, writer.Finish(nil, nil))
}

// TestTapeWriteFillsUpBeforeItGoesOn feeds the Tape at half its speed: it stops once for each two buffers
// of data, not for each record.
func TestTapeWriteFillsUpBeforeItGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		drive := &pacedTape{tarPositionDevice: &tarPositionDevice{tarTestDevice: &tarTestDevice{}}}
		options := tarTestOptions(t, false, pacedRecord)
		options.Buffer = pacedBuffer
		session, err := newTarTestWriteSession(drive, options)
		require.NoError(t, err)
		const records = 1024
		for _, file := range pacedFiles(1000, records) {
			writePaced(t, session, file, func(n int) { time.Sleep(time.Duration(n) * 4 * pacedTime / pacedRecord) })
		}
		_, err = session.Finalize(t.Context(), nil)
		require.NoError(t, err)
		require.Positive(t, drive.stops)
		require.LessOrEqual(t, drive.stops, 2*drive.writes*pacedRecord/pacedBuffer)
		require.Less(t, drive.stops, drive.writes/20)
	})
}

// TestParityAreaKeepsStreaming stops the scratch disk while a parity shard goes to Tape.
func TestParityAreaKeepsStreaming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		drive := &pacedTape{tarPositionDevice: &tarPositionDevice{tarTestDevice: &tarTestDevice{}}}
		object, err := newTapeObject(drive, tarTestOptions(t, false, pacedRecord), 0)
		require.NoError(t, err)
		const size = 400 * pacedRecord
		payload := &pacedReader{Reader: bytes.NewReader(randomTarBytes(size, 1)), stallAt: size / 2, stall: 60 * pacedTime}
		packer := &objectPacker{options: framedtar.Options{}, writtenAt: time.Unix(1, 0), buffer: newObjectBuffer(pacedBuffer, pacedRecord)}
		_, err = packer.write(t.Context(), func(string, uint64) (objectWriter, error) { return object, nil }, "",
			packedFile{name: "payload", size: size, content: payload})
		require.NoError(t, err)
		require.Zero(t, drive.stops)
	})
}

// TestMemberKeepsStreaming stops the disk of the local data shards while a member's data goes to Tape: the
// Tape goes on while the buffer lasts, and the disk gets everything the Tape accepted.
func TestMemberKeepsStreaming(t *testing.T) {
	for _, test := range []struct {
		name  string
		stall time.Duration
		stops int
	}{
		{"within the buffer", 40 * pacedTime, 0},
		{"beyond the buffer", 400 * pacedTime, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				drive := &pacedTape{tarPositionDevice: &tarPositionDevice{tarTestDevice: &tarTestDevice{}}}
				options := tarTestOptions(t, false, pacedRecord)
				object, err := newTapeObject(drive, options, 0)
				require.NoError(t, err)

				// The disk is twice as fast as the Tape, but stops once.
				var kept []byte
				keep := func(p []byte) error {
					before := len(kept)
					kept = append(kept, p...)
					time.Sleep(time.Duration(len(p)) * pacedTime / pacedRecord / 2)
					if half := 200 * pacedRecord; before < half && len(kept) >= half {
						time.Sleep(test.stall)
					}
					return nil
				}
				sink := newObjectSink(t.Context(), newObjectBuffer(pacedBuffer, pacedRecord), object, keeper{keep, 8 * pacedRecord})
				content := randomTarBytes(400*pacedRecord+5, 1)
				_, err = sink.Write(content)
				require.NoError(t, err)
				require.NoError(t, sink.end(false))
				require.Equal(t, test.stops, drive.stops)
				require.Equal(t, 401*pacedRecord, len(kept))
				require.True(t, bytes.HasPrefix(kept, content))
			})
		})
	}
}

// pacedReader reads at twice the speed of a pacedTape and stops once.
type pacedReader struct {
	io.Reader
	read, stallAt int
	stall         time.Duration
}

func (r *pacedReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p[:min(len(p), pacedRecord)])
	time.Sleep(time.Duration(n) * pacedTime / pacedRecord / 2)
	if r.read < r.stallAt && r.read+n >= r.stallAt {
		time.Sleep(r.stall)
	}
	r.read += n
	return n, err
}

// tapeWithFiles returns a drive whose Tape file 1 holds files, and where each lies.
func tapeWithFiles(t *testing.T, files []testTarFile) (*tarPositionDevice, []*tarTestFile) {
	t.Helper()
	drive := &tarPositionDevice{tarTestDevice: &tarTestDevice{records: []tarTestRecord{{mark: true}}}}
	session, err := newTarTestWriteSession(drive, tarTestOptions(t, false, pacedRecord))
	require.NoError(t, err)
	for _, file := range files {
		writePaced(t, session, file, func(int) {})
	}
	result, err := session.Finalize(t.Context(), nil)
	require.NoError(t, err)
	written := tarTestCompleted(t, session, result)
	require.Len(t, written, len(files))
	drive.base, drive.bits = 0, 64
	return drive, written
}

// readPaced reads one file and checks it, calling pace for each part.
func readPaced(t *testing.T, session ReadSession, at *tarTestFile, want []byte, pace func(int)) {
	t.Helper()
	source, err := session.Source(at.request())
	require.NoError(t, err)
	file, err := source.Content.Open(t.Context())
	require.NoError(t, err)
	got, part := make([]byte, 0, len(want)), make([]byte, pacedRecord)
	for {
		n, err := file.Read(part)
		got = append(got, part[:n]...)
		pace(n)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
	}
	require.True(t, bytes.Equal(want, got), at.Path)
	require.NoError(t, file.Close())
}

// TestTapeReadKeepsStreaming reads files to a target that stops for a while: neither large nor small ones
// stop the Tape while the buffer lasts.
func TestTapeReadKeepsStreaming(t *testing.T) {
	for _, size := range []int{16 * pacedRecord, 2000, 100} {
		for _, test := range []struct {
			name  string
			stall time.Duration
			stops int
		}{
			{"within the buffer", 50 * pacedTime, 0},
			{"beyond the buffer", 400 * pacedTime, 1},
		} {
			t.Run(fmt.Sprintf("%d/%s", size, test.name), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					files := pacedFiles(size, 400)
					held, written := tapeWithFiles(t, files)
					drive := &pacedTape{tarPositionDevice: held}
					options := tarTestOptions(t, false, pacedRecord)
					options.Buffer, options.Navigator = pacedBuffer, drive
					session, err := newTarTestReadSession(drive, options)
					require.NoError(t, err)
					require.True(t, session.Capabilities().Buffered)

					// The target is twice as fast as the Tape, but stops once.
					taken := 0
					for index, file := range files {
						readPaced(t, session, written[index], file.data, func(n int) {
							before := taken
							taken += n
							time.Sleep(time.Duration(n) * pacedTime / pacedRecord / 2)
							if half := 200 * pacedRecord; before < half && taken >= half {
								time.Sleep(test.stall)
							}
						})
					}
					require.Equal(t, test.stops, drive.stops)
					require.NoError(t, finalizeErr(session.Finalize(t.Context(), nil)))
				})
			})
		}
	}
}

// slotTape remembers which parts of the buffer the drive read into.
type slotTape struct {
	*pacedTape
	slots map[*byte]bool
}

func (d *slotTape) Read(ctx context.Context, data []byte) (tape.RecordResult, error) {
	d.slots[&data[0]] = true
	return d.pacedTape.Read(ctx, data)
}

// TestTapeReadReusesWarmSlots reads files to a target that keeps up with the Tape: the records go through a
// few slots, and the rest of the buffer stays untouched.
func TestTapeReadReusesWarmSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		files := pacedFiles(16*pacedRecord, 400)
		held, written := tapeWithFiles(t, files)
		drive := &slotTape{pacedTape: &pacedTape{tarPositionDevice: held}, slots: make(map[*byte]bool)}
		options := tarTestOptions(t, false, pacedRecord)
		options.Buffer, options.Navigator = pacedBuffer, drive
		session, err := newTarTestReadSession(drive, options)
		require.NoError(t, err)
		for index, file := range files {
			readPaced(t, session, written[index], file.data, func(n int) { time.Sleep(time.Duration(n) * pacedTime / pacedRecord / 2) })
		}
		require.NoError(t, finalizeErr(session.Finalize(t.Context(), nil)))
		require.LessOrEqual(t, len(drive.slots), 3)
	})
}

// TestTapeReadLeavesTheRestAlone reads one file of many: the drive reads little beyond it.
func TestTapeReadLeavesTheRestAlone(t *testing.T) {
	files := pacedFiles(8*pacedRecord, 800)
	drive, written := tapeWithFiles(t, files)
	options := tarTestOptions(t, false, pacedRecord)
	options.Buffer, options.Navigator = pacedBuffer, drive
	session, err := newTarTestReadSession(drive, options)
	require.NoError(t, err)
	readPaced(t, session, written[50], files[50].data, func(int) {})
	require.NoError(t, finalizeErr(session.Finalize(t.Context(), nil)))
	require.LessOrEqual(t, drive.reads, 2*10)
}

// TestTapeReadAheadIsInvisible reads files in random orders, with and without LOCATE, over a bad record or
// ones that are too short, and gets what the bare drive gives.
func TestTapeReadAheadIsInvisible(t *testing.T) {
	var files []testTarFile
	rng := rand.New(rand.NewPCG(5, 7))
	for index := range 60 {
		files = append(files, testTarFile{name: fmt.Sprintf("f%02d", index), data: randomTarBytes(rng.IntN(6*pacedRecord), uint64(index))})
	}
	for seed := range uint64(60) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 1))
			held, written := tapeWithFiles(t, files)
			var bad map[int]bool
			if seed%2 == 1 {
				bad = map[int]bool{1 + rng.IntN(len(held.records)-3): true}
			}
			for range seed % 5 * 4 {
				short := &held.records[1+rng.IntN(len(held.records)-3)]
				short.data = short.data[:len(short.data)/2]
			}
			order := rng.Perm(len(files))[:30]
			if seed%3 == 0 {
				order = []int{}
				for index := range files {
					order = append(order, index)
				}
			}
			read := func(buffer int64) (outcomes []string) {
				drive := &badRecordTape{tarPositionDevice: &tarPositionDevice{tarTestDevice: &tarTestDevice{records: held.records}, bits: 64}, bad: bad}
				options := tarTestOptions(t, false, pacedRecord)
				options.Buffer = buffer
				if seed%4 < 2 {
					options.Navigator = drive
				}
				session, err := newTarTestReadSession(drive, options)
				require.NoError(t, err)
				for _, index := range order {
					source, err := session.Source(written[index].request())
					require.NoError(t, err)
					file, err := source.Content.Open(t.Context())
					var content []byte
					if err == nil {
						content, err = io.ReadAll(file)
						err = errors.Join(err, file.Close())
					}
					if err == nil {
						require.True(t, bytes.Equal(files[index].data, content), files[index].name)
					}
					outcomes = append(outcomes, fmt.Sprintf("%d medium=%t failed=%t", index, tape.IsMediumError(err), err != nil))
				}
				require.NoError(t, finalizeErr(session.Finalize(t.Context(), nil)))
				return outcomes
			}
			require.Equal(t, read(0), read(int64(pacedRecord*(1+rng.IntN(20)))))
		})
	}
}

// badRecordTape fails to read some records with a medium error, which leaves the drive behind them.
type badRecordTape struct {
	*tarPositionDevice
	bad map[int]bool
}

func (d *badRecordTape) Read(ctx context.Context, data []byte) (tape.RecordResult, error) {
	if d.bad[d.cursor] {
		d.cursor++
		return tape.RecordResult{}, fmt.Errorf("%w, %w", tape.ErrMediumError, &tape.CommandError{Sense: tape.Sense{Key: 3, ASC: 0x11}})
	}
	return d.tarPositionDevice.Read(ctx, data)
}

// TestObjectSinkPassesEverythingOn writes random parts through small buffers to an object that may fail, and
// keeps what the object took, which may fail too.
func TestObjectSinkPassesEverythingOn(t *testing.T) {
	for seed := range uint64(400) {
		rng := rand.New(rand.NewPCG(seed, 2))
		content := randomTarBytes(rng.IntN(20_000), seed)
		object := &recordingObject{failAfter: -1, unit: 1}
		if rng.IntN(2) == 0 {
			object.unit = 1 + rng.IntN(600)
		}
		if rng.IntN(3) == 0 {
			object.failAfter = rng.IntN(len(content)+1) / object.unit * object.unit
		}
		var kept []byte
		keep, keepFails := keeper{turn: int64(1 + rng.IntN(1000))}, -1
		if rng.IntN(3) == 0 {
			keepFails = rng.IntN(len(content) + 1)
		}
		if rng.IntN(2) == 0 {
			keep.take = func(p []byte) error {
				if keepFails >= 0 && len(kept)+len(p) > keepFails {
					return errKeepFailed
				}
				kept = append(kept, p...)
				return nil
			}
		}
		sink := newObjectSink(t.Context(), newObjectBuffer(int64(1+rng.IntN(3000)), object.unit), object, keep)
		var err error
		for rest := content; len(rest) > 0 && err == nil; {
			n := min(len(rest), 1+rng.IntN(5000))
			_, err = sink.Write(rest[:n])
			rest = rest[n:]
		}
		drop := err != nil || rng.IntN(4) == 0
		if failure := sink.end(drop); err == nil {
			err = failure
		}

		// The object took the content in order and in whole units, filled up by a frame that says nothing.
		require.EqualValues(t, len(object.taken), sink.out)
		require.Zero(t, len(object.taken)%object.unit)
		same := min(len(content), len(object.taken))
		require.True(t, bytes.Equal(content[:same], object.taken[:same]))
		if rest := object.taken[same:]; len(rest) > 0 {
			require.Less(t, len(rest), object.unit+compression.MinPaddingBytes)
			_, frameErr := io.Copy(io.Discard, compression.NewStreamReader(bytes.NewReader(rest)))
			require.NoError(t, frameErr)
		}

		// What it took was kept, unless keeping failed.
		require.True(t, bytes.HasPrefix(object.taken, kept))
		if keep.take != nil && sink.keepErr == nil {
			require.Len(t, kept, len(object.taken))
		}
		switch {
		case err != nil:
			require.True(t, errors.Is(err, errObjectFailed) || errors.Is(err, errKeepFailed), err)
		case !drop:
			require.GreaterOrEqual(t, len(object.taken), len(content))
		}
	}
}

var errObjectFailed, errKeepFailed = errors.New("object failed"), errors.New("keep failed")

// recordingObject keeps what it takes and fails once it has failAfter bytes, unless that is negative.
type recordingObject struct {
	objectWriter
	unit      int
	taken     []byte
	failAfter int
}

func (o *recordingObject) Unit() int { return o.unit }

func (o *recordingObject) Write(_ context.Context, p []byte) (int, error) {
	if len(p)%o.unit != 0 {
		panic("the object got a part of a unit")
	}
	if o.failAfter >= 0 && len(o.taken)+len(p) > o.failAfter {
		n := o.failAfter - len(o.taken)
		o.taken = append(o.taken, p[:n]...)
		return n, errObjectFailed
	}
	o.taken = append(o.taken, p...)
	return len(p), nil
}
