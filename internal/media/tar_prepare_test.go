package media

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func tarCapacityPreparedFixture(t *testing.T) (*tape.Device, *tapetest.Drive) {
	t.Helper()
	// Reuse synthetic SSC/native issue hooks; no operating-system device is opened.
	ctx := context.Background()
	fixture := tapetest.NewDrive()
	transport, err := fixture.Open(tape.Identity{})
	require.NoError(t, err)
	prepared, err := tape.NewDevice(ctx, tape.Identity{}, &tapetest.NativeTransport{Transport: transport})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Cleanup(context.Background())) })

	// Capacity preparation requires a genuinely configured Device.
	_, err = prepared.Configure(ctx, entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), tape.Read)
	require.NoError(t, err)
	return prepared, fixture
}

func TestTarCapacityPreparationFailureIsNotOptional(t *testing.T) {
	// Cancellation of the real observation cannot become an optional capacity result.
	prepared, _ := tarCapacityPreparedFixture(t)
	logger := logrus.New()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	options, err := prepareTarCapacity(ctx, logger, prepared, 5*time.Second)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, options)
}

func TestTarCapacityExplicitOffUsesInitialOnly(t *testing.T) {
	// Explicit Off preserves the unknown fallback without a construction policy override.
	ctx := context.Background()
	prepared, fixture := tarCapacityPreparedFixture(t)
	logger := logrus.New()
	options, err := prepareTarCapacity(ctx, logger, prepared, 0)
	require.NoError(t, err)
	require.Nil(t, options)

	// A later known estimate remains preparation-only while polling is explicitly Off.
	fixture.CapacityEOD, fixture.CapacityEW = proto.Uint32(1), proto.Uint32(2)
	options, err = prepareTarCapacity(ctx, logger, prepared, 0)
	require.NoError(t, err)
	require.NotNil(t, options)
	require.Equal(t, uint64(1_000_000), *options.Initial.RemainingBytes)
	require.Nil(t, options.Observe)
	require.Zero(t, options.Interval)
}

func TestTarCapacitySupportedProviderUsesConfiguredCadenceAndRecoversUnknown(t *testing.T) {
	for _, config := range []struct {
		name     string
		interval time.Duration
	}{{"default", 5 * time.Second}, {"Off", 0}, {"custom", 17 * time.Second}} {
		for _, unknown := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/unknown_%t", config.name, unknown), func(t *testing.T) {
				// A real prepared response establishes counter support even with the unknown sentinel.
				prepared, fixture := tarCapacityPreparedFixture(t)
				fixture.CapacityEOD, fixture.CapacityEW = proto.Uint32(1), proto.Uint32(2)
				if unknown {
					fixture.CapacityEOD, fixture.CapacityEW = proto.Uint32(math.MaxUint32), proto.Uint32(math.MaxUint32)
				}
				logger := logrus.New()
				interval := config.interval
				options, err := prepareTarCapacity(context.Background(), logger, prepared, interval)
				require.NoError(t, err)
				if interval == 0 && unknown {
					require.Nil(t, options)
					return
				}
				require.NotNil(t, options)
				if interval == 0 {
					require.Nil(t, options.Observe)
					require.Zero(t, options.Interval)
					return
				}
				require.Equal(t, interval, options.Interval)
				require.NotNil(t, options.Observe)
				require.Equal(t, tape.CapacityEstimate, options.Initial.Quality)
				if unknown {
					require.Nil(t, options.Initial.RemainingBytes)
				}

				// The same native observer can recover a usable estimate; the initial fact stays immutable.
				fixture.CapacityEOD, fixture.CapacityEW = proto.Uint32(1), proto.Uint32(2)
				sample, err := options.Observe(context.Background())
				require.NoError(t, err)
				require.Equal(t, uint64(1_000_000), *sample.RemainingBytes)
				if unknown {
					require.Nil(t, options.Initial.RemainingBytes)
				}
			})
		}
	}
}

