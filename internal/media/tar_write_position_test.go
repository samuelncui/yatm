package media

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

type tarWritePositionDevice struct {
	*tarTestDevice
	start         tape.Position
	bits          uint32
	queries       int
	zeroWarningAt int
	observe       func(int, tape.Position) (tape.Position, error)
}

func (d *tarWritePositionDevice) Write(ctx context.Context, data []byte) (tape.RecordResult, error) {
	if d.writes+1 == d.zeroWarningAt {
		d.writes++
		return tape.RecordResult{AcceptedKnown: true, EarlyWarning: true}, tape.ErrEarlyWarning
	}
	return d.tarTestDevice.Write(ctx, data)
}

func (d *tarWritePositionDevice) Position(context.Context) (tape.Position, error) {
	d.queries++
	position := d.start
	position.Object += uint64(len(d.records))
	position.File += uint64(d.marks)
	if d.observe != nil {
		return d.observe(d.queries, position)
	}
	return position, nil
}

func (*tarWritePositionDevice) Locate(context.Context, uint32, uint64) error {
	return errors.New("writer must not locate")
}

func (d *tarWritePositionDevice) AddressBits() uint32 { return d.bits }

type tarWritePositionInfo struct{ tarTestInfo }

func (tarWritePositionInfo) ModTime() time.Time { return time.Unix(1000, 0) }

func newTarWritePositionDevice() *tarWritePositionDevice {
	// Tape file 1 follows an empty Tape file 0, so its first object is 1.
	return &tarWritePositionDevice{tarTestDevice: &tarTestDevice{}, bits: 64,
		start: tape.Position{Object: 1, File: 1, ObjectKnown: true, FileKnown: true}}
}

func writeTarPositionMember(t *testing.T, session WriteSession, name string, size int) {
	t.Helper()
	_, writer, err := openTarTestMember(t, context.Background(), session, name, size)
	require.NoError(t, err)
	_, err = writeContent(writer, make([]byte, size))
	require.NoError(t, err)
	require.NoError(t, finishTarTestMember(writer, make([]byte, size)))
}

func tarWriteLocator(t *testing.T, file *tarTestFile) *entity.TarMetadata {
	t.Helper()
	locator := file.Storage.Metadata.GetTar()
	require.NoError(t, entity.ValidateTarMember(locator, file.StoredSize))
	return locator
}

func TestTarWritePositionsCountBytesAndPadTheFinalRecord(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		t.Run(map[bool]string{false: "variable", true: "fixed"}[fixed], func(t *testing.T) {
			// Tape file 1 follows a three-record Tape file 0; two members share one record, and position
			// queries only check its start and completion.
			device := newTarWritePositionDevice()
			device.start.Object = 4
			options := tarTestOptions(t, fixed, 8192)
			options.Navigator, options.Offset = device, 3*8192
			session, err := newTarTestWriteSession(device, options)
			require.NoError(t, err)
			require.Zero(t, device.queries)
			writeTarPositionMember(t, session, "first", 1)
			writeTarPositionMember(t, session, "second", 1)
			require.Equal(t, 1, device.queries)
			result, err := session.Finalize(context.Background(), nil)
			require.NoError(t, err)

			// Both record modes end the Tape file with a full record. A copy starts at its first frame, and its
			// stored size reaches its last frame's end, tar header and trailer included.
			files := tarTestCompleted(t, session, result)
			require.Len(t, files, 2)
			require.Equal(t, 2, device.queries)
			require.Len(t, device.records, 2)
			require.Len(t, device.records[0].data, 8192)
			for index, file := range files {
				require.EqualValues(t, 3*8192+index*tarRawSize(1), tarWriteLocator(t, file).OffsetBytes)
				require.EqualValues(t, tarRawSize(1), *file.StoredSize)
				require.Empty(t, file.Storage.Metadata.Compression, "the member is stored Raw")
			}
		})
	}
}

