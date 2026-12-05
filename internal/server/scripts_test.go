package server

import (
	"testing"

	"github.com/samuelncui/yatm/internal/config"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/stretchr/testify/require"
)

func TestExecutorScriptsCopiesEveryScript(t *testing.T) {
	scripts := config.Scripts{
		Tape: config.TapeScripts{Encrypt: "e", Format: "k", Mount: "m", Umount: "u", Info: "r"},
		Disc: config.DiscScripts{Mount: "dm", Umount: "du", Info: "di", Burn: "db"},
		Volume: config.VolumeScripts{
			Info:   "vi",
			Groups: []config.VolumeGroup{{Name: "ext4", Types: []string{"HDD"}, Mount: "vm", Umount: "vu", Format: "vf"}},
		},
	}
	require.Equal(t, executor.Scripts{
		Tapes:     device.TapeScripts{Encrypt: "e", Mkfs: "k", Mount: "m", Umount: "u", ReadInfo: "r"},
		Discs:     device.DiscScripts{Info: "di", Mount: "dm", Umount: "du", Burn: "db"},
		HardDisks: device.HardDiskScripts{Info: "vi", Groups: []device.ScriptGroup{{Name: "ext4", Types: []string{"HDD"}, Mount: "vm", Umount: "vu", Format: "vf"}}},
	}, executorScripts(scripts))
	require.Equal(t, executor.Scripts{}, executorScripts(config.Scripts{}))
}
