//go:build linux || darwin

package archive_test

import (
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
)

// BenchmarkSeriesArchive measures an Archive to tar Tapes outside a Media series and as the members of a
// 4+2 series that carry their full parity area. tape-MB/s is what the write gives the Tape, parity areas
// included, parity-MB/s the data that the computation after a full member protects, and local-B/B the
// process's file I/O for each byte written to the data areas: 1 outside a series, which only reads the
// originals, and 3 + 2m/k within one. YATM_TRANSFER_BENCH_SCALE=small shrinks the shards.
func BenchmarkSeriesArchive(b *testing.B) {
	const k, m, warm, measured = 4, 2, 5, 4
	shardSize := int64(256 << 20)
	if os.Getenv("YATM_TRANSFER_BENCH_SCALE") == "small" {
		shardSize = 16 << 20
	}
	for _, protected := range []bool{false, true} {
		name := "none"
		if protected {
			name = fmt.Sprintf("%d+%d", k, m)
		}
		b.Run(name, func(b *testing.B) {
			requireOneOperation(b)
			b.StopTimer()
			l := openSeriesLab(b, realDir(b, b.TempDir()))
			_, err := l.settings.Job.Save(b.Context(), &entity.JobSettings{Execution: settingspkg.DefaultJobExecution()})
			require.NoError(b, err)

			// One Archive has more than its members take, so that each of them ends full and seals itself.
			var series int64
			members, sizes := measured, make([]int, 16*measured)
			if protected {
				series, members = l.series("benchmark", k, m, shardSize).ID, warm+measured
				sizes = make([]int, 17*members)
			}
			for i := range sizes {
				sizes[i] = int(k * shardSize / 16)
			}
			id := l.archive(sizes...)

			// Time the writes alone, then the computation that each of them starts.
			var tapeBytes, dataBytes, localBytes int64
			var parityTime time.Duration
			for number := 1; number <= members; number++ {
				target := tapeTarget(fmt.Sprintf("BEN%03d", number), series)
				target.Profile = entity.NewTapeProfile(entity.TapeDefaultTarFormat(), "")
				counts := number > members-measured
				l.insert(target)
				runtime.GC()
				before := fileIO(b)
				if counts {
					b.StartTimer()
				}
				job := l.write(id, target)
				b.StopTimer()
				start := time.Now()
				if protected {
					require.True(b, sealed(l.last(series)), job.Error)
					l.settle()
				} else {
					require.Empty(b, job.Error)
				}
				drive := l.tapes[target.Identity]
				if counts {
					parityTime += time.Since(start)
					localBytes += fileIO(b) - before
					for _, record := range drive.Records {
						tapeBytes += int64(len(record.Data))
					}
				}
				if protected && counts {
					for _, object := range l.last(series).Profile.Series.DataObjects {
						dataBytes += object.LengthBytes
					}
				}
				drive.Records = nil
				if !protected {
					break
				}
			}
			if !protected {
				dataBytes = tapeBytes
			}

			// The I/O is what the design counts. Small files, headers and the Catalog add little, and a member that
			// ends full has read ahead of its end, which only counts for members as small as these.
			b.ReportMetric(float64(tapeBytes)/1e6/b.Elapsed().Seconds(), "tape-MB/s")
			if protected {
				b.ReportMetric(float64(dataBytes)/1e6/parityTime.Seconds(), "parity-MB/s")
			}
			if localBytes > 0 {
				b.ReportMetric(float64(localBytes)/float64(dataBytes), "local-B/B")
				want := 1.0
				if protected {
					want = 3 + 2*float64(m)/k
				}
				readAhead := executor.NewBuffers(settingspkg.DefaultJobExecution()).Packed().Transfer
				require.InDelta(b, want, float64(localBytes)/float64(dataBytes), want/20+float64(measured*readAhead)/float64(dataBytes))
			}
		})
	}
}

// fileIO returns the bytes that the process has read and written through system calls, 0 where the system
// does not count them.
func fileIO(b *testing.B) int64 {
	b.Helper()
	content, err := os.ReadFile("/proc/self/io")
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(b, err)
	var read, written int64
	_, err = fmt.Sscanf(string(content), "rchar: %d\nwchar: %d", &read, &written)
	require.NoError(b, err)
	return read + written
}