func TestTarWritePositionAcrossRecordsAndLongPAX(t *testing.T) {
	for _, name := range []string{"short", strings.Repeat("long/", 30) + "member"} {
		t.Run(name, func(t *testing.T) {
			// Small records force the header/PAX chain and the member's end across accepted record boundaries.
			device := newTarWritePositionDevice()
			options := tarTestOptions(t, false, 512)
			options.Navigator = device
			session, err := newTarTestWriteSession(device, options)
			require.NoError(t, err)
			writeTarPositionMember(t, session, name, 1)
			session.settle()
			memberRecords := len(device.records)
			result, err := session.Finalize(context.Background(), nil)
			require.NoError(t, err)
			files := tarTestCompleted(t, session, result)
			require.Len(t, files, 1)
			require.Zero(t, tarWriteLocator(t, files[0]).OffsetBytes)
			require.EqualValues(t, memberRecords, files[0].end()/512, "the member's last byte lies in the next record")
			require.NotZero(t, files[0].end()%512)
			require.Equal(t, 2, device.queries)
		})
	}
}

func TestTarWriteOptionalPositionUnknownSkipsTheCheck(t *testing.T) {
	for _, query := range []int{1, 2} {
		for _, unsupported := range []bool{false, true} {
			t.Run(fmt.Sprintf("query%d/%s", query, map[bool]string{false: "GOOD unknown", true: "unsupported"}[unsupported]), func(t *testing.T) {
				// Clean optional-query absence leaves the counted locator unchanged.
				device := newTarWritePositionDevice()
				device.observe = func(call int, position tape.Position) (tape.Position, error) {
					if call == query {
						if unsupported {
							return tape.Position{}, tape.ErrUnsupported
						}
						position.ObjectKnown = false
					}
					return position, nil
				}
				options := tarTestOptions(t, false, 4096)
				options.Navigator = device
				session, err := newTarTestWriteSession(device, options)
				require.NoError(t, err)
				writeTarPositionMember(t, session, "sequential", 1)
				result, err := session.Finalize(context.Background(), nil)
				require.NoError(t, err)
				files := tarTestCompleted(t, session, result)
				require.Len(t, files, 1)
				locator := tarWriteLocator(t, files[0])
				require.Equal(t, query, device.queries)
				require.EqualValues(t, 1, locator.TapeFile)
				require.Zero(t, locator.OffsetBytes)
				require.EqualValues(t, tarRawSize(1), files[0].end())
			})
		}
	}
}

