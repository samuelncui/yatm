package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/transfer/framedtar"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type tarFixtureItem struct {
	*transfer.SimpleJob
	source  transfer.ContentSource
	targets []transfer.ContentTarget
}

func (i *tarFixtureItem) ContentSource() transfer.ContentSource    { return i.source }
func (i *tarFixtureItem) ContentTargets() []transfer.ContentTarget { return i.targets }

func runTarFixtureStream(t *testing.T, item *tarFixtureItem) transfer.Result {
	t.Helper()
	// Exercise the real transfer engine against the prepared Session endpoint and ordinary files.
	var results []transfer.Result
	engine, err := transfer.NewStream(context.Background(), func(batch []transfer.Result) error {
		results = append(results, batch...)
		return nil
	}, transfer.WithHashPolicy(transfer.HashReadRefresh),
		transfer.SetFromDevice(transfer.LinearDevice(true)), transfer.SetToDevice(transfer.LinearDevice(true)))
	require.NoError(t, err)
	require.NoError(t, engine.Submit(item))
	require.NoError(t, engine.Close())
	require.NoError(t, engine.Wait())
	require.Len(t, results, 1)
	require.NoError(t, results[0].Err)
	require.Len(t, results[0].Targets, 1)
	require.NoError(t, results[0].Targets[0].Err)
	return results[0]
}

func tarFactoryFixture(t *testing.T) (*Executor, *attemptFixture, *tapetest.Drive, int64) {
	t.Helper()
	// Use the real Catalog/Settings and attempt lifecycle; only SSC hardware responses are synthetic.
	exe := setupTestExecutor(t)
	require.NoError(t, exe.Lib().AutoMigrate())
	fixture := tapetest.NewDrive()
	installTarFixtureScript(t, exe, fixture)
	exe.tapes.UseProvider(fixture)
	job := createTestCatalogJob(t, exe, entity.JobKind_JOB_KIND_ARCHIVE)
	require.NoError(t, exe.beginAttempt(job.ID, func(error) {}))
	t.Cleanup(func() { exe.endAttempt(job.ID) })
	return exe, exe.newAttemptFixture(job.ID, nil, nil), fixture, job.ID
}

// tarFixtureWriteSession retains receipts for bounded fixtures, where Archive's item table is not present.
type tarFixtureWriteSession struct {
	mediapkg.WriteSession
	targets []*tarFixtureTarget
}

type tarFixtureTarget struct {
	ref  mediapkg.TargetRef
	path string
	size int64
}

func (t *tarFixtureTarget) Position() (*entity.StoragePosition, *int64) { return t.ref.Position() }

func newTarFixtureWriteSession(session mediapkg.WriteSession, err error) (mediapkg.WriteSession, error) {
	if err != nil {
		return nil, err
	}
	return &tarFixtureWriteSession{WriteSession: session}, nil
}

func (s *tarFixtureWriteSession) Target(path string, size int64) (mediapkg.TargetRef, error) {
	ref, err := s.WriteSession.Target(path, size)
	if err != nil {
		return ref, err
	}
	target := &tarFixtureTarget{ref: ref, path: path}
	s.targets = append(s.targets, target)
	return mediapkg.TargetRef{Content: target}, nil
}

func (t *tarFixtureTarget) Open(ctx context.Context, metadata transfer.ContentMetadata) (transfer.ContentWriter, error) {
	if metadata.Info != nil {
		t.size = metadata.Info.Size()
	}
	return t.ref.Content.Open(ctx, metadata)
}

// tarFixtureFile is a published member with the facts its Archive item keeps.
type tarFixtureFile struct {
	Path       string
	Size       int64
	Storage    *entity.StoragePosition
	StoredSize *int64
}

func tarFixtureInventory(session mediapkg.WriteSession, result *mediapkg.WriteResult, ctx context.Context,
	emit func(*tarFixtureFile) error,
) error {
	// The test replays its own target receipts through the real final validator, never a compatibility inventory.
	if result.Inventory != nil {
		return errors.New("tar fixture returned an independent inventory")
	}
	for _, target := range session.(*tarFixtureWriteSession).targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		staged, stored := target.ref.Position()
		if staged == nil {
			continue
		}
		storage, err := result.FinalizeStorage(staged, stored)
		if err != nil {
			return err
		}
		if storage != nil {
			if err := emit(&tarFixtureFile{Path: target.path, Size: target.size, Storage: storage, StoredSize: stored}); err != nil {
				return err
			}
		}
	}
	return nil
}

func tarFormatTarget(mode entity.TapeRecordMode) *entity.ArchiveMediaTarget {
	return &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Name: "Tar fixture", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Profile: entity.NewTapeProfile(&entity.TarFormat{RecordMode: mode.Enum(), RecordBytes: proto.Uint32(4096)}, "")}
}

func tarWriteFixtureMember(t *testing.T, session mediapkg.WriteSession, name string, data []byte) transfer.Result {
	t.Helper()
	// The engine observes the native source once and writes its actual metadata through the tar endpoint.
	filename := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.WriteFile(filename, data, 0600))
	target, err := session.Target(name, int64(len(data)))
	require.NoError(t, err)
	return runTarFixtureStream(t, &tarFixtureItem{
		SimpleJob: &transfer.SimpleJob{Path: filename, Dsts: []string{name}}, targets: []transfer.ContentTarget{target.Content},
	})
}

