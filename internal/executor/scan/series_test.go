package scan

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

const (
	healthy    = entity.PositionHealth_POSITION_HEALTH_HEALTHY
	damaged    = entity.PositionHealth_POSITION_HEALTH_DAMAGED
	missing    = entity.PositionHealth_POSITION_HEALTH_MISSING
	unreadable = entity.PositionHealth_POSITION_HEALTH_UNREADABLE
)

func memberFiles(seed uint64) []memberFile {
	return []memberFile{
		{"trip/a.jpg", memberContent(seed, 200_000), memberMtime}, {"trip/b.jpg", memberContent(seed+1, 90_000), memberMtime},
		{"trip/c.jpg", memberContent(seed+2, 150_000), memberMtime}, {"trip/empty", nil, memberMtime},
	}
}

func fileNames(files []memberFile) (names []string) {
	for _, file := range files {
		names = append(names, file.name)
	}
	return names
}

func TestMediaScanOfAHealthySeriesMember(t *testing.T) {
	// The Media header, both parity shards and every file check out on every kind, and nothing but the files
	// is a copy.
	forMemberKinds(t, func(t *testing.T, f *memberFixture) {
		files := memberFiles(1)
		member := f.writeMember(t, memberSpec{parity: 2, files: files})
		scan := f.complete(t)
		require.True(t, proto.Equal(&entity.ScanSeriesResult{MediaHeader: entity.ScanFinding_SCAN_FINDING_MATCH, HealthyParityShardCount: 2}, scan.progress.Series), scan.progress.Series)
		require.EqualValues(t, len(files), scan.progress.MatchedCount)
		require.EqualValues(t, len(files), scan.progress.UnchangedCount)
		require.Zero(t, scan.progress.AddedCount)
		require.False(t, scan.progress.Incomplete)
		health, details := f.shardHealth(t, member)
		require.Equal(t, []entity.PositionHealth{healthy, healthy}, health)
		for i, detail := range details {
			require.Equal(t, scan.id, detail.JobId)
			require.Greater(t, detail.CheckedAtNs, member.parity[i].HealthDetail.GetCheckedAtNs())
		}
		positions, checks := recordedHealth(t, f.exe, member.media.ID)
		require.ElementsMatch(t, fileNames(files), slices.Collect(maps.Keys(positions)))
		for name, status := range positions {
			require.Equal(t, healthy, status, name)
			require.Equal(t, scan.id, checks[name].JobId, name)
		}
	})
}

func TestMediaScanOfAClosingMedia(t *testing.T) {
	// A closing Media holds only parity shards; a Scan has them and the Media header to check.
	forMemberKinds(t, func(t *testing.T, f *memberFixture) {
		member := f.writeMember(t, memberSpec{parity: 3, closing: true})
		scan := f.complete(t)
		require.True(t, proto.Equal(&entity.ScanSeriesResult{MediaHeader: entity.ScanFinding_SCAN_FINDING_MATCH, HealthyParityShardCount: 3}, scan.progress.Series), scan.progress.Series)
		require.False(t, scan.progress.Incomplete)
		health, _ := f.shardHealth(t, member)
		require.Equal(t, []entity.PositionHealth{healthy, healthy, healthy}, health)
	})
}