func TestTarWritePositionContradictionsNeverPublish(t *testing.T) {
	for name, change := range map[string]func(tape.Position) (tape.Position, error){
		"partition":    func(p tape.Position) (tape.Position, error) { p.Partition = 1; return p, nil },
		"file":         func(p tape.Position) (tape.Position, error) { p.File++; return p, nil },
		"object reset": func(p tape.Position) (tape.Position, error) { p.Object = 0; return p, nil },
		"beginning":    func(p tape.Position) (tape.Position, error) { p.Beginning = true; return p, nil },
		"malformed":    func(p tape.Position) (tape.Position, error) { return p, tape.ErrMalformed },
		"uncertain":    func(p tape.Position) (tape.Position, error) { return p, tape.ErrUncertain },
		"mixed unsupported": func(p tape.Position) (tape.Position, error) {
			return p, errors.Join(tape.ErrUnsupported, errors.New("drive failure"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			// A completed mark is insufficient when the subsequent exact position contradicts the write.
			device := newTarWritePositionDevice()
			device.observe = func(call int, p tape.Position) (tape.Position, error) {
				if call == 2 {
					return change(p)
				}
				return p, nil
			}
			options := tarTestOptions(t, false, 4096)
			options.Navigator = device
			session, err := newTarTestWriteSession(device, options)
			require.NoError(t, err)
			writeTarPositionMember(t, session, "member", 1)
			result, err := session.Finalize(context.Background(), nil)
			require.Nil(t, result)
			require.ErrorIs(t, err, ErrFinalizeUnusable)
			require.Equal(t, 1, device.marks)
		})
	}
}

func TestTarWritePositionWidth(t *testing.T) {
	// A 32-bit pair cannot report the completed object past its range, so only the start is checked.
	device := newTarWritePositionDevice()
	device.bits = 32
	device.start.Object = math.MaxUint32
	options := tarTestOptions(t, false, 512)
	options.Navigator, options.Offset = device, (math.MaxUint32-1)*512
	session, err := newTarTestWriteSession(device, options)
	require.NoError(t, err)
	writeTarPositionMember(t, session, "sequential", 1)
	result, err := session.Finalize(context.Background(), nil)
	require.NoError(t, err)
	files := tarTestCompleted(t, session, result)
	require.Len(t, files, 1)
	require.Equal(t, options.Offset, tarWriteLocator(t, files[0]).OffsetBytes)
	require.Equal(t, 1, device.queries)
	require.Equal(t, 5, device.writes)
	require.Equal(t, 1, device.marks)
}

func TestTarWritePositionsPublishSettledStop(t *testing.T) {
	for _, zero := range []bool{false, true} {
		for _, warning := range []bool{false, true} {
			t.Run(map[bool]string{false: "accepted", true: "unissued"}[zero]+map[bool]string{false: " cancel", true: " EW"}[warning], func(t *testing.T) {
				// The first member ends in the fifth record; the next command can settle with zero or full acceptance.
				device := newTarWritePositionDevice()
				device.writeErrorAt = 6
				device.rejectWrite = zero
				device.writeErr = context.Canceled
				if warning {
					device.writeErrorAt = 0
					device.warningAt = 6
					if zero {
						device.warningAt = 0
						device.zeroWarningAt = 6
					}
				}
				options := tarTestOptions(t, false, 512)
				options.Navigator = device
				session, err := newTarTestWriteSession(device, options)
				require.NoError(t, err)
				writeTarPositionMember(t, session, "first", 1)
				cause := stopTarTestSession(t, session)

				// Both settlements validate the accepted members and query the final position.
				result, err := session.Finalize(context.Background(), cause)
				require.NoError(t, err)
				files := tarTestCompleted(t, session, result)
				require.Len(t, files, 1)
				require.Zero(t, tarWriteLocator(t, files[0]).OffsetBytes)
				require.EqualValues(t, tarRawSize(1), files[0].end())
				require.Equal(t, 2, device.queries)
			})
		}
	}
}

func TestTarWritePositionLazyEmptyFileAndUnknownOrdinal(t *testing.T) {
	// A Session without a member observes the start but writes no trailer, padding or filemark.
	device := newTarWritePositionDevice()
	device.start.FileKnown = false
	options := tarTestOptions(t, false, 4096)
	options.Navigator = device
	session, err := newTarTestWriteSession(device, options)
	require.NoError(t, err)
	require.Zero(t, device.queries)
	result, err := session.Finalize(context.Background(), nil)
	require.NoError(t, err)
	require.Empty(t, tarTestCompleted(t, session, result))
	require.Equal(t, 1, device.queries)
	require.Zero(t, device.writes)
	require.Zero(t, device.marks)
}

func TestTarWritePositionRejectsUnsafeStart(t *testing.T) {
	for name, change := range map[string]func(tape.Position) tape.Position{
		"partition": func(p tape.Position) tape.Position { p.Partition = 1; return p },
		"file":      func(p tape.Position) tape.Position { p.File = 2; return p },
		"object":    func(p tape.Position) tape.Position { p.Object = 7; return p },
	} {
		t.Run(name, func(t *testing.T) {
			// The drive must agree with the prepared Tape file and its offset before a header reaches it.
			device := newTarWritePositionDevice()
			device.start = change(device.start)
			options := tarTestOptions(t, false, 512)
			options.Navigator = device
			session, err := newTarTestWriteSession(device, options)
			require.NoError(t, err)
			ref, err := session.Target("member", 1)
			require.NoError(t, err)
			_, err = ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "member", size: 1}}})
			require.Error(t, err)
			result, err := session.Finalize(context.Background(), nil)
			require.Nil(t, result)
			require.ErrorIs(t, err, ErrFinalizeUnusable)
			require.Zero(t, device.writes)
			require.Zero(t, device.marks)
		})
	}
}

