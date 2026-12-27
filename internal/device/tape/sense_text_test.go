package tape

import (
	"fmt"
	"testing"

	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/stretchr/testify/require"
)

// The common sense codes read as sentences in front of the command's own report; another code shows only that report.
func TestCommandErrorReadsAsItsMeaning(t *testing.T) {
	empty := fmt.Errorf("probe failed, %w", &CommandError{Response: Response{Status: 2}, Sense: Sense{Key: 2, ASC: 0x3a}})
	require.Equal(t, "No Tape is loaded. Load a Tape. Then start again.\nDetails: "+empty.Error(), usertext.Describe(empty))
	other := &CommandError{Response: Response{Status: 2}, Sense: Sense{Key: 5, ASC: 0x24}}
	require.Equal(t, other.Error(), usertext.Describe(other))
}
