package executor

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func installTarFixtureScript(t *testing.T, exe *Executor, fixture *tapetest.Drive) {
	t.Helper()
	// Only this external adapter can supply the synthetic drive key, and it rejects overlapping raw I/O.
	directory := t.TempDir()
	fixture.ScriptKey, fixture.ScriptGuard = filepath.Join(directory, "applied"), filepath.Join(directory, "open")
	// The identification script reports the fixture's cartridge memory barcode and counts its runs.
	fixture.IdentityFile, fixture.IdentityCalls = filepath.Join(directory, "identity.json"), filepath.Join(directory, "identity-calls")
	fixture.SetBarcode(t, fixture.Barcode)
	fixture.Scripts.ReadInfo = writeExecutorTestScript(t, "readinfo", fmt.Sprintf(
		"#!/bin/sh\nset -eu\necho run >> %q\ncp %q \"$OUT\"\n", fixture.IdentityCalls, fixture.IdentityFile))
	fixture.Scripts.Encrypt = writeExecutorTestScript(t, "encrypt", fmt.Sprintf(
		"#!/bin/sh\nset -eu\ntest ! -e %q\ntest -n \"$DEVICE\"\ntest -n \"$TAPE_BARCODE\"\ntest -n \"$TAPE_DIR\"\ncp \"$KEY_FILE\" %q\n", fixture.ScriptGuard, fixture.ScriptKey))
	exe.UseTapes(fixture.Scripts, fixture)
}

func tarEncryptedReadTarget(stored *library.Media) *entity.ReadMediaTarget {
	target := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0"}
	target.ExpectedMediaId, target.ExpectedIdentity, target.ExpectedProfile = stored.ID, stored.Identity, stored.Profile
	return target
}

// formatTarFixture registers an empty cartridge through production FORMAT and opens a fresh attempt.
func formatTarFixture(t *testing.T, exe *Executor, backend *attemptFixture, jobID int64) *library.Media {
	t.Helper()
	ctx := context.Background()
	write, err := openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE))
	require.NoError(t, err)
	tarWriteFixtureMember(t, write, "seed", []byte("seed"))
	result, err := write.Finalize(ctx, nil)
	require.NoError(t, err)
	stored, err := exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind,
		Identity: result.Media.Identity, Profile: result.Media.Profile})
	require.NoError(t, err)
	exe.endAttempt(jobID)
	require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
	return stored
}

func TestTarScriptFormatAppendAndSelectedRead(t *testing.T) {
	// Use real factories and the engine, with an external script and synthetic SSC device only.
	ctx := context.Background()
	exe, backend, fixture, jobID := tarFactoryFixture(t)
	var diagnostics bytes.Buffer
	backend.logger.SetOutput(&diagnostics)
	write, err := newTarFixtureWriteSession(openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)))
	require.NoError(t, err)
	require.Equal(t, 1, countTarEvents(fixture, "script"))
	events := strings.Join(fixture.SecurityEvents, ",")
	require.Contains(t, events, "rewind")
	require.Less(t, strings.Index(events, "rewind"), strings.Index(events, "script"))

	// Content uses the adapter-provided key and normal unload policy, and is written after the script.
	data := bytes.Repeat([]byte("script encrypted member\n"), 1000)
	tarWriteFixtureMember(t, write, "first.bin", data)
	result, err := write.Finalize(ctx, nil)
	require.NoError(t, err)
	events = strings.Join(fixture.SecurityEvents, ",")
	require.Less(t, strings.Index(events, "script"), strings.Index(events, "write"))
	require.NotEmpty(t, result.Media.Profile.GetTape().EncryptionKey)
	key, err := devicepkg.DecodeTapeKey(result.Media.Profile.GetTape().EncryptionKey)
	require.NoError(t, err)
	defer clear(key)
	for _, record := range fixture.Records {
		if !record.Mark {
			require.Equal(t, key, record.Key)
		}
	}
	require.Nil(t, fixture.CipherKey, "the configured device policy clears on normal unload")
	var member *tarFixtureFile
	require.NoError(t, tarFixtureInventory(write, result, ctx, func(value *tarFixtureFile) error { member = value; return nil }))
	require.NotNil(t, member)

	// Successful publication keeps its business key without any automatic recovery side files.
	copies, err := filepath.Glob(filepath.Join(exe.jobWorkPath(jobID), "tapes", "ABC001", "recovery-*"))
	require.NoError(t, err)
	require.Empty(t, copies)
	stored, err := exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile})
	require.NoError(t, err)

	// APPEND loads once, runs the script once before the label and tail, then writes without another LOAD.
	exe.endAttempt(jobID)
	require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
	fixture.SecurityEvents = nil
	appendSession, err := newTarFixtureWriteSession(openWrite(ctx, backend, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}))
	require.NoError(t, err)
	require.Equal(t, 1, countTarEvents(fixture, "script"))
	require.Equal(t, []string{"load", "script"}, fixture.SecurityEvents[:2])
	require.Equal(t, 1, countTarEvents(fixture, "load"))
	tarWriteFixtureMember(t, appendSession, "later.txt", []byte("later encrypted member"))
	appended, err := appendSession.Finalize(ctx, nil)
	require.NoError(t, err)
	require.True(t, proto.Equal(result.Media.Profile, appended.Media.Profile))

	// Explicit Media selection supplies the saved key and restores the exact member bytes.
	exe.endAttempt(jobID)
	require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
	fixture.SecurityEvents = nil
	read, err := openRead(ctx, backend, tarEncryptedReadTarget(stored))
	require.NoError(t, err)
	require.Equal(t, 1, countTarEvents(fixture, "script"))
	source, err := read.Source(mediapkg.ReadRequest{Path: member.Path, Storage: member.Storage, StoredSize: member.StoredSize})
	require.NoError(t, err)
	destination := filepath.Join(t.TempDir(), "restored")
	runTarFixtureStream(t, &tarFixtureItem{SimpleJob: &transfer.SimpleJob{Path: member.Path, Dsts: []string{destination}}, source: source.Content})
	actual, err := os.ReadFile(destination)
	require.NoError(t, err)
	require.Equal(t, data, actual)
	require.NoError(t, finalizeErr(read.Finalize(ctx, nil)))
	require.Equal(t, fixture.Opens, fixture.Closes)
	require.NotContains(t, diagnostics.String(), stored.Profile.GetTape().EncryptionKey)
	require.NotContains(t, diagnostics.String(), hex.EncodeToString(key))
}