func TestTarWriteUnknownReportedFileKeepsIndependentOrdinal(t *testing.T) {
	// BOT/filemark navigation owns the file ordinal even when the optional query omits it.
	device := newTarWritePositionDevice()
	device.start.FileKnown = false
	options := tarTestOptions(t, false, 4096)
	options.Navigator = device
	session, err := newTarTestWriteSession(device, options)
	require.NoError(t, err)
	writeTarPositionMember(t, session, "member", 1)
	result, err := session.Finalize(context.Background(), nil)
	require.NoError(t, err)
	files := tarTestCompleted(t, session, result)
	require.Len(t, files, 1)
	require.EqualValues(t, 1, tarWriteLocator(t, files[0]).TapeFile)
	require.EqualValues(t, tarRawSize(1), files[0].end())
	require.Equal(t, 2, device.queries)
}

func TestTarWriteUnknownPositionIgnoresUndefinedAddress(t *testing.T) {
	for _, query := range []int{1, 2} {
		for _, fileKnown := range []bool{false, true} {
			t.Run(fmt.Sprintf("query%d/file-known=%t", query, fileKnown), func(t *testing.T) {
				// LONU leaves both partition and object undefined; independently exact file facts still apply.
				device := newTarWritePositionDevice()
				device.observe = func(call int, p tape.Position) (tape.Position, error) {
					if call == query {
						p.ObjectKnown = false
						p.Object = math.MaxUint64
						p.Partition = math.MaxUint32
						p.FileKnown = fileKnown
					}
					return p, nil
				}
				options := tarTestOptions(t, false, 4096)
				options.Navigator = device
				session, err := newTarTestWriteSession(device, options)
				require.NoError(t, err)
				writeTarPositionMember(t, session, "sequential", 1)
				result, err := session.Finalize(context.Background(), nil)
				require.NoError(t, err)
				files := tarTestCompleted(t, session, result)
				require.Len(t, files, 1)
				require.EqualValues(t, 1, tarWriteLocator(t, files[0]).TapeFile)
			})
		}
	}
}

func TestTarWritePositionUnsupportedCommandLeaves(t *testing.T) {
	for _, asc := range []byte{0x20, 0x24} {
		for _, query := range []int{1, 2} {
			t.Run(fmt.Sprintf("ASC=%02x/query%d", asc, query), func(t *testing.T) {
				// Raw READ POSITION preserves the typed clean command rejection instead of a sentinel.
				device := newTarWritePositionDevice()
				device.observe = func(call int, p tape.Position) (tape.Position, error) {
					if call == query {
						return p, fmt.Errorf("READ POSITION failed, %w", &tape.CommandError{Response: tape.Response{Completed: true, Status: 2}, Sense: tape.Sense{Key: 5, ASC: asc}})
					}
					return p, nil
				}
				options := tarTestOptions(t, false, 4096)
				options.Navigator = device
				session, err := newTarTestWriteSession(device, options)
				require.NoError(t, err)
				writeTarPositionMember(t, session, "sequential", 1)
				result, err := session.Finalize(context.Background(), nil)
				require.NoError(t, err)
				files := tarTestCompleted(t, session, result)
				require.Len(t, files, 1)
				require.EqualValues(t, tarRawSize(1), files[0].end())
			})
		}
	}
}

type tarPipelineWarningDevice struct {
	*tarTestDevice
	started chan struct{}
	release chan struct{}
}

func (d *tarPipelineWarningDevice) Write(ctx context.Context, data []byte) (tape.RecordResult, error) {
	if d.writes == 0 {
		close(d.started)
		<-d.release
	}
	return d.tarTestDevice.Write(ctx, data)
}

type tarPipelineItem struct {
	content transfer.ContentSource
	source  string
	target  transfer.ContentTarget
}

func (i *tarPipelineItem) Source() string                        { return i.source }
func (*tarPipelineItem) Targets() []string                       { return []string{"member"} }
func (i *tarPipelineItem) ContentSource() transfer.ContentSource { return i.content }
func (i *tarPipelineItem) ContentTargets() []transfer.ContentTarget {
	return []transfer.ContentTarget{i.target}
}

