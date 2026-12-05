package device

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

const xorrisoBlank = `Drive current: -outdev '/dev/sr0'
Media current: BD-R sequential recording
Media status : is blank
Media summary: 0 sessions, 0 data blocks, 0 data, 23.3g free
Media space  : 12219392s`

func TestBundledDiscInfoScriptReportsTheLoadedDisc(t *testing.T) {
	for _, test := range []struct {
		name string
		// blkid prints blkidOut and exits blkidStatus; xorriso prints xorrisoOut and exits xorrisoStatus.
		blkidOut    string
		blkidStatus int
		blockdev    string
		xorrisoOut  string
		xorriso     int
		want        Identification
		wantErr     bool
	}{
		{
			name:     "an ISO 9660 disc",
			blkidOut: "DEVNAME=/dev/sr0\nUUID=2024-03-04-05-06-07-08\nLABEL=Family\\ Photos\\ \\(2024\\)\nTYPE=iso9660\n", blockdev: "4700372992",
			want: Identification{Identity: "2024-03-04-05-06-07-08", Format: "iso9660", Label: "Family Photos (2024)", CapacityBytes: 4700372992},
		},
		{
			name:     "a UDF disc without a size",
			blkidOut: "UUID=4f1c0a2b3c4d5e6f\nTYPE=udf\nLABEL=照片\n",
			want:     Identification{Identity: "4f1c0a2b3c4d5e6f", Format: "udf", Label: "照片"},
		},
		{
			name:     "an ISO 9660 disc without a UUID",
			blkidOut: "TYPE=iso9660\nLABEL=OLD\n",
			want:     Identification{Format: "iso9660", Label: "OLD"},
		},
		{
			name:     "a quote and a backslash in the label",
			blkidOut: "UUID=2024\nLABEL=a\\\"b\\\\c\nTYPE=iso9660\n",
			want:     Identification{Identity: "2024", Format: "iso9660", Label: `a"b\c`},
		},
		{
			name:     "another filesystem has no identity",
			blkidOut: "UUID=abc\nTYPE=ext4\n", blockdev: "1000",
			want: Identification{CapacityBytes: 1000},
		},
		{
			name: "a blank disc", blkidStatus: 2, xorrisoOut: xorrisoBlank,
			want: Identification{Type: "BD-R", Blank: true, CapacityBytes: 12219392 * 2048},
		},
		{
			name: "a written disc without a filesystem", blkidStatus: 2,
			xorrisoOut: "Media current: DVD+RW\nMedia status : is written , is appendable\nMedia space  : 100s",
			want:       Identification{Type: "DVD+RW", CapacityBytes: 100 * 2048},
		},
		{name: "blkid is not installed", blkidStatus: 127, xorrisoOut: xorrisoBlank, wantErr: true},
		{name: "blkid fails on a blank disc", blkidStatus: 4, xorrisoOut: xorrisoBlank, want: Identification{Type: "BD-R", Blank: true, CapacityBytes: 12219392 * 2048}},
		{name: "blkid and xorriso fail", blkidStatus: 4, xorrisoOut: "no medium", xorriso: 1, wantErr: true},
		{name: "xorriso fails", blkidStatus: 2, xorrisoOut: "no drive", xorriso: 1, wantErr: true},
		{name: "xorriso reports no space", blkidStatus: 2, xorrisoOut: "Media status : is blank", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Stand-ins for the host tools are the only commands on PATH besides the system's own.
			bin := filepath.Join(t.TempDir(), "bin")
			require.NoError(t, os.Mkdir(bin, 0o755))
			stub := func(name, output string, status int) {
				data := filepath.Join(bin, name+".out")
				require.NoError(t, os.WriteFile(data, []byte(output), 0o644))
				writeTestScriptAt(t, filepath.Join(bin, name), fmt.Sprintf("cat %s\nexit %d", strconv.Quote(data), status))
			}
			stub("blkid", test.blkidOut, test.blkidStatus)
			stub("xorriso", test.xorrisoOut, test.xorriso)
			if test.blockdev == "" {
				writeTestScriptAt(t, filepath.Join(bin, "blockdev"), "exit 1")
			} else {
				stub("blockdev", test.blockdev+"\n", 0)
			}
			script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "disc", "info"))
			require.NoError(t, err)
			wrapper := writeTestScript(t, "disc-info", fmt.Sprintf("export PATH=%q:/usr/bin:/bin\nexec %q", bin, script))
			discs := NewDiscs(NewQueue(), nil, DiscScripts{Info: wrapper}, t.TempDir())

			identified, err := discs.Identify(context.Background(), nil, "/dev/sr0", nil)
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, *identified)
		})
	}
}
