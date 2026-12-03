package scan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/acp"
	"github.com/samuelncui/acp/signature"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/media"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

// encodedItem copies one source through a compressed target's encoder, as an Archive copy does.
type encodedItem struct {
	*acp.SimpleJob
	target media.TargetRef
}

func (i *encodedItem) TargetEncoder() (string, func(io.Writer) (io.WriteCloser, error)) {
	return i.target.Encoder()
}

// writeCompressedCopy runs a real ACP copy of plain to target through the codec, leaving the
// signature entry that marks it, and returns its stored size.
func writeCompressedCopy(t *testing.T, target string, plain []byte, algorithm compression.Algorithm) int64 {
	t.Helper()
	return writeCompressedCopyWith(t, target, plain, algorithm, acp.HashRead)
}

// writeCompressedCopyWith writes the copy under the given hash policy; ACP's marker holds both hashes under either.
func writeCompressedCopyWith(t *testing.T, target string, plain []byte, algorithm compression.Algorithm, policy acp.HashPolicy) int64 {
	t.Helper()
	source := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.WriteFile(source, plain, 0o644))
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	ref := media.TargetRef{Path: target, Encoding: &media.Encoding{Stream: compression.StreamOptions{Algorithm: algorithm, Workers: 2}}}
	var failure error
	stream, err := acp.NewStream(t.Context(), func(results []acp.Result) error {
		for _, result := range results {
			failure = errors.Join(failure, result.Err)
			for _, written := range result.Targets {
				failure = errors.Join(failure, written.Err)
			}
		}
		return nil
	}, acp.WithHashPolicy(policy))
	require.NoError(t, err)
	require.NoError(t, stream.Submit(&encodedItem{SimpleJob: &acp.SimpleJob{Path: source, Dsts: []string{target}}, target: ref}))
	require.NoError(t, stream.Close())
	require.NoError(t, stream.Wait())
	require.NoError(t, failure)
	info, err := os.Stat(target)
	require.NoError(t, err)
	return info.Size()
}

func compressedPlain(name string) []byte {
	return bytes.Repeat([]byte("compressed copy "+name+" "), 2048)
}

func TestMediaScanDecodesCompressedVolumeCopies(t *testing.T) {
	// A Volume holding a compressed copy records its plaintext size, hash and stored size once the
	// result is applied; an original that merely carries the suffix is stored as is.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	plain := compressedPlain("notes")
	stored := writeCompressedCopy(t, filepath.Join(volume.Root, "docs", "notes.txt.yatm.zst"), plain, compression.Zstd)
	named := []byte("an original named like a copy")
	writeScanFile(t, volume.Root, "named.yatm.lz4", named, 0o644, time.Unix(10, 0))
	// A copy numbered after a name collision is a compressed copy by its entry, not by its name.
	numberedPlain := compressedPlain("numbered")
	numberedStored := writeCompressedCopy(t, filepath.Join(volume.Root, "docs", "notes.txt.yatm.1.zst"), numberedPlain, compression.Zstd)

	scanAndApply(t, exe, volume, true, &entity.ApplyScanJobRequest{})
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 3)
	byPath := make(map[string]*library.Position, len(positions))
	for _, position := range positions {
		byPath[position.Path] = position
	}
	compressed := byPath["docs/notes.txt.yatm.zst"]
	require.NotNil(t, compressed)
	hash := sha256.Sum256(plain)
	require.Equal(t, int64(len(plain)), compressed.Size)
	require.Equal(t, proto.Int64(stored), compressed.StoredSize)
	require.Equal(t, hash[:], signatureHash(compressed.Signature), "the read decoded the copy")
	require.Equal(t, storedSignatureOf(t, filepath.Join(volume.Root, "docs", "notes.txt.yatm.zst")), compressed.StorageMetadata.GetStoredSignature(), "the decoder hashed the stored bytes")
	numbered := byPath["docs/notes.txt.yatm.1.zst"]
	require.NotNil(t, numbered)
	require.Equal(t, int64(len(numberedPlain)), numbered.Size)
	require.Equal(t, proto.Int64(numberedStored), numbered.StoredSize)
	require.Equal(t, "zstd", numbered.StorageMetadata.GetCompression())
	original := byPath["named.yatm.lz4"]
	require.NotNil(t, original)
	hash = sha256.Sum256(named)
	require.Equal(t, int64(len(named)), original.Size)
	require.Nil(t, original.StoredSize)
	require.Equal(t, hash[:], signatureHash(original.Signature))
	require.Empty(t, original.StorageMetadata.GetStoredSignature())
}