func TestMediaScanRecordsParityShardDamage(t *testing.T) {
	forMemberKinds(t, func(t *testing.T, f *memberFixture) {
		// The Library records another SHA-256 of the fifth parity shard than the one written.
		files := memberFiles(1)
		member := f.writeMember(t, memberSpec{parity: 7, files: files, record: func(shards []*library.ParityShard) {
			shards[4].SHA256 = slices.Clone(shards[4].SHA256)
			shards[4].SHA256[0] ^= 1
		}})

		// The second to fourth have a damaged shard header, payload and file list. The sixth is gone, which a
		// Tape file cannot be, and the last cannot be read.
		f.flip(t, member.places[1], 200)
		f.flip(t, member.places[2], 150_000)
		f.flip(t, member.places[3], -130_000)
		want := []entity.PositionHealth{healthy, damaged, damaged, damaged, damaged, healthy, unreadable}
		result := &entity.ScanSeriesResult{MediaHeader: entity.ScanFinding_SCAN_FINDING_MATCH, HealthyParityShardCount: 2, DamagedParityShardCount: 4, UnreadableParityShardCount: 1}
		if f.root == "" {
			first, _ := f.tapeFile(member.places[6].GetTapeFile())
			f.drive.faults[first+2] = mediumError
		} else {
			f.remove(t, member.places[5].GetPath())
			f.remove(t, member.places[6].GetPath())
			require.NoError(t, os.Mkdir(filepath.Join(f.root, member.places[6].GetPath()), 0o755))
			want[5], result.HealthyParityShardCount, result.MissingParityShardCount = missing, 1, 1
		}
		before := f.digest(t)
		scan := f.complete(t)

		// Each is recorded with this check, listed with its reason, and left as it is.
		health, details := f.shardHealth(t, member)
		require.Equal(t, want, health)
		listed := scan.progress.Series.UnhealthyParityShards
		for i, detail := range details {
			require.Equal(t, scan.id, detail.JobId, i)
			if want[i] == healthy {
				continue
			}
			require.NotEmpty(t, listed)
			require.EqualValues(t, member.parity[i].GroupNumber, listed[0].Group)
			require.EqualValues(t, member.parity[i].ShardIndex, listed[0].Index)
			require.Equal(t, want[i], parityShardHealth[listed[0].Finding])
			require.NotEmpty(t, listed[0].Detail)
			listed = listed[1:]
		}
		require.Empty(t, listed)
		scan.progress.Series.UnhealthyParityShards = nil
		require.True(t, proto.Equal(result, scan.progress.Series), scan.progress.Series)
		require.Equal(t, before, f.digest(t), "a Scan repairs nothing")
		require.EqualValues(t, len(files), scan.progress.MatchedCount, "the files are checked all the same")
		require.False(t, scan.progress.Incomplete)

		// A later check supersedes the health: the repaired payload is healthy again.
		f.flip(t, member.places[2], 150_000)
		again := f.complete(t)
		want[2] = healthy
		health, details = f.shardHealth(t, member)
		require.Equal(t, want, health)
		require.Equal(t, again.id, details[2].JobId)
	})
}

func TestMediaScanReportsTheMediaHeader(t *testing.T) {
	forMemberKinds(t, func(t *testing.T, f *memberFixture) {
		// A header that states another series number reads well.
		member := f.writeMember(t, memberSpec{parity: 1, files: memberFiles(1), header: func(header *entity.SeriesMediaHeader) { header.SeriesNumber = 9 }})
		place := &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: ".yatm/header.tar.zst"}}
		if f.root == "" {
			place = &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{}}
		}
		check := func(finding entity.ScanFinding, detail string) {
			t.Helper()
			scan := f.complete(t)
			require.Equal(t, finding, scan.progress.Series.MediaHeader)
			require.Contains(t, scan.progress.Series.MediaHeaderDetail, detail)
			require.Contains(t, scan.logLine(t, "Scan checked the Media header"), detail)
			require.EqualValues(t, 1, scan.progress.Series.HealthyParityShardCount, "the parity area is checked all the same")
			require.EqualValues(t, 4, scan.progress.MatchedCount)
			health, _ := f.shardHealth(t, member)
			require.Equal(t, []entity.PositionHealth{healthy}, health)
		}
		check(entity.ScanFinding_SCAN_FINDING_MISMATCH, "the series number is 9, not 2")
		f.flip(t, place, 200)
		check(entity.ScanFinding_SCAN_FINDING_MISMATCH, "read the Media header failed")
		if f.root == "" {
			f.drive.faults[0] = mediumError
			check(entity.ScanFinding_SCAN_FINDING_UNREADABLE, "")
			return
		}
		f.remove(t, place.GetPath())
		check(entity.ScanFinding_SCAN_FINDING_MISSING, "the Media has no Media header")
	})
}

