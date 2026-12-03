package executor

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
)

// finalizeErr is the error of a read Session's Finalize; the tests that call it ignore its Index.
func finalizeErr(_ mediapkg.FinalInventory, err error) error { return err }

func TestReadSessionDoesNotDependOnRestoreCopies(t *testing.T) {
	// A neutral read Session accepts a target without Restore-specific tables.
	ctx := context.Background()
	f := newVolumeDiskFixture(t, nil)
	profile := entity.NewVolumeProfile("", false)
	stored, err := f.exe.Lib().CreateMedia(ctx, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: diskIdentity, Profile: profile})
	require.NoError(t, err)

	// The frozen expectation validates the disk/catalog identity without querying a runner's manifest.
	target := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: diskDevice}
	target.ExpectedMediaId, target.ExpectedIdentity, target.ExpectedProfile = stored.ID, stored.Identity, stored.Profile
	session, err := f.exe.OpenReadSession(ctx, 1, nil, nil, target, "", f.identify(t))
	require.NoError(t, err)
	require.Equal(t, stored.ID, session.Media().ID)
	require.NoError(t, finalizeErr(session.Finalize(ctx, nil)))
}

func TestTapeReadRejectsWrongExpectedIdentityBeforeMount(t *testing.T) {
	// The physical identity is known, but does not belong to the Job's frozen expected Media.
	ctx := context.Background()
	root := t.TempDir()
	db := resourcetest.OpenCatalog(t)
	lib := library.New(db)
	require.NoError(t, lib.AutoMigrate())
	stored, err := lib.CreateMedia(ctx, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ABC001",
		Profile: entity.NewTapeProfile(nil, "")})
	require.NoError(t, err)
	mutationMarker := filepath.Join(root, "mutated")
	readInfo := writeExecutorTestScript(t, "identity", `printf '%s\n' '{"barcode":"ABC001"}' > "$OUT"`)
	mutation := writeExecutorTestScript(t, "mutation", fmt.Sprintf(": > %s", strconv.Quote(mutationMarker)))
	exe := New(nil, lib, nil, []string{"fixture-device"}, Paths{Work: t.TempDir()}, Scripts{Tapes: devicepkg.TapeScripts{ReadInfo: readInfo, Encrypt: mutation, Mount: mutation}}, nil)
	require.NoError(t, exe.beginAttempt(1, func(error) {}))
	t.Cleanup(func() { exe.endAttempt(1) })
	target := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "fixture-device"}
	target.ExpectedMediaId, target.ExpectedIdentity, target.ExpectedProfile = stored.ID, "DIFFERENT", stored.Profile

	// No encryption or mount side effect is permitted for a mismatched cartridge.
	_, err = openRead(ctx, exe.newAttemptFixture(1, nil, nil), target)
	require.ErrorContains(t, err, "is not the expected Media")
	require.NoFileExists(t, mutationMarker)
}

func TestReadSessionOpensFromTheFrozenExpectation(t *testing.T) {
	// The Job identified the Media before opening the read, so the Session's descriptor is the frozen
	// expectation and the name the Job passed.
	ctx := context.Background()
	f := newVolumeDiskFixture(t, nil)
	profile := entity.NewVolumeProfile("", false)
	target := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: diskDevice}
	target.ExpectedMediaId, target.ExpectedIdentity, target.ExpectedProfile = 7, diskIdentity, profile
	session, err := f.exe.OpenReadSession(ctx, 1, nil, nil, target, "Archive volume", f.identify(t))
	require.NoError(t, err)
	total := filesystemTotal(t, f.data)
	require.Equal(t, &mediapkg.Descriptor{ID: 7, Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: diskIdentity,
		Name: "Archive volume", Profile: target.ExpectedProfile, CapacityBytes: total}, session.Media())
	require.NoError(t, finalizeErr(session.Finalize(ctx, nil)))

	// The frozen profile still decides the kind, so a Disc expectation cannot open a Volume.
	target.ExpectedProfile = entity.NewDiscProfile("BACKUP")
	_, err = f.exe.OpenReadSession(ctx, 1, nil, nil, target, "", nil)
	require.ErrorContains(t, err, "frozen Media expectations")
}

// filesystemTotal is the size of the filesystem at root, which a Volume's Media records as its capacity.
func filesystemTotal(t *testing.T, root string) int64 {
	t.Helper()
	stat := new(syscall.Statfs_t)
	require.NoError(t, syscall.Statfs(root, stat))
	return int64(stat.Blocks) * int64(stat.Bsize)
}