// storedSignatureOf is the signature of a file's bytes on Media, as a write records it.
func storedSignatureOf(t *testing.T, filename string) []byte {
	t.Helper()
	content, err := os.ReadFile(filename)
	require.NoError(t, err)
	hash := sha256.Sum256(content)
	stored, err := entity.NewFileSignature(hash[:], int64(len(content)))
	require.NoError(t, err)
	return stored
}

func TestMediaScanComparesCompressedVolumeCopiesByPlaintext(t *testing.T) {
	// A Scan decodes a copy whose Position records a stored size and compares the plaintext hash, so
	// other content of the same size is likely damage; a copy that cannot be decoded is unreadable.
	ctx := context.Background()
	exe, volume, media := setupVerifyExecutor(t)
	commit := func(name string, plain []byte, expected []byte) *library.Position {
		filename := filepath.Join(volume.Root, name)
		stored := writeCompressedCopy(t, filename, plain, algorithmNamed(name))
		info, err := os.Stat(filename)
		require.NoError(t, err)
		hash := sha256.Sum256(expected)
		commitScanPositions(t, exe, media, &library.MediaFile{Path: name, Size: int64(len(expected)), StoredSize: proto.Int64(stored),
			StorageMetadata: &entity.StorageMetadata{Compression: string(algorithmNamed(name))},
			Hash:            hash[:], Mode: info.Mode(), ModTime: info.ModTime(), WriteTime: info.ModTime()})
		positions, _, err := exe.Lib().ListPositionsPage(ctx, media.ID, "", "", 1000)
		require.NoError(t, err)
		for _, position := range positions {
			if position.Path == name {
				return position
			}
		}
		t.Fatalf("committed Position %q is missing", name)
		return nil
	}
	good := commit("good.txt.yatm.zst", compressedPlain("good"), compressedPlain("good"))
	lz := commit("lz.txt.yatm.lz4", compressedPlain("lz"), compressedPlain("lz"))
	damaged := commit("damaged.txt.yatm.zst", compressedPlain("damage-1"), compressedPlain("damage-2"))
	corrupt := commit("corrupt.txt.yatm.zst", compressedPlain("corrupt"), compressedPlain("corrupt"))
	filename := filepath.Join(volume.Root, corrupt.Path)
	content, err := os.ReadFile(filename)
	require.NoError(t, err)
	content[len(content)/2] ^= 0xff
	require.NoError(t, os.WriteFile(filename, content, 0o644))

	id, run := createVerifyJob(t, exe, volume)
	run()
	waitVerifyIdle(t, exe, id, entity.JobStatus_JOB_STATUS_READY)
	progress, err := (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.Equal(t, int64(2), progress.MatchedCount)
	require.Equal(t, int64(1), progress.DamagedCount)
	require.Equal(t, int64(1), progress.UnreadableCount)
	applied := applyScanJob(t, exe, id, &entity.ApplyScanJobRequest{LikelyDamaged: entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)
	for _, position := range []*library.Position{good, lz} {
		require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, readVerifyPosition(t, exe, position).HealthStatus, position.Path)
	}
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, readVerifyPosition(t, exe, damaged).HealthStatus)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_UNREADABLE, readVerifyPosition(t, exe, corrupt).HealthStatus)
}