func TestTarFactoryFormatAppendInventoryAndSelectedTransferRead(t *testing.T) {
	for _, tc := range []struct {
		mode   entity.TapeRecordMode
		opcode byte
	}{
		{entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, 0x92},
		{entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 0x92},
		{entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, 0x2b},
		{entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 0x2b},
	} {
		t.Run(fmt.Sprintf("%s/LOCATE_%02x", tc.mode, tc.opcode), func(t *testing.T) {
			// FORMAT produces an ordinary content archive at BOT and a restorable record policy.
			ctx := context.Background()
			exe, backend, fixture, jobID := tarFactoryFixture(t)
			fixture.Locate10, fixture.ShortPosition = tc.opcode == 0x2b, tc.opcode == 0x2b
			fixture.PositionUnknownUntilMotion = true
			originalMode := append([]byte(nil), fixture.Mode...)
			write, err := newTarFixtureWriteSession(openWrite(ctx, backend, tarFormatTarget(tc.mode)))
			require.NoError(t, err)
			data := make([]byte, 12<<10)
			for i := range data {
				data[i] = byte(i)
			}
			copied := tarWriteFixtureMember(t, write, "data.bin", data)
			result, err := write.Finalize(ctx, nil)
			require.NoError(t, err)
			require.Equal(t, originalMode, fixture.Mode)
			require.Equal(t, fixture.Opens, fixture.Closes)
			var member *tarFixtureFile
			require.NoError(t, tarFixtureInventory(write, result, ctx, func(value *tarFixtureFile) error { member = value; return nil }))
			require.NotNil(t, member)
			require.Zero(t, member.Storage.Metadata.GetTar().TapeFile)
			require.Zero(t, member.Storage.Metadata.GetTar().OffsetBytes, "the first member starts at BOT")
			require.Equal(t, int64(len(data)), member.Size)
			parameters, err := filepath.Glob(filepath.Join(exe.jobWorkPath(jobID), "tapes", "ABC001", "recovery-*.json"))
			require.NoError(t, err)
			require.Empty(t, parameters)
			stored, err := exe.Lib().CreateMedia(ctx, &library.Media{
				Kind: result.Media.Kind, Identity: result.Media.Identity, Name: result.Media.Name,
				Profile: result.Media.Profile,
			})
			require.NoError(t, err)

			// APPEND derives its policy from the cartridge, even after the device default changes.
			_, err = exe.settings.Device.Save(ctx, &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{
				Device: "/dev/nst0", Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{
					DefaultFormat: proto.String(entity.TapeFormatLTFSV1), TarFormat: &entity.TarFormat{
						RecordBytes: proto.Uint32(8192),
					},
				}},
			}}})
			require.NoError(t, err)
			exe.endAttempt(jobID)
			require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
			appendTarget := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}

			// The cartridge memory barcode is the Tape identity.
			barcode, writes := fixture.Barcode, fixture.Writes
			fixture.SetBarcode(t, "")
			_, err = openWrite(ctx, backend, appendTarget)
			require.ErrorContains(t, err, "reports no identity")
			require.Equal(t, writes, fixture.Writes)
			require.Equal(t, fixture.Opens, fixture.Closes)
			fixture.SetBarcode(t, barcode)
			exe.endAttempt(jobID)
			require.NoError(t, exe.beginAttempt(jobID, func(error) {}))

			// A short-only drive takes the EOD object from READ POSITION and counts filemarks by SPACE.
			appendSession, err := newTarFixtureWriteSession(openWrite(ctx, backend, appendTarget))
			require.NoError(t, err)
			tarWriteFixtureMember(t, appendSession, "later.txt", []byte("later archive"))
			appended, err := appendSession.Finalize(ctx, nil)
			require.NoError(t, err)
			require.NoError(t, tarFixtureInventory(appendSession, appended, ctx, func(value *tarFixtureFile) error {
				require.Equal(t, uint64(1), value.Storage.Metadata.GetTar().TapeFile)
				require.Equal(t, fixture.FileOffset(1), value.Storage.Metadata.GetTar().OffsetBytes, "APPEND counts the earlier Tape files' records")
				return nil
			}))

			// The prepared read factory exposes the same frozen member to the engine.
			exe.endAttempt(jobID)
			require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
			target := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0"}
			target.ExpectedMediaId, target.ExpectedIdentity, target.ExpectedProfile = stored.ID, stored.Identity, stored.Profile
			read, err := openRead(ctx, backend, target)
			require.NoError(t, err)
			var observed []string
			require.NoError(t, read.WalkInventory(ctx, nil, func(value *mediapkg.InventoryEntry) error {
				if value.Path == member.Path {
					require.True(t, proto.Equal(member.Storage.Metadata.GetTar(), value.Storage.Metadata.GetTar()))
				}
				observed = append(observed, value.Path)
				return nil
			}))
			require.Equal(t, []string{member.Path, "later.txt"}, observed)
			beforeLocate := len(fixture.LocateCommands)
			source, err := read.Source(mediapkg.ReadRequest{Path: member.Path, Storage: member.Storage, StoredSize: member.StoredSize})
			require.NoError(t, err)
			output := filepath.Join(t.TempDir(), "restored")
			restored := runTarFixtureStream(t, &tarFixtureItem{
				SimpleJob: &transfer.SimpleJob{Path: member.Path, Dsts: []string{output}}, source: source.Content,
			})
			require.Len(t, fixture.LocateCommands, beforeLocate+1)
			require.Equal(t, tc.opcode, fixture.LocateCommands[beforeLocate][0])
			require.Equal(t, copied.SHA256, restored.SHA256)
			actual, err := os.ReadFile(output)
			require.NoError(t, err)
			require.Equal(t, data, actual)
			hash := sha256.Sum256(data)
			require.Equal(t, hash[:], restored.SHA256)
			require.NoError(t, finalizeErr(read.Finalize(ctx, nil)))
			require.Equal(t, originalMode, fixture.Mode)
			require.Equal(t, fixture.Opens, fixture.Closes)
			require.GreaterOrEqual(t, fixture.Opens, 3, "FORMAT, APPEND and READ use separate descriptors")
			action := byte(6)
			if tc.opcode == 0x2b {
				action = 0
			}
			require.Contains(t, fixture.PositionCommands, action)
		})
	}
}

