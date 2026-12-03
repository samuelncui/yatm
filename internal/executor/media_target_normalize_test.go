package executor

import (
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
)

func TestTargetChecksReturnTrimmedCopies(t *testing.T) {
	// The flows use the checked target as given, so the check trims it and leaves the request alone.
	read := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: " /dev/disk/by-id/ata-X \n"}
	checkedRead, err := CheckReadTarget(read, false)
	require.NoError(t, err)
	require.Equal(t, "/dev/disk/by-id/ata-X", checkedRead.Device)
	require.Equal(t, " /dev/disk/by-id/ata-X \n", read.Device)

	write := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: " /dev/disk/by-id/ata-X ", Name: " Photos ",
		Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, Compression: offCompression()}
	checkedWrite, err := CheckWriteTarget(write)
	require.NoError(t, err)
	require.Equal(t, "/dev/disk/by-id/ata-X", checkedWrite.Device)
	require.Equal(t, "Photos", checkedWrite.Name)
	require.Equal(t, " Photos ", write.Name)

	_, err = CheckReadTarget(&entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: "  "}, false)
	require.ErrorIs(t, err, ErrInvalidRequest)
	_, err = CheckWriteTarget(nil)
	require.ErrorIs(t, err, ErrInvalidRequest)
}
