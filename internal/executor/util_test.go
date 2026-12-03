package executor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/dataformat"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUtil_DB(t *testing.T) {
	// Only explicitly identified published bundles may open a Job database.
	tempDir := t.TempDir()
	exe := &Executor{paths: Paths{Work: tempDir}}
	require.NoError(t, os.MkdirAll(path.Join(tempDir, "jobs", "1"), 0o755))
	require.NoError(t, os.WriteFile(path.Join(tempDir, "jobs", "1", "state.db"), nil, 0o644))
	metadata, err := json.Marshal(dataformat.NewBundle(1, 1*int64(time.Second)))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path.Join(tempDir, "jobs", "1", "job.json"), metadata, 0o644))

	// Valid metadata admits the existing state without altering its identity.
	db, err := exe.NewStateDB(context.Background(), 1)
	require.NoError(t, err)
	require.NotNil(t, db)
	require.NoError(t, resource.CloseDB(db))
}

func TestUtil_Log(t *testing.T) {
	// Create the Job root without any legacy log subdirectory.
	tempDir := t.TempDir()
	exe := &Executor{paths: Paths{Work: tempDir}}

	os.MkdirAll(path.Join(tempDir, "jobs", "1"), 0755)

	// Append the log directly under the Job root.
	w, err := exe.NewLogWriter(context.Background(), 1)
	assert.NoError(t, err)
	w.Write([]byte("test log"))
	w.Close()
	assert.FileExists(t, path.Join(tempDir, "jobs", "1", "job.log"))
	assert.NoDirExists(t, path.Join(tempDir, "jobs", "1", "logs"))

	// Read the same root-level log through the public API.
	r, err := exe.NewLogReader(context.Background(), 1)
	assert.NoError(t, err)
	buf := make([]byte, 100)
	n, _ := r.Read(buf)
	assert.Equal(t, "test log", string(buf[:n]))
	r.Close()
}

func TestUtil_Progress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Seed a durable baseline and one deterministic active transfer.
		p := NewProgress()
		p.SetGlobalTotal(200, 10)
		p.SetGlobalCopied(20, 1)
		p.StartSession()
		p.UpdateSessionCurrent(100, 5)
		time.Sleep(2 * time.Second)

		// Report the current-attempt average from transfer time only.
		ent := p.ToEntity()
		assert.Equal(t, int64(200), ent.TotalBytes)
		assert.Equal(t, int64(10), ent.TotalFileCount)
		assert.Equal(t, int64(120), ent.CopiedBytes)
		assert.Equal(t, int64(6), ent.CopiedFileCount)
		assert.Equal(t, int64(50), ent.AverageSpeedBytesPerSecond)

		// Committing keeps the copied total and resets the attempt's speeds.
		p.CommitSession()
		ent = p.ToEntity()
		assert.Equal(t, int64(120), ent.CopiedBytes)
		assert.Zero(t, ent.AverageSpeedBytesPerSecond)
	})
}

func TestEnsureTapeWorkPath(t *testing.T) {
	// The per-Tape directory takes the normalized barcode.
	ctx := context.Background()
	exe := &Executor{paths: Paths{Work: t.TempDir()}}
	require.NoError(t, os.MkdirAll(path.Join(exe.paths.Work, "jobs", "1"), 0o755))
	dir, err := exe.EnsureTapeWorkPath(ctx, 1, " abc001 ")
	require.NoError(t, err)
	require.Equal(t, path.Join(exe.paths.Work, "jobs", "1", "tapes", "ABC001"), dir)

	// Barcodes cannot escape the per-Job tapes directory.
	for _, barcode := range []string{"", ".", "../ABC001", "A/B", "ABC-01", "ABC0017"} {
		_, err := exe.EnsureTapeWorkPath(ctx, 1, barcode)
		require.Error(t, err)
	}
}

func TestAppendMediaRecord(t *testing.T) {
	// Each call appends exactly one line and leaves the earlier ones intact.
	file := path.Join(t.TempDir(), "media.jsonl")
	require.NoError(t, appendMediaRecord(file, MediaRecord{
		Operation: "archive", Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0", Identity: "ABC001", Name: "First",
		MediaID: 3, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, Files: 2, Bytes: 10,
	}))
	require.NoError(t, appendMediaRecord(file, MediaRecord{
		Operation: "restore", Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: "/dev/sr0", Err: errors.New("device lost"),
	}))
	require.NoError(t, appendMediaRecord(file, MediaRecord{Operation: "scan", Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Skipped: 2}))
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	require.Len(t, lines, 3)

	var first, second, third map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &first))
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &second))
	require.NoError(t, json.Unmarshal([]byte(lines[2]), &third))
	_, err = time.Parse(time.RFC3339Nano, first["time"].(string))
	require.NoError(t, err)
	delete(first, "time")
	delete(second, "time")
	delete(third, "time")
	require.Equal(t, map[string]any{
		"operation": "archive", "kind": "tape", "device": "/dev/nst0", "identity": "ABC001", "name": "First",
		"media_id": float64(3), "mode": "append", "file_count": float64(2), "bytes": float64(10),
	}, first)
	require.Equal(t, map[string]any{
		"operation": "restore", "kind": "disc", "device": "/dev/sr0", "identity": "", "name": "",
		"file_count": float64(0), "bytes": float64(0), "error": "device lost",
	}, second)

	require.Equal(t, map[string]any{
		"operation": "scan", "kind": "volume", "device": "", "identity": "", "name": "",
		"file_count": float64(0), "bytes": float64(0), "skipped": float64(2),
	}, third)

	// A path that cannot be opened is an error for the caller to warn about.
	require.Error(t, appendMediaRecord(path.Join(file, "missing", "media.jsonl"), MediaRecord{}))
}
