package executor

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

type tarAppendFixtureProvider struct {
	*tapetest.Drive
	caseName      string
	commands      [][]byte
	readObjects   []int
	eodMotions    int
	backMotions   int
	tailPositions int
	tailReads     int
	tailLocates   int
	beforeCommand func(tape.Command)
}

func (p *tarAppendFixtureProvider) Open(identity tape.Identity) (tape.Transport, error) {
	transport, err := p.Drive.Open(identity)
	if err != nil {
		return nil, err
	}
	return &tapetest.ScriptedTransport{Transport: transport, Respond: func(ctx context.Context, command tape.Command) (tape.Response, error) {
		return p.execute(ctx, command, transport)
	}}, nil
}

func (p *tarAppendFixtureProvider) execute(ctx context.Context, command tape.Command, base tape.Transport) (tape.Response, error) {
	// Observe real factory preparation over synthetic records; inject only this case's identified failure.
	p.commands = append(p.commands, bytes.Clone(command.CDB))
	if p.beforeCommand != nil {
		p.beforeCommand(command)
	}
	opcode := command.CDB[0]
	if opcode == 0x11 && command.CDB[1] == 3 {
		p.eodMotions++
		if p.caseName == "failed SPACE" {
			return tape.Response{}, errors.New("injected SPACE failure")
		}
		if p.caseName == "unknown SPACE completion" {
			return tape.Response{}, nil
		}
	}
	if opcode == 0x11 && bytes.Equal(command.CDB, []byte{0x11, 1, 0xff, 0xff, 0xff, 0}) {
		p.backMotions++
	}
	if p.eodMotions != 0 && (opcode == 0x92 || opcode == 0x2b) {
		p.tailLocates++
		if p.caseName == "failed first LOCATE" && p.tailLocates == 1 ||
			p.caseName == "failed restoration" && p.tailLocates == 2 {
			return tape.Response{}, errors.New("injected LOCATE failure")
		}
	}
	if opcode == 8 {
		p.readObjects = append(p.readObjects, p.Cursor)
		if p.eodMotions != 0 || p.backMotions != 0 {
			p.tailReads++
		}
	}
	response, err := base.Execute(ctx, command)

	// A completed SPACE may expose unknown counters, which refuse APPEND like any contradiction.
	if p.eodMotions != 0 && opcode == 0x34 {
		p.tailPositions++
		if p.tailPositions == 1 && p.caseName == "unknown EOD file" {
			command.Data[0] |= 8
		}
		if p.tailPositions == 1 && p.caseName == "medium changed" {
			sense := tapetest.Sense(6, 0, 0, 0)
			sense[12] = 0x28
			return tape.Response{Completed: true, Status: 2, Sense: sense}, nil
		}
		if p.tailPositions == 2 && p.caseName == "file ordinal contradiction" ||
			p.tailPositions == 3 && p.caseName == "restored ordinal contradiction" {
			binary.BigEndian.PutUint64(command.Data[16:24], 7)
		}
	}
	if opcode == 8 && p.tailReads == 2 && p.caseName == "data after final mark" {
		return tape.Response{Completed: true}, nil
	}
	return response, err
}

func tarAppendFixture(t *testing.T, mode entity.TapeRecordMode) (*Executor, *attemptFixture, *tapetest.Drive) {
	t.Helper()
	// Use the existing writer/publication path to create a nontrivial archived prefix in Tape file 0.
	exe, backend, fixture, _ := tarFactoryFixture(t)
	write, err := newTarFixtureWriteSession(openWrite(t.Context(), backend, tarFormatTarget(mode)))
	require.NoError(t, err)
	tarWriteFixtureMember(t, write, "prefix", bytes.Repeat([]byte{0x4a}, 512<<10))
	result, err := write.Finalize(t.Context(), nil)
	require.NoError(t, err)
	_, err = exe.Lib().CreateMedia(t.Context(), &library.Media{
		Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile,
	})
	require.NoError(t, err)
	return exe, backend, fixture
}