// damageMarker replaces a copy's ACP signature entry with bytes that are not an entry, so that no
// inventory can read its marker.
func damageMarker(t *testing.T, filename string) {
	t.Helper()
	name := "acp.signature"
	if runtime.GOOS != "darwin" {
		name = "user." + name
	}
	if err := unix.Setxattr(filename, name, []byte("not a signature entry"), 0); err != nil {
		t.Skipf("fixture filesystem does not support signature entries: %v", err)
	}
	_, _, err := signature.Read(filename)
	require.Error(t, err, "the marker is damaged")
}

func TestMediaScanAnswerFromACacheEntryIsNoCheck(t *testing.T) {
	// Under FILL_MISSING a compressed Volume copy whose marker carries its plaintext hash is answered
	// from that entry without reading the file. That is no check: the result does not claim one, and
	// applying it leaves the copy's recorded health and check time alone.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	plain := compressedPlain("cached")
	name := "cached.txt.yatm.zst"
	filename := filepath.Join(volume.Root, name)
	stored := writeCompressedCopyWith(t, filename, plain, compression.Zstd, acp.HashReadRefresh)
	info, err := os.Stat(filename)
	require.NoError(t, err)
	hash := sha256.Sum256(plain)
	commitScanPositions(t, exe, media, &library.MediaFile{Path: name, Size: int64(len(plain)), StoredSize: proto.Int64(stored),
		Mode: info.Mode(), ModTime: info.ModTime(), WriteTime: info.ModTime(), Hash: hash[:],
		StorageMetadata: &entity.StorageMetadata{Compression: "zstd", StoredSignature: storedSignatureOf(t, filename)}})
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 1)
	require.NoError(t, exe.Lib().PublishPositionHealth(ctx, &library.PositionHealthObservation{PositionID: positions[0].ID,
		Health: entity.PositionHealth_POSITION_HEALTH_DAMAGED, CheckedAtNS: 1}))

	job := scanAndApply(t, exe, volume, false, &entity.ApplyScanJobRequest{})
	reply, err := (&service{exe: exe}).ListEntries(ctx, &entity.ListScanJobEntriesRequest{Id: job.ID, Limit: 10})
	require.NoError(t, err)
	entries := reply.Entries
	require.Len(t, entries, 1)
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_UNCHANGED, entries[0].Change)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED, entries[0].Finding, "a cache entry is not a check")
	require.Zero(t, entries[0].CheckedAtNs)
	after, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, after[0].HealthStatus)
	require.EqualValues(t, 1, after[0].HealthDetail.GetCheckedAtNs())
	require.Equal(t, storedSignatureOf(t, filename), after[0].StorageMetadata.GetStoredSignature(), "a read that hashed nothing keeps the recorded stored signature")
}

