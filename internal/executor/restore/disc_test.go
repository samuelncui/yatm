package restore

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/disc/disctest"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestRestoreDiscSelectionUsesLoadedDiscFacts(t *testing.T) {
	ctx := context.Background()
	base, lib := setupTestExecutor(t)
	identity := "2024-03-04-05-06-07-08"
	device := disctest.WriteDisc(t, identity, "PHOTOS")
	profile := entity.NewDiscProfile("PHOTOS")
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "executor.db"))
	require.NoError(t, err)
	other := disctest.WriteDisc(t, "2024-03-04-05-06-07-09", "OTHER")
	empty := filepath.Join(t.TempDir(), "empty.iso")
	require.NoError(t, os.WriteFile(empty, make([]byte, 1<<20), 0o600))
	exe := executor.NewWithCatalog(db, db, lib, base.Settings(), nil, []string{device, other, empty}, base.Paths(), executor.Scripts{Discs: devicepkg.DiscScripts{Info: disctest.DiscInfo(t)}}, nil)
	require.NoError(t, exe.AutoMigrate())

	_, file := createMediaFile(t, lib, &library.Media{
		Kind: entity.MediaKind_MEDIA_KIND_DISC, Identity: identity, Profile: profile, CreatedAtNS: time.Now().UnixNano(),
	}, ".", "photo.txt", []byte("photo"), nil)
	job := createRestoreJob(t, exe, file.ID)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	var frozen Copy
	require.NoError(t, runner.db.First(&frozen).Error)

	// Run the selection inside an attempt, as RestoreMedia does.
	selectWith := func(target *entity.ReadMediaTarget) (*entity.ReadMediaTarget, error) {
		type result struct {
			target *entity.ReadMediaTarget
			err    error
		}
		done := make(chan result, 1)
		require.NoError(t, exe.StartJob(ctx, job.ID, entity.JobKind_JOB_KIND_RESTORE, func(attempt context.Context, _ executor.Runner) error {
			selected, _, err := runner.frozenReadTarget(attempt, target)
			done <- result{selected, err}
			return err
		}))
		observed := <-done
		require.Eventually(t, func() bool { return !exe.IsRunning(job.ID) }, 5*time.Second, time.Millisecond)
		return observed.target, observed.err
	}

	// The loaded disc selects its pending Copy; the caller's expectations are replaced.
	request := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: device}
	request.ExpectedIdentity = "CLIENT"
	selected, err := selectWith(request)
	require.NoError(t, err)
	require.Equal(t, device, selected.GetDevice())
	require.EqualValues(t, frozen.MediaID, selected.ExpectedMediaId)
	require.Equal(t, identity, selected.ExpectedIdentity)
	require.True(t, proto.Equal(profile, selected.ExpectedProfile))

	// A completed Copy and a disc that is not pending in this Job are never selected.
	require.NoError(t, runner.db.Model(&Copy{}).Where("id = ?", frozen.ID).Update("status", entity.CopyStatus_COPY_STATUS_COMPLETED).Error)
	_, err = selectWith(request)
	require.ErrorContains(t, err, "no frozen pending Restore candidate")
	require.NoError(t, runner.db.Model(&Copy{}).Where("id = ?", frozen.ID).Update("status", entity.CopyStatus_COPY_STATUS_PENDING).Error)
	_, err = selectWith(&entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: other})
	require.ErrorContains(t, err, "no frozen pending Restore candidate")
	_, err = selectWith(&entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: empty})
	require.ErrorContains(t, err, "reports no identity")
	_, err = selectWith(&entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: "/dev/unconfigured"})
	require.ErrorContains(t, err, "not configured")
}