func countTarEvents(fixture *tapetest.Drive, name string) int {
	count := 0
	for _, event := range fixture.SecurityEvents {
		if event == name {
			count++
		}
	}
	return count
}

func TestTarScriptFailureAndWrongKeyDoNotWrite(t *testing.T) {
	for _, operation := range []string{"FORMAT", "READ", "APPEND"} {
		for _, failure := range []string{"script exit", "wrong key", "invalid key"} {
			if operation == "FORMAT" && failure != "script exit" {
				continue
			}
			t.Run(operation+"/"+failure, func(t *testing.T) {
				// Complete a cartridge before injecting a failed preparation; retain all existing records.
				ctx := context.Background()
				exe, backend, fixture, jobID := tarFactoryFixture(t)
				var stored *library.Media
				if operation != "FORMAT" {
					write, err := openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE))
					require.NoError(t, err)
					tarWriteFixtureMember(t, write, "seed", []byte("seed"))
					result, err := write.Finalize(ctx, nil)
					require.NoError(t, err)
					if failure == "wrong key" {
						result.Media.Profile.GetTape().EncryptionKey = "v1:" + strings.Repeat("01", 32)
					}
					if failure == "invalid key" {
						result.Media.Profile.GetTape().EncryptionKey = "v1:zz"
					}
					stored, err = exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile})
					require.NoError(t, err)
					exe.endAttempt(jobID)
					require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
				}

				// Inject only the adapter failure after preparing any existing cartridge.
				if failure == "script exit" {
					fixture.Scripts.Encrypt = writeExecutorTestScript(t, "fail", "#!/bin/sh\nexit 23\n")
					exe.UseTapes(fixture.Scripts, fixture)
				}
				before, unloads := fixture.Writes, fixture.Unloads

				// A failed script has no plaintext fallback, rekey retry or data WRITE.
				var err error
				switch operation {
				case "FORMAT":
					_, err = openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE))
				case "READ":
					var read mediapkg.ReadSession
					read, err = openRead(ctx, backend, tarEncryptedReadTarget(stored))
					if failure == "wrong key" {
						// No label is read at open, so the Tape's own records are the first to refuse the wrong key.
						require.NoError(t, err)
						err = read.WalkInventory(ctx, nil, func(*mediapkg.InventoryEntry) error { return nil })
						_, _ = read.Finalize(ctx, err)
					}
				case "APPEND":
					_, err = openWrite(ctx, backend, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND})
				}
				require.Error(t, err)
				if failure == "script exit" {
					require.ErrorContains(t, err, "exit status 23")
				}
				require.Equal(t, before, fixture.Writes)
				require.Equal(t, fixture.Opens, fixture.Closes)

				// The matching cartridge ends unloaded, including after a script that held the drive without a
				// descriptor; an invalid saved key is refused before device access.
				require.Equal(t, unloads+map[bool]int{true: 1}[failure != "invalid key"], fixture.Unloads)
				exe.endAttempt(jobID)
				require.Len(t, exe.ListAvailableDevices(), 1)
			})
		}
	}
}