func TestTarWriteTargetResolutionCanOverlapTransferEarlyWarning(t *testing.T) {
	// Archive resolves the next manifest page while the engine owns the ordered target write lane.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	device := &tarPipelineWarningDevice{tarTestDevice: &tarTestDevice{warningAt: 1}, started: make(chan struct{}), release: make(chan struct{})}
	options := tarChoiceOptions(t, false, 512, "")
	session, err := newTarTestWriteSession(device, options)
	require.NoError(t, err)
	ref, err := session.Target("member", 1)
	require.NoError(t, err)
	filename := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.WriteFile(filename, make([]byte, 8<<20), 0644))
	results := make(chan []transfer.Result, 1)
	engine, err := transfer.NewStream(ctx, func(batch []transfer.Result) error { results <- batch; return nil },
		transfer.WithHashPolicy(transfer.HashRead), transfer.SetToDevice(DeviceOptions(AccessSequential)...), transfer.WithReadBuffer(1))
	require.NoError(t, err)
	require.NoError(t, engine.Submit(&tarPipelineItem{source: filename, target: ref.Content}))
	select {
	case <-device.started:
	case <-ctx.Done():
		t.Fatal("the engine did not start the record write")
	}

	// Releasing WRITE and describing later references share no synchronization of mutable session stop state.
	close(device.release)
	for index := 0; index < 1000; index++ {
		_, err := session.Target("later", 1)
		require.NoError(t, err)
	}
	closeErr := engine.Close()
	waitErr := engine.Wait()
	require.ErrorIs(t, errors.Join(closeErr, waitErr), ErrTargetNoSpace)
	var batch []transfer.Result
	select {
	case batch = <-results:
	case <-ctx.Done():
		t.Fatal("the engine did not report the warning")
	}
	require.Len(t, batch, 1)
	require.Len(t, batch[0].Targets, 1)
	require.ErrorIs(t, batch[0].Targets[0].Err, ErrTargetNoSpace)
	result, err := session.Finalize(context.Background(), ErrTargetNoSpace)
	require.NoError(t, err)
	require.Empty(t, tarTestCompleted(t, session, result))
	require.Equal(t, 1, device.writes)
	require.Equal(t, 1, device.marks)
}

// tarMixedWarningDevice joins cause with the warning of its sixth WRITE, the first after the record that
// ends a small first member.
type tarMixedWarningDevice struct {
	*tarTestDevice
	cause error
}

func (d *tarMixedWarningDevice) Write(ctx context.Context, data []byte) (tape.RecordResult, error) {
	result, err := d.tarTestDevice.Write(ctx, data)
	if d.writes == 6 {
		result.EarlyWarning = true
		return result, errors.Join(err, tape.ErrEarlyWarning, d.cause)
	}
	return result, err
}

func TestTarWriteMixedWarningEvidenceCannotPublish(t *testing.T) {
	for _, cause := range []error{tape.ErrUncertain, tape.ErrMalformed, errors.New("hardware failure")} {
		t.Run(cause.Error(), func(t *testing.T) {
			// A permissive provider must not convert a warning joined with real failure into a usable prefix.
			device := &tarMixedWarningDevice{tarTestDevice: &tarTestDevice{}, cause: cause}
			options := tarTestOptions(t, false, 512)
			cleanup := 0
			options.Release = func(context.Context) error { cleanup++; return nil }
			session, err := newTarTestWriteSession(device, options)
			require.NoError(t, err)
			writeTarPositionMember(t, session, "first", 1)
			err = stopTarTestSession(t, session)
			require.ErrorIs(t, err, cause)
			result, err := session.Finalize(context.Background(), err)
			require.Nil(t, result)
			require.ErrorIs(t, err, ErrFinalizeUnusable)
			require.ErrorIs(t, err, cause)
			require.Zero(t, device.marks)
			require.Equal(t, 1, cleanup)
		})
	}
}

