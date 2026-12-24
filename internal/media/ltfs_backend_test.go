package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/media/readplan"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

// noTapeProvider offers no drive, so a test never reaches a physical one.
type noTapeProvider struct{}

var errNoTape = errors.New("no Tape drive in this test")

func (noTapeProvider) Resolve(string) (tape.Identity, error) { return tape.Identity{}, errNoTape }
func (noTapeProvider) CheckOwnership(context.Context, tape.Identity) error {
	return errNoTape
}
func (noTapeProvider) Inspect(context.Context, tape.Identity) (*entity.InspectDeviceResponse, error) {
	return nil, errNoTape
}
func (noTapeProvider) Open(tape.Identity) (tape.Transport, error) { return nil, errNoTape }

// ltfsFixture is one configured Tape drive served with a test's scripts, and the leases of one attempt.
type ltfsFixture struct {
	queue  *device.Queue
	tapes  *device.Tapes
	leases *device.Leases
	device string
	work   string
}

func newLTFSFixture(t *testing.T, scripts device.TapeScripts) *ltfsFixture {
	t.Helper()
	const drive = "/dev/nst0"
	queue := device.NewQueue()
	f := &ltfsFixture{queue: queue, device: drive, work: t.TempDir()}
	f.tapes = device.NewTapes(queue, []string{drive}, scripts, f.work)
	f.tapes.UseProvider(noTapeProvider{})
	f.leases = queue.NewLeases()
	t.Cleanup(f.leases.Release)
	return f
}

// hold leases the drive for the attempt and returns its handle.
func (f *ltfsFixture) hold(t *testing.T) *device.Tape {
	t.Helper()
	require.NoError(t, f.tapes.Acquire(t.Context(), f.leases, f.device, nil))
	return f.tapes.Open(f.leases, f.device, logrus.New())
}

// attempt is the Attempt of the fixture's drive; media is the record the Library holds, if any.
func (f *ltfsFixture) attempt(media *Descriptor) *Attempt {
	attempt := preparedReadAttempt()
	attempt.JobID, attempt.Leases, attempt.Work = 1, f.leases, f.work
	attempt.Media = func(context.Context, string) (*Descriptor, error) { return media, nil }
	attempt.TapeDir = func(context.Context, string) (string, error) { return f.work, nil }
	return attempt
}

// preparedReadAttempt is an Attempt whose prepared-read hooks discard what they are given.
func preparedReadAttempt() *Attempt {
	return &Attempt{
		Logger:              logrus.New(),
		PreparedRead:        func(string, *entity.TapePreparedRead) {},
		PreparedReadPlanned: func(string, int64, entity.TapeReadOrder, string) {},
	}
}

// available reports whether the drive is free once the attempt ended.
func (f *ltfsFixture) available(t *testing.T) bool {
	t.Helper()
	f.leases.Release()
	return !f.tapes.List(t.Context())[0].Busy
}

func TestWaitForTapeIndexAcceptsDelayedCapture(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "ABC001.schema")
	written := make(chan error, 1)
	go func() {
		time.Sleep(50 * time.Millisecond)
		written <- os.WriteFile(filename, []byte("index"), 0o600)
	}()
	require.NoError(t, waitForTapeIndex(context.Background(), filename))
	require.NoError(t, <-written)
}

func TestLTFSWriteFinalizeStopsAfterUnmountFailureAndKeepsDeviceUnavailable(t *testing.T) {
	// A leased Tape with failed unmount has no usable physical result.
	unmount := writeTestScript(t, "unmount", "exit 1")
	f := newLTFSFixture(t, device.TapeScripts{Umount: unmount})
	indexPath := filepath.Join(t.TempDir(), "ABC001.schema")
	require.NoError(t, os.WriteFile(indexPath, []byte("invalid index"), 0o600))
	session := &ltfsWriteSession{
		tape:         f.hold(t),
		MountedFiles: MountedFiles{Root: t.TempDir()}, tapeDir: t.TempDir(), indexPath: indexPath,
		recycleKey: func() {},
	}

	// A failed normal unmount invalidates the attempt without waiting for or parsing an Index.
	result, err := session.Finalize(t.Context(), ErrTargetNoSpace)
	require.Nil(t, result)
	require.ErrorIs(t, err, ErrFinalizeUnusable)
	require.ErrorContains(t, err, "unmount Tape failed")
	require.NotContains(t, err.Error(), "LTFS index")

	// Ending the attempt keeps the uncertain physical device unavailable for later work.
	require.False(t, f.available(t))
}