func TestTarCapacityFactoryLogsMissesAndRecovery(t *testing.T) {
	for _, initial := range []string{"known", "malformed", "deadline", "unknown"} {
		t.Run(initial, func(t *testing.T) {
			// Use the real Device/factory/observer path; no construction override supplies samples.
			ctx := context.Background()
			fixture := tapetest.NewDrive()
			fixture.CapacityEOD, fixture.CapacityEW = proto.Uint32(1), proto.Uint32(2)
			transport, err := fixture.Open(tape.Identity{})
			require.NoError(t, err)
			// Fail only optional capacity payloads after a known-complete native command.
			failure := ""
			faults := &tapetest.ScriptedTransport{Transport: transport, Respond: func(ctx context.Context, command tape.Command) (tape.Response, error) {
				if command.CDB[0] == 0x4d && failure == "malformed" {
					command.Data[0] = 0
					return tape.Response{Completed: true, Residual: int32(len(command.Data) - 1)}, nil
				}
				if command.CDB[0] == 0x4d && failure == "deadline" {
					return tape.Response{Completed: true}, context.DeadlineExceeded
				}
				return transport.Execute(ctx, command)
			}}
			native := &tapetest.NativeTransport{Transport: faults}
			prepared, err := tape.NewDevice(ctx, tape.Identity{}, native)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, prepared.Cleanup(context.Background())) })
			_, err = prepared.Configure(ctx, entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), tape.Read)
			require.NoError(t, err)
			failure = initial
			if initial == "unknown" {
				fixture.CapacityEOD, fixture.CapacityEW = proto.Uint32(math.MaxUint32), proto.Uint32(math.MaxUint32)
			}
			var diagnostics bytes.Buffer
			logger := logrus.New()
			logger.SetFormatter(&logrus.TextFormatter{DisableTimestamp: true, DisableColors: true})
			logger.SetOutput(&diagnostics)
			options, err := prepareTarCapacity(ctx, logger, prepared, 5*time.Second)
			require.NoError(t, err)
			require.NotNil(t, options)
			require.NotNil(t, options.Observe)
			require.Equal(t, 5*time.Second, options.Interval)
			initialMisses := 0
			if initial != "known" {
				initialMisses = 1
				require.Contains(t, diagnostics.String(), "level=warning")
				require.Contains(t, diagnostics.String(), "consecutive_failures=1")
			}
			if initial == "malformed" || initial == "deadline" {
				require.Nil(t, options.Initial)
			}

			// Ordinary cancellation neither adds failures nor emits recovery.
			diagnostics.Reset()
			before := len(fixture.CapacityQueries)
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			_, err = options.Observe(canceled)
			require.ErrorIs(t, err, context.Canceled)
			require.Len(t, fixture.CapacityQueries, before)
			require.Empty(t, diagnostics.String())

			// Each settled failure and unknown non-value is logged, without inventing zero space.
			for _, next := range []string{"malformed", "deadline", "unknown"} {
				failure = next
				fixture.CapacityEOD, fixture.CapacityEW = proto.Uint32(math.MaxUint32), proto.Uint32(math.MaxUint32)
				sample, err := options.Observe(ctx)
				if failure == "unknown" {
					require.NoError(t, err)
					require.NotNil(t, sample)
					require.Nil(t, sample.RemainingBytes)
				} else {
					require.Error(t, err)
				}
			}
			require.Equal(t, 3, bytes.Count(diagnostics.Bytes(), []byte("level=warning")))
			require.Contains(t, diagnostics.String(), fmt.Sprintf("consecutive_failures=%d", initialMisses+3))
			require.Contains(t, diagnostics.String(), "error=")
			require.NotContains(t, diagnostics.String(), "remaining_native_bytes=0")

			// A subsequent real value logs recovery once; later successful observations stay quiet.
			diagnostics.Reset()
			failure = ""
			fixture.CapacityEOD, fixture.CapacityEW = proto.Uint32(1), proto.Uint32(2)
			for range 2 {
				sample, err := options.Observe(ctx)
				require.NoError(t, err)
				require.Equal(t, uint64(1_000_000), *sample.RemainingBytes)
			}
			require.Equal(t, 1, bytes.Count(diagnostics.Bytes(), []byte("tar capacity sample recovered")))
			require.Contains(t, diagnostics.String(), "level=info")
		})
	}
}

func TestTarPolicyLogContainsPublicOptionsWithoutEncodedKey(t *testing.T) {
	// Even an encrypted profile supplies only whitelisted public facts to the operator log.
	logger := logrus.New()
	var output strings.Builder
	logger.SetOutput(&output)
	logTarPolicy(context.Background(), logger, "/dev/nst0", "FORMAT", entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), "v1:retained-secret-key").GetTape())
	require.Contains(t, output.String(), "record_bytes=4096")
	require.NotContains(t, output.String(), "retained-secret-key")
	require.NotContains(t, output.String(), "v1:")
}