func TestTarFactoryCachedCapacityClosesBeforeMemberWithoutStreamingQueries(t *testing.T) {
	// A synthetic zero-space estimate closes the Session before any member.
	ctx := context.Background()
	exe, backend, fixture, _ := tarFactoryFixture(t)
	fixture.CapacityEOD, fixture.CapacityEW = proto.Uint32(1), proto.Uint32(1)
	_, err := exe.settings.Device.Save(ctx, &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{
		Device: "/dev/nst0", Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{CapacityPollIntervalSeconds: proto.Uint32(0)}},
	}}})
	require.NoError(t, err)
	write, err := newTarFixtureWriteSession(openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)))
	require.NoError(t, err)
	require.Equal(t, []int{0, 0, 0}, fixture.CapacityQueries)
	before := fixture.Writes
	source := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.WriteFile(source, []byte("pending content"), 0600))
	info, err := os.Stat(source)
	require.NoError(t, err)

	// Manifest reference construction cannot consume space; actual metadata is checked at ordered Open.
	target, err := write.Target("data.bin", 0)
	require.NoError(t, err)
	_, err = target.Content.Open(ctx, transfer.ContentMetadata{Info: info})
	require.ErrorIs(t, err, mediapkg.ErrTargetNoSpace)
	require.Equal(t, before, fixture.Writes)
	result, err := write.Finalize(ctx, err)
	require.NoError(t, err)
	require.ErrorIs(t, result.Stop, mediapkg.ErrTargetNoSpace)
	require.Equal(t, []int{0, 0, 0}, fixture.CapacityQueries, "explicit Off must not issue during content/finalization")
	require.NoError(t, tarFixtureInventory(write, result, ctx, func(*tarFixtureFile) error {
		t.Fatal("a refused member cannot publish")
		return nil
	}))

	// A Session that admitted no member writes no Tape file and no filemark.
	require.Empty(t, fixture.Records)
	require.Zero(t, fixture.Filemarks)
	require.Equal(t, fixture.Opens, fixture.Closes)
}

func TestTarFactoryRefusesUnterminatedAppendWithoutWrite(t *testing.T) {
	// A valid earlier archive does not authorize overwriting unsealable trailing records.
	ctx := context.Background()
	exe, backend, fixture, _ := tarFactoryFixture(t)
	write, err := newTarFixtureWriteSession(openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)))
	require.NoError(t, err)
	tarWriteFixtureMember(t, write, "seed", []byte("seed"))
	result, err := write.Finalize(ctx, nil)
	require.NoError(t, err)
	_, err = exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile})
	require.NoError(t, err)
	fixture.Records = append(fixture.Records, tapetest.Record{Data: []byte("unterminated tail")})
	before := fixture.Writes
	_, err = newTarFixtureWriteSession(openWrite(ctx, backend, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}))
	require.ErrorContains(t, err, "terminating filemark")
	require.Equal(t, before, fixture.Writes)
	require.Equal(t, fixture.Opens, fixture.Closes)
}

func TestTarFactoryUnknownCompletionWithholdsPublication(t *testing.T) {
	// Unknown content completion withholds publication and leaves the drive unavailable.
	ctx := context.Background()
	exe, backend, fixture, jobID := tarFactoryFixture(t)
	fixture.FailMark = 1
	session, err := newTarFixtureWriteSession(openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)))
	require.NoError(t, err)
	tarWriteFixtureMember(t, session, "member.bin", []byte("member"))
	result, err := session.Finalize(ctx, nil)
	require.Nil(t, result)
	require.Error(t, err)
	exe.endAttempt(jobID)
	require.Empty(t, exe.ListAvailableDevices())
	parameters, globErr := filepath.Glob(filepath.Join(exe.jobWorkPath(jobID), "tapes", "ABC001", "recovery-*.json"))
	require.NoError(t, globErr)
	require.Empty(t, parameters)
	require.Zero(t, fixture.Unloads, "an untrusted transport receives no unload")
	stored, lookupErr := exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_TAPE, "ABC001")
	require.NoError(t, lookupErr)
	require.Nil(t, stored)

	// A cleanup failure also invalidates an otherwise completed stream and retains the drive.
	exe, backend, fixture, jobID = tarFactoryFixture(t)
	session, err = newTarFixtureWriteSession(openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)))
	require.NoError(t, err)
	fixture.CleanupError = errors.New("cleanup failed")
	tarWriteFixtureMember(t, session, "member.bin", []byte("member"))
	result, err = session.Finalize(ctx, nil)
	require.Nil(t, result)
	require.ErrorIs(t, err, mediapkg.ErrFinalizeUnusable)
	exe.endAttempt(jobID)
	require.Empty(t, exe.ListAvailableDevices())
}