func TestLTFSWriteFinalizeReturnsInvalidPostUnmountIndexForArchiveValidation(t *testing.T) {
	// A post-unmount Index remains a physical stream for Archive to validate against its manifest.
	tapeDir := t.TempDir()
	unmount := writeTestScript(t, "unmount", "test \"$DEVICE\" = \"/dev/nst0\"\nprintf 'invalid index\\n' > \"$TAPE_DIR/ABC001.schema\"")
	f := newLTFSFixture(t, device.TapeScripts{Umount: unmount})
	session := &ltfsWriteSession{
		tape: f.hold(t), barcode: "ABC001",
		MountedFiles: MountedFiles{Root: t.TempDir()}, tapeDir: tapeDir, indexPath: filepath.Join(tapeDir, "ABC001.schema"),
		recycleKey: func() {},
	}

	// Finalization exposes the bounded post-unmount Index for Archive to validate before publication.
	result, err := session.Finalize(t.Context(), nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.Inventory)
	err = result.Inventory(t.Context(), func(*CompletedFile) error { return nil })
	require.ErrorContains(t, err, "parse LTFS index failed")
	require.True(t, f.available(t))
}

func TestLTFSFormatRecordsTheCapacityIdentificationReports(t *testing.T) {
	// A new LTFS Tape record takes the capacity the identification reports; none leaves it unknown.
	f := newLTFSFixture(t, device.TapeScripts{})
	backend := &ltfsBackend{tapes: f.tapes}
	target := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Name: "LTFS"}
	for _, test := range []struct {
		identified *device.Identification
		want       int64
	}{{&device.Identification{CapacityBytes: 12_000_000_000_000}, 12_000_000_000_000}, {&device.Identification{}, 0}} {
		pending, err := backend.formatMedia(nil, target, test.identified)
		require.NoError(t, err)
		pending.recycle()
		require.Equal(t, test.want, pending.media.CapacityBytes)
	}
}

func TestLTFSSessionsRejectUnverifiedIdentityBeforeMutation(t *testing.T) {
	registered := &Descriptor{ID: 1, Identity: "ABC001", Kind: entity.MediaKind_MEDIA_KIND_TAPE, Profile: entity.NewTapeProfile(nil, "")}
	format, appended := entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND
	tests := []struct {
		name          string
		deviceBarcode string
		probeFails    bool
		probeOutput   string
		write         entity.ArchiveWriteMode
		read          bool
		wantError     string
	}{
		{name: "format probe failure", probeFails: true, write: format, wantError: "read tape info failed"},
		{name: "format missing barcode field", probeOutput: `{}`, write: format, wantError: "missing identity or barcode field"},
		{name: "append identity unavailable", write: appended, wantError: `reports no identity, expected="ABC001"`},
		{name: "restore identity unavailable", read: true, wantError: `reports no identity, expected="ABC001"`},
		{name: "append identity mismatch", deviceBarcode: "ABC002", write: appended, wantError: `is not the expected Media, expected="ABC001" loaded="ABC002"`},
		{name: "format identity mismatch", deviceBarcode: "ABC002", write: format, wantError: `is not the expected Media, expected="ABC001" loaded="ABC002"`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Record every physical mutation behind the identity check.
			mutationMarker := filepath.Join(t.TempDir(), "mutation")
			output := test.probeOutput
			if output == "" {
				output = fmt.Sprintf(`{"barcode":%q}`, test.deviceBarcode)
			}
			readInfo := writeTestScript(t, "read-info", fmt.Sprintf("printf '%%s\\n' %s > \"$OUT\"", strconv.Quote(output)))
			if test.probeFails {
				readInfo = writeTestScript(t, "failed-read-info", "exit 1")
			}
			mutation := writeTestScript(t, "mutate", fmt.Sprintf(": > %s", strconv.Quote(mutationMarker)))
			f := newLTFSFixture(t, device.TapeScripts{ReadInfo: readInfo, Encrypt: mutation, Mkfs: mutation, Mount: mutation})
			backend := &ltfsBackend{tapes: f.tapes}

			// Neither read nor write sessions may cross into encryption, format, or mount.
			var err error
			if test.read {
				require.NoError(t, f.tapes.Acquire(t.Context(), f.leases, f.device, nil))
				var identified *device.Identification
				identified, err = f.tapes.Identify(t.Context(), nil, f.device, nil)
				if err == nil {
					_, err = backend.OpenRead(t.Context(), f.attempt(nil), &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: f.device}, registered, identified)
				}
			} else {
				var stored *Descriptor
				if test.write == appended {
					stored = registered
				}
				_, err = backend.OpenWrite(t.Context(), f.attempt(stored), &entity.ArchiveMediaTarget{
					Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: f.device, Identity: "ABC001", Mode: test.write,
				})
			}
			require.ErrorContains(t, err, test.wantError)
			require.NoFileExists(t, mutationMarker)
		})
	}
}

