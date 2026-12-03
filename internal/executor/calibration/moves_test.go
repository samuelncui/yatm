package calibration

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
)

func TestMovesFileAppendsAndSkipsAnIncompleteLastLine(t *testing.T) {
	filename := filepath.Join(t.TempDir(), movesFile)
	moves, err := readMoves(filename)
	require.NoError(t, err)
	require.Empty(t, moves)

	first := &entity.CalibrationMove{FromWrap: 3, FromSpan: 0.25, ToWrap: 17, ToSpan: 0.8, Seconds: 41.2}
	second := &entity.CalibrationMove{FromWrap: 17, FromSpan: 0.8, ToWrap: 2, ToSpan: 0.1, Seconds: 39}
	require.NoError(t, appendMove(filename, first))
	require.NoError(t, appendMove(filename, second))

	// A crash while a move was being written leaves a last line without its newline.
	file, err := os.OpenFile(filename, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = file.WriteString(`{"fromWrap":9,"fromSp`)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	moves, err = readMoves(filename)
	require.NoError(t, err)
	require.Len(t, moves, 2)
	require.Equal(t, first.ToWrap, moves[0].ToWrap)
	require.Equal(t, second.Seconds, moves[1].Seconds)
}