func TestTarWorkUnloadsWhetherItSucceedsFailsOrIsCancelled(t *testing.T) {
	// Like the LTFS unmount, every tar Media step on the matching cartridge ends with LOAD UNLOAD.
	ctx := context.Background()
	exe, backend, fixture, jobID := tarFactoryFixture(t)
	unloaded := func(want int, message string) {
		t.Helper()
		require.Equal(t, want, fixture.Unloads, message)
		require.Equal(t, fixture.Opens, fixture.Closes)
		exe.endAttempt(jobID)
		require.NotEmpty(t, exe.ListAvailableDevices(), "an unloaded drive stays available")
		require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
		fixture.Unloads = 0
	}
	format := tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)

	// A different cartridge fails the identity check and stays loaded, as LTFS leaves it.
	fixture.SetBarcode(t, "XYZ999L5")
	_, err := openWrite(ctx, backend, format)
	require.ErrorContains(t, err, "is not the expected Media")
	unloaded(0, "a different cartridge stays loaded")
	fixture.SetBarcode(t, "ABC001L5")

	write, err := openWrite(ctx, backend, format)
	require.NoError(t, err)
	_, err = write.Finalize(ctx, errors.New("controlled write failure"))
	require.NoError(t, err, "an independent failure still settles the confirmed stream")
	unloaded(1, "a failed write unloads")

	write, err = openWrite(ctx, backend, format)
	require.NoError(t, err)
	tarWriteFixtureMember(t, write, "seed", []byte("seed"))
	result, err := write.Finalize(ctx, nil)
	require.NoError(t, err)
	unloaded(1, "a completed write unloads")
	stored, err := exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile})
	require.NoError(t, err)

	appendTarget := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}
	canceled, cancel := context.WithCancel(ctx)
	write, err = openWrite(canceled, backend, appendTarget)
	require.NoError(t, err)
	tarWriteFixtureMember(t, write, "member.bin", []byte("member"))
	cancel()
	_, err = write.Finalize(canceled, context.Canceled)
	require.ErrorIs(t, err, mediapkg.ErrFinalizeUnusable)
	unloaded(1, "a cancelled write unloads")

	// A preparation failure after the identity check unloads too.
	records := fixture.Records
	fixture.Records = append(append([]tapetest.Record(nil), records...), tapetest.Record{Data: []byte("unterminated tail")})
	_, err = openWrite(ctx, backend, appendTarget)
	require.ErrorContains(t, err, "terminating filemark")
	unloaded(1, "a failed write preparation unloads")
	fixture.Records = records

	target := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0"}
	target.ExpectedMediaId, target.ExpectedIdentity, target.ExpectedProfile = stored.ID, stored.Identity, stored.Profile
	for _, cause := range []error{errors.New("controlled read failure"), context.Canceled, nil} {
		read, err := openRead(ctx, backend, target)
		require.NoError(t, err)
		require.NoError(t, finalizeErr(read.Finalize(ctx, cause)))
		unloaded(1, fmt.Sprintf("a read ending with %v unloads", cause))
	}
}

func TestTarWorkLoadsTheCartridgeBeforeItsIdentityCheck(t *testing.T) {
	// Each step leaves the cartridge ejected in the drive; the next step loads it without the operator.
	ctx := context.Background()
	exe, backend, fixture, jobID := tarFactoryFixture(t)
	fixture.EjectOnUnload, fixture.LoadAttention = true, true
	loaded := func(message string) {
		t.Helper()
		require.Equal(t, 1, fixture.Loads, message)
		require.Equal(t, "load", fixture.SecurityEvents[0], "LOAD precedes every other recorded command")
		fixture.Loads, fixture.SecurityEvents = 0, nil
	}
	next := func() {
		t.Helper()
		require.True(t, fixture.Ejected)
		require.Equal(t, fixture.Opens, fixture.Closes)
		fixture.SecurityEvents = nil
		exe.endAttempt(jobID)
		require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
	}

	write, err := openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE))
	require.NoError(t, err)
	loaded("FORMAT loads")
	tarWriteFixtureMember(t, write, "first.txt", []byte("first"))
	result, err := write.Finalize(ctx, nil)
	require.NoError(t, err)
	stored, err := exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile})
	require.NoError(t, err)
	next()

	// The LTFS density check never loads an ejected cartridge; Device details inspection is held to
	// the passive allowlist in the Tape package, which rejects LOAD UNLOAD.
	require.NoError(t, mustTape(t, backend, "/dev/nst0").SupportsLTFS(ctx))
	require.Zero(t, fixture.Loads)
	require.True(t, fixture.Ejected)

	exe.endAttempt(jobID)
	require.NoError(t, exe.beginAttempt(jobID, func(error) {}))

	write, err = openWrite(ctx, backend, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND})
	require.NoError(t, err)
	loaded("APPEND loads")
	_, err = write.Finalize(ctx, nil)
	require.NoError(t, err)
	next()

	target := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0"}
	target.ExpectedMediaId, target.ExpectedIdentity, target.ExpectedProfile = stored.ID, stored.Identity, stored.Profile
	read, err := openRead(ctx, backend, target)
	require.NoError(t, err)
	loaded("a read loads")
	require.NoError(t, finalizeErr(read.Finalize(ctx, nil)))
	next()

	// An empty drive reports its missing medium; nothing is unloaded and the drive stays available.
	fixture.Empty, fixture.Unloads = true, 0
	_, err = openRead(ctx, backend, target)
	require.Equal(t, entity.DeviceReason_DEVICE_REASON_NO_MEDIUM, tape.Reason(err))
	require.Equal(t, 1, fixture.Loads)
	require.Zero(t, fixture.Unloads)
	require.Equal(t, fixture.Opens, fixture.Closes)
	exe.endAttempt(jobID)
	require.NotEmpty(t, exe.ListAvailableDevices())
	require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
}