func TestLTFSWriteChecksEligibilityUnderTheLeaseBeforeAnyScript(t *testing.T) {
	// The record of the barcode decides FORMAT and APPEND before the density check and the readinfo script.
	marker := filepath.Join(t.TempDir(), "readinfo")
	readInfo := writeTestScript(t, "read-info", fmt.Sprintf(": > %s\nexit 1", strconv.Quote(marker)))
	registered := &Descriptor{ID: 1, Identity: "ABC001", Profile: entity.NewTapeProfile(nil, "")}
	tar := &Descriptor{ID: 2, Identity: "ABC001", Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), "")}
	for _, test := range []struct {
		name    string
		mode    entity.ArchiveWriteMode
		stored  *Descriptor
		wantErr string
	}{
		{"append to a tar record", entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, tar, "APPEND format differs from the immutable Tape profile"},
		{"format of a registered barcode", entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, registered, "Tape already exists in the Library"},
		{"append without a record", entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, nil, "APPEND requires available registered Tape Media"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newLTFSFixture(t, device.TapeScripts{ReadInfo: readInfo})
			_, err := (&ltfsBackend{tapes: f.tapes}).OpenWrite(t.Context(), f.attempt(test.stored), &entity.ArchiveMediaTarget{
				Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: f.device, Identity: "ABC001", Mode: test.mode,
			})
			require.ErrorContains(t, err, test.wantErr)
			require.NoFileExists(t, marker)
		})
	}
}

func TestLTFSWriteRunsItsScriptsInTheOrderOfItsMode(t *testing.T) {
	registered := &Descriptor{ID: 1, Identity: "ABC001", Profile: entity.NewTapeProfile(nil, "")}
	for _, test := range []struct {
		name   string
		mode   entity.ArchiveWriteMode
		stored *Descriptor
		want   string
	}{
		{"FORMAT", entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, nil, "readinfo encrypt format mount"},
		{"APPEND", entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, registered, "readinfo encrypt mount"},
	} {
		t.Run(test.name, func(t *testing.T) {
			steps := filepath.Join(t.TempDir(), "steps")
			step := func(name, extra string) string {
				return writeTestScript(t, name, fmt.Sprintf("echo %s >> %q\n%s", name, steps, extra))
			}
			f := newLTFSFixture(t, device.TapeScripts{
				ReadInfo: step("readinfo", `printf '{"barcode":"ABC001"}\n' > "$OUT"`),
				Encrypt:  step("encrypt", ""), Mkfs: step("format", ""), Mount: step("mount", ""),
			})
			session, err := (&ltfsBackend{tapes: f.tapes}).OpenWrite(t.Context(), f.attempt(test.stored), &entity.ArchiveMediaTarget{
				Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: f.device, Identity: "ABC001", Mode: test.mode,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.Remove(session.(*ltfsWriteSession).Root) })
			recorded, err := os.ReadFile(steps)
			require.NoError(t, err)
			require.Equal(t, test.want, strings.Join(strings.Fields(string(recorded)), " "))
		})
	}
}

func TestLTFSReadFinalizeDoesNotReloadTheMountedCartridge(t *testing.T) {
	for _, unmountFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("unmountFails=%t", unmountFails), func(t *testing.T) {
			// ReadInfo would load the cartridge; a held read Session must never invoke it again.
			root := t.TempDir()
			reloaded := filepath.Join(root, "reloaded")
			readInfo := writeTestScript(t, "identity", fmt.Sprintf(": > %s\nexit 1", strconv.Quote(reloaded)))
			unmounted := filepath.Join(root, "unmounted")
			unmount := fmt.Sprintf(": > %s", strconv.Quote(unmounted))
			if unmountFails {
				unmount += "\nexit 1"
			}
			f := newLTFSFixture(t, device.TapeScripts{ReadInfo: readInfo, Umount: writeTestScript(t, "umount", unmount)})
			mountPoint := filepath.Join(root, "mounted")
			require.NoError(t, os.Mkdir(mountPoint, 0755))
			recycled := 0
			session := &ltfsReadSession{
				sessionInfo: sessionInfo{Descriptor: &Descriptor{Identity: "ABC001"}}, device: f.device, tape: f.hold(t),
				MountedFiles: MountedFiles{Root: mountPoint}, tapeDir: root, recycleKey: func() { recycled++ },
			}

			// Unmount determines success, and either outcome releases the temporary key exactly once.
			_, err := session.Finalize(t.Context(), nil)
			if unmountFails {
				require.ErrorContains(t, err, "unmount Tape failed")
				require.DirExists(t, mountPoint)
			} else {
				require.NoError(t, err)
				require.NoDirExists(t, mountPoint)
			}
			require.NoFileExists(t, reloaded)
			require.FileExists(t, unmounted)
			require.Equal(t, 1, recycled)
		})
	}
}