func TestMediaScanComparesACopyReadAsIsWithItsStoredSignature(t *testing.T) {
	// A compressed copy whose marker is unreadable is read as stored bytes. Bytes equal to the recorded
	// stored signature are the record's own content, so the copy is unchanged and keeps its record;
	// other bytes behind the same size and mtime are likely damage, and a copy recorded without a
	// stored signature has nothing to equal and counts as changed.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	var recorded []*library.MediaFile
	write := func(name string, withStored bool) string {
		filename := filepath.Join(volume.Root, name)
		plain := compressedPlain(name)
		stored := writeCompressedCopy(t, filename, plain, compression.Zstd)
		info, err := os.Stat(filename)
		require.NoError(t, err)
		hash := sha256.Sum256(plain)
		metadata := &entity.StorageMetadata{Compression: "zstd"}
		if withStored {
			metadata.StoredSignature = storedSignatureOf(t, filename)
		}
		recorded = append(recorded, &library.MediaFile{Path: name, Size: int64(len(plain)), StoredSize: proto.Int64(stored),
			Mode: info.Mode(), ModTime: info.ModTime(), WriteTime: info.ModTime(), Hash: hash[:], StorageMetadata: metadata})
		return filename
	}
	damaged := write("damaged.txt.yatm.zst", true)
	intact := write("intact.txt.yatm.zst", true)
	unsigned := write("unsigned.txt.yatm.zst", false)
	commitScanPositions(t, exe, media, recorded...)
	before, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, before, 3)

	// The damaged copy keeps its size and mtime.
	info, err := os.Stat(damaged)
	require.NoError(t, err)
	content, err := os.ReadFile(damaged)
	require.NoError(t, err)
	content[len(content)/2] ^= 0xff
	require.NoError(t, os.WriteFile(damaged, content, 0o644))
	require.NoError(t, os.Chtimes(damaged, info.ModTime(), info.ModTime()))
	for _, filename := range []string{intact, damaged, unsigned} {
		damageMarker(t, filename)
	}

	job := scanAndApply(t, exe, volume, true, &entity.ApplyScanJobRequest{
		Changed: entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED, LikelyDamaged: entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED})
	type verdict struct {
		change  entity.ScanChange
		finding entity.ScanFinding
	}
	got := make(map[string]verdict)
	reply, err := (&service{exe: exe}).ListEntries(ctx, &entity.ListScanJobEntriesRequest{Id: job.ID, Limit: 10})
	require.NoError(t, err)
	for _, entry := range reply.Entries {
		got[entry.Path] = verdict{entry.Change, entry.Finding}
	}
	require.Equal(t, map[string]verdict{
		"intact.txt.yatm.zst":   {entity.ScanChange_SCAN_CHANGE_UNCHANGED, entity.ScanFinding_SCAN_FINDING_MATCH},
		"damaged.txt.yatm.zst":  {entity.ScanChange_SCAN_CHANGE_CHANGED, entity.ScanFinding_SCAN_FINDING_MISMATCH},
		"unsigned.txt.yatm.zst": {entity.ScanChange_SCAN_CHANGE_CHANGED, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED},
	}, got)

	// Applying keeps every record's content and compression; only the damaged ones lose their health.
	after, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, after, 3)
	for i, position := range after {
		require.Equal(t, before[i].Signature, position.Signature, position.Path)
		require.Equal(t, before[i].Size, position.Size, position.Path)
		require.Equal(t, before[i].StoredSize, position.StoredSize, position.Path)
		require.True(t, proto.Equal(before[i].StorageMetadata, position.StorageMetadata), position.Path)
		health := entity.PositionHealth_POSITION_HEALTH_DAMAGED
		if position.Path == "intact.txt.yatm.zst" {
			health = entity.PositionHealth_POSITION_HEALTH_HEALTHY
		}
		require.Equal(t, health, position.HealthStatus, position.Path)
	}
}

func TestMediaScanNeverRewritesARecordedCopyWhoseMarkerIsDamaged(t *testing.T) {
	// A Volume copy whose marker cannot be read is observed as stored bytes, since the Scan reads the
	// medium before it looks at the Library. Such a copy, intact or replaced, is a changed one, and
	// marking it damaged keeps the record's content: the Library never takes the stored bytes as plain content.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	record := func(name string, plain []byte) (string, *library.MediaFile) {
		filename := filepath.Join(volume.Root, name)
		stored := writeCompressedCopy(t, filename, plain, compression.Zstd)
		info, err := os.Stat(filename)
		require.NoError(t, err)
		hash := sha256.Sum256(plain)
		return filename, &library.MediaFile{Path: name, Size: int64(len(plain)), StoredSize: proto.Int64(stored),
			Mode: info.Mode(), ModTime: info.ModTime(), WriteTime: info.ModTime(), Hash: hash[:],
			StorageMetadata: &entity.StorageMetadata{Compression: "zstd"}}
	}
	keptName, kept := record("kept.txt.yatm.zst", compressedPlain("kept"))
	replacedName, replaced := record("replaced.txt.yatm.zst", compressedPlain("replaced"))
	commitScanPositions(t, exe, media, kept, replaced)
	before, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, before, 2)
	damageMarker(t, keptName)
	require.NoError(t, os.WriteFile(replacedName, []byte("plain bytes where the copy was"), 0o644))
	damageMarker(t, replacedName)

	for _, force := range []bool{false, true} {
		job := scanAndApply(t, exe, volume, force, &entity.ApplyScanJobRequest{Changed: entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED})
		changes := make(map[string]entity.ScanChange)
		for _, entry := range listScanEntries(t, exe, job.ID) {
			changes[entry.Path] = entry.Change
		}
		require.Equal(t, map[string]entity.ScanChange{kept.Path: entity.ScanChange_SCAN_CHANGE_CHANGED, replaced.Path: entity.ScanChange_SCAN_CHANGE_CHANGED},
			changes, "force=%t", force)

		after, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
		require.NoError(t, err)
		require.Len(t, after, 2)
		for i, position := range after {
			require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, position.HealthStatus, position.Path)
			require.Equal(t, before[i].Signature, position.Signature, "force=%t: %s keeps its content", force, position.Path)
			require.Equal(t, before[i].Size, position.Size, position.Path)
		}
	}
}

