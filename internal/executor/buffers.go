package executor

import (
	"github.com/samuelncui/yatm/entity"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
)

// Buffers are the sizes of the buffers of one running operation, all counted in bytes whatever the sizes
// of the files are. Nothing else decides how much an operation holds against a disk or a Tape that
// falters; the buffer memory setting is their sum.
type Buffers struct {
	// Turn is one disk turn: what a stream reads or writes at once.
	Turn int64
	// Transfer is what the transfer run holds between its sources and its targets.
	Transfer int64
	// Media is what a Session holds at its Media, beyond the transfer run, where files are packed into one
	// object, or read from one. A Media series member's local data shards are written from it as well.
	Media int64
}

// NewBuffers gives the whole buffer memory to the transfer run, for an operation whose Session holds
// nothing itself.
func NewBuffers(settings *entity.JobExecutionSettings) Buffers {
	return Buffers{Turn: int64(settings.GetDiskTurnMib()) << 20, Transfer: int64(settings.GetBufferMemoryMib()) << 20}
}

// SessionBuffers divides the memory between the transfer run and a Session of these capabilities.
func SessionBuffers(settings *entity.JobExecutionSettings, session mediapkg.Capabilities) Buffers {
	b := NewBuffers(settings)
	if session.Buffered {
		b = b.Packed()
	}
	return b
}

// Packed divides the memory for a Session that holds a buffer itself. That one holds any mix of file
// sizes, while the transfer run reads a bounded number of files at once, so it gets all but what the run
// needs to use its disk turns.
func (b Buffers) Packed() Buffers {
	run := max(b.Transfer/4, 2*b.Turn, transfer.MinBufferMemory)
	b.Media, b.Transfer = b.Transfer-run, run
	return b
}

// Window returns how much of each shard a parity computation holds at once: a disk turn, as long as the
// 2m + 1 windows it holds fit the buffer memory.
func (b Buffers) Window(m int) int64 {
	return min(b.Turn, (b.Transfer+b.Media)/int64(2*m+1))
}