// setLTFSAttributes gives path the attributes a mounted LTFS reports, named as the platform names
// them, or skips the test where the fixture filesystem cannot hold them.
func setLTFSAttributes(t *testing.T, path string, values map[string][]byte) {
	t.Helper()
	for name, value := range values {
		if runtime.GOOS != "darwin" {
			name = "user." + name
		}
		if err := unix.Setxattr(path, name, value, 0); err != nil {
			t.Skipf("fixture filesystem does not support LTFS attribute fixtures: %v", err)
		}
	}
}

// setLTFSStart gives path the partition and start block a mounted LTFS reports for its first block.
func setLTFSStart(t *testing.T, path, partition string, block uint64) {
	t.Helper()
	setLTFSAttributes(t, path, map[string][]byte{"ltfs.partition": []byte(partition),
		"ltfs.startblock": []byte(strconv.FormatUint(block, 10))})
}

func ltfsTestOrder(partition string, block uint64) []byte {
	return entity.StorageOrder((&entity.LtfsMetadata{Extents: []*entity.LtfsExtent{{Partition: partition, StartBlock: block}}}).Pack())
}

// autoReadSettings are the frozen settings of a Device that prefers the planned read order.
func autoReadSettings(parameters *entity.TapeReadParameters) *TapeSettings {
	return &TapeSettings{
		ReadOrder: entity.TapeReadOrder_TAPE_READ_ORDER_AUTO, PlanningBudget: time.Minute, MinimumGain: 6.15,
		ReadParameters: func(*entity.InspectDeviceResponse) (*entity.TapeReadParameters, string, string) {
			if parameters == nil {
				return nil, "unavailable", "no parameters in this test"
			}
			return parameters, "builtin", ""
		},
	}
}

func TestLTFSReadOrderNonConventionalPartitionMapStaysLogical(t *testing.T) {
	point := t.TempDir()
	values := ltfsAttributeValues()
	values["ltfs.partitionMap"] = []byte("I:b,D:a")
	setLTFSAttributes(t, point, values)
	session := &ltfsReadSession{attempt: preparedReadAttempt(), sessionInfo: sessionInfo{Descriptor: &Descriptor{ID: 1, Identity: "ABC001"}},
		MountedFiles: MountedFiles{Root: point}, device: "fixture"}
	require.NoError(t, session.prepareReadOrder(t.Context(), &ltfsReadSnapshot{settings: autoReadSettings(nil)}))
	provider, reason, err := session.ReadOrder(t.Context())
	require.NoError(t, err)
	require.Nil(t, provider)
	require.Contains(t, reason, "convention")
}

