package executor

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

func TestTarFactoryNavigationLadderAndIssuedFailures(t *testing.T) {
	positionErr, locateErr := errors.New("fixture position failed"), errors.New("fixture LOCATE failed")
	for _, tc := range []struct {
		name      string
		prepare   func(*tapetest.Drive)
		runtime   func(*tapetest.Drive)
		locates   int
		spaces    int
		wantError error
	}{
		{
			name: "unknown pair spaces records", spaces: 1, prepare: func(f *tapetest.Drive) {
				value := byte(0)
				f.NavigationSupport = &value
			},
		},
		{
			name: "unsupported pair spaces records", spaces: 1, prepare: func(f *tapetest.Drive) {
				value := byte(1)
				f.NavigationSupport = &value
			},
		},
		{
			name: "reported pair contradicts rejected position", spaces: 1,
			prepare: func(f *tapetest.Drive) { f.PositionUnsupported = true },
		},
		{
			name: "unknown write position", locates: 1, prepare: func(f *tapetest.Drive) { f.PositionUnknown = true },
		},
		{
			name: "reads issue no position query", locates: 1,
			runtime: func(f *tapetest.Drive) { f.PositionError = positionErr },
		},
		{
			name: "issued LOCATE failure", locates: 1, wantError: locateErr,
			runtime: func(f *tapetest.Drive) { f.LocateError = locateErr },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Create an ordinary completed archive whose second member starts in a later record.
			ctx := context.Background()
			exe, backend, fixture, _ := tarFactoryFixture(t)
			if tc.prepare != nil {
				tc.prepare(fixture)
			}
			write, err := newTarFixtureWriteSession(openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)))
			require.NoError(t, err)
			tarWriteFixtureMember(t, write, "first.bin", make([]byte, 6000))
			data := []byte("logical-object navigation with a SPACE fallback")
			copied := tarWriteFixtureMember(t, write, "data.bin", data)
			result, err := write.Finalize(ctx, nil)
			require.NoError(t, err)
			var members []*tarFixtureFile
			require.NoError(t, tarFixtureInventory(write, result, ctx, func(value *tarFixtureFile) error {
				members = append(members, value)
				return nil
			}))
			require.Len(t, members, 2)
			member := members[1]
			require.Greater(t, member.Storage.Metadata.GetTar().OffsetBytes, fixture.FileOffset(0)+4096)

			// A fresh descriptor validates the same frozen identity/profile before consuming the stored locator.
			stored, err := exe.Lib().CreateMedia(ctx, &library.Media{
				Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile,
			})
			require.NoError(t, err)
			target := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0"}
			target.ExpectedMediaId, target.ExpectedIdentity, target.ExpectedProfile = stored.ID, stored.Identity, stored.Profile
			read, err := openRead(ctx, backend, target)
			require.NoError(t, err)
			if tc.runtime != nil {
				tc.runtime(fixture)
			}
			queries, spaces := len(fixture.PositionCommands), fixture.RecordSpaces
			source, err := read.Source(mediapkg.ReadRequest{Path: member.Path, Storage: member.Storage, StoredSize: member.StoredSize})
			require.NoError(t, err)

			// LOCATE reaches the member when a pair exists, SPACE over records otherwise; issued failures
			// retain their cause and stop the lane.
			file, err := source.Content.Open(ctx)
			if tc.wantError != nil {
				require.Nil(t, file)
				require.ErrorIs(t, err, tc.wantError)
				require.ErrorIs(t, err, mediapkg.ErrReadUnavailable)
				fixture.PositionError, fixture.LocateError = nil, nil
				_, err = source.Content.Open(ctx)
				require.ErrorIs(t, err, mediapkg.ErrReadUnavailable)
			} else {
				require.NoError(t, err)
				actual, err := io.ReadAll(file)
				require.NoError(t, err)
				require.NoError(t, file.Close())
				require.Equal(t, data, actual)
				hash := sha256.Sum256(actual)
				require.Equal(t, copied.SHA256, hash[:])
			}
			require.Len(t, fixture.PositionCommands, queries, "reads track their position without READ POSITION")
			require.Len(t, fixture.LocateCommands, tc.locates)
			require.Equal(t, tc.spaces, fixture.RecordSpaces-spaces, "a lane without LOCATE spaces over the skipped records")
			require.NoError(t, finalizeErr(read.Finalize(ctx, nil)))
			require.Equal(t, fixture.Opens, fixture.Closes)
		})
	}
}