func TestMediaScanFindsALostSeriesMember(t *testing.T) {
	forMemberKinds(t, func(t *testing.T, f *memberFixture) {
		// Losing a member marks it and makes its copies and parity shards missing.
		ctx := context.Background()
		member := f.writeMember(t, memberSpec{parity: 2, files: memberFiles(1)})
		require.NoError(t, f.exe.Lib().MarkMediaLost(ctx, member.media.ID))
		state := func() (lost bool, copies, shards []entity.PositionHealth) {
			media, err := f.exe.Lib().GetMedia(ctx, member.media.ID)
			require.NoError(t, err)
			positions, _ := recordedHealth(t, f.exe, member.media.ID)
			shards, _ = f.shardHealth(t, member)
			return media.Profile.GetSeries().GetLost(), slices.Collect(maps.Values(positions)), shards
		}
		lost, copies, shards := state()
		require.True(t, lost)
		require.Equal(t, slices.Repeat([]entity.PositionHealth{missing}, 4), copies)
		require.Equal(t, slices.Repeat([]entity.PositionHealth{missing}, 2), shards)

		// A Scan that finds its Media header, its files and its parity shards takes all of it back.
		scan := f.complete(t)
		require.Contains(t, scan.logLine(t, "The Media was marked lost and is found"), fmt.Sprintf("media_id=%d", member.media.ID))
		lost, copies, shards = state()
		require.False(t, lost)
		require.Equal(t, slices.Repeat([]entity.PositionHealth{healthy}, 4), copies)
		require.Equal(t, slices.Repeat([]entity.PositionHealth{healthy}, 2), shards)
	})
}

func TestMediaScanKeepsALossMarkedWhileItReads(t *testing.T) {
	forMemberKinds(t, func(t *testing.T, f *memberFixture) {
		// The user deletes the member once the Scan has read its record, and the read finds all of it.
		ctx, marked := context.Background(), false
		member := f.writeMember(t, memberSpec{parity: 2, files: memberFiles(1)})
		const callback = "test:lost-while-read"
		require.NoError(t, f.db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
			if tx.Statement.Table == "parity_shards" && !marked {
				marked = true
				require.NoError(t, f.exe.Lib().MarkMediaLost(ctx, member.media.ID))
			}
		}))
		scan := f.complete(t)
		require.NoError(t, f.db.Callback().Query().Remove(callback))
		require.True(t, marked)
		require.EqualValues(t, 4, scan.progress.MatchedCount)

		// What it found from before the loss makes nothing on the lost member healthy.
		media, err := f.exe.Lib().GetMedia(ctx, member.media.ID)
		require.NoError(t, err)
		require.True(t, media.Profile.GetSeries().GetLost())
		copies, _ := recordedHealth(t, f.exe, member.media.ID)
		require.Equal(t, slices.Repeat([]entity.PositionHealth{missing}, 4), slices.Collect(maps.Values(copies)))
		shards, _ := f.shardHealth(t, member)
		require.Equal(t, []entity.PositionHealth{missing, missing}, shards)
	})
}

func TestMediaScanKeepsAMemberLostWithoutItsMediaHeader(t *testing.T) {
	// The header states another series number, so this is not known to be the recorded member.
	forMemberKinds(t, func(t *testing.T, f *memberFixture) {
		member := f.writeMember(t, memberSpec{parity: 1, files: memberFiles(1), header: func(header *entity.SeriesMediaHeader) { header.SeriesNumber = 9 }})
		require.NoError(t, f.exe.Lib().MarkMediaLost(context.Background(), member.media.ID))
		scan := f.complete(t)
		require.Equal(t, entity.ScanFinding_SCAN_FINDING_MISMATCH, scan.progress.Series.MediaHeader)
		media, err := f.exe.Lib().GetMedia(context.Background(), member.media.ID)
		require.NoError(t, err)
		require.True(t, media.Profile.GetSeries().GetLost())
	})
}