// openTarFixtureMember admits one member of size bytes through the target lane without the engine.
func openTarFixtureMember(t *testing.T, ctx context.Context, session mediapkg.WriteSession, name string, size int) (transfer.ContentWriter, error) {
	t.Helper()
	filename := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(filename, make([]byte, size), 0600))
	info, err := os.Stat(filename)
	require.NoError(t, err)
	target, err := session.Target(name, int64(size))
	require.NoError(t, err)
	return target.Content.Open(ctx, transfer.ContentMetadata{Info: info})
}

func TestTarFactoryInterruptedWriteKeepsConfirmedMembers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		published []string
		failWrite int
		failMark  int
	}{
		{name: "cancel between members", published: []string{"first.bin"}},
		{name: "cancel inside member", published: []string{"first.bin"}},
		{name: "source failure inside member", published: []string{"first.bin"}},
		{name: "write error", failWrite: 2},
		{name: "filemark failure", failMark: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 4096-byte records: the first member is covered by accepted records only once later bytes fill them.
			ctx := context.Background()
			exe, backend, fixture, jobID := tarFactoryFixture(t)
			fixture.FailWrite, fixture.FailMark = tc.failWrite, tc.failMark
			format := tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)
			format.Compression.FrameSizeMib = proto.Uint32(1)
			write, err := newTarFixtureWriteSession(openWrite(ctx, backend, format))
			require.NoError(t, err)
			first := bytes.Repeat([]byte("first member\n"), 700)
			if tc.failWrite != 0 {
				first = make([]byte, 8<<20) // long enough for its own Write to meet the failure
			}
			var cause error
			if tc.failWrite != 0 {
				filename := filepath.Join(t.TempDir(), "first.bin")
				require.NoError(t, os.WriteFile(filename, first, 0600))
				target, err := write.Target("first.bin", int64(len(first)))
				require.NoError(t, err)
				writer, err := target.Content.Open(ctx, transfer.ContentMetadata{Info: must(os.Stat(filename))})
				require.NoError(t, err)
				_, cause = writeContent(writer, first)
				require.Error(t, cause)
				require.Error(t, writer.Finish(nil, cause))
			} else {
				tarWriteFixtureMember(t, write, "first.bin", first)
			}
			switch tc.name {
			case "cancel between members":
				// The second complete member stays in the unwritten final record.
				tarWriteFixtureMember(t, write, "second.bin", make([]byte, 5000))
				cause = context.Canceled
			case "cancel inside member", "source failure inside member", "filemark failure":
				canceled, cancel := context.WithCancel(ctx)
				writer, err := openTarFixtureMember(t, canceled, write, "interrupted.bin", 16<<20)
				require.NoError(t, err)
				_, err = writeContent(writer, make([]byte, 8<<20))
				require.NoError(t, err)
				cause = errors.New("source failed")
				if tc.name != "source failure inside member" {
					cancel()
					cause = context.Canceled
				}
				require.Error(t, writer.Finish(nil, cause))
				cancel()
			}
			result, err := write.Finalize(ctx, cause)
			if tc.published == nil {
				require.ErrorIs(t, err, mediapkg.ErrFinalizeUnusable)
				require.Nil(t, result)
				if tc.failWrite != 0 {
					require.Equal(t, tc.failWrite, fixture.Writes, "no record follows the failure")
				}
				return
			}
			require.NoError(t, err)

			// The Tape file ends with the accepted records: neither the rest of the frames nor end blocks follow.
			var archive []byte
			for _, record := range fixture.Records {
				archive = append(archive, record.Data...)
			}
			complete, err := framedtar.Walk(bytes.NewReader(archive), nil, func(*framedtar.WalkedMember) error { return nil })
			require.NoError(t, err)
			require.False(t, complete)
			require.Equal(t, 1, fixture.Filemarks)
			require.Equal(t, 1, fixture.Unloads)
			var published []*tarFixtureFile
			require.NoError(t, tarFixtureInventory(write, result, ctx, func(value *tarFixtureFile) error {
				published = append(published, value)
				return nil
			}))
			var names []string
			for _, value := range published {
				names = append(names, value.Path)
			}
			require.Equal(t, tc.published, names)
			stored, err := exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind,
				Identity: result.Media.Identity, Profile: result.Media.Profile})
			require.NoError(t, err)

			// APPEND proves the interrupted Tape file's closing filemark and adds an independent archive.
			exe.endAttempt(jobID)
			require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
			appendSession, err := newTarFixtureWriteSession(openWrite(ctx, backend, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}))
			require.NoError(t, err)
			tarWriteFixtureMember(t, appendSession, "later.txt", []byte("later archive"))
			appended, err := appendSession.Finalize(ctx, nil)
			require.NoError(t, err)
			require.NoError(t, tarFixtureInventory(appendSession, appended, ctx, func(value *tarFixtureFile) error {
				published = append(published, value)
				return nil
			}))
			require.Len(t, published, len(tc.published)+1)
			require.Equal(t, "later.txt", published[len(published)-1].Path)

			// A fresh inventory skips the truncated tail, and every published member restores.
			exe.endAttempt(jobID)
			require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
			read, err := openRead(ctx, backend, tarEncryptedReadTarget(stored))
			require.NoError(t, err)
			var observed []string
			require.NoError(t, read.WalkInventory(ctx, nil, func(value *mediapkg.InventoryEntry) error {
				observed = append(observed, value.Path)
				return nil
			}))
			var expected []string
			for _, value := range published {
				expected = append(expected, value.Path)
			}
			require.Equal(t, expected, observed, "unpublished members were never recorded completely")
			for _, value := range published {
				source, err := read.Source(mediapkg.ReadRequest{Path: value.Path, Storage: value.Storage, StoredSize: value.StoredSize})
				require.NoError(t, err)
				output := filepath.Join(t.TempDir(), "restored")
				runTarFixtureStream(t, &tarFixtureItem{
					SimpleJob: &transfer.SimpleJob{Path: value.Path, Dsts: []string{output}}, source: source.Content,
				})
				actual, err := os.ReadFile(output)
				require.NoError(t, err)
				require.Len(t, actual, int(value.Size))
			}
			require.NoError(t, finalizeErr(read.Finalize(ctx, nil)))
			require.Equal(t, fixture.Opens, fixture.Closes)
		})
	}
}

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func TestDeviceSettingsStayFrozenBeforeAsynchronousPreparation(t *testing.T) {
	// Admit a real Archive attempt, then change saved defaults before its factory resolves choices.
	ctx := context.Background()
	exe := setupTestExecutor(t)
	require.NoError(t, exe.Lib().AutoMigrate())
	job := createTestJob(t, exe, entity.JobKind_JOB_KIND_ARCHIVE, 0)
	waitJobStatus(t, exe, job.ID, entity.JobStatus_JOB_STATUS_READY)
	prefs := &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{Device: "/dev/nst0", Options: &entity.DeviceConfig_Tape{
		Tape: &entity.TapeDeviceSettings{CapacityPollIntervalSeconds: proto.Uint32(9), DefaultFormat: proto.String(entity.TapeFormatTarPAXV1), TarFormat: &entity.TarFormat{
			RecordMode: entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE.Enum(), RecordBytes: proto.Uint32(4096),
		}},
	}}}}
	_, err := exe.settings.Device.Save(ctx, prefs)
	require.NoError(t, err)
	started, release := make(chan struct{}), make(chan struct{}, 1)
	t.Cleanup(func() {
		select {
		case release <- struct{}{}:
		default:
		}
	})
	type resolvedTarget struct {
		value    *entity.ArchiveMediaTarget
		interval time.Duration
		defaults *entity.TapeDeviceSettings
		err      error
	}
	resolved := make(chan resolvedTarget, 1)
	request := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Profile: entity.NewTapeProfile(&entity.TarFormat{
		RecordMode: entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED.Enum(), RecordBytes: proto.Uint32(65536),
	}, "")}
	require.NoError(t, exe.StartJob(ctx, job.ID, entity.JobKind_JOB_KIND_ARCHIVE, func(runCtx context.Context, _ Runner) error {
		close(started)
		<-release
		value, err := mediapkg.AdmitTarWrite(request, nil)
		settings, settingsErr := exe.tapeSettings(runCtx, request.Device)
		snapshot, snapshotErr := exe.deviceSettings(runCtx)
		resolved <- resolvedTarget{value, settings.CapacityPollInterval, entity.TapeDefaults(snapshot, request.Device), errors.Join(err, settingsErr, snapshotErr)}
		return err
	}))
	<-started

	// The submitted values are kept as is, the capacity cadence comes from the admission snapshot, and a later fresh operation observes the new cadence.
	prefs.Devices[0].GetTape().DefaultFormat = proto.String(entity.TapeFormatLTFSV1)
	prefs.Devices[0].GetTape().TarFormat.RecordBytes = proto.Uint32(8192)
	prefs.Devices[0].GetTape().CapacityPollIntervalSeconds = proto.Uint32(0)
	_, err = exe.settings.Device.Save(ctx, prefs)
	require.NoError(t, err)
	release <- struct{}{}
	frozen := <-resolved
	require.NoError(t, frozen.err)
	require.Equal(t, entity.TapeFormatTarPAXV1, frozen.value.GetProfile().GetTape().FormatName())
	require.EqualValues(t, 65536, frozen.value.GetProfile().GetTape().GetTar().GetRecordBytes())
	require.Equal(t, 9*time.Second, frozen.interval)

	// The admitted snapshot keeps the saved defaults the attempt was admitted with.
	require.Equal(t, entity.TapeFormatTarPAXV1, frozen.defaults.GetDefaultFormat())
	require.EqualValues(t, 4096, frozen.defaults.GetTarFormat().GetRecordBytes())
	waitJobReleased(t, exe, job.ID)
	fresh, err := exe.tapeSettings(ctx, "/dev/nst0")
	require.NoError(t, err)
	require.Zero(t, fresh.CapacityPollInterval)
	current, err := exe.deviceSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, entity.TapeFormatLTFSV1, entity.TapeDefaults(current, "/dev/nst0").GetDefaultFormat())
	require.EqualValues(t, 8192, entity.TapeDefaults(current, "/dev/nst0").GetTarFormat().GetRecordBytes())
}