func TestTarFactoryCompletedPositionCheck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inject func(*tapetest.Drive)
		failed bool
	}{
		{"GOOD unknown", func(f *tapetest.Drive) { f.PositionUnknown = true }, false},
		{"clean unsupported", func(f *tapetest.Drive) { f.PositionUnsupported = true }, false},
		{"contradictory accepted count", func(f *tapetest.Drive) { f.PositionDelta = 1 }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Check an exact start and physically accepted member before changing the final observation.
			ctx := context.Background()
			_, backend, fixture, _ := tarFactoryFixture(t)
			write, err := newTarFixtureWriteSession(openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)))
			require.NoError(t, err)
			tarWriteFixtureMember(t, write, "data.bin", []byte("completed content"))
			tc.inject(fixture)

			// Unknown optional evidence skips the check; a real count contradiction cannot publish success.
			result, err := write.Finalize(ctx, nil)
			if tc.failed {
				require.Nil(t, result)
				require.ErrorContains(t, err, "completed position contradicts accepted records and filemark")
			} else {
				require.NoError(t, err)
				var count int
				require.NoError(t, tarFixtureInventory(write, result, ctx, func(value *tarFixtureFile) error {
					count++
					require.Equal(t, fixture.FileOffset(0), value.Storage.Metadata.GetTar().OffsetBytes)
					return nil
				}))
				require.Equal(t, 1, count)
			}
			require.Equal(t, fixture.Opens, fixture.Closes)
		})
	}
}

// tarFixtureFileRecords returns the record indexes of Tape file n, its filemark included.
func tarFixtureFileRecords(f *tapetest.Drive, n int) (int, int) {
	first := 0
	for index, record := range f.Records {
		if !record.Mark {
			continue
		}
		if n == 0 {
			return first, index + 1
		}
		n--
		first = index + 1
	}
	return first, len(f.Records)
}

