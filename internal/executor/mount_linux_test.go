package executor

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMountedBelowDecodesMountPoints(t *testing.T) {
	// Mount points are octal-escaped in mountinfo; only a mount strictly inside the directory counts.
	table := "22 1 0:21 / / rw,relatime shared:1 - ext4 /dev/sda1 rw\n" +
		"36 22 0:32 /data /srv/files/with\\040space\\134dir rw,relatime shared:2 - ext4 /dev/sdb1 rw\n" +
		"37 22 0:33 / /srv/filesystem rw,relatime shared:3 - tmpfs tmpfs rw\n"
	require.True(t, mountedBelow(table, "/srv"))
	require.True(t, mountedBelow(table, "/srv/files"))
	require.False(t, mountedBelow(table, `/srv/files/with space\dir`))
	require.False(t, mountedBelow(table, "/srv/file"))
	require.False(t, mountedBelow(table, "/srv/files/other"))
}