// recordCompressedCopy writes a compressed copy of plain under the Volume and commits its Position with
// the signature of its stored bytes, as an Archive records it.
func recordCompressedCopy(t *testing.T, exe *executor.Executor, volume *diskVolume, record *library.Media, name string, plain []byte) string {
	t.Helper()
	filename := filepath.Join(volume.Root, name)
	stored := writeCompressedCopy(t, filename, plain, compression.Zstd)
	info, err := os.Stat(filename)
	require.NoError(t, err)
	hash := sha256.Sum256(plain)
	commitScanPositions(t, exe, record, &library.MediaFile{Path: name, Size: int64(len(plain)), StoredSize: proto.Int64(stored),
		Mode: info.Mode(), ModTime: info.ModTime(), WriteTime: info.ModTime(), Hash: hash[:],
		StorageMetadata: &entity.StorageMetadata{Compression: "zstd", StoredSignature: storedSignatureOf(t, filename)}})
	return filename
}

// scanVolume runs a Media Scan of the Volume under a policy to READY and returns it with its entries by path.
func scanVolume(t *testing.T, exe *executor.Executor, volume *diskVolume, policy entity.ScanSignaturePolicy) (*executor.Job, map[string]*entity.ScanEntry) {
	t.Helper()
	reply, err := (&service{exe: exe}).Create(context.Background(), &entity.CreateScanJobRequest{Spec: volumeScanSpec(volume.Identity, policy)})
	require.NoError(t, err)
	job := waitScanStatus(t, exe, reply.Job.Id, entity.JobStatus_JOB_STATUS_READY)
	entries := make(map[string]*entity.ScanEntry)
	page, err := (&service{exe: exe}).ListEntries(context.Background(), &entity.ListScanJobEntriesRequest{Id: job.ID, Limit: 100})
	require.NoError(t, err)
	for _, entry := range page.Entries {
		entries[entry.Path] = entry
	}
	return job, entries
}

func TestMediaScanReadAsIsAnsweredFromACacheEntryIsUnchangedNotChecked(t *testing.T) {
	// A copy whose marker is gone but whose bytes carry a plain cache entry is read as is, and ACP
	// answers from that entry: the hash is the recorded stored signature, so the copy is unchanged
	// without a check and applying keeps its record.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	name := "cached.txt.yatm.zst"
	filename := recordCompressedCopy(t, exe, volume, media, name, compressedPlain("cached"))
	before, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	info, err := os.Stat(filename)
	require.NoError(t, err)
	content, err := os.ReadFile(filename)
	require.NoError(t, err)
	hash := sha256.Sum256(content)
	if err := signature.WritePath(filename, signature.Entry{Size: info.Size(), MtimeNS: info.ModTime().UnixNano(), SHA256: hash[:]}); err != nil {
		t.Skipf("fixture filesystem does not support signature entries: %v", err)
	}

	job, entries := scanVolume(t, exe, volume, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING)
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_UNCHANGED, entries[name].Change)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED, entries[name].Finding)
	applied := applyScanJob(t, exe, job.ID, &entity.ApplyScanJobRequest{})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)
	after, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, after, 1)
	require.Equal(t, before[0].Signature, after[0].Signature)
	require.Equal(t, before[0].StoredSize, after[0].StoredSize)
	require.True(t, proto.Equal(before[0].StorageMetadata, after[0].StorageMetadata))
}

