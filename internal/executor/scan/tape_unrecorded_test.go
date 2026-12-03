package scan

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// setupTapeScan configures one Tape drive whose readinfo adapter reports ABC001, which the Library
// has no record of.
func setupTapeScan(t *testing.T) *executor.Executor {
	t.Helper()
	root := t.TempDir()
	db, err := resource.OpenSQLite(filepath.Join(root, "executor.db"))
	require.NoError(t, err)
	libraryDB, err := resource.OpenSQLite(filepath.Join(root, "library.db"))
	require.NoError(t, err)
	settings := testSettings(t, libraryDB)
	lib := library.NewWithSettings(libraryDB, settings.LibraryReader)
	require.NoError(t, lib.AutoMigrate())
	require.NoError(t, settings.AutoMigrate())
	readInfo := filepath.Join(root, "read-info")
	require.NoError(t, os.WriteFile(readInfo, []byte("#!/bin/sh\nprintf x >> '"+filepath.Join(root, "identified")+"'\nprintf '%s\\n' '{\"barcode\":\"ABC001\"}' > \"$OUT\"\n"), 0o755))
	exe := executor.NewWithCatalog(db, db, lib, settings, []string{"/dev/nst0"}, nil, executor.Paths{Work: filepath.Join(root, "work")},
		executor.Scripts{Tapes: devicepkg.TapeScripts{ReadInfo: readInfo}}, nil)
	require.NoError(t, exe.AutoMigrate())
	return exe
}

func TestTapeScanWithoutARecordNeedsItsValuesBeforeTheRead(t *testing.T) {
	// The Scan fails after identifying the Tape and before reading it when a value it needs is missing.
	ctx := context.Background()
	for _, test := range []struct {
		name string
		spec *entity.ScanJobSpec
		err  string
	}{
		{"no format", &entity.ScanJobSpec{Target: tapeDevice()}, "give its format"},
		{"tar without its key", unrecordedTapeSpec(entity.TapeFormatTarPAXV1, testTarOptions(), nil), "read with its key"},
	} {
		t.Run(test.name, func(t *testing.T) {
			exe := setupTapeScan(t)
			reply, err := Create(ctx, exe, &entity.CreateScanJobRequest{Spec: test.spec})
			require.NoError(t, err)
			failed := waitScanStatus(t, exe, reply.Job.Id, entity.JobStatus_JOB_STATUS_FAILED)
			require.Contains(t, failed.Error, `Media "ABC001" has no Library record`)
			require.Contains(t, failed.Error, test.err)
		})
	}
}

func TestScanCreationNeverReturnsTheTapeKey(t *testing.T) {
	// The format and record policy come back for recreating the Scan; the key must be given again.
	ctx := context.Background()
	exe := setupTapeScan(t)
	reply, err := Create(ctx, exe, &entity.CreateScanJobRequest{Spec: unrecordedTapeSpec(entity.TapeFormatTarPAXV1, testTarOptions(), proto.String(testTapeKey))})
	require.NoError(t, err)
	creation, err := (&service{exe: exe}).GetCreation(ctx, &entity.GetScanJobCreationRequest{Id: reply.Job.Id})
	require.NoError(t, err)
	tape := creation.Request.GetSpec().GetTarget().GetProfile().GetTape()
	require.Equal(t, entity.TapeFormatTarPAXV1, tape.FormatName())
	require.True(t, proto.Equal(testTarOptions(), tape.GetTar()))
	require.Empty(t, tape.EncryptionKey)
	require.Contains(t, creation.UnavailableReason, "encryption key")
	// The Scan itself fails without a drive to read; let it settle before its work directory goes.
	require.Eventually(t, func() bool { return !exe.IsRunning(reply.Job.Id) }, 10*time.Second, 10*time.Millisecond)
}

func TestTapeScanIdentifiesItsTapeOnce(t *testing.T) {
	// The Scan identifies the Tape to choose its record and hands the result to the read Session; the
	// Session then fails at its unconfigured scripts, after it would have identified the Tape again.
	exe := setupTapeScan(t)
	reply, err := Create(context.Background(), exe, &entity.CreateScanJobRequest{Spec: unrecordedTapeSpec(entity.TapeFormatLTFSV1, nil, nil)})
	require.NoError(t, err)
	failed := waitScanStatus(t, exe, reply.Job.Id, entity.JobStatus_JOB_STATUS_FAILED)
	require.NotContains(t, failed.Error, "give its format")
	identified, err := os.ReadFile(filepath.Join(filepath.Dir(exe.Paths().Work), "identified"))
	require.NoError(t, err)
	require.Equal(t, "x", string(identified))
}