func TestTarScriptUnknownAlgorithmRemainsReadable(t *testing.T) {
	// A successful configured script need not expose a recognized algorithm through the drive report.
	ctx := context.Background()
	exe, backend, fixture, jobID := tarFactoryFixture(t)
	fixture.HideAlgorithm = true
	write, err := openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE))
	require.NoError(t, err)
	tarWriteFixtureMember(t, write, "seed", []byte("seed"))
	result, err := write.Finalize(ctx, nil)
	require.NoError(t, err)
	require.NotEmpty(t, result.Media.Profile.GetTape().EncryptionKey)
	stored, err := exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile})
	require.NoError(t, err)

	// Unknown algorithm conditions cannot become a plaintext model; ordinary read and APPEND still work.
	exe.endAttempt(jobID)
	require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
	read, err := openRead(ctx, backend, tarEncryptedReadTarget(stored))
	require.NoError(t, err)
	require.NoError(t, finalizeErr(read.Finalize(ctx, nil)))
	exe.endAttempt(jobID)
	require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
	appendSession, err := openWrite(ctx, backend, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND})
	require.NoError(t, err)
	_, err = appendSession.Finalize(ctx, nil)
	require.NoError(t, err)
}

func TestTarMismatchedBarcodeNeverRunsEncryptScript(t *testing.T) {
	for _, operation := range []string{"FORMAT", "READ", "APPEND"} {
		t.Run(operation, func(t *testing.T) {
			// Encrypted READ/APPEND may use only the selected cartridge's key; FORMAT also checks before its adapter.
			ctx := context.Background()
			exe, backend, fixture, jobID := tarFactoryFixture(t)
			var stored *library.Media
			if operation != "FORMAT" {
				stored = formatTarFixture(t, exe, backend, jobID)
			}
			fixture.SetBarcode(t, "OTHER1L5")
			fixture.SecurityEvents = nil
			fixture.Scripts.Encrypt = writeExecutorTestScript(t, "must-not-encrypt", "#!/bin/sh\nexit 43\n")
			exe.UseTapes(fixture.Scripts, fixture)
			before := fixture.Writes

			// A nonempty conflicting MAM identity stops before script execution, repositioning or writing.
			var err error
			switch operation {
			case "FORMAT":
				_, err = openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE))
			case "READ":
				_, err = openRead(ctx, backend, tarEncryptedReadTarget(stored))
			case "APPEND":
				_, err = openWrite(ctx, backend, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND})
			}
			require.ErrorContains(t, err, "is not the expected Media")
			require.NotContains(t, err.Error(), "exit status 43")
			require.Equal(t, before, fixture.Writes)
			require.Zero(t, fixture.BarcodeWrites)
			require.Equal(t, "OTHER1L5", fixture.Barcode)
			require.Zero(t, countTarEvents(fixture, "script"))
			require.NotContains(t, fixture.SecurityEvents, "mode")
			require.NotContains(t, fixture.SecurityEvents, "rewind")
			require.Equal(t, fixture.Opens, fixture.Closes)
		})
	}
}

func TestTarSessionsIdentifyTheTapeOncePerAttempt(t *testing.T) {
	// The identification script runs once for each attempt's FORMAT, APPEND and read, never again in the Session.
	ctx := context.Background()
	exe, backend, fixture, jobID := tarFactoryFixture(t)
	stored := formatTarFixture(t, exe, backend, jobID)
	require.Equal(t, 1, fixture.Identifications(), "FORMAT identifies once")

	appendTarget := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}
	write, err := openWrite(ctx, backend, appendTarget)
	require.NoError(t, err)
	tarWriteFixtureMember(t, write, "later", []byte("later"))
	_, err = write.Finalize(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, 2, fixture.Identifications(), "APPEND identifies once")
	exe.endAttempt(jobID)
	require.NoError(t, exe.beginAttempt(jobID, func(error) {}))

	read, err := openRead(ctx, backend, tarEncryptedReadTarget(stored))
	require.NoError(t, err)
	require.NoError(t, finalizeErr(read.Finalize(ctx, nil)))
	require.Equal(t, 3, fixture.Identifications(), "a read identifies once")
}