func TestMediaScanComparesAStoredSignatureWithAnotherSizeOrMtime(t *testing.T) {
	// A copy read as is whose bytes differ from the recorded stored signature is changed, and with
	// another size or another mtime it is not likely damage but a plain change.
	exe, volume, media := setupScanExecutor(t)
	resized := recordCompressedCopy(t, exe, volume, media, "resized.txt.yatm.zst", compressedPlain("resized"))
	retimed := recordCompressedCopy(t, exe, volume, media, "retimed.txt.yatm.zst", compressedPlain("retimed"))
	file, err := os.OpenFile(resized, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteString("extra")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	info, err := os.Stat(retimed)
	require.NoError(t, err)
	content, err := os.ReadFile(retimed)
	require.NoError(t, err)
	content[len(content)/2] ^= 0xff
	require.NoError(t, os.WriteFile(retimed, content, 0o644))
	require.NoError(t, os.Chtimes(retimed, info.ModTime().Add(time.Second), info.ModTime().Add(time.Second)))
	damageMarker(t, resized)
	damageMarker(t, retimed)

	_, entries := scanVolume(t, exe, volume, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ)
	for _, name := range []string{"resized.txt.yatm.zst", "retimed.txt.yatm.zst"} {
		require.Equal(t, entity.ScanChange_SCAN_CHANGE_CHANGED, entries[name].Change, name)
		require.Equal(t, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED, entries[name].Finding, name)
	}
}

func TestMediaScanKnownOnlyKeepsACompressedCopyItDidNotRead(t *testing.T) {
	// Under KNOWN_ONLY a copy without a marker is not read, so only its size and mtime are compared
	// with the recorded stored size and mtime: equal is unchanged but unverifiable and keeps the record,
	// any other size is a change that could not be verified.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	intact := recordCompressedCopy(t, exe, volume, media, "intact.txt.yatm.zst", compressedPlain("intact"))
	grown := recordCompressedCopy(t, exe, volume, media, "grown.txt.yatm.zst", compressedPlain("grown"))
	info, err := os.Stat(grown)
	require.NoError(t, err)
	file, err := os.OpenFile(grown, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteString("extra")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.NoError(t, os.Chtimes(grown, info.ModTime(), info.ModTime()))
	damageMarker(t, intact)
	damageMarker(t, grown)
	before, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)

	job, entries := scanVolume(t, exe, volume, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY)
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_UNCHANGED, entries["intact.txt.yatm.zst"].Change)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNVERIFIABLE, entries["intact.txt.yatm.zst"].Finding)
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_CHANGED, entries["grown.txt.yatm.zst"].Change)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNVERIFIABLE, entries["grown.txt.yatm.zst"].Finding)
	applied := applyScanJob(t, exe, job.ID, &entity.ApplyScanJobRequest{Changed: entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)
	after, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, after, 2)
	for i, position := range after {
		require.Equal(t, before[i].Signature, position.Signature, position.Path)
		require.Equal(t, before[i].Size, position.Size, position.Path)
		require.Equal(t, before[i].StoredSize, position.StoredSize, position.Path)
		require.True(t, proto.Equal(before[i].StorageMetadata, position.StorageMetadata), position.Path)
	}
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, after[0].HealthStatus, "the grown copy")
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, after[1].HealthStatus, "the intact copy keeps its health")
}