func TestTapeFormatRequiresConcreteValues(t *testing.T) {
	variable, fixed := entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE.Enum(), entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED.Enum()
	for _, tc := range []struct {
		name    string
		profile *entity.MediaProfile
		err     string
	}{
		{name: "tar", profile: tarProfile(&entity.TarFormat{RecordMode: fixed, RecordBytes: proto.Uint32(65536)})},
		{name: "LTFS", profile: entity.NewTapeProfile(nil, "")},
		{name: "no format", err: "FORMAT requires a Tape format"},
		{name: "tar without options", profile: tarProfile(nil), err: "tar Media profile must set the record mode and record bytes"},
		{name: "tar without record mode", profile: tarProfile(&entity.TarFormat{RecordBytes: proto.Uint32(65536)}),
			err: "tar Media profile must set the record mode and record bytes"},
		{name: "tar without record bytes", profile: tarProfile(&entity.TarFormat{RecordMode: variable}),
			err: "tar Media profile must set the record mode and record bytes"},
		{name: "tar with an unaligned record", profile: tarProfile(&entity.TarFormat{RecordMode: fixed, RecordBytes: proto.Uint32(1000)}),
			err: "512"},
		{name: "a key", profile: entity.NewTapeProfile(nil, "v1:key"), err: "takes no encryption key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The request check never fills a missing value and touches no hardware; resolution keeps what it accepted.
			_, _, fixture, _ := tarFactoryFixture(t)
			target := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Profile: tc.profile}
			original := proto.Clone(target)
			_, err := CheckWriteTarget(target)
			if tc.err != "" {
				require.ErrorIs(t, err, ErrInvalidRequest)
				require.ErrorContains(t, err, tc.err)
			} else {
				require.NoError(t, err)
				resolved, err := mediapkg.AdmitTarWrite(target, nil)
				require.NoError(t, err)
				require.True(t, proto.Equal(original, resolved))
			}
			require.True(t, proto.Equal(original, target))
			require.Zero(t, fixture.Opens)
			require.Empty(t, fixture.Records)
		})
	}
}

