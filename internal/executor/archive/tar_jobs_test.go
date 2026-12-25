//go:build linux || darwin

package archive_test

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/executor/archive"
	"github.com/samuelncui/yatm/internal/library"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// writeHookDrive runs onWrite before each WRITE of the stand-in drive, counted from 1 across the test, and
// reports early warning at the WRITE it returns true for.
type writeHookDrive struct {
	transferDrive
	writes  *int
	onWrite func(write int) (warning bool)
}

func (d writeHookDrive) Open(identity tape.Identity) (tape.Transport, error) {
	transport, err := d.transferDrive.Open(identity)
	if err != nil {
		return nil, err
	}
	return &tapetest.BoundedTransport{Limit: 2 << 20, Transport: &tapetest.ScriptedTransport{Transport: transport,
		Respond: func(ctx context.Context, command tape.Command) (tape.Response, error) {
			if command.CDB[0] != 0x0a {
				return transport.Execute(ctx, command)
			}
			*d.writes++
			warning := d.onWrite(*d.writes)
			response, err := transport.Execute(ctx, command)
			if err == nil && warning {
				response.Status, response.Sense = 2, tapetest.Sense(0, 0x40, 2, 0)
			}
			return response, err
		}}}, nil
}

// TestTarJobs drives one tar Tape through real Jobs under every Compression choice: an original that fails
// mid-file, a Tape file cut at early warning, an APPEND of what is left, a Restore, a Media Scan with and
// without the Library record, and damage to one copy.
func TestTarJobs(t *testing.T) {
	for _, algorithm := range []string{"off", "zstd", "lz4"} {
		t.Run(algorithm, func(t *testing.T) {
			// Half of each file is random, so the cut at record warning lies inside d-tail.bin.
			root := realDir(t, t.TempDir())
			source := &transferSource{transferScale: transferScale{name: "jobs"}, root: root, hashes: map[string][32]byte{}}
			for name, size := range map[string]int64{"a-long.bin": 64 << 20, "b-shrinks.bin": 3 << 20, "c-photo.jpg": 200 << 10, "d-tail.bin": 40 << 20, "e-small.txt": 10} {
				hash, err := writeTransferFile(filepath.Join(root, source.name, name), name, size)
				require.NoError(t, err)
				source.hashes[path.Join(source.name, name)] = hash
				source.count++
			}
			group := newTransferGroup(t, "tar", source, algorithm)
			group.compression.Workers, group.compression.FrameSizeMib = proto.Uint32(1), proto.Uint32(1)
			warning := 80
			if algorithm == "off" {
				warning = 150
			}

			// The first record is written while a-long.bin still streams, before b-shrinks.bin is read, because
			// it is longer than what the buffers hold.
			execution := settingspkg.DefaultJobExecution()
			execution.DiskTurnMib, execution.BufferMemoryMib = 1, 32
			_, err := group.settings.Job.Save(t.Context(), &entity.JobSettings{Execution: execution})
			require.NoError(t, err)
			shrinks := filepath.Join(root, source.name, "b-shrinks.bin")
			var sizes <-chan struct{}
			writes, shrink := 0, sync.OnceValue(func() error {
				<-sizes
				return os.Truncate(shrinks, 1<<20)
			})
			group.exe.UseTapes(group.drive.Scripts, writeHookDrive{transferDrive{group.drive}, &writes, func(write int) bool {
				if err := shrink(); err != nil {
					t.Error(err)
				}
				return write == warning
			}})
			id := group.prepareArchive(t)
			sizes = archive.SourcesRecorded(t, group.exe, id)
			target := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: group.device, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT,
				Identity: "ABC001", Compression: group.compression, Profile: entity.NewTapeProfile(entity.TapeDefaultTarFormat(), "")}
			group.writeTar(t, id, target)
			require.Equal(t, warning, writes, "nothing follows the early warning but the filemark")
			require.Equal(t, map[string]entity.CopyStatus{"a-long.bin": entity.CopyStatus_COPY_STATUS_SUBMITTED, "b-shrinks.bin": entity.CopyStatus_COPY_STATUS_PENDING,
				"c-photo.jpg": entity.CopyStatus_COPY_STATUS_SUBMITTED, "d-tail.bin": entity.CopyStatus_COPY_STATUS_PENDING, "e-small.txt": entity.CopyStatus_COPY_STATUS_PENDING},
				group.itemStatuses(t, id))

			// APPEND accepts the cut Tape file as its tail and writes the rest.
			_, err = writeTransferFile(shrinks, "b-shrinks.bin", 3<<20)
			require.NoError(t, err)
			target.Mode, target.Profile = entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, nil
			group.writeTar(t, id, target)
			for name, status := range group.itemStatuses(t, id) {
				require.Equal(t, entity.CopyStatus_COPY_STATUS_SUBMITTED, status, name)
			}

			// Every copy records the bytes its frames occupy, and the Tape counts them.
			media, err := group.exe.Lib().GetMediaByIdentity(t.Context(), entity.MediaKind_MEDIA_KIND_TAPE, "ABC001")
			require.NoError(t, err)
			recorded := group.positions(t, media)
			require.Len(t, recorded, source.count)
			var written int64
			for name, position := range recorded {
				require.NotNil(t, position.StoredSize, name)
				written += *position.StoredSize
				compressed := algorithm != "off" && path.Ext(name) == ".bin"
				require.Equal(t, compressed, position.StorageMetadata.GetCompression() != "", name)
				require.Equal(t, compressed, *position.StoredSize < position.Size, name)
			}
			require.Equal(t, written, media.WrittenBytes)

			// Restore and a Media Scan read both Tape files; the content equals the originals.
			group.restoreTar(t, source.count, nil)
			require.Equal(t, scanCounts{unchanged: 5}, group.scanTar(t, nil))

			// The same Tape without its record lists the same copies, and never the voided one.
			unrecorded := newTransferGroup(t, "tar", source, algorithm)
			unrecorded.drive.Records = group.drive.Records
			require.Equal(t, scanCounts{added: 5}, unrecorded.scanTar(t, proto.Clone(media.Profile).(*entity.MediaProfile)))
			media, err = unrecorded.exe.Lib().GetMediaByIdentity(t.Context(), entity.MediaKind_MEDIA_KIND_TAPE, "ABC001")
			require.NoError(t, err)
			found := unrecorded.positions(t, media)
			require.Len(t, found, len(recorded))
			for name, position := range found {
				require.Equal(t, recorded[name].Signature, position.Signature, name)
				require.Equal(t, recorded[name].Size, position.Size, name)
				require.Equal(t, recorded[name].StoredSize, position.StoredSize, name)
				require.True(t, proto.Equal(recorded[name].StorageMetadata, position.StorageMetadata), name)
			}

			// A damaged frame costs only its copy, in a Restore and in a Media Scan.
			damaged := recorded["a-long.bin"]
			offset := damaged.StorageMetadata.GetTar().OffsetBytes + uint64(*damaged.StoredSize)/2
			for _, record := range group.drive.Records {
				if size := uint64(len(record.Data)); offset >= size {
					offset -= size
					continue
				}
				record.Data[offset] ^= 0x5a
				break
			}
			group.restoreTar(t, source.count-1, map[string]bool{"a-long.bin": true})
			require.Equal(t, scanCounts{unchanged: 4, unreadable: 1}, group.scanTar(t, nil))
			for name, position := range group.positions(t, damagedMedia(t, group)) {
				want := entity.PositionHealth_POSITION_HEALTH_HEALTHY
				if name == "a-long.bin" {
					want = entity.PositionHealth_POSITION_HEALTH_UNREADABLE
				}
				require.Equal(t, want, position.HealthStatus, name)
			}
		})
	}
}

