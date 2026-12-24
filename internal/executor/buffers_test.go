package executor

import (
	"testing"

	"github.com/samuelncui/yatm/entity"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

func TestBuffersDivideTheBufferMemory(t *testing.T) {
	for _, settings := range []*entity.JobExecutionSettings{
		settingspkg.DefaultJobExecution(),
		{DiskTurnMib: 8, BufferMemoryMib: 32},
		{DiskTurnMib: 1024, BufferMemoryMib: 4096},
		{DiskTurnMib: 1, BufferMemoryMib: 65536},
	} {
		// However it is divided, the memory is the setting's, and the run keeps the two turns it needs.
		whole := NewBuffers(settings)
		memory := int64(settings.BufferMemoryMib) << 20
		for _, b := range []Buffers{whole, whole.Packed()} {
			require.Equal(t, memory, b.Transfer+b.Media)
			require.GreaterOrEqual(t, b.Transfer, 2*b.Turn)
			engine, err := transfer.NewStream(t.Context(), func([]transfer.Result) error { return nil }, transfer.WithBufferMemory(b.Transfer),
				transfer.WithDiskSchedule(transfer.DiskSchedule{Scheduler: transfer.NewScheduler(transfer.NewGrouper()), TurnBytes: b.Turn}))
			require.NoError(t, err)
			require.NoError(t, engine.Close())
		}
		require.GreaterOrEqual(t, whole.Packed().Media, 2*whole.Turn)
		require.Equal(t, whole.Packed(), SessionBuffers(settings, mediapkg.Capabilities{Buffered: true}))
		require.Equal(t, whole, SessionBuffers(settings, mediapkg.Capabilities{}))
	}
}