func TestLTFSReadOrderPreparedSessionPublishesUsableNativeProvider(t *testing.T) {
	// A mounted filesystem supplies LTFS facts through its normal xattr interface.
	point := t.TempDir()
	setLTFSAttributes(t, point, ltfsAttributeValues())
	path := filepath.Join(point, "native name.txt")
	require.NoError(t, os.WriteFile(path, []byte("actual native bytes"), 0600))
	report := &entity.InspectDeviceResponse{SerialNumber: proto.String("SN1"),
		Report: &entity.InspectDeviceResponse_Tape{Tape: &entity.TapeDeviceReport{DensityCode: proto.Uint32(0x58)}}}
	// The Device settings select the built-in parameters of the loaded density.
	settings := autoReadSettings(nil)
	settings.ReadParameters = func(report *entity.InspectDeviceResponse) (*entity.TapeReadParameters, string, string) {
		return settingspkg.SelectTapeReadParameters(nil, "/dev/nst0", report)
	}
	snapshot := &ltfsReadSnapshot{report: report, settings: settings,
		endpoints: []tape.WrapEndpoint{{Partition: 1, Object: 100}, {Partition: 1, Wrap: 1, Object: 180},
			{Partition: 0, Wrap: 4, Object: 8}}, source: "A3/1F/45"}
	f := newLTFSFixture(t, device.TapeScripts{Umount: writeTestScript(t, "unmounted", ":")})
	var published *entity.TapePreparedRead
	var settled entity.TapeReadOrder
	attempt := &Attempt{Logger: logrus.New(), JobID: 1,
		PreparedRead: func(_ string, value *entity.TapePreparedRead) {
			published = proto.Clone(value).(*entity.TapePreparedRead)
		},
		PreparedReadPlanned: func(_ string, _ int64, order entity.TapeReadOrder, _ string) { settled = order },
	}
	session := &ltfsReadSession{attempt: attempt, tape: f.hold(t), sessionInfo: sessionInfo{Descriptor: &Descriptor{ID: 1, Identity: "ABC001"}},
		device: "/dev/nst0", MountedFiles: MountedFiles{Root: point}, tapeDir: t.TempDir(), recycleKey: func() {}}
	require.NoError(t, session.prepareReadOrder(t.Context(), snapshot))
	provider, reason, err := session.ReadOrder(t.Context())
	require.NoError(t, err)
	require.NotNil(t, provider, reason)
	request := ReadRequest{Path: "native name.txt", Storage: &entity.StoragePosition{Metadata: (&entity.LtfsMetadata{
		Extents: []*entity.LtfsExtent{{Partition: "b", StartBlock: 10, ByteCount: 19}},
	}).Pack()}}
	ranges, known := provider.Ranges(request)
	require.True(t, known)
	require.Equal(t, uint32(1), ranges[0].Start.Partition)
	_, known = provider.(readplan.Provider).Finish(readplan.State{
		Position: &entity.TapeBytePosition{Partition: 1, LogicalObject: 11}, Stream: "ltfs",
	})
	require.True(t, known, "the prepared provider must price its normal terminal action")
	source, err := session.Source(request)
	require.NoError(t, err)
	native, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	require.Equal(t, native, source.Path)
	require.Nil(t, source.Content)

	// Recorded extents alone plan the route; no captured Index is read while mounted.
	var spans []readplan.Span
	for i := range 2 {
		ranges, known := provider.Ranges(ReadRequest{Storage: &entity.StoragePosition{Metadata: (&entity.LtfsMetadata{
			Extents: []*entity.LtfsExtent{{Partition: "b", StartBlock: uint64(10 + i*100), ByteCount: 19}},
		}).Pack()}})
		require.True(t, known)
		spans = append(spans, readplan.Span{ID: int64(i + 1), Ranges: ranges})
	}
	input := iter.Seq2[readplan.Span, error](func(yield func(readplan.Span, error) bool) {
		for _, span := range spans {
			if !yield(span, nil) {
				return
			}
		}
	})
	sequence, err := readplan.Plan(t.Context(), t.TempDir(), provider, input)
	require.NoError(t, err)
	require.NotContains(t, sequence.Reason(), "incomplete")
	require.NotContains(t, sequence.Reason(), "unavailable")
	ids, err := sequence.Next(t.Context(), 10)
	require.NoError(t, err)
	require.Equal(t, []int64{1, 2}, ids, "the route from the assumed post-mount position reads the nearer file first")
	require.NoError(t, sequence.Close())

	// The Session's map stays in memory, and the record settles with the planner's outcome.
	require.Contains(t, published.PositionSource, "A3/1F/45")
	require.Equal(t, entity.TapeReadOrder_TAPE_READ_ORDER_AUTO.String(), published.EffectiveOrder)
	require.Equal(t, "builtin", published.ParametersSource)
	require.Equal(t, settingspkg.TapeBuiltinSourceReference(0x58), published.ParametersReference)
	session.ReadOrderPlanned(entity.TapeReadOrder_TAPE_READ_ORDER_AUTO, "planned")
	require.Equal(t, entity.TapeReadOrder_TAPE_READ_ORDER_AUTO, settled)

	// Finalization withdraws that snapshot.
	require.NoError(t, finalizeErr(session.Finalize(t.Context(), nil)))
	_, known = provider.Ranges(request)
	require.False(t, known)
	provider, reason, err = session.ReadOrder(t.Context())
	require.NoError(t, err)
	require.Nil(t, provider)
	require.Contains(t, reason, "finalized")
}

func TestLTFSReadOrderOptionalObservationFailurePreservesNativeSession(t *testing.T) {
	// Missing optional native facts disable the provider; they do not replace or wrap the ordinary source.
	point := t.TempDir()
	path := filepath.Join(point, "file")
	require.NoError(t, os.WriteFile(path, []byte("native"), 0600))
	session := &ltfsReadSession{attempt: preparedReadAttempt(), sessionInfo: sessionInfo{Descriptor: &Descriptor{ID: 1, Identity: "ABC001"}},
		MountedFiles: MountedFiles{Root: point}, device: "fixture"}
	require.NoError(t, session.prepareReadOrder(t.Context(), &ltfsReadSnapshot{settings: autoReadSettings(nil)}))
	provider, reason, err := session.ReadOrder(t.Context())
	require.NoError(t, err)
	require.Nil(t, provider)
	require.Contains(t, reason, "volumeBlocksize")
	source, err := session.Source(ReadRequest{Path: "file"})
	require.NoError(t, err)
	native, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	require.Equal(t, native, source.Path)
	require.Nil(t, source.Content)

	// Cancellation keeps its identity rather than becoming an optional metadata miss.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = session.ReadOrder(ctx)
	require.True(t, errors.Is(err, context.Canceled))
}