func TestMediaScanStoppedInTheParityAreaKeepsWhatItFinished(t *testing.T) {
	// The read ends inside the second parity shard, also of a member that holds nothing but parity shards.
	for name, spec := range map[string]memberSpec{"data member": {parity: 3, files: memberFiles(1)}, "closing Media": {parity: 3, closing: true}} {
		stopped := func(t *testing.T, fault func(f *memberFixture) (tape.Response, error)) (f *memberFixture, member *writtenMember, before []*entity.PositionHealthDetail, scan memberScan) {
			f = newMemberFixture(t, entity.MediaKind_MEDIA_KIND_TAPE)
			member = f.writeMember(t, spec)
			copies, _ := recordedHealth(t, f.exe, member.media.ID)
			_, before = f.shardHealth(t, member)
			first, _ := f.tapeFile(member.places[1].GetTapeFile())
			f.drive.faults[first+2] = func() (tape.Response, error) { return fault(f) }
			scan = f.scan(t, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_UNSPECIFIED, entity.JobStatus_JOB_STATUS_FAILED)
			require.EqualValues(t, 1, scan.progress.Series.HealthyParityShardCount)
			require.EqualValues(t, 2, scan.progress.Series.UnreadParityShardCount)
			require.Empty(t, scan.progress.Series.UnhealthyParityShards)
			after, _ := recordedHealth(t, f.exe, member.media.ID)
			require.Equal(t, copies, after, "no copy was reached")
			return f, member, before, scan
		}
		t.Run(name+" by the operator", func(t *testing.T) {
			// The Tape is confirmed, so the finished check counts; the others keep theirs.
			f, member, before, scan := stopped(t, func(f *memberFixture) (tape.Response, error) {
				for _, id := range f.exe.RunningJobIDs() {
					if err := f.exe.Cancel(id); err != nil {
						return tape.Response{}, err
					}
				}
				return tape.Response{}, context.Canceled
			})
			require.True(t, scan.progress.Incomplete)
			require.EqualValues(t, len(spec.files), scan.progress.UnreadCount)
			_, details := f.shardHealth(t, member)
			require.Equal(t, scan.id, details[0].JobId)
			require.True(t, proto.Equal(before[1], details[1]) && proto.Equal(before[2], details[2]))
		})
		t.Run(name+" by a lost drive", func(t *testing.T) {
			// An uncertain drive also fails Finalize, which withholds the finished check.
			f, member, before, scan := stopped(t, func(f *memberFixture) (tape.Response, error) {
				f.drive.Poison = &tape.UncertainError{Cause: errors.New("the drive is gone")}
				return tape.Response{}, f.drive.Poison
			})
			require.Contains(t, scan.job.Error, "the drive is gone")
			_, details := f.shardHealth(t, member)
			for i := range before {
				require.True(t, proto.Equal(before[i], details[i]), i)
			}
		})
	}
}

func TestMediaScanOfChangedCopiesInADataObject(t *testing.T) {
	forMemberKinds(t, func(t *testing.T, f *memberFixture) {
		files := memberFiles(1)
		member := f.writeMember(t, memberSpec{parity: 1, files: files})
		f.replaceDataObject(t, member)
		scan := f.complete(t)
		require.EqualValues(t, 2, scan.progress.ChangedCount)
		require.EqualValues(t, 1, scan.progress.DamagedCount, "other content behind an equal size and modification time")
		require.EqualValues(t, 1, scan.progress.UnreadableCount)
		health, details := recordedHealth(t, f.exe, member.media.ID)
		require.Equal(t, map[string]entity.PositionHealth{"trip/a.jpg": damaged, "trip/b.jpg": damaged, "trip/c.jpg": unreadable, "trip/empty": healthy}, health)
		for name, detail := range details {
			require.Nil(t, detail.Observed, name)
		}
		if f.root == "" {
			return
		}

		// Without its data object every copy is missing.
		f.remove(t, member.object.Place.GetPath())
		scan = f.complete(t)
		require.EqualValues(t, len(files), scan.progress.RemovedCount)
		health, _ = recordedHealth(t, f.exe, member.media.ID)
		for _, file := range files {
			require.Equal(t, missing, health[file.name], file.name)
		}
	})
}

// replaceDataObject writes the member's files with other content of the first two, the second with another
// modification time too, on another medium of the same kind, and puts that data object in the place of the
// member's. The frames of the third file are damaged.
func (f *memberFixture) replaceDataObject(t *testing.T, member *writtenMember) {
	t.Helper()
	files := memberFiles(1)
	files[0].data, files[1].data = memberContent(50, len(files[0].data)), memberContent(51, len(files[1].data))
	files[1].mtime = memberMtime.Add(time.Hour)
	other := newMemberFixture(t, f.kind)
	changed := other.writeMember(t, memberSpec{parity: len(member.places), files: files})
	require.True(t, proto.Equal(member.object, changed.object), "both data objects have one layout")
	if f.root == "" {
		first, count := f.tapeFile(member.object.Place.GetTapeFile())
		from, _ := other.tapeFile(changed.object.Place.GetTapeFile())
		for i := range count {
			copy(f.drive.Records[first+i].Data, other.drive.Records[from+i].Data)
		}
	} else {
		content, err := os.ReadFile(filepath.Join(other.root, changed.object.Place.GetPath()))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(f.root, member.object.Place.GetPath()), content, 0o600))
	}
	locator := member.storage["trip/c.jpg"].GetTar()
	f.flip(t, member.object.Place, int(locator.OffsetBytes-member.object.Place.OffsetBytes)+int(member.storedSize["trip/c.jpg"])/2)
}

