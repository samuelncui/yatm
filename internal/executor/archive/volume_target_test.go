package archive

import (
	"context"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// writeVolumeTarget runs one Archive Media attempt on the Volume target and returns the settled Job.
func writeVolumeTarget(t *testing.T, exe *executor.Executor, id int64, target *entity.ArchiveMediaTarget) *executor.Job {
	t.Helper()
	ctx := context.Background()
	_, err := (&service{exe: exe}).WriteMedia(ctx, &entity.WriteArchiveMediaRequest{Id: id, Target: target})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !exe.IsRunning(id) }, 15*time.Second, 10*time.Millisecond)
	job, err := exe.GetJob(ctx, id)
	require.NoError(t, err)
	return job
}

func TestArchiveToAnUnrecordedVolumeCreatesItsMediaAtPublication(t *testing.T) {
	// A Hard disk with a filesystem but no Media record is archived to directly: the publication that
	// adds its first files creates the record, named by the target or after the filesystem identity.
	ctx := context.Background()
	exe := setupTestExecutor(t, executor.Scripts{})
	_, original, _ := publishArchiveOriginal(t, exe, "original", []byte("content"))
	_, identity, _ := volumesOf(exe).Add(t, "spare", false)

	job := createTargetJob(t, exe, nil, original)
	target := volumeTarget(exe, identity)
	target.Name = "Spare disk"
	written := writeVolumeTarget(t, exe, job.ID, target)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, written.Status, written.Error)
	media, err := exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_VOLUME, identity)
	require.NoError(t, err)
	require.NotNil(t, media)
	require.Equal(t, "Spare disk", media.Name)
	require.Equal(t, "SN-spare", media.Profile.GetSerialNumber())
	require.NotNil(t, media.Profile.GetVolume())
	require.Positive(t, media.CapacityBytes)
	require.Equal(t, 1, mediaFileCount(t, exe, media.ID))

	// A later Archive appends to the record the first one created; its name does not rename it.
	_, second, _ := publishArchiveOriginal(t, exe, "second", []byte("more content"))
	job = createTargetJob(t, exe, nil, second)
	target = volumeTarget(exe, identity)
	target.Name = "Another name"
	written = writeVolumeTarget(t, exe, job.ID, target)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, written.Status, written.Error)
	require.Equal(t, 2, mediaFileCount(t, exe, media.ID))
	media, err = exe.Lib().GetMedia(ctx, media.ID)
	require.NoError(t, err)
	require.Equal(t, "Spare disk", media.Name)
}

func TestArchiveToAnUnrecordedVolumeNamesItAfterItsIdentity(t *testing.T) {
	ctx := context.Background()
	exe := setupTestExecutor(t, executor.Scripts{})
	_, original, _ := publishArchiveOriginal(t, exe, "original", []byte("content"))
	_, identity, _ := volumesOf(exe).Add(t, "unnamed", false)
	job := createTargetJob(t, exe, nil, original)
	written := writeVolumeTarget(t, exe, job.ID, volumeTarget(exe, identity))
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, written.Status, written.Error)
	media, err := exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_VOLUME, identity)
	require.NoError(t, err)
	require.Equal(t, identity, media.Name)
}

func TestArchiveToAnUnrecordedVolumeNamesItAfterTheSuggestedName(t *testing.T) {
	// The user's name wins over the script's suggested name, which wins over the identity.
	ctx := context.Background()
	exe := setupTestExecutor(t, executor.Scripts{})
	volumes := volumesOf(exe)
	for _, test := range []struct{ name, given, want string }{
		{name: "suggested", want: "EXAMPLEDISK14T SN0A1B2C"},
		{name: "given", given: "Chosen", want: "Chosen"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, original, _ := publishArchiveOriginal(t, exe, "original-"+test.name, []byte("content"))
			_, identity, _ := volumes.Add(t, "suggest-"+test.name, false)
			volumes.Suggest(t, "suggest-"+test.name, "EXAMPLEDISK14T SN0A1B2C")
			job := createTargetJob(t, exe, nil, original)
			target := volumeTarget(exe, identity)
			target.Name = test.given
			written := writeVolumeTarget(t, exe, job.ID, target)
			require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, written.Status, written.Error)
			media, err := exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_VOLUME, identity)
			require.NoError(t, err)
			require.Equal(t, test.want, media.Name)
		})
	}
}