func TestLTFSInventoryListsAFreshMountWithoutAnIndex(t *testing.T) {
	// A fresh LTFS mount has no captured Index; the listing and the starts LTFS reports order the read.
	root := t.TempDir()
	tapeDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "dir"), 0o700))
	for name, content := range map[string]string{"dir/a.txt": "first", "b.txt": "second", "empty.txt": ""} {
		require.NoError(t, os.WriteFile(filepath.Join(root, filepath.FromSlash(name)), []byte(content), 0o600))
	}
	setLTFSStart(t, filepath.Join(root, "dir", "a.txt"), "b", 40)
	setLTFSStart(t, filepath.Join(root, "b.txt"), "b", 7)
	f := newLTFSFixture(t, device.TapeScripts{Umount: writeTestScript(t, "unmount", ":")})
	session := &ltfsReadSession{sessionInfo: sessionInfo{Descriptor: &Descriptor{Identity: "ABC001"}}, device: "fixture-device",
		tape: f.hold(t), MountedFiles: MountedFiles{Root: root}, tapeDir: tapeDir, recycleKey: func() {}}
	var entries []*InventoryEntry
	require.NoError(t, session.WalkInventory(t.Context(), nil, func(entry *InventoryEntry) error {
		entries = append(entries, entry)
		return nil
	}))

	// The empty file has no block and reads first; no entry carries extents.
	slices.SortFunc(entries, func(a, b *InventoryEntry) int { return bytes.Compare(a.Storage.Order, b.Storage.Order) })
	var paths []string
	for _, entry := range entries {
		paths = append(paths, entry.Path)
		require.Nil(t, entry.Storage.Metadata, entry.Path)
	}
	require.Equal(t, []string{"empty.txt", "b.txt", "dir/a.txt"}, paths)
	require.Empty(t, entries[0].Storage.Order)
	require.Equal(t, ltfsTestOrder("b", 7), entries[1].Storage.Order)
	require.Equal(t, int64(5), entries[2].Info.Size())

	// Finalization needs no captured Index either, and without one there is nothing to load.
	index, err := session.Finalize(t.Context(), nil)
	require.NoError(t, err)
	require.Nil(t, index)
	_, err = os.Stat(filepath.Join(tapeDir, "ABC001.schema"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestLTFSReadSessionExposesTheIndexCapturedAtUnmount(t *testing.T) {
	// LTFS writes its Index at unmount; the Session returns it from finalization and parses it
	// with the loader Archive uses.
	tapeDir := t.TempDir()
	unmount := writeTestScript(t, "unmount", `printf '%s' '<ltfsindex><directory><name>ABC001</name><contents><directory><name>dir</name><contents>`+
		`<file><name>a.txt</name><length>5</length><extentinfo><extent><fileoffset>0</fileoffset><partition>b</partition><startblock>40</startblock><byteoffset>0</byteoffset><bytecount>5</bytecount></extent></extentinfo></file>`+
		`</contents></directory></contents></directory></ltfsindex>' > "$TAPE_DIR/ABC001.schema"`)
	f := newLTFSFixture(t, device.TapeScripts{Umount: unmount})
	session := &ltfsReadSession{sessionInfo: sessionInfo{Descriptor: &Descriptor{Identity: "ABC001"}}, device: "fixture-device",
		tape: f.hold(t), MountedFiles: MountedFiles{Root: t.TempDir()}, tapeDir: tapeDir, recycleKey: func() {}}
	require.Nil(t, session.capturedIndex(), "nothing is captured while mounted")
	index, err := session.Finalize(t.Context(), nil)
	require.NoError(t, err)
	require.NotNil(t, index)
	var files []*CompletedFile
	require.NoError(t, index(t.Context(), func(file *CompletedFile) error {
		files = append(files, file)
		return nil
	}))
	require.Len(t, files, 1)
	require.Equal(t, "dir/a.txt", files[0].Path)
	extents := files[0].Storage.GetMetadata().GetLtfs().GetExtents()
	require.Len(t, extents, 1)
	require.EqualValues(t, 40, extents[0].StartBlock)
}

func TestLTFSInventoryFailsWithoutAnLTFSStart(t *testing.T) {
	// A nonempty file without a reported start, as on a mount that is not LTFS, fails the listing.
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "file.txt"), []byte("content"), 0o600))
	called := false
	err := (&ltfsReadSession{MountedFiles: MountedFiles{Root: root}}).WalkInventory(t.Context(), nil, func(*InventoryEntry) error {
		called = true
		return nil
	})
	require.ErrorIs(t, err, ErrReadUnavailable)
	require.False(t, called)
}