func TestTarAppendBoundedTailPublishesNextArchive(t *testing.T) {
	for _, mode := range []entity.TapeRecordMode{
		entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED,
	} {
		t.Run(mode.String(), func(t *testing.T) {
			// SPACE EOD and two boundary READs prove the tail; the archived prefix is read only for its first record
			// and the rest of the 128 KiB block that holds the first tar header.
			exe, backend, fixture := tarAppendFixture(t, mode)
			provider := &tarAppendFixtureProvider{Drive: fixture, caseName: "bounded"}
			exe.tapes.UseProvider(provider)
			logger, hook := logtest.NewNullLogger()
			backend.logger = logger
			end := len(fixture.Records)
			writes := fixture.Writes
			session, err := newTarFixtureWriteSession(openWrite(t.Context(), backend, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}))
			require.NoError(t, err)
			require.Equal(t, writes, fixture.Writes, "tail proof cannot write")
			require.Equal(t, end, fixture.Cursor, "prepared position must follow the original final mark")
			require.Equal(t, 1, provider.eodMotions)
			require.Equal(t, 2, provider.tailReads)
			require.Equal(t, 2, provider.tailLocates)
			for _, object := range provider.readObjects {
				if object > 32 && object < end-1 {
					t.Fatalf("record %d was read before the terminal proof", object)
				}
			}

			// Success is logged once with the real ordinal.
			verified := 0
			for _, entry := range hook.AllEntries() {
				if entry.Message == "tar APPEND tail verified" {
					verified++
					require.Equal(t, logrus.InfoLevel, entry.Level)
					require.EqualValues(t, 1, entry.Data["next_archive"])
					require.GreaterOrEqual(t, entry.Data["elapsed_ms"].(int64), int64(0))
				}
			}
			require.Equal(t, 1, verified)

			tarWriteFixtureMember(t, session, "after", []byte("new content"))
			result, err := session.Finalize(t.Context(), nil)
			require.NoError(t, err)
			var published []*tarFixtureFile
			require.NoError(t, tarFixtureInventory(session, result, t.Context(), func(value *tarFixtureFile) error {
				published = append(published, value)
				return nil
			}))
			require.Len(t, published, 1)
			require.EqualValues(t, 1, published[0].Storage.Metadata.GetTar().TapeFile)
			require.Equal(t, fixture.Opens, fixture.Closes)
		})
	}
}

func TestTarAppendRefusesAShortFirstRecordBeforeWriting(t *testing.T) {
	// In variable mode a short first record is not the saved record size, so the proof refuses before any write.
	exe, backend, fixture := tarAppendFixture(t, entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)
	exe.tapes.UseProvider(&tarAppendFixtureProvider{Drive: fixture, caseName: "bounded"})
	first := fixture.Records[0].Data
	require.NotEmpty(t, first)
	fixture.Records[0].Data = first[:len(first)-1]
	writes, marks, records := fixture.Writes, fixture.Filemarks, len(fixture.Records)
	session, err := openWrite(t.Context(), backend, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND})
	require.ErrorContains(t, err, "first record of Tape file 0 is")
	require.Nil(t, session)
	require.Equal(t, writes, fixture.Writes)
	require.Equal(t, marks, fixture.Filemarks)
	require.Len(t, fixture.Records, records)
	require.Equal(t, fixture.Opens, fixture.Closes)
}

func TestTarAppendBadTailNeverStartsWriter(t *testing.T) {
	for _, name := range []string{"failed SPACE", "unknown SPACE completion", "failed first LOCATE", "medium changed",
		"file ordinal contradiction", "unterminated last record", "data after final mark", "failed restoration",
		"restored ordinal contradiction", "unknown EOD file"} {
		t.Run(name, func(t *testing.T) {
			// A failed or incomplete proof must return before APPEND write configuration and Session creation.
			exe, backend, fixture := tarAppendFixture(t, entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)
			provider := &tarAppendFixtureProvider{Drive: fixture, caseName: name}
			exe.tapes.UseProvider(provider)
			logger, hook := logtest.NewNullLogger()
			backend.logger = logger
			if name == "unterminated last record" {
				fixture.Records = append(fixture.Records, tapetest.Record{Data: []byte("unclosed")})
			}
			writes, marks, records := fixture.Writes, fixture.Filemarks, len(fixture.Records)
			session, err := openWrite(t.Context(), backend, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND})
			require.Error(t, err)
			require.Nil(t, session)
			require.Equal(t, writes, fixture.Writes)
			require.Equal(t, marks, fixture.Filemarks)
			require.Len(t, fixture.Records, records)
			require.Equal(t, fixture.Opens, fixture.Closes)
			require.Equal(t, 1, provider.eodMotions)
			for _, entry := range hook.AllEntries() {
				require.NotEqual(t, "tar APPEND tail verified", entry.Message, "failed proof must not log success")
			}

			// No post-failure rewind may conceal the motion/tail failure by scanning the old payload.
			eod := false
			for _, cdb := range provider.commands {
				if cdb[0] == 0x11 && cdb[1] == 3 {
					eod = true
				}
				if eod {
					require.NotEqualValues(t, 1, cdb[0], "bad proof must not rewind to scan from BOT")
					require.NotEqualValues(t, 0x0a, cdb[0], "bad proof must not issue WRITE")
				}
			}
		})
	}
}