func TestMediaScanMovedCompressedCopyKeepsItsRecordedStoredSignature(t *testing.T) {
	// A renamed compressed copy is paired by its content signature when its marker answers the Scan, and
	// by its stored signature when the marker is gone; either way applying the move keeps the copy's
	// content, algorithm and stored signature. A marker without a hash of the stored bytes leaves the
	// observation without one, so the record's own is kept.
	for name, mark := range map[string]func(t *testing.T, filename string, plain []byte){
		"marker answers": func(t *testing.T, filename string, plain []byte) {
			info, err := os.Stat(filename)
			require.NoError(t, err)
			hash := sha256.Sum256(plain)
			if err := signature.WritePath(filename, signature.Entry{Size: info.Size(), MtimeNS: info.ModTime().UnixNano(),
				Decoded: &signature.Decoded{Encoding: "zstd", Size: int64(len(plain)), SHA256: hash[:]}}); err != nil {
				t.Skipf("fixture filesystem does not support signature entries: %v", err)
			}
		},
		"marker gone": func(t *testing.T, filename string, _ []byte) { damageMarker(t, filename) },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			exe, volume, media := setupScanExecutor(t)
			plain := compressedPlain("moved")
			filename := recordCompressedCopy(t, exe, volume, media, "old.txt.yatm.zst", plain)
			before, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
			require.NoError(t, err)
			mark(t, filename, plain)
			require.NoError(t, os.MkdirAll(filepath.Join(volume.Root, "dir"), 0o755))
			require.NoError(t, os.Rename(filename, filepath.Join(volume.Root, "dir", "new.txt.yatm.zst")))

			job, entries := scanVolume(t, exe, volume, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING)
			require.Len(t, entries, 1)
			require.Equal(t, entity.ScanChange_SCAN_CHANGE_MOVED, entries["dir/new.txt.yatm.zst"].Change)
			applied := applyScanJob(t, exe, job.ID, &entity.ApplyScanJobRequest{})
			require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)
			after, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
			require.NoError(t, err)
			require.Len(t, after, 1)
			require.Equal(t, "dir/new.txt.yatm.zst", after[0].Path)
			require.Equal(t, before[0].Signature, after[0].Signature)
			require.Equal(t, before[0].Size, after[0].Size)
			require.Equal(t, before[0].StoredSize, after[0].StoredSize)
			require.True(t, proto.Equal(before[0].StorageMetadata, after[0].StorageMetadata))
		})
	}
}

func TestMediaScanRecordsTheStoredSignatureOfACopyACacheEntryAnswered(t *testing.T) {
	// Without Library records, a compressed copy a cache entry answers is added with the signature of
	// its stored bytes, which the marker holds, though nothing decoded it.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	filename := filepath.Join(volume.Root, "added.txt.yatm.zst")
	plain := compressedPlain("added")
	stored := writeCompressedCopy(t, filename, plain, compression.Zstd)

	scanAndApply(t, exe, volume, false, &entity.ApplyScanJobRequest{})
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 1)
	hash := sha256.Sum256(plain)
	require.Equal(t, hash[:], signatureHash(positions[0].Signature))
	require.Equal(t, proto.Int64(stored), positions[0].StoredSize)
	require.Equal(t, storedSignatureOf(t, filename), positions[0].StorageMetadata.GetStoredSignature())
}

func TestMediaScanKnownOnlyRecordsNoStoredSignatureForAnAddedCompressedCopy(t *testing.T) {
	// KNOWN_ONLY persists what it did before the stored signature was taken from the marker: a copy
	// added under it has none, though its marker is fresh.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	filename := filepath.Join(volume.Root, "added.txt.yatm.zst")
	writeCompressedCopy(t, filename, compressedPlain("added"), compression.Zstd)

	job, _ := scanVolume(t, exe, volume, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY)
	applied := applyScanJob(t, exe, job.ID, &entity.ApplyScanJobRequest{})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 1)
	require.Empty(t, positions[0].StorageMetadata.GetStoredSignature())
}

// algorithmNamed returns the algorithm a test fixture's name ends with; fixtures are named by it,
// while the product decides from a copy's signature entry alone.
func algorithmNamed(name string) compression.Algorithm {
	if strings.HasSuffix(name, compression.Suffix(compression.LZ4)) {
		return compression.LZ4
	}
	return compression.Zstd
}