func damagedMedia(t *testing.T, g *transferGroup) *library.Media {
	t.Helper()
	media, err := g.exe.Lib().GetMediaByIdentity(t.Context(), entity.MediaKind_MEDIA_KIND_TAPE, "ABC001")
	require.NoError(t, err)
	return media
}

// jobSettled also accepts a Job that waits for Media again after a file failed or the Tape filled.
func jobSettled(job *entity.Job, running bool) bool {
	return !running && (jobReady(job, running) || jobCompleted(job, running))
}

func (g *transferGroup) writeTar(t *testing.T, id int64, target *entity.ArchiveMediaTarget) {
	t.Helper()
	_, err := g.archives.WriteMedia(t.Context(), &entity.WriteArchiveMediaRequest{Id: id, Target: target})
	require.NoError(t, err)
	g.waitJob(t, id, jobSettled)
}

// itemStatuses returns each Archive item's status by its base name.
func (g *transferGroup) itemStatuses(t *testing.T, id int64) map[string]entity.CopyStatus {
	t.Helper()
	page, err := g.archives.ListFiles(t.Context(), &entity.ListArchiveJobFilesRequest{Id: id, Limit: 100})
	require.NoError(t, err)
	statuses := make(map[string]entity.CopyStatus, len(page.Items))
	for _, item := range page.Items {
		statuses[path.Base(item.File.TargetPath)] = item.Status
	}
	return statuses
}