func TestMediaScanOfAnUnrecordedSeriesMember(t *testing.T) {
	forMemberKinds(t, func(t *testing.T, f *memberFixture) {
		// The record a Scan creates is an ordinary one: only the files, with their places in the data object.
		files := memberFiles(1)
		member := f.writeMember(t, memberSpec{parity: 2, files: files, unrecorded: true})
		check := func(scan memberScan) *library.Media {
			t.Helper()
			require.True(t, proto.Equal(&entity.ScanSeriesResult{Unrecorded: true}, scan.progress.Series), scan.progress.Series)
			require.Contains(t, scan.logLine(t, "The Media carries series data that the Library does not record"), "series=photos")
			stored, err := f.exe.Lib().GetMedia(t.Context(), scan.progress.MediaId)
			require.NoError(t, err)
			require.Nil(t, stored.SeriesID)
			require.Nil(t, stored.Profile.Series)
			shards, err := f.exe.Lib().ListParityShards(t.Context(), library.ParityShardFilter{MediaID: stored.ID})
			require.NoError(t, err)
			require.Empty(t, shards)
			return stored
		}
		scan := f.complete(t)
		require.EqualValues(t, len(files), scan.progress.AddedCount)
		stored := check(scan)
		positions, err := f.exe.Lib().ListMediaFilePositions(t.Context(), stored.ID, "", 100)
		require.NoError(t, err)
		require.Len(t, positions, len(files))
		for i, position := range positions {
			require.Equal(t, files[i].name, position.Path)
			require.Equal(t, member.storedSize[position.Path], *position.StoredSize)
			require.True(t, proto.Equal(member.storage[position.Path], position.StorageMetadata), "%s: %v", position.Path, position.StorageMetadata)
			require.Equal(t, f.root != "", position.StorageMetadata.GetTar().GetObjectPath() != "")
		}

		// It reads the same again, and a difference in a data object is never one to decide on, although the
		// record alone would let a Volume's copies change.
		scan = f.complete(t)
		check(scan)
		require.EqualValues(t, len(files), scan.progress.UnchangedCount)
		f.replaceDataObject(t, member)
		check(f.complete(t))
		health, details := recordedHealth(t, f.exe, stored.ID)
		require.Equal(t, map[string]entity.PositionHealth{"trip/a.jpg": damaged, "trip/b.jpg": damaged, "trip/c.jpg": unreadable, "trip/empty": healthy}, health)
		require.Nil(t, details["trip/b.jpg"].Observed)
		if f.root == "" {
			return
		}
		f.remove(t, member.object.Place.GetPath())
		check(f.complete(t))
		health, _ = recordedHealth(t, f.exe, stored.ID)
		for _, file := range files {
			require.Equal(t, missing, health[file.name], file.name)
		}
	})
}

func TestMediaScanNeverRegistersTheSeriesDirectory(t *testing.T) {
	// A Volume outside a series happens to hold the objects of another Volume's member.
	other := newMemberFixture(t, entity.MediaKind_MEDIA_KIND_VOLUME)
	other.writeMember(t, memberSpec{parity: 1, files: memberFiles(1)})
	exe, volume, media := setupScanExecutor(t)
	require.NoError(t, os.CopyFS(volume.Root, os.DirFS(other.root)))
	require.FileExists(t, filepath.Join(volume.Root, ".yatm", "header.tar.zst"))
	writeScanFile(t, volume.Root, "plain.txt", []byte("plain"), 0o644, memberMtime)
	writeScanFile(t, volume.Root, "sub/.yatm/own.txt", []byte("the user's"), 0o644, memberMtime)
	for range 2 {
		// The second round has no record, so the Scan creates one.
		job := createScanJob(t, exe, volume, true)
		waitScanStatus(t, exe, job.ID, entity.JobStatus_JOB_STATUS_COMPLETED)
		progress, err := (&service{exe: exe}).GetProgress(t.Context(), &entity.GetScanJobProgressRequest{Id: job.ID})
		require.NoError(t, err)
		require.Nil(t, progress.Series)
		health, _ := recordedHealth(t, exe, progress.MediaId)
		require.ElementsMatch(t, []string{"plain.txt", "sub/.yatm/own.txt"}, slices.Collect(maps.Keys(health)))
		_, err = exe.Lib().DeleteMedia(t.Context(), false, progress.MediaId)
		require.NoError(t, err)
	}
	require.NotZero(t, media.ID)
}