func TestTarWriteTypedWarningCannotRescueCancellation(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		t.Run(map[bool]string{false: "variable", true: "fixed"}[fixed], func(t *testing.T) {
			// Actual raw EW includes its current SSC count evidence and can also carry settled caller cancellation.
			warning := &tape.CommandError{Response: tape.Response{Completed: true, Status: 2}, Sense: tape.Sense{Key: 0, EOM: true, ASCQ: 2, InformationValid: true}}
			device := &tarMixedWarningDevice{tarTestDevice: &tarTestDevice{}, cause: errors.Join(warning, context.Canceled)}
			options := tarTestOptions(t, fixed, 512)
			options.Mode.WarningCounts = true
			session, err := newTarTestWriteSession(device, options)
			require.NoError(t, err)
			writeTarPositionMember(t, session, "first", 1)
			cause := stopTarTestSession(t, session)
			require.ErrorIs(t, cause, context.Canceled)

			// Known acceptance is still not permission to issue a rescue filemark after cancellation.
			result, err := session.Finalize(context.Background(), cause)
			require.Nil(t, result)
			require.ErrorIs(t, err, ErrFinalizeUnusable)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, 6, device.writes)
			require.Zero(t, device.marks)
		})
	}
}

func TestTarWriteObservedEarlyWarningClosesAdmission(t *testing.T) {
	for _, known := range []bool{false, true} {
		t.Run(fmt.Sprintf("object-known=%t", known), func(t *testing.T) {
			// A safe-start READ POSITION warning is already write-stop evidence, even without an object address.
			device := newTarWritePositionDevice()
			device.start.BeyondEarlyWarning = true
			device.start.ObjectKnown = known
			options := tarTestOptions(t, false, 4096)
			options.Navigator = device
			session, err := newTarTestWriteSession(device, options)
			require.NoError(t, err)
			ref, err := session.Target("pending", 1)
			require.NoError(t, err)
			_, cause := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "pending", size: 1}}})
			require.ErrorIs(t, cause, ErrTargetNoSpace)
			require.ErrorIs(t, cause, tape.ErrEarlyWarning)
			result, err := session.Finalize(context.Background(), cause)
			require.NoError(t, err)
			require.Empty(t, tarTestCompleted(t, session, result))
			require.Zero(t, device.writes)
			require.Zero(t, device.marks)
		})
	}
}

// tarMemberEndingBefore returns text whose compressed member ends in the last few bytes of a record, so
// that the end blocks' frame crosses into the next one.
func tarMemberEndingBefore(t *testing.T, recordBytes uint64) []byte {
	t.Helper()
	for size := 10500; size < 13000; size++ {
		data := tarTestText(size, uint64(size))
		s, err := newTarTestWriteSession(&tarTestDevice{}, tarChoiceOptions(t, false, int(recordBytes), compression.Zstd))
		require.NoError(t, err)
		writeTarTestMember(t, s, "member", data, nil)
		_, stored := s.targets[0].Position()
		_, err = s.Finalize(context.Background(), nil)
		require.NoError(t, err)
		if used := uint64(*stored) % recordBytes; used != 0 && recordBytes-used < 16 {
			return data
		}
	}
	t.Fatal("no size ends its member just before a record boundary")
	return nil
}

func TestTarWriteFinalizeRetainsWarningWithoutPhysicalFailure(t *testing.T) {
	ending := tarMemberEndingBefore(t, 1024)
	for _, fixed := range []bool{false, true} {
		for _, endBlocksOnly := range []bool{false, true} {
			for _, zero := range []bool{false, true} {
				t.Run(fmt.Sprintf("fixed=%t/end-blocks-only=%t/zero=%t", fixed, endBlocksOnly, zero), func(t *testing.T) {
					// Finalization may encounter the first warning after the engine has finished the member: in the
					// member's last record, or in the one that holds only the end blocks and the frame that fills it.
					device := newTarWritePositionDevice()
					options := tarChoiceOptions(t, fixed, 1024, compression.Zstd)
					options.Navigator = device
					cleanups := 0
					options.Release = func(context.Context) error { cleanups++; return nil }
					session, err := newTarTestWriteSession(device, options)
					require.NoError(t, err)
					data := ending
					if !endBlocksOnly {
						data = []byte("x")
					}
					writeTarTestMember(t, session, "member", data, nil)
					session.settle()
					priorWrites := device.writes
					warningAt := priorWrites + 1
					if endBlocksOnly {
						warningAt++
					}
					if zero {
						device.zeroWarningAt = warningAt
					} else {
						device.warningAt = warningAt
					}

					// A usable physical result carries the stop separately from its completion error.
					result, err := session.Finalize(context.Background(), nil)
					require.NoError(t, err)
					require.NotNil(t, result)
					require.ErrorIs(t, result.Stop, ErrTargetNoSpace)
					require.ErrorIs(t, result.Stop, tape.ErrEarlyWarning)
					require.Equal(t, warningAt, device.writes)
					require.Equal(t, 1, device.marks)
					require.Equal(t, 1, cleanups)
					require.Equal(t, 2, device.queries)
					files := tarTestCompleted(t, session, result)
					if zero && !endBlocksOnly {
						require.Empty(t, files)
					} else {
						require.Len(t, files, 1)
						require.LessOrEqual(t, files[0].end(), uint64(warningAt*1024))
					}
					if !zero {
						require.Len(t, device.records[warningAt-1].data, 1024, "the final record is full in both modes")
					}
				})
			}
		}
	}
}