func TestLTFSStartFailureOfOneFileIsItsOwn(t *testing.T) {
	root := t.TempDir()
	filename := filepath.Join(root, "file.txt")
	require.NoError(t, os.WriteFile(filename, []byte("content"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "empty.txt"), nil, 0o600))

	// An I/O error of the attribute read belongs to the file; it is not an unavailable read, so it
	// counts toward the read failure limit without stopping the Session by itself.
	_, err := ltfsStartUnread(filename, &os.PathError{Op: "getxattr", Path: filename, Err: syscall.EIO})
	require.True(t, IsReadIOError(err))
	require.False(t, IsReadUnavailable(err))
	_, err = ltfsStartUnread(filename, fmt.Errorf("read failed, %w", syscall.EIO))
	require.True(t, IsReadIOError(err))
	require.False(t, IsReadUnavailable(err))

	// A device error, and a file with no start attribute on a mount that is not LTFS, stay unavailable.
	_, err = ltfsStartUnread(filename, syscall.ENODEV)
	require.ErrorIs(t, err, ErrReadUnavailable)
	_, err = ltfsStartUnread(filename, syscall.ENODATA)
	require.ErrorIs(t, err, ErrReadUnavailable)
	order, err := ltfsStartUnread(filepath.Join(root, "empty.txt"), syscall.ENODATA)
	require.NoError(t, err)
	require.Empty(t, order)

	// The listing reports such a file with its error and lists the files around it.
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "z.txt"), []byte("z"), 0o600))
	setLTFSStart(t, filepath.Join(root, "a.txt"), "b", 1)
	setLTFSStart(t, filepath.Join(root, "z.txt"), "b", 2)
	setLTFSStart(t, filename, "b", 3)
	require.NoError(t, os.Chmod(filename, 0))
	t.Cleanup(func() { _ = os.Chmod(filename, 0o600) })
	_, err = ltfsStartOrder(filename)
	if !errors.Is(err, fs.ErrPermission) {
		t.Skipf("the file's start stays readable without permission bits, err=%v", err)
	}
	require.ErrorContains(t, err, "read LTFS attribute failed")
	require.ErrorContains(t, err, filename)
	failed := map[string]error{}
	var listed []string
	require.NoError(t, (&ltfsReadSession{MountedFiles: MountedFiles{Root: root}}).WalkInventory(t.Context(), nil, func(entry *InventoryEntry) error {
		if entry.Err != nil {
			require.NotNil(t, entry.Info, "a file keeps its facts")
			failed[entry.Path] = entry.Err
			return nil
		}
		listed = append(listed, entry.Path)
		return nil
	}))
	require.ElementsMatch(t, []string{"a.txt", "empty.txt", "z.txt"}, listed)
	require.Len(t, failed, 1)
	require.ErrorIs(t, failed["file.txt"], fs.ErrPermission)
}

func TestLTFSOrderKeyFollowsTheStartLTFSReports(t *testing.T) {
	root := t.TempDir()
	session := &ltfsReadSession{MountedFiles: MountedFiles{Root: root}}
	write := func(name, content string) string {
		filename := filepath.Join(root, name)
		require.NoError(t, os.WriteFile(filename, []byte(content), 0o600))
		return filename
	}
	setLTFSStart(t, write("recorded.txt", "content"), "b", 123)
	setLTFSStart(t, write("invalid.txt", "content"), "b", 0)
	setLTFSAttributes(t, filepath.Join(root, "invalid.txt"), map[string][]byte{"ltfs.startblock": []byte("x")})
	write("plain.txt", "content")
	write("empty.txt", "")

	// The key is the one a recorded copy with that first extent has.
	order, err := session.OrderKey(ReadRequest{Path: "recorded.txt"})
	require.NoError(t, err)
	require.Equal(t, ltfsTestOrder("b", 123), order)
	order, err = session.OrderKey(ReadRequest{Path: "empty.txt"})
	require.NoError(t, err)
	require.Empty(t, order)

	// A missing file keeps its own error; a nonempty file without a valid start makes the read unavailable.
	_, err = session.OrderKey(ReadRequest{Path: "missing.txt"})
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NotErrorIs(t, err, ErrReadUnavailable)
	for _, name := range []string{"plain.txt", "invalid.txt"} {
		_, err = session.OrderKey(ReadRequest{Path: name})
		require.ErrorIs(t, err, ErrReadUnavailable, name)
	}

	// A directory now at a copy's path fails that copy alone, not the read.
	require.NoError(t, os.Mkdir(filepath.Join(root, "dir"), 0o700))
	_, err = session.OrderKey(ReadRequest{Path: "dir"})
	require.ErrorContains(t, err, "not a regular file")
	require.NotErrorIs(t, err, ErrReadUnavailable)
	require.NotErrorIs(t, err, os.ErrNotExist)
}