func TestMediaScanWithKnownFactsReadsNoMemberContent(t *testing.T) {
	// A member's copies carry no cache entry, so KNOWN_ONLY compares sizes and modification times and leaves
	// the parity shards unchecked, which is what was asked and not an incomplete read.
	f := newMemberFixture(t, entity.MediaKind_MEDIA_KIND_VOLUME)
	member := f.writeMember(t, memberSpec{parity: 2, files: memberFiles(1)})
	_, before := f.shardHealth(t, member)
	f.flip(t, member.places[0], 150_000)
	scan := f.scan(t, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY, entity.JobStatus_JOB_STATUS_COMPLETED)
	require.EqualValues(t, 4, scan.progress.UnverifiableCount)
	require.EqualValues(t, 4, scan.progress.UnchangedCount)
	require.True(t, proto.Equal(&entity.ScanSeriesResult{MediaHeader: entity.ScanFinding_SCAN_FINDING_MATCH, UnreadParityShardCount: 2}, scan.progress.Series), scan.progress.Series)
	require.False(t, scan.progress.Incomplete)
	health, details := f.shardHealth(t, member)
	require.Equal(t, []entity.PositionHealth{healthy, healthy}, health)
	for i := range before {
		require.True(t, proto.Equal(before[i], details[i]))
	}
}

func TestMediaScanKeepsTheContentAStoppedTapeListingRead(t *testing.T) {
	// The listing fails inside the second file: the first, which it read, is checked, and the second unread.
	f := newMemberFixture(t, entity.MediaKind_MEDIA_KIND_TAPE)
	files := memberFiles(1)[:2]
	files[0].data, files[1].data = memberContent(1, 1000), memberContent(2, 20*memberRecord)
	member := f.writeMember(t, memberSpec{parity: 1, files: files})
	first, count := f.tapeFile(member.object.Place.GetTapeFile())
	f.drive.faults[first+count/2] = mediumError
	scan := f.scan(t, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_UNSPECIFIED, entity.JobStatus_JOB_STATUS_FAILED)
	require.True(t, scan.progress.Incomplete)
	require.EqualValues(t, 1, scan.progress.MatchedCount)
	require.EqualValues(t, 1, scan.progress.UnreadCount)
	_, details := recordedHealth(t, f.exe, member.media.ID)
	require.Equal(t, scan.id, details[files[0].name].JobId)
	require.NotEqual(t, scan.id, details[files[1].name].GetJobId())
}

func TestMediaScanReadsAMemberOnce(t *testing.T) {
	// The parity area and the data objects are read once, front to back: the listing reads the content.
	f := newMemberFixture(t, entity.MediaKind_MEDIA_KIND_TAPE)
	member := f.writeMember(t, memberSpec{parity: 2, files: memberFiles(1)})
	clear(f.drive.reads)
	scan := f.complete(t)
	for _, place := range append(member.places, member.object.Place) {
		first, count := f.tapeFile(place.GetTapeFile())
		for index := range count {
			require.Equal(t, 1, f.drive.reads[first+index], "Tape file %d record %d", place.GetTapeFile(), index)
		}
	}
	require.EqualValues(t, len(memberFiles(1)), scan.progress.MatchedCount)

	// The Job log has the bytes and the time of the parity area.
	line := scan.logLine(t, "Scan parity area finished")
	require.Contains(t, line, fmt.Sprintf("bytes=%d", member.parity[0].PayloadBytes+member.parity[1].PayloadBytes))
	require.Regexp(t, `elapsed_ms=\d+`, line)
	require.Contains(t, line, "parity_shards=2")
}