func TestTarWriteEmptyFinalizeRetainsObservedWarning(t *testing.T) {
	for _, known := range []bool{false, true} {
		t.Run(fmt.Sprintf("object-known=%t", known), func(t *testing.T) {
			// No source opened: only normal empty finalization observes the prepared content start.
			device := newTarWritePositionDevice()
			device.start.BeyondEarlyWarning = true
			device.start.ObjectKnown = known
			options := tarTestOptions(t, false, 4096)
			options.Navigator = device
			session, err := newTarTestWriteSession(device, options)
			require.NoError(t, err)
			require.Zero(t, device.queries)
			result, err := session.Finalize(context.Background(), nil)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.ErrorIs(t, result.Stop, ErrTargetNoSpace)
			require.ErrorIs(t, result.Stop, tape.ErrEarlyWarning)
			require.Empty(t, tarTestCompleted(t, session, result))
			require.Zero(t, device.writes)
			require.Zero(t, device.marks)
			require.Equal(t, 1, device.queries)
		})
	}
}

func TestTarWriteFinalizeCancellationKeepsOnlyAcceptedMembers(t *testing.T) {
	for _, cancellation := range []error{context.Canceled, context.DeadlineExceeded} {
		for _, acceptedPrefix := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/accepted-prefix=%t", cancellation, acceptedPrefix), func(t *testing.T) {
				// Cancellation between finished members and finalization does not flush the buffered suffix.
				device := newTarWritePositionDevice()
				options := tarTestOptions(t, false, 4096)
				options.Navigator = device
				session, err := newTarTestWriteSession(device, options)
				require.NoError(t, err)
				buffered := 1
				if acceptedPrefix {
					writeTarPositionMember(t, session, "first", 2000)
					buffered = 2000
				}
				writeTarPositionMember(t, session, "buffered", buffered)
				session.settle()
				writes := device.writes

				// Only the member covered by an accepted record survives; the one that ends in the unwritten record
				// does not.
				cause := fmt.Errorf("caller stopped: %w", cancellation)
				result, err := session.Finalize(context.Background(), cause)
				require.NoError(t, err)
				completed := tarTestCompleted(t, session, result)
				require.Len(t, completed, map[bool]int{true: 1}[acceptedPrefix])
				if acceptedPrefix {
					require.Equal(t, "first", completed[0].Path)
				}
				require.Equal(t, writes, device.writes)
				require.Equal(t, 1, device.marks)
				require.Equal(t, 2, device.queries, "the start and the completed position are both checked")
			})
		}
	}
}