func TestTarFormatAssignsAbsentMAMBarcode(t *testing.T) {
	mismatch := "OTHER1"
	for _, tc := range []struct {
		name, barcode string
		stored        *string
		writes        int
		err           string
	}{
		{name: "absent", writes: 1},
		{name: "readback mismatch", stored: &mismatch, writes: 1, err: "tar Tape barcode readback differs"},
		{name: "present match", barcode: "ABC001L5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// FORMAT writes an absent cartridge memory barcode and proves it by readback before the first content.
			ctx := context.Background()
			_, backend, fixture, _ := tarFactoryFixture(t)
			fixture.BarcodeStored = tc.stored
			fixture.SetBarcode(t, tc.barcode)
			session, err := openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE))
			require.Equal(t, tc.writes, fixture.BarcodeWrites)
			require.Equal(t, fixture.Opens, fixture.Closes+map[bool]int{false: 0, true: 1}[err == nil])
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				require.Zero(t, fixture.Writes)
				require.Zero(t, countTarEvents(fixture, "script"))
				return
			}
			require.NoError(t, err)
			require.Equal(t, map[bool]string{false: "ABC001L5", true: "ABC001"}[tc.writes == 1], fixture.Barcode)
			tarWriteFixtureMember(t, session, "first.txt", []byte("first"))
			_, err = session.Finalize(ctx, nil)
			require.NoError(t, err)
			events := strings.Join(fixture.SecurityEvents, ",")
			if tc.writes == 1 {
				require.Less(t, strings.Index(events, "attribute"), strings.Index(events, "script"))
			}
			require.Less(t, strings.Index(events, "script"), strings.Index(events, "write"))
		})
	}
}