func TestTarFactoryActionsWithoutPositionOrLocate(t *testing.T) {
	// A drive that reports no position and has no LOCATE still FORMATs, APPENDs and reads every Tape
	// file: APPEND counts the earlier records by SPACE, and reads reach other Tape files by SPACE.
	ctx := context.Background()
	exe, backend, fixture, jobID := tarFactoryFixture(t)
	fixture.NoNavigation = true
	provider := &tarAppendFixtureProvider{Drive: fixture}
	exe.tapes.UseProvider(provider)
	write, err := newTarFixtureWriteSession(openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)))
	require.NoError(t, err)
	contents := [][]byte{make([]byte, 6000), []byte("first archive, second member")}
	copied := []transfer.Result{tarWriteFixtureMember(t, write, "first.bin", contents[0]), tarWriteFixtureMember(t, write, "data.bin", contents[1])}
	result, err := write.Finalize(ctx, nil)
	require.NoError(t, err)
	var members []*tarFixtureFile
	require.NoError(t, tarFixtureInventory(write, result, ctx, func(value *tarFixtureFile) error {
		members = append(members, value)
		return nil
	}))
	stored, err := exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile})
	require.NoError(t, err)
	appendTarget := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}

	// An unterminated or contradictory tail refuses APPEND without writing or changing the recorded Tape.
	for _, name := range []string{"unterminated last record", "data after final mark"} {
		exe.endAttempt(jobID)
		require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
		recorded := append([]tapetest.Record(nil), fixture.Records...)
		if name == "unterminated last record" {
			fixture.Records = append(fixture.Records, tapetest.Record{Data: make([]byte, 4096)})
		}
		*provider = tarAppendFixtureProvider{Drive: fixture, caseName: name}
		writes, marks := fixture.Writes, fixture.Filemarks
		_, err = openWrite(ctx, backend, appendTarget)
		require.Error(t, err, name)
		require.Equal(t, writes, fixture.Writes, name)
		require.Equal(t, marks, fixture.Filemarks, name)
		if name == "unterminated last record" {
			require.ErrorContains(t, err, "no terminating filemark")
			require.Zero(t, provider.backMotions, "counting refuses the unterminated tail before the boundary READs")
		} else {
			require.ErrorContains(t, err, "recorded EOD immediately after the terminating filemark")
			require.Equal(t, 1, provider.backMotions)
		}
		fixture.Records = recorded
		require.Equal(t, fixture.Opens, fixture.Closes)
	}

	// The proof rewinds, spaces over records to EOD, steps back over the final filemark and reads it
	// and EOD; the new Tape file starts after the records before EOD.
	exe.endAttempt(jobID)
	require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
	*provider = tarAppendFixtureProvider{Drive: fixture}
	logger, hook := logtest.NewNullLogger()
	backend.logger = logger
	end := len(fixture.Records)
	session, err := newTarFixtureWriteSession(openWrite(ctx, backend, appendTarget))
	require.NoError(t, err)
	require.Equal(t, end, fixture.Cursor, "the proof leaves the device after the final filemark")
	rewind := 0
	for index, cdb := range provider.commands {
		if cdb[0] == 1 {
			rewind = index
		}
	}
	records, read := []byte{0x11, 0, 0x7f, 0xff, 0xff, 0}, []byte{8, 0, 0, 0x10, 0, 0}
	require.Equal(t, [][]byte{records, records, {0x11, 1, 0xff, 0xff, 0xff, 0}, read, read},
		provider.commands[rewind+1:rewind+6], "Tape file 0's filemark, Tape file 1's filemark, EOD")
	verified := 0
	for _, entry := range hook.AllEntries() {
		if entry.Message == "tar APPEND tail verified" {
			verified++
			require.EqualValues(t, 1, entry.Data["next_archive"])
			require.Equal(t, fixture.FileOffset(1), entry.Data["offset_bytes"])
		}
	}
	require.Equal(t, 1, verified)
	contents = append(contents, []byte("appended archive"))
	copied = append(copied, tarWriteFixtureMember(t, session, "later.txt", contents[2]))
	appended, err := session.Finalize(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, tarFixtureInventory(session, appended, ctx, func(value *tarFixtureFile) error {
		require.EqualValues(t, 1, value.Storage.Metadata.GetTar().TapeFile)
		require.Equal(t, fixture.FileOffset(1), value.Storage.Metadata.GetTar().OffsetBytes)
		members = append(members, value)
		return nil
	}))
	require.Len(t, members, 3)

	// Reads reach Tape file 1 forward and Tape file 0 again from BOT, reading only the selected
	// member's own Tape file.
	exe.endAttempt(jobID)
	require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
	readSession, err := openRead(ctx, backend, tarEncryptedReadTarget(stored))
	require.NoError(t, err)
	for _, index := range []int{2, 1, 0} {
		provider.readObjects = nil
		spaces := fixture.RecordSpaces
		file := int(members[index].Storage.Metadata.GetTar().TapeFile)
		source, err := readSession.Source(mediapkg.ReadRequest{Path: members[index].Path, Storage: members[index].Storage, StoredSize: members[index].StoredSize})
		require.NoError(t, err)
		reader, err := source.Content.Open(ctx)
		require.NoError(t, err)
		actual, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		require.Equal(t, contents[index], actual)
		hash := sha256.Sum256(actual)
		require.Equal(t, copied[index].SHA256, hash[:])
		first, last := tarFixtureFileRecords(fixture, file)
		for _, object := range provider.readObjects {
			require.True(t, object >= first && object < last, "READ of object %d outside Tape file %d", object, file)
		}
		require.Greater(t, fixture.RecordSpaces, spaces, "member %d is reached by SPACE", index)
	}
	require.NoError(t, finalizeErr(readSession.Finalize(ctx, nil)))
	require.Empty(t, fixture.LocateCommands)
	require.Equal(t, fixture.Opens, fixture.Closes)
}