func TestTarWriteTypedZeroWarningPreservesAcceptedPrefix(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		t.Run(map[bool]string{false: "variable", true: "fixed"}[fixed], func(t *testing.T) {
			// Qualified SSC counts use bytes in variable mode and records in fixed mode.
			units := int64(512)
			if fixed {
				units = 1
			}
			warning := &tape.CommandError{Response: tape.Response{Completed: true, Status: 2, Residual: 512},
				Sense: tape.Sense{Key: 0, EOM: true, ASCQ: 2, InformationValid: true, Information: units}}
			device := &tarMixedWarningDevice{tarTestDevice: &tarTestDevice{writeErrorAt: 6, rejectWrite: true}, cause: warning}
			options := tarTestOptions(t, fixed, 512)
			options.Mode.WarningCounts = true
			session, err := newTarTestWriteSession(device, options)
			require.NoError(t, err)
			writeTarPositionMember(t, session, "first", 1)
			cause := stopTarTestSession(t, session)
			require.ErrorIs(t, cause, ErrTargetNoSpace)
			result, err := session.Finalize(context.Background(), cause)
			require.NoError(t, err)
			require.Len(t, tarTestCompleted(t, session, result), 1)
			require.Equal(t, 6, device.writes)
			require.Len(t, device.records, 6)
		})
	}
}

func TestTarWriteUnsupportedQueryFlagsCannotPublish(t *testing.T) {
	for name, change := range map[string]func(*tape.CommandError){
		"filemark":     func(e *tape.CommandError) { e.Sense.Filemark = true },
		"EOM":          func(e *tape.CommandError) { e.Sense.EOM = true },
		"ILI":          func(e *tape.CommandError) { e.Sense.ILI = true },
		"host failure": func(e *tape.CommandError) { e.Response.HostStatus = 1 },
	} {
		for _, query := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/query%d", name, query), func(t *testing.T) {
				// Unsupported opcode sense does not excuse contradictory boundary or transport evidence.
				device := newTarWritePositionDevice()
				device.observe = func(call int, p tape.Position) (tape.Position, error) {
					if call == query {
						failure := &tape.CommandError{Response: tape.Response{Completed: true, Status: 2}, Sense: tape.Sense{Key: 5, ASC: 0x20}}
						change(failure)
						return p, failure
					}
					return p, nil
				}
				options := tarTestOptions(t, false, 4096)
				options.Navigator = device
				session, err := newTarTestWriteSession(device, options)
				require.NoError(t, err)
				ref, err := session.Target("member", 1)
				require.NoError(t, err)
				writer, cause := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "member", size: 1}}})
				if query == 1 {
					require.Error(t, cause)
				} else {
					require.NoError(t, cause)
					_, err = writeContent(writer, []byte{1})
					require.NoError(t, err)
					require.NoError(t, writer.Finish(nil, nil))
				}
				result, err := session.Finalize(context.Background(), cause)
				require.Nil(t, result)
				require.ErrorIs(t, err, ErrFinalizeUnusable)
			})
		}
	}
}

func TestTarWritePositionOfTapeFileZeroStartsAtBOT(t *testing.T) {
	// Tape file 0 starts at BOT, object 0, where the drive reports the beginning of the partition.
	device := newTarWritePositionDevice()
	device.start = tape.Position{Beginning: true, ObjectKnown: true, FileKnown: true}
	device.observe = func(query int, position tape.Position) (tape.Position, error) {
		position.Beginning = query == 1
		return position, nil
	}
	options := tarTestOptions(t, false, 4096)
	options.Navigator, options.TapeFile = device, 0
	session, err := newTarTestWriteSession(device, options)
	require.NoError(t, err)
	writeTarPositionMember(t, session, "first", 1)
	result, err := session.Finalize(context.Background(), nil)
	require.NoError(t, err)
	files := tarTestCompleted(t, session, result)
	require.Len(t, files, 1)
	locator := tarWriteLocator(t, files[0])
	require.Zero(t, locator.TapeFile)
	require.Zero(t, locator.OffsetBytes)

	// The beginning of the partition contradicts a Tape file that starts after earlier records.
	device = newTarWritePositionDevice()
	device.start = tape.Position{Beginning: true, ObjectKnown: true, FileKnown: true}
	options = tarTestOptions(t, false, 4096)
	options.Navigator, options.Offset = device, 4096
	session, err = newTarTestWriteSession(device, options)
	require.NoError(t, err)
	ref, err := session.Target("member", 1)
	require.NoError(t, err)
	_, err = ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "member", size: 1}}})
	require.Error(t, err)
}