func TestTarFactoryCompressedFormatInventoryAndRead(t *testing.T) {
	for _, algorithm := range []compression.Algorithm{compression.Zstd, compression.LZ4} {
		for _, mode := range []entity.TapeRecordMode{entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE} {
			t.Run(fmt.Sprintf("%s/%s", algorithm, mode), func(t *testing.T) {
				// A compressed FORMAT through the prepared factory reads back by Inventory and by selected reads.
				ctx := context.Background()
				exe, backend, fixture, jobID := tarFactoryFixture(t)
				// Admission leases the drive before a Session opens.
				require.NoError(t, exe.AcquireTapeDevice(ctx, jobID, "/dev/nst0", nil))
				formatTarget := tarFormatTarget(mode)
				formatTarget.Compression = &entity.CompressionOptions{
					Enabled: proto.Bool(true), Algorithm: proto.String(string(algorithm)),
					Level: entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(), Workers: proto.Uint32(2), FrameSizeMib: proto.Uint32(1),
				}
				write, err := newTarFixtureWriteSession(openWrite(ctx, backend, formatTarget))
				require.NoError(t, err)
				contents := map[string][]byte{
					"notes.txt": bytes.Repeat([]byte("compressible archive notes\n"), 2000),
					"photo.jpg": bytes.Repeat([]byte{1, 2, 3, 5, 8, 13}, 3000),
					"small.txt": []byte("small"),
				}
				for _, name := range []string{"notes.txt", "photo.jpg", "small.txt"} {
					tarWriteFixtureMember(t, write, name, contents[name])
				}
				result, err := write.Finalize(ctx, nil)
				require.NoError(t, err)
				var members []*tarFixtureFile
				require.NoError(t, tarFixtureInventory(write, result, ctx, func(value *tarFixtureFile) error {
					members = append(members, value)
					return nil
				}))
				require.Len(t, members, 3)
				media, err := exe.Lib().CreateMedia(ctx, &library.Media{
					Kind: result.Media.Kind, Identity: result.Media.Identity, Name: result.Media.Name, Profile: result.Media.Profile,
				})
				require.NoError(t, err)

				exe.endAttempt(jobID)
				require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
				target := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0"}
				target.ExpectedMediaId, target.ExpectedIdentity, target.ExpectedProfile = media.ID, media.Identity, media.Profile
				read, err := openRead(ctx, backend, target)
				require.NoError(t, err)
				var entries []*mediapkg.InventoryEntry
				require.NoError(t, read.WalkInventory(ctx, nil, func(value *mediapkg.InventoryEntry) error {
					entries = append(entries, value)
					return nil
				}))
				require.Len(t, entries, len(members))
				for i, entry := range entries {
					require.Equal(t, members[i].Path, entry.Path)
					require.True(t, proto.Equal(members[i].Storage, entry.Storage))
					require.NotNil(t, entry.StoredSize)
					require.Equal(t, members[i].StoredSize, entry.StoredSize)
				}
				for _, index := range []int{2, 0, 1} {
					member := members[index]
					source, err := read.Source(mediapkg.ReadRequest{Path: member.Path, Storage: member.Storage, StoredSize: member.StoredSize})
					require.NoError(t, err)
					output := filepath.Join(t.TempDir(), "restored")
					runTarFixtureStream(t, &tarFixtureItem{SimpleJob: &transfer.SimpleJob{Path: member.Path, Dsts: []string{output}}, source: source.Content})
					actual, err := os.ReadFile(output)
					require.NoError(t, err)
					require.Equal(t, contents[filepath.Base(member.Path)], actual)
				}
				require.NoError(t, finalizeErr(read.Finalize(ctx, nil)))
				require.Equal(t, fixture.Opens, fixture.Closes)
			})
		}
	}
}

func TestTapeFormatNamesABlankTapeAfterItsBarcode(t *testing.T) {
	// A FORMAT without a Tape name gives the new Tape its barcode as its name.
	ctx := context.Background()
	_, backend, _, _ := tarFactoryFixture(t)
	target := tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)
	target.Name = ""
	write, err := newTarFixtureWriteSession(openWrite(ctx, backend, target))
	require.NoError(t, err)
	require.Equal(t, "ABC001", write.Media().Name)
	_, err = write.Finalize(ctx, nil)
	require.NoError(t, err)
}

func TestTarReadOfATapeWithoutARecordUsesTheGivenPolicy(t *testing.T) {
	// A Tape without a record is read with the record policy and key the user gave; no label
	// supplies or confirms anything, so the Session's Media is exactly what was given.
	ctx := context.Background()
	_, backend, _, _ := tarFactoryFixture(t)
	write, err := newTarFixtureWriteSession(openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)))
	require.NoError(t, err)
	tarWriteFixtureMember(t, write, "data.bin", []byte("content"))
	result, err := write.Finalize(ctx, nil)
	require.NoError(t, err)
	formatted := result.Media.Profile.GetTape()

	given := func(bytes uint32) *entity.ReadMediaTarget {
		target := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0"}
		target.ExpectedIdentity = "ABC001"
		target.ExpectedProfile = entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, bytes), formatted.EncryptionKey)
		return target
	}
	walk := func(session mediapkg.ReadSession) (count int, err error) {
		err = session.WalkInventory(ctx, nil, func(*mediapkg.InventoryEntry) error { count++; return nil })
		return count, err
	}
	target := given(4096)
	read, err := openRead(ctx, backend, target)
	require.NoError(t, err)
	media := read.Media()
	require.True(t, proto.Equal(target.ExpectedProfile, media.Profile))
	require.Zero(t, media.ID)
	count, err := walk(read)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.NoError(t, finalizeErr(read.Finalize(ctx, nil)))

	// A record size the Tape was not written with fails when its records are read.
	read, err = openRead(ctx, backend, given(8192))
	require.NoError(t, err)
	_, err = walk(read)
	require.Error(t, err)
	_, _ = read.Finalize(ctx, err)
}

// writeContent gives a content writer bytes that stay unchanged, in parts as the engine does, and returns
// how many it took.
func writeContent(w transfer.ContentWriter, p []byte) (taken int, err error) {
	for part := range slices.Chunk(p, 64<<10) {
		if err := w.WriteOwned(part, func() {}); err != nil {
			return taken, err
		}
		taken += len(part)
	}
	return taken, nil
}