func TestArchiveRefusesVolumeTargetsThatTheKindDoesNotTake(t *testing.T) {
	// Each refusal is a request error: no attempt starts and the Job stays READY.
	ctx := context.Background()
	exe := setupTestExecutor(t, executor.Scripts{})
	_, original, _ := publishArchiveOriginal(t, exe, "original", []byte("content"))
	_, identity, _ := volumesOf(exe).Add(t, "refused", false)
	job := createTargetJob(t, exe, nil, original)

	for name, change := range map[string]func(*entity.ArchiveMediaTarget){
		"FORMAT with an identity": func(target *entity.ArchiveMediaTarget) {
			target.Mode, target.Identity = entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, identity
		},
		"profile":  func(target *entity.ArchiveMediaTarget) { target.Profile = entity.NewVolumeProfile("", false) },
		"readback": func(target *entity.ArchiveMediaTarget) { target.ReadBack = proto.Bool(true) },
	} {
		target := volumeTarget(exe, identity)
		change(target)
		_, err := (&service{exe: exe}).WriteMedia(ctx, &entity.WriteArchiveMediaRequest{Id: job.ID, Target: target})
		require.ErrorIs(t, err, executor.ErrInvalidRequest, name)
	}
	tape := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, ScriptGroup: "ext4", Compression: offCompression()}
	_, err := (&service{exe: exe}).WriteMedia(ctx, &entity.WriteArchiveMediaRequest{Id: job.ID, Target: tape})
	require.ErrorIs(t, err, executor.ErrInvalidRequest)
	current, err := exe.GetJob(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, current.Status)
}

func TestArchiveFormatsABlankHardDiskAndNamesItsRecord(t *testing.T) {
	ctx := context.Background()
	exe := setupTestExecutor(t, executor.Scripts{})
	_, original, _ := publishArchiveOriginal(t, exe, "original", []byte("content"))
	volumes := volumesOf(exe)
	device := volumes.AddBlank(t, "blank")
	job := createTargetJob(t, exe, nil, original)

	// The new filesystem's identity names the Volume, which publication records under the given name.
	target := &entity.ArchiveMediaTarget{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: device, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT,
		Name: "Fresh disk", Compression: offCompression(),
	}
	written := writeVolumeTarget(t, exe, job.ID, target)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, written.Status, written.Error)
	identity := volumes.Scripts.Identity(t, "blank")
	require.NotEmpty(t, identity)
	media, err := exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_VOLUME, identity)
	require.NoError(t, err)
	require.NotNil(t, media)
	require.Equal(t, "Fresh disk", media.Name)
	require.Positive(t, media.CapacityBytes)
	require.Equal(t, 1, mediaFileCount(t, exe, media.ID))

	// The disk is registered now: formatting it again fails the attempt and returns the Archive to READY.
	_, second, _ := publishArchiveOriginal(t, exe, "second", []byte("more content"))
	again := createTargetJob(t, exe, nil, second)
	written = writeVolumeTarget(t, exe, again.ID, target)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, written.Status)
	require.Contains(t, written.Error, "registered Volume")
	require.Equal(t, 1, volumes.Scripts.FormatCalls(t))
}

func TestArchiveToAVolumeChecksTheExpectedIdentity(t *testing.T) {
	// A mismatch is a failed attempt that returns the Job for another Media choice.
	exe := setupTestExecutor(t, executor.Scripts{})
	_, original, _ := publishArchiveOriginal(t, exe, "original", []byte("content"))
	_, identity, _ := volumesOf(exe).Add(t, "expected", false)
	job := createTargetJob(t, exe, nil, original)
	target := volumeTarget(exe, identity)
	target.Identity = "00000000-0000-0000-0000-000000000000"
	written := writeVolumeTarget(t, exe, job.ID, target)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, written.Status)
	require.Contains(t, written.Error, "is not the expected Media")
}

// offCompression is the concrete Compression choice of a write that compresses nothing.
func offCompression() *entity.CompressionOptions {
	return &entity.CompressionOptions{
		Enabled: proto.Bool(false), Algorithm: proto.String("zstd"),
		Level: entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(), Workers: proto.Uint32(1), FrameSizeMib: proto.Uint32(16),
	}
}