func TestMediaScanListingReportsItsProgress(t *testing.T) {
	// The listing of a member reads its content. What the Library records on the Media is its total, and the
	// bytes it read count before the file they belong to is listed.
	files := memberFiles(1)[:2]
	files[0].data, files[1].data = memberContent(1, 1000), memberContent(2, 7<<18)
	size := int64(1000 + 7<<18)
	for _, test := range []struct {
		name       string
		unrecorded bool
		// recorded changes what the Library records before the Scan.
		recorded func(t *testing.T, f *memberFixture, member *writtenMember)
		check    func(t *testing.T, stage *entity.StageProgress)
	}{
		{name: "recorded", check: func(t *testing.T, stage *entity.StageProgress) {
			require.EqualValues(t, size, *stage.Total)
			require.Greater(t, stage.Completed, int64(1000))
			require.Less(t, stage.Completed, size)
		}},
		{name: "more on the Media than recorded", recorded: func(t *testing.T, f *memberFixture, member *writtenMember) {
			// The large file is known to be missing, so the total is that of the small one.
			positions, err := f.exe.Lib().ListMediaFilePositions(t.Context(), member.media.ID, "", 10)
			require.NoError(t, err)
			for _, position := range positions {
				if position.Path == files[1].name {
					require.NoError(t, f.exe.Lib().PublishPositionHealth(t.Context(), &library.PositionHealthObservation{PositionID: position.ID, Health: missing, CheckedAtNS: 1}))
				}
			}
		}, check: func(t *testing.T, stage *entity.StageProgress) {
			require.EqualValues(t, 1000, *stage.Total)
			require.EqualValues(t, 1000, stage.Completed)
		}},
		{name: "without a record", unrecorded: true, check: func(t *testing.T, stage *entity.StageProgress) {
			require.Nil(t, stage.Total)
			require.Equal(t, entity.EstimateState_ESTIMATE_STATE_NOT_APPLICABLE, stage.EstimateState)
			require.Equal(t, entity.ProgressUnit_PROGRESS_UNIT_ITEMS, stage.Unit)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newMemberFixture(t, entity.MediaKind_MEDIA_KIND_TAPE)
			member := f.writeMember(t, memberSpec{files: files, unrecorded: test.unrecorded})
			if test.recorded != nil {
				test.recorded(t, f, member)
			}

			// Look while the drive stands late in the large file, which the listing reads up to there.
			first, count := f.tapeFile(member.object.Place.GetTapeFile())
			var seen *entity.Progress
			f.drive.before[first+count*3/4] = func() {
				for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
					reply, err := (&service{exe: f.exe}).GetProgress(context.Background(), &entity.GetScanJobProgressRequest{Id: 1})
					if err != nil {
						return
					}
					if seen = reply.Progress; test.unrecorded || seen.CopiedBytes > 1000 {
						return
					}
				}
			}
			scan := f.complete(t)
			require.EqualValues(t, 1, scan.id)
			require.NotNil(t, seen)
			require.Equal(t, entity.JobPhase_JOB_PHASE_INDEXING, seen.Stage.Phase)
			require.False(t, seen.TotalKnown)
			test.check(t, seen.Stage)
			require.EqualValues(t, len(files), scan.progress.Progress.CopiedFileCount)
			require.EqualValues(t, size, scan.progress.Progress.CopiedBytes)
			require.True(t, scan.progress.Progress.TotalKnown)
			require.EqualValues(t, size, scan.progress.Progress.TotalBytes)
		})
	}

	t.Run("stopped", func(t *testing.T) {
		// A listing that stops leaves counters alone: what it found is no total.
		f := newMemberFixture(t, entity.MediaKind_MEDIA_KIND_TAPE)
		member := f.writeMember(t, memberSpec{files: files})
		first, count := f.tapeFile(member.object.Place.GetTapeFile())
		f.drive.faults[first+count/2] = mediumError
		scan := f.scan(t, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_UNSPECIFIED, entity.JobStatus_JOB_STATUS_FAILED)
		require.Nil(t, scan.progress.Progress.Stage.Total)
		require.Zero(t, scan.progress.Progress.SpeedBytesPerSecond)
	})
}

func TestListingReportsItsSpeed(t *testing.T) {
	// The content a listing reads moves the speed on, at most once a second; a request only reads it.
	r := newProgressRunner(t)
	r.setPhase(entity.JobPhase_JOB_PHASE_INDEXING)
	r.listing = &contentListing{total: executor.Counts{Files: 2, Bytes: 1000}, sampled: time.Now()}
	r.progress.StartSession()
	r.readListed(100)
	progress, err := r.progressSnapshot(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 100, progress.Stage.Completed)
	require.Zero(t, progress.SpeedBytesPerSecond)
	for range 2 {
		time.Sleep(time.Millisecond)
		r.listing.sampled = time.Now().Add(-time.Second)
		r.readListed(100)
	}
	progress, err = r.progressSnapshot(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 300, progress.Stage.Completed)
	require.Positive(t, progress.SpeedBytesPerSecond)
	r.finishListing()
	progress, err = r.progressSnapshot(t.Context())
	require.NoError(t, err)
	require.Nil(t, progress.Stage.Total)
	require.Zero(t, progress.SpeedBytesPerSecond)
}