func TestLTFSOrderKeyKeepsAnInaccessibleFileAlone(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	require.NoError(t, os.Mkdir(locked, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(locked, "file.txt"), []byte("content"), 0o600))
	require.NoError(t, os.Chmod(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	_, err := (&ltfsReadSession{MountedFiles: MountedFiles{Root: root}}).OrderKey(ReadRequest{Path: "locked/file.txt"})
	require.ErrorIs(t, err, os.ErrPermission)
	require.NotErrorIs(t, err, ErrReadUnavailable)
}

func TestLTFSWriteTargetsNameCompressedCopies(t *testing.T) {
	// An LTFS write names a compressed copy with its algorithm's suffix and leaves other files as is.
	mountPoint, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	session := &ltfsWriteSession{FileWriter: FileWriter{Compression: testCompression(compression.LZ4)}, MountedFiles: MountedFiles{Root: mountPoint}}
	plain := bytes.Repeat([]byte("ltfs compressed copy "), 4096)
	sources := map[string][]byte{"a/notes.txt": plain, "a/archive.zip": plain}
	targets := make(map[string]TargetRef)
	var target TargetRef
	for name, content := range sources {
		target, err = session.Target(name, int64(len(content)))
		require.NoError(t, err)
		targets[name] = target
	}
	require.Equal(t, filepath.Join(mountPoint, "a", "notes.txt.yatm.lz4"), targets["a/notes.txt"].Path)
	require.Equal(t, filepath.Join(mountPoint, "a", "archive.zip"), targets["a/archive.zip"].Path)
	require.Nil(t, targets["a/archive.zip"].Encoding)

	written := copyToTargets(t, sources, targets)
	requireCompressedCopy(t, targets["a/notes.txt"].Path, plain, written[targets["a/notes.txt"].Path])

	// A write without compression keeps every name.
	target, err = (&ltfsWriteSession{MountedFiles: MountedFiles{Root: mountPoint}}).Target("a/notes.txt", int64(len(plain)))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(mountPoint, "a", "notes.txt"), target.Path)
	require.Nil(t, target.Encoding)
}

func TestLTFSWriteTargetsNumberTakenMediaPaths(t *testing.T) {
	// A name the Media already holds, or a compressed copy's name another file took, is numbered.
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "docs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "docs", "a.txt.yatm.zst"), []byte("old"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "flat"), []byte("old"), 0o644))
	session := &ltfsWriteSession{FileWriter: FileWriter{Compression: testCompression(compression.Zstd)}, MountedFiles: MountedFiles{Root: root}}
	session.Namer.Existing = ExistingPath(root, nil)
	plain := bytes.Repeat([]byte("numbered "), 4096)
	for _, tc := range []struct{ name, want string }{
		{"docs/a.txt", "docs/a.txt.yatm.1.zst"},
		{"docs/b.txt", "docs/b.txt.yatm.zst"},
		{"flat/x.jpg", "flat.1/x.jpg"},
		{"docs/b.txt.yatm.zst", "docs/b.txt.yatm.1.zst"},
	} {
		target, err := session.Target(tc.name, int64(len(plain)))
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.want, target.MediaPath, tc.name)
		require.Equal(t, filepath.Join(root, filepath.FromSlash(tc.want)), target.Path, tc.name)
	}
}

func TestLTFSInventoryReportsCompressedCopies(t *testing.T) {
	// The LTFS inventory walks like a Volume's and reports a marked compressed copy's plaintext size and
	// stored size.
	root := t.TempDir()
	plain, stored := fillCompressedInventory(t, root)
	setLTFSStart(t, filepath.Join(root, "notes.txt.yatm.zst"), "b", 40)
	setLTFSStart(t, filepath.Join(root, "plain.txt"), "b", 50)
	requireCompressedInventory(t, &ltfsReadSession{MountedFiles: MountedFiles{Root: root}}, plain, stored)
}
