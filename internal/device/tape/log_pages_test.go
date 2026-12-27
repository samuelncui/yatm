package tape

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestOptionalLogQueriesKeepTheWriter runs the queries on the lane that wrote the data: a settled failure
// of one leaves the drive to the closing commands, and an unknown outcome refuses them.
func TestOptionalLogQueriesKeepTheWriter(t *testing.T) {
	unsupported := fixedSense(0x70, 5, 0x24, 0, false, 0, 0)
	for name, test := range map[string]struct {
		response Response
		refused  bool
	}{
		"unsupported": {response: Response{Completed: true, Status: 2, Sense: unsupported}},
		"timeout":     {response: Response{Completed: true, HostStatus: 3}},
		"busy":        {response: Response{Completed: true, Status: 8}},
		"garbage":     {response: Response{Completed: true, Residual: MaxQueryBytes - 3}},
		"reset":       {response: Response{Completed: true, HostStatus: 8}, refused: true},
	} {
		for _, page := range []byte{logWriteErrors, logSequentialAccess, LogTapeAlert, logPerformance} {
			t.Run(name, func(t *testing.T) {
				unloads := 0
				transport := capacityTestTransport(func(command Command) (Response, error) {
					if command.CDB[0] == 0x4d {
						return test.response, nil
					}
					unloads++
					return Response{Completed: true}, nil
				}, func() (*serializedTransport, error) { t.Fatal("the private lane was opened"); return nil, nil }, func() error { return nil })

				_, err := transport.Execute(context.Background(), logCommand(page))
				require.Equal(t, test.refused, errors.Is(err, ErrUncertain), "%v", err)
				_, err = transport.Execute(context.Background(), Command{CDB: []byte{0x1b, 0, 0, 0, 0, 0}, Timeout: time.Second, Direction: NoData})
				require.Equal(t, test.refused, err != nil, "%v", err)
				require.Equal(t, map[bool]int{false: 1, true: 0}[test.refused], unloads)
				_ = transport.Close()
			})
		}
	}
}

func TestOptionalLogQueriesAreExactForms(t *testing.T) {
	require.True(t, optionalLogCommand(logCommand(LogTapeAlert)))
	require.False(t, passiveCommand(logCommand(LogTapeAlert)), "an inspection never clears the TapeAlert flags")
	require.True(t, exactCapacityCommand(capacityCommand()))
	require.False(t, exactCapacityCommand(logCommand(logWriteErrors)), "the private lane reads the capacity only")
	for _, change := range []struct {
		index int
		value byte
	}{{0, 0x4c}, {1, 1}, {2, 0x02}, {2, 0xc2}, {2, 0x71}, {3, 1}, {5, 1}, {8, 1}, {9, 1}} {
		command := logCommand(logWriteErrors)
		command.CDB[change.index] = change.value
		require.False(t, optionalLogCommand(command), "%x", command.CDB)
	}
}