// positions returns the Media's recorded copies by their base names, each only once.
func (g *transferGroup) positions(t *testing.T, media *library.Media) map[string]*library.Position {
	t.Helper()
	rows, err := g.exe.Lib().ListMediaFilePositions(t.Context(), media.ID, "", 100)
	require.NoError(t, err)
	positions := make(map[string]*library.Position, len(rows))
	for _, row := range rows {
		require.NotContains(t, positions, path.Base(row.Path))
		positions[path.Base(row.Path)] = row
	}
	return positions
}

// restoreTar restores every archived file and requires verified of them to equal their originals and the
// failed ones to have no output.
func (g *transferGroup) restoreTar(t *testing.T, verified int, failed map[string]bool) {
	t.Helper()
	ctx := t.Context()
	var selections []*entity.FileSelection
	for name := range g.source.hashes {
		file, err := g.exe.Lib().GetByPath(ctx, library.Root.ID, "Unforged/Transfer/"+name)
		require.NoError(t, err)
		require.NotNil(t, file, name)
		selections = append(selections, &entity.FileSelection{Scope: entity.FileScope_FILE_SCOPE_ALL,
			Target: &entity.FileSelection_Library{Library: &entity.LibrarySelection{FileId: file.ID}}})
	}
	created, err := g.restores.Create(ctx, &entity.CreateRestoreJobRequest{Spec: &entity.RestoreJobSpec{
		Destination: &entity.RestoreDestination{LocationId: g.destination}, Selections: selections}})
	require.NoError(t, err)
	id := created.Job.Id
	g.waitJob(t, id, jobReady)
	_, err = g.restores.RestoreMedia(ctx, &entity.RestoreMediaRequest{Id: id, Target: &entity.ReadMediaTarget{Kind: g.kind(), Device: g.device}})
	require.NoError(t, err)
	g.waitJob(t, id, jobSettled)
	progress, err := g.restores.GetProgress(ctx, &entity.GetRestoreJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.EqualValues(t, verified, progress.Summary.GetVerifiedFiles())
	require.EqualValues(t, len(failed), progress.Summary.GetPendingFiles())

	// A later Restore numbers its outputs beside the earlier ones' Files, so content names them.
	outputs := map[[32]byte]bool{}
	require.NoError(t, filepath.WalkDir(g.restoreRoot, func(filename string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		hash, err := hashFile(filename)
		outputs[hash] = true
		return err
	}))
	require.Len(t, outputs, verified)
	for name, hash := range g.source.hashes {
		require.Equal(t, !failed[path.Base(name)], outputs[hash], name)
	}
	require.NoError(t, os.RemoveAll(g.restoreRoot))
	require.NoError(t, os.Mkdir(g.restoreRoot, 0o755))
}

type scanCounts struct{ added, unchanged, unreadable int64 }

// scanTar runs a Media Scan, with the profile of a Tape without a record, and returns what it found.
func (g *transferGroup) scanTar(t *testing.T, profile *entity.MediaProfile) scanCounts {
	t.Helper()
	created, err := g.scans.Create(t.Context(), &entity.CreateScanJobRequest{Spec: &entity.ScanJobSpec{
		Target: &entity.ReadMediaTarget{Kind: g.kind(), Device: g.device, Profile: profile}}})
	require.NoError(t, err)
	g.waitJob(t, created.Job.Id, jobCompleted)
	progress, err := g.scans.GetProgress(t.Context(), &entity.GetScanJobProgressRequest{Id: created.Job.Id})
	require.NoError(t, err)
	require.False(t, progress.Incomplete)
	require.Zero(t, progress.ChangedCount+progress.RemovedCount+progress.MovedCount+progress.DamagedCount+progress.MissingCount+progress.UnreadCount)
	return scanCounts{added: progress.AddedCount, unchanged: progress.UnchangedCount, unreadable: progress.UnreadableCount}
}
