package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/parity"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const (
	seriesTestJob  = int64(41)
	seriesOtherJob = int64(42)
)

// seriesFixture writes a Media series as a Job would, with members' data areas kept in memory as the
// Media.
type seriesFixture struct {
	t            *testing.T
	exe          *Executor
	series       *library.MediaSeries
	params       parity.Params
	data, parity string // the series' own directories
	stop         context.CancelFunc
	// areas are the data areas on Media by series number.
	areas   map[int][]byte
	objects int
	// closing are the shard headers of the parity shards on closing Media.
	closing []*entity.ParityShardHeader
	rng     *rand.Rand
}

// newSeriesFixture creates an open series whose scratch directories are separate or one directory.
func newSeriesFixture(t *testing.T, k, m int, shardSize int64, shared bool) *seriesFixture {
	t.Helper()
	ctx := context.Background()
	exe := setupTestExecutor(t)
	require.NoError(t, exe.lib.AutoMigrate())
	dataRoot := t.TempDir()
	parityRoot := dataRoot
	if !shared {
		parityRoot = t.TempDir()
	}
	settings := settingspkg.DefaultJobExecution()
	settings.DiskTurnMib, settings.BufferMemoryMib = 1, 32
	_, err := exe.settings.Job.Save(ctx, &entity.JobSettings{Execution: settings})
	require.NoError(t, err)
	exe.paths.DataShardScratch, exe.paths.ParityShardScratch = dataRoot, parityRoot
	series, err := exe.lib.CreateSeries(ctx, &library.MediaSeries{Name: "test", StoredParams: &entity.SeriesParams{K: uint32(k), M: uint32(m), ShardSizeBytes: shardSize,
		Code: entity.SeriesCode_SERIES_CODE_CAUCHY_REED_SOLOMON_GF256}})
	require.NoError(t, err)
	name := fmt.Sprintf("series-%d", series.ID)
	f := &seriesFixture{t: t, exe: exe, series: series, params: series.Params(), data: filepath.Join(dataRoot, name),
		parity: filepath.Join(parityRoot, name), areas: make(map[int][]byte), rng: rand.New(rand.NewPCG(uint64(k), uint64(m)))}
	f.start()
	f.begin(seriesTestJob)
	t.Cleanup(func() { f.stop(); f.idle() })
	return f
}

// start gives the Executor the series manager of a new process.
func (f *seriesFixture) start() {
	ctx, cancel := context.WithCancel(context.Background())
	f.exe.series, f.stop = newSeriesManager(ctx, f.exe), cancel
}

// restart stops the process' computation and starts a new process.
func (f *seriesFixture) restart() {
	f.stop()
	f.idle()
	f.start()
}

// begin starts an attempt of a Job without a runner.
func (f *seriesFixture) begin(jobID int64) {
	f.t.Helper()
	require.NoError(f.t, f.exe.beginAttempt(jobID, func(error) {}))
}

// idle waits until no computation runs.
func (f *seriesFixture) idle() {
	m := f.exe.series
	for {
		m.mu.Lock()
		computation, changed := m.activity(f.series.ID).computation, m.activity(f.series.ID).changed
		m.mu.Unlock()
		if computation == nil {
			return
		}
		<-changed
	}
}

func (f *seriesFixture) hold() *SeriesHold {
	f.t.Helper()
	hold, err := f.exe.HoldSeries(context.Background(), seriesTestJob, f.series.ID)
	require.NoError(f.t, err)
	return hold
}

// pause takes the disk's turn, so that no shard file is read or written, and returns a step that lets
// the computation do one turn and the release of the disk.
func (f *seriesFixture) pause() (step, resume func()) {
	f.t.Helper()
	stream, err := f.exe.diskTurns.Stream(filepath.Dir(f.data), 1, 1)
	require.NoError(f.t, err)
	_, err = stream.Turn(context.Background())
	require.NoError(f.t, err)
	step = func() {
		// Give the disk away until the computation has used it once or has ended.
		m := f.exe.series
		m.mu.Lock()
		computation := m.activity(f.series.ID).computation
		m.mu.Unlock()
		if computation == nil {
			return
		}
		for done := computation.done.Load(); computation.done.Load() == done; time.Sleep(10 * time.Microsecond) {
			_, err := stream.Turn(context.Background())
			require.NoError(f.t, err)
			m.mu.Lock()
			ended := m.activity(f.series.ID).computation != computation
			m.mu.Unlock()
			if ended {
				return
			}
		}
	}
	return step, stream.Close
}

func volumePlace(directory, name string) *entity.SeriesPlace {
	return &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: ".yatm/" + directory + "/" + name}}
}

// register writes the parity area of the next member, checking every parity shard against the members'
// data areas, and registers it.
func (f *seriesFixture) register(hold *SeriesHold, number int, shards []parity.ParityShard, closing bool) *library.Media {
	f.t.Helper()
	ctx := context.Background()
	var records []*library.ParityShard
	for _, shard := range shards {
		require.NoError(f.t, hold.Wait(ctx, shard.Group, nil))
		local, err := hold.OpenParityShard(ctx, shard, closing)
		require.NoError(f.t, err)
		payload, err := io.ReadAll(io.NewSectionReader(local, 0, local.Size()))
		require.NoError(f.t, err)
		require.NoError(f.t, local.Close())
		f.checkParity(shard, payload, local.Record)
		local.Record.Place = volumePlace("parity", fmt.Sprintf("%d-%d.tar.zst", shard.Group, shard.Index))
		records = append(records, local.Record)
		if closing {
			f.closing = append(f.closing, local.Header)
		}
	}
	profile, seriesNumber := entity.NewVolumeProfile("", false), int64(number)
	profile.Series = &entity.SeriesMemberProfile{Closing: closing}
	member, err := hold.RegisterMember(ctx, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: fmt.Sprintf("member-%d", number),
		Profile: profile, SeriesID: &f.series.ID, SeriesNumber: &seriesNumber}, records)
	require.NoError(f.t, err)
	for _, shard := range shards {
		require.NoFileExists(f.t, filepath.Join(f.parity, shard.FileName()), "a parity shard on Media needs no local copy")
	}
	return member
}

// next starts the next member.
func (f *seriesFixture) next(hold *SeriesHold) *library.Media {
	f.t.Helper()
	number, shards, err := hold.NextMember(context.Background())
	require.NoError(f.t, err)
	member := f.register(hold, number, shards, false)
	return member
}

// write appends one data object of length bytes to a member in uneven pieces.
func (f *seriesFixture) write(hold *SeriesHold, member *library.Media, length int, seal bool) {
	f.t.Helper()
	ctx := context.Background()
	area, err := hold.OpenDataArea(ctx, member.ID)
	require.NoError(f.t, err)
	number := int(*member.SeriesNumber)
	require.Equal(f.t, int64(len(f.areas[number])), area.Length())
	object := f.random(length)
	for rest := object; len(rest) > 0; {
		n := min(len(rest), 1+f.rng.IntN(700_000))
		piece := bytes.Clone(rest[:n])
		require.NoError(f.t, area.Append(piece))
		clear(piece) // the Media layer reuses its record buffer at once
		rest = rest[n:]
	}
	f.areas[number] = append(f.areas[number], object...)
	require.Equal(f.t, int64(len(f.areas[number])), area.Length())
	f.objects++
	_, err = area.Record(ctx, volumePlace("data", fmt.Sprintf("%d.tar.zst", f.objects)), seal)
	require.NoError(f.t, err)
	require.NoError(f.t, area.Close())
}

// writeWhole writes a member whose Media the Library learns of only once all its data is written, as a Tape or a Disc.
func (f *seriesFixture) writeWhole(hold *SeriesHold, length int) {
	f.t.Helper()
	ctx := context.Background()
	number, shards, err := hold.NextMember(ctx)
	require.NoError(f.t, err)
	area, err := hold.OpenDataArea(ctx, 0)
	require.NoError(f.t, err)
	object := f.random(length)
	require.NoError(f.t, area.Append(bytes.Clone(object)))
	area.Bind(f.register(hold, number, shards, false).ID)
	f.areas[number] = object
	f.objects++
	_, err = area.Record(ctx, volumePlace("data", fmt.Sprintf("%d.tar.zst", f.objects)), true)
	require.NoError(f.t, err)
	require.NoError(f.t, area.Close())
}

// writeOnly writes while another computation of the series runs, so that nothing is computed ahead of the
// sealing.
func (f *seriesFixture) writeOnly(hold *SeriesHold, member *library.Media, length int) {
	f.t.Helper()
	f.idle()
	m := f.exe.series
	other := func(computation *seriesComputation) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.activity(f.series.ID).computation = computation
	}
	other(new(seriesComputation))
	defer other(nil)
	f.write(hold, member, length, false)
}

func (f *seriesFixture) random(length int) []byte {
	value := make([]byte, length)
	for i := range value {
		value[i] = byte(f.rng.Uint32())
	}
	return value
}

// shard returns the bytes of a data shard on Media, nil when it holds none.
func (f *seriesFixture) shard(shard parity.DataShard) []byte {
	area := f.areas[shard.Member]
	from := min(int64(shard.Index-1)*f.params.ShardSize, int64(len(area)))
	return area[from:min(from+f.params.ShardSize, int64(len(area)))]
}

// want computes a group's parity shards from the data areas on Media in one step.
func (f *seriesFixture) want(group int) [][]byte {
	f.t.Helper()
	coder, err := parity.NewCoder(f.params.K, f.params.M)
	require.NoError(f.t, err)
	data, length := make([][]byte, f.params.K), 0
	for position, shard := range f.params.GroupData(group) {
		if shard.Member > 0 {
			data[position] = f.shard(shard)
			length = max(length, len(data[position]))
		}
	}
	shards := make([][]byte, f.params.M)
	for index := range shards {
		shards[index] = make([]byte, length)
	}
	require.NoError(f.t, coder.Encode(data, shards))
	return shards
}

// checkParity checks a parity shard's payload and that its record alone reproduces it: the sum of each
// recorded data shard times its coefficient.
func (f *seriesFixture) checkParity(shard parity.ParityShard, payload []byte, record *library.ParityShard) {
	f.t.Helper()
	require.True(f.t, bytes.Equal(f.want(shard.Group)[shard.Index-1], payload), "parity shard %v differs", shard)
	sum := sha256.Sum256(payload)
	require.Equal(f.t, sum[:], record.SHA256)
	require.Equal(f.t, int64(len(payload)), record.PayloadBytes)
	solved := make([]byte, len(payload))
	for _, source := range record.DataShards.DataShards {
		content := f.shard(parity.DataShard{Member: int(source.SeriesNumber), Index: int(source.Index)})
		require.NotEmpty(f.t, content, "a data shard without data is left out")
		require.Equal(f.t, int64(len(content)), source.ValidLengthBytes)
		media, err := f.exe.lib.GetMedia(context.Background(), source.MediaId)
		require.NoError(f.t, err)
		require.Equal(f.t, source.SeriesNumber, *media.SeriesNumber)
		var products [256]byte
		for value := range products {
			products[value] = galoisProduct(byte(source.Coefficient), byte(value))
		}
		for i, value := range content {
			solved[i] ^= products[value]
		}
	}
	require.True(f.t, bytes.Equal(solved, payload), "the record of parity shard %v does not reproduce it", shard)
}

// galoisProduct multiplies in GF(2^8) modulo x^8 + x^4 + x^3 + x^2 + 1.
func galoisProduct(a, b byte) byte {
	var product int
	for bit := 7; bit >= 0; bit-- {
		if product <<= 1; product&0x100 != 0 {
			product ^= 0x11d
		}
		if b>>bit&1 != 0 {
			product ^= int(a)
		}
	}
	return byte(product)
}

// checkLocal checks a group's local parity shards.
func (f *seriesFixture) checkLocal(group int) {
	f.t.Helper()
	for index, want := range f.want(group) {
		file, err := parity.OpenParityFile(f.parity, parity.ParityShard{Group: group, Index: index + 1})
		require.NoError(f.t, err)
		got, err := io.ReadAll(io.NewSectionReader(file, 0, file.Size()))
		require.NoError(f.t, errors.Join(err, file.Close()))
		require.True(f.t, bytes.Equal(want, got), "parity shard %d of group %d differs", index+1, group)
	}
}

// files returns the content of every file in the series' directories by name.
func (f *seriesFixture) files() map[string][]byte {
	f.t.Helper()
	files := make(map[string][]byte)
	for _, directory := range []string{f.data, f.parity} {
		entries, err := os.ReadDir(directory)
		if !errors.Is(err, os.ErrNotExist) {
			require.NoError(f.t, err)
		}
		for _, entry := range entries {
			content, err := os.ReadFile(filepath.Join(directory, entry.Name()))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			require.NoError(f.t, err)
			files[entry.Name()] = content
		}
	}
	return files
}

// replaceFiles makes files the whole content of the series' directories, as a crash left it.
func (f *seriesFixture) replaceFiles(files map[string][]byte) {
	f.t.Helper()
	for name, directory := range map[string]string{"data": f.data, "parity": f.parity} {
		if name == "data" || f.data != f.parity {
			require.NoError(f.t, os.RemoveAll(directory))
			require.NoError(f.t, os.Mkdir(directory, 0o700))
		}
	}
	for name, content := range files {
		directory := f.parity
		if name[:5] == "data-" {
			directory = f.data
		}
		require.NoError(f.t, os.WriteFile(filepath.Join(directory, name), content, 0o600))
	}
}

func names(files map[string][]byte) []string {
	result := make([]string, 0, len(files))
	for name := range files {
		result = append(result, name)
	}
	return result
}

func TestSeriesParityEqualsTheCoderOverTheDataAreas(t *testing.T) {
	const mib = 1 << 20
	for _, test := range []struct {
		k, m   int
		shard  int64
		shared bool
		// members holds each member's data objects by length; the last one of a member may seal it.
		members [][]int
	}{
		// From one member to more than k+m, with shards of several windows, empty members, members
		// that are not full, objects across shard boundaries and shards shorter than a block.
		{k: 1, m: 1, shard: 3*mib + 5, members: [][]int{{3*mib + 5}, {0}, {100}}},
		{k: 2, m: 1, shard: 2*mib + 100, shared: true, members: [][]int{{mib, 3 * mib}, {2*mib + 100, 1}, {}}},
		{k: 4, m: 2, shard: mib + 1, members: [][]int{{4*mib + 4}, {mib, mib, 10}, {3 * mib}, {4*mib + 4}, {4 * mib}, {5}, {2 * mib}}},
		{k: 3, m: 2, shard: 5000, shared: true, members: [][]int{{15000}, {1, 5000, 4999}, {14999}, {15000}, {7000, 8000}, {3}}},
		{k: 2, m: 3, shard: 700, members: [][]int{{1}}},
	} {
		t.Run(fmt.Sprintf("%d+%d", test.k, test.m), func(t *testing.T) {
			ctx := context.Background()
			f := newSeriesFixture(t, test.k, test.m, test.shard, test.shared)
			hold := f.hold()
			for number, objects := range test.members {
				member := f.next(hold)
				for index, length := range objects {
					f.write(hold, member, length, number%2 == 0 && index == len(objects)-1)
				}
			}

			// Closing writes every remaining parity shard with later members as zeros and leaves no
			// scratch; register checks each shard on the way.
			media, err := hold.StartClosing(ctx)
			require.NoError(t, err)
			require.Len(t, media, test.m)
			for r, shards := range media {
				f.register(hold, len(test.members)+r+1, shards, true)
			}
			f.idle()
			require.Empty(t, f.files())
			require.NoError(t, hold.Close(ctx))
			require.NoDirExists(t, f.data)
			require.NoDirExists(t, f.parity)
			shards, err := f.exe.lib.ListParityShards(ctx, library.ParityShardFilter{SeriesID: f.series.ID})
			require.NoError(t, err)
			require.Len(t, shards, test.m*(len(test.members)+test.k-1))

			// The shard headers on closing Media name the members that then hold their groups' other shards.
			held := make(map[[2]int64]int64)
			for _, shard := range shards {
				holder, err := f.exe.lib.GetMedia(ctx, shard.MediaID)
				require.NoError(t, err)
				held[[2]int64{shard.GroupNumber, int64(shard.ShardIndex)}] = *holder.SeriesNumber
			}
			require.NotEmpty(t, f.closing)
			for _, header := range f.closing {
				require.Len(t, header.OtherParityShards, test.m-1)
				for _, other := range header.OtherParityShards {
					require.Equal(t, held[[2]int64{other.Group, int64(other.Index)}], other.SeriesNumber)
				}
			}

			// A closed series cannot be opened again.
			hold.Release()
			_, err = f.exe.HoldSeries(ctx, seriesTestJob, f.series.ID)
			require.ErrorIs(t, err, library.ErrInvalidSeries)
		})
	}
}

// sealedMember returns a fixture whose first member's group is ready to compute: its data shards are
// local, the member still takes data.
func sealedMember(t *testing.T, k, m int, shared bool) (*seriesFixture, *SeriesHold, *library.Media) {
	t.Helper()
	f := newSeriesFixture(t, k, m, 5<<19, shared)
	hold := f.hold()
	member := f.next(hold)
	f.writeOnly(hold, member, k*5<<19)
	return f, hold, member
}

func TestSeriesDataShardsGoOnlyAfterEveryParityShard(t *testing.T) {
	ctx := context.Background()
	f, hold, _ := sealedMember(t, 2, 2, false)
	before := f.files()
	require.Len(t, before, 2)
	step, resume := f.pause()
	require.NoError(t, hold.Seal(ctx))

	// Look between any two turns: while a data shard file exists it is whole, and none is gone before
	// both parity shards have their final names.
	for {
		_, err := os.Stat(filepath.Join(f.data, "data-1-1"))
		content, readErr := os.ReadFile(filepath.Join(f.data, "data-1-1"))
		if errors.Is(err, os.ErrNotExist) || errors.Is(readErr, os.ErrNotExist) {
			break
		}
		require.NoError(t, errors.Join(err, readErr))
		require.True(t, bytes.Equal(before["data-1-1"], content))
		step()
	}
	f.checkLocal(1)
	resume()
	f.idle()
	require.ElementsMatch(t, []string{"data-1-2", "parity-1-1", "parity-1-2"}, names(f.files()))

	// A parity shard that cannot be completed keeps every data shard.
	member := f.next(hold)
	f.write(hold, member, 100, false)
	require.NoError(t, os.MkdirAll(filepath.Join(f.parity, "parity-2-2", "in the way"), 0o755))
	require.NoError(t, hold.Seal(ctx))
	require.ErrorContains(t, hold.Wait(ctx, 2, nil), "complete shard parity-2-2 failed")
	require.FileExists(t, filepath.Join(f.parity, "parity-2-1"))
	require.NoFileExists(t, filepath.Join(f.parity, "parity-2-2.tmp"))
	require.FileExists(t, filepath.Join(f.data, "data-1-2"))
	require.FileExists(t, filepath.Join(f.data, "data-2-1"))
	require.NoError(t, os.RemoveAll(filepath.Join(f.parity, "parity-2-2")))
	require.NoError(t, hold.Seal(ctx))
	require.NoError(t, hold.Wait(ctx, 2, nil))
	f.checkLocal(2)
}

func TestSeriesComputationStartsAgainAfterAStop(t *testing.T) {
	ctx := context.Background()
	for turns := range 5 {
		t.Run(fmt.Sprintf("after %d turns", turns), func(t *testing.T) {
			f, hold, _ := sealedMember(t, 3, 2, turns%2 == 0)
			before := f.files()
			step, resume := f.pause()
			require.NoError(t, hold.Seal(ctx))
			for range turns {
				step()
			}
			crashed := f.files()

			// Shutdown stops the computation at its next turn; nothing but its temporary files goes.
			f.stop()
			f.idle()
			require.Equal(t, before, f.files())
			resume()
			require.ErrorIs(t, hold.Wait(ctx, 1, nil), context.Canceled)
			f.start()
			require.NoError(t, f.exe.ResumeSeries(ctx))
			f.idle()
			f.checkLocal(1)
			complete := f.files()
			require.ElementsMatch(t, []string{"data-1-2", "data-1-3", "parity-1-1", "parity-1-2"}, names(complete))

			// A process that dies leaves temporary files, torn at any byte.
			for name, content := range crashed {
				if name[:5] != "data-" {
					crashed[name] = append(content[:len(content)*2/3], "torn"...)
				}
			}
			crashed["parity-1-2.tmp"] = []byte("torn")
			f.restart()
			f.replaceFiles(crashed)
			require.NoError(t, f.exe.ResumeSeries(ctx))
			f.idle()
			require.Equal(t, complete, f.files())
		})
	}
}

func TestSeriesDamagedDataShardStopsTheComputation(t *testing.T) {
	ctx := context.Background()
	f, hold, _ := sealedMember(t, 2, 1, true)
	path := filepath.Join(f.data, "data-1-1")
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	content[1<<20+4+77] ^= 1
	require.NoError(t, os.WriteFile(path, content, 0o600))
	before := f.files()

	// Waiting names the shard and the offset of its damaged block, and nothing is deleted.
	require.NoError(t, hold.Seal(ctx))
	err = hold.Wait(ctx, 1, nil)
	var damaged *parity.DamagedShardError
	require.ErrorAs(t, err, &damaged)
	require.Equal(t, parity.DamagedShardError{Shard: "data-1-1", Offset: 1 << 20}, *damaged)
	require.ErrorContains(t, err, "shard data-1-1 is damaged at offset 1048576")
	require.Equal(t, before, f.files())
	progress, stopped := f.exe.SeriesComputation(f.series.ID)
	require.ErrorAs(t, stopped, &damaged)
	require.Equal(t, 1, progress.Group)
	require.Equal(t, int64(2*5<<19), progress.TotalBytes)
	require.Less(t, progress.DoneBytes, progress.TotalBytes)
	require.Zero(t, progress.Remaining)

	// The next write to the series reports it at once, also from another Job.
	hold.Release()
	f.begin(seriesOtherJob)
	for _, job := range []int64{seriesTestJob, seriesOtherJob} {
		_, err = f.exe.HoldSeries(ctx, job, f.series.ID)
		require.ErrorAs(t, err, &damaged)
	}

	// A missing data shard is reported when the series opens in a new process.
	require.NoError(t, os.Remove(path))
	f.restart()
	_, err = f.exe.HoldSeries(ctx, seriesTestJob, f.series.ID)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "data-1-1")
}

func TestSeriesOpensOnceItsScratchCanBeRead(t *testing.T) {
	ctx := context.Background()
	for name, hide := range map[string]func(t *testing.T, f *seriesFixture) (undo func()){
		"a disk that is not mounted": func(t *testing.T, f *seriesFixture) func() {
			mounted := filepath.Join(t.TempDir(), "mounted")
			require.NoError(t, os.Rename(f.data, mounted))
			return func() { require.NoError(t, os.Rename(mounted, f.data)) }
		},
		"a shard that cannot be opened": func(t *testing.T, f *seriesFixture) func() {
			path, kept := filepath.Join(f.data, "data-1-1"), filepath.Join(t.TempDir(), "kept")
			require.NoError(t, os.Rename(path, kept))
			require.NoError(t, os.Mkdir(path, 0o700))
			return func() {
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Rename(kept, path))
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			// The process ends before the group of the sealed member is computed.
			f, hold, _ := sealedMember(t, 2, 1, false)
			_, resume := f.pause()
			require.NoError(t, hold.Seal(ctx))
			f.stop()
			f.idle()
			resume()

			// The next one cannot read the data shard, neither when it starts nor for a Job.
			undo := hide(t, f)
			f.start()
			require.NoError(t, f.exe.ResumeSeries(ctx))
			f.idle()
			_, stopped := f.exe.SeriesComputation(f.series.ID)
			require.ErrorIs(t, stopped, errDataShard)
			_, err := f.exe.HoldSeries(ctx, seriesTestJob, f.series.ID)
			require.ErrorIs(t, err, errDataShard)

			// Once it can be read, the next opening computes the group.
			undo()
			hold, err = f.exe.HoldSeries(ctx, seriesTestJob, f.series.ID)
			require.NoError(t, err)
			require.NoError(t, hold.Wait(ctx, 1, nil))
			f.checkLocal(1)
		})
	}
}

func TestSeriesSealingStartsOneComputation(t *testing.T) {
	ctx := context.Background()
	f, hold, member := sealedMember(t, 2, 2, false)
	_, resume := f.pause()
	require.NoError(t, hold.Seal(ctx))
	computation := f.exe.series.activity(f.series.ID).computation
	require.NotNil(t, computation)

	// Sealing again while the group is computed neither starts another computation nor changes the member.
	sealed, err := f.exe.lib.GetMedia(ctx, member.ID)
	require.NoError(t, err)
	require.Equal(t, entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED, sealed.Profile.Series.WriteState)
	require.NoError(t, hold.Seal(ctx))
	require.NoError(t, hold.Seal(ctx))
	require.Same(t, computation, f.exe.series.activity(f.series.ID).computation)
	again, err := f.exe.lib.GetMedia(ctx, member.ID)
	require.NoError(t, err)
	require.Equal(t, sealed, again)
	resume()
	f.idle()
	f.checkLocal(1)

	// Sealing after it computes nothing again.
	first, err := os.Stat(filepath.Join(f.parity, "parity-1-1"))
	require.NoError(t, err)
	require.NoError(t, hold.Seal(ctx))
	f.idle()
	second, err := os.Stat(filepath.Join(f.parity, "parity-1-1"))
	require.NoError(t, err)
	require.True(t, os.SameFile(first, second))
}

func TestSeriesHasOneWriterAtATime(t *testing.T) {
	ctx := context.Background()
	f := newSeriesFixture(t, 2, 1, 1000, true)

	// Only a running Job can hold a series.
	_, err := f.exe.HoldSeries(ctx, seriesOtherJob, f.series.ID)
	require.ErrorIs(t, err, ErrJobNotRunning)
	f.begin(seriesOtherJob)

	// A second Job is refused at once with the holder's name; the holder may open the series again.
	hold := f.hold()
	f.hold()
	_, err = f.exe.HoldSeries(ctx, seriesOtherJob, f.series.ID)
	require.ErrorIs(t, err, ErrSeriesBusy)
	require.ErrorContains(t, err, "job_id=41")
	require.ErrorIs(t, f.exe.RemoveSeriesScratch(ctx, f.series.ID), ErrSeriesBusy)

	// Another series is free, and closing holds the series like any other write.
	other, err := f.exe.lib.CreateSeries(ctx, &library.MediaSeries{Name: "other",
		StoredParams: &entity.SeriesParams{K: 1, M: 1, ShardSizeBytes: 1, Code: f.series.StoredParams.GetCode()}})
	require.NoError(t, err)
	_, err = f.exe.HoldSeries(ctx, seriesOtherJob, other.ID)
	require.NoError(t, err)
	f.write(hold, f.next(hold), 10, true)
	_, err = hold.StartClosing(ctx)
	require.NoError(t, err)
	_, err = f.exe.HoldSeries(ctx, seriesOtherJob, f.series.ID)
	require.ErrorIs(t, err, ErrSeriesBusy)

	// The end of the holder's attempt frees the series, and a failed opening keeps no hold.
	f.exe.endAttempt(seriesTestJob)
	f.idle()
	_, err = f.exe.HoldSeries(ctx, seriesOtherJob, f.series.ID)
	require.NoError(t, err)
	_, err = f.exe.HoldSeries(ctx, seriesOtherJob, other.ID+100)
	require.Error(t, err)
	require.Zero(t, f.exe.series.activity(other.ID+100).holder)
}

func TestSeriesWaitReportsProgressAndCanBeCanceled(t *testing.T) {
	f, hold, _ := sealedMember(t, 2, 2, true)
	step, resume := f.pause()
	require.NoError(t, hold.Seal(context.Background()))

	// The first group reads one data shard of 2.5 MiB and writes two parity shards as long.
	const total = 3 * 5 << 19
	ctx, cancel := context.WithCancel(context.Background())
	var reports []SeriesProgress
	step()
	err := hold.Wait(ctx, 1, func(progress SeriesProgress) {
		reports = append(reports, progress)
		cancel()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, reports, 1)
	require.Equal(t, 1, reports[0].Group)
	require.Equal(t, int64(total), reports[0].TotalBytes)
	require.Greater(t, reports[0].DoneBytes, int64(0))
	require.Less(t, reports[0].DoneBytes, int64(total))
	require.Greater(t, reports[0].Remaining, time.Duration(0))

	// Canceling the wait leaves the computation running for the next one.
	progress, stopped := f.exe.SeriesComputation(f.series.ID)
	require.NoError(t, stopped)
	require.NotNil(t, progress)
	resume()
	require.NoError(t, hold.Wait(context.Background(), 1, nil))
	f.checkLocal(1)

	// A group that no sealed member completes yet is an error, not an endless wait.
	require.ErrorIs(t, hold.Wait(context.Background(), 2, nil), library.ErrInvalidSeries)
}

func TestSeriesSpaceChecks(t *testing.T) {
	ctx := context.Background()
	f := newSeriesFixture(t, 2, 2, 1000, false)
	dataRoot, parityRoot := filepath.Dir(f.data), filepath.Dir(f.parity)
	free := map[string]int64{dataRoot: 1999, parityRoot: 1 << 40}
	setFree := func() {
		f.exe.series.freeBytes = func(directory string) (int64, error) { return free[directory], nil }
	}
	setFree()
	hold := f.hold()

	// A new member needs its whole data area, one that takes data the rest of it.
	_, err := hold.OpenDataArea(ctx, 0)
	require.ErrorIs(t, err, errScratchSpace)
	require.ErrorContains(t, err, fmt.Sprintf("directory=%s needed=2000 free=1999", dataRoot))
	free[dataRoot] = 2000
	member := f.next(hold)
	f.write(hold, member, 700, false)
	free[dataRoot] = 1299
	_, err = hold.OpenDataArea(ctx, member.ID)
	require.ErrorIs(t, err, errScratchSpace)
	require.ErrorContains(t, err, "needed=1300 free=1299")
	free[dataRoot] = 1300
	f.write(hold, member, 0, false)

	// A computation needs its m parity shards; the group's payload is 700 bytes here.
	free[parityRoot] = 1399
	require.NoError(t, hold.Seal(ctx))
	err = hold.Wait(ctx, 1, nil)
	require.ErrorIs(t, err, errScratchSpace)
	require.ErrorContains(t, err, fmt.Sprintf("directory=%s needed=1400 free=1399", parityRoot))
	require.FileExists(t, filepath.Join(f.data, "data-1-1"))

	// More space is all it takes: opening the series starts the computation again.
	free[parityRoot] = 1400
	hold.Release()
	hold = f.hold()
	require.NoError(t, hold.Wait(ctx, 1, nil))
	f.checkLocal(1)

	// Closing needs what is not computed yet: here groups 2 and 3 after a full second member, of which
	// the first frees its data shard on a shared filesystem before the second is written.
	free[dataRoot] = 2000
	f.write(hold, f.next(hold), 2000, false)
	state, err := f.exe.loadSeries(ctx, f.series.ID)
	require.NoError(t, err)
	require.Equal(t, int64(4000), state.closingBytes(false))
	require.Equal(t, int64(3000), state.closingBytes(true))
	free[parityRoot] = 2999
	_, err = hold.StartClosing(ctx)
	require.ErrorIs(t, err, errScratchSpace)
	require.ErrorContains(t, err, "needed=3000 free=2999")
	unchanged, err := f.exe.loadSeries(ctx, f.series.ID)
	require.NoError(t, err)
	require.True(t, unchanged.writing(), "a refused closing seals nothing")
	free[parityRoot] = 3000
	media, err := hold.StartClosing(ctx)
	require.NoError(t, err)
	require.Equal(t, [][]parity.ParityShard{{{Group: 2, Index: 1}, {Group: 3, Index: 1}}, {{Group: 1, Index: 2}, {Group: 2, Index: 2}, {Group: 3, Index: 2}}}, media)
	require.NoError(t, hold.Wait(ctx, 3, nil))
	f.checkLocal(2)
	f.checkLocal(3)

	// Closing has begun: the data shards that a further member's groups need are gone.
	_, _, err = hold.NextMember(ctx)
	require.ErrorIs(t, err, library.ErrInvalidSeries)
	f.restart()
	setFree()
	_, _, err = f.hold().NextMember(ctx)
	require.ErrorIs(t, err, library.ErrInvalidSeries)
}

func TestSeriesTakesDataAfterAClosingThatLeftNoParity(t *testing.T) {
	ctx := context.Background()
	for _, k := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d+1", k), func(t *testing.T) {
			// With k = 1 no group follows the last member. Otherwise the process ends before the first parity
			// shard of those groups is complete.
			f := newSeriesFixture(t, k, 1, 1000, true)
			hold := f.hold()
			f.write(hold, f.next(hold), k*1000, false)
			f.idle()
			_, resume := f.pause()
			_, err := hold.StartClosing(ctx)
			require.NoError(t, err)
			if k > 1 {
				_, _, err = hold.NextMember(ctx)
				require.ErrorIs(t, err, library.ErrInvalidSeries, "the computation for closing runs")
			}
			f.restart()
			resume()
			require.NoError(t, f.exe.ResumeSeries(ctx))
			f.idle()

			// The next member still gives its data to the groups, and register checks each parity shard.
			hold = f.hold()
			f.write(hold, f.next(hold), k*1000, false)
			media, err := hold.StartClosing(ctx)
			require.NoError(t, err)
			f.register(hold, 3, media[0], true)
			require.NoError(t, hold.Close(ctx))
		})
	}
}

func TestSeriesNeedsItsScratchDirectories(t *testing.T) {
	ctx := context.Background()
	f := newSeriesFixture(t, 1, 1, 1000, true)
	dataRoot := filepath.Dir(f.data)
	// A computation that still runs reads the directories.
	configure := func(data, parity string) {
		f.idle()
		f.exe.paths.DataShardScratch, f.exe.paths.ParityShardScratch = data, parity
	}

	// Neither a member write nor closing starts without both directories.
	hold := f.hold()
	refuse := func(want error) {
		t.Helper()
		_, _, err := hold.NextMember(ctx)
		require.ErrorIs(t, err, want)
		_, err = hold.OpenDataArea(ctx, 0)
		require.ErrorIs(t, err, want)
	}
	configure("", dataRoot)
	refuse(errDataScratchUnset)
	configure(dataRoot, "")
	refuse(errParityScratchUnset)
	configure(dataRoot, filepath.Join(dataRoot, "unmounted"))
	refuse(os.ErrNotExist)

	// A computation waits for the parity-shard directory to be configured.
	configure(dataRoot, dataRoot)
	f.write(hold, f.next(hold), 10, false)
	configure(dataRoot, "")
	_, err := hold.StartClosing(ctx)
	require.ErrorIs(t, err, errParityScratchUnset)
	require.NoError(t, hold.Seal(ctx))
	require.ErrorIs(t, hold.Wait(ctx, 1, nil), errParityScratchUnset)
	configure("", dataRoot)
	require.NoError(t, hold.Seal(ctx))
	require.ErrorIs(t, hold.Wait(ctx, 1, nil), errDataScratchUnset)

	// A directory that does not exist, such as an unmounted disk, is refused rather than created.
	missing := filepath.Join(dataRoot, "unmounted")
	configure(dataRoot, missing)
	require.NoError(t, hold.Seal(ctx))
	require.ErrorIs(t, hold.Wait(ctx, 1, nil), os.ErrNotExist)
	require.NoDirExists(t, missing)
	configure(dataRoot, dataRoot)
	hold.Release()
	require.NoError(t, f.hold().Wait(ctx, 1, nil))
	f.checkLocal(1)
}

func TestSeriesOpeningCutsUnrecordedBytes(t *testing.T) {
	ctx := context.Background()
	f := newSeriesFixture(t, 3, 1, 3<<19, false)
	hold := f.hold()
	member := f.next(hold)
	f.writeOnly(hold, member, 2_000_000)
	recorded := f.files()
	require.Len(t, recorded, 2)

	// The Media accepted more bytes, reaching the third data shard, but the Library recorded nothing.
	area, err := hold.OpenDataArea(ctx, member.ID)
	require.NoError(t, err)
	require.NoError(t, area.Append(f.random(2_000_000)))
	require.NoError(t, area.Sync())
	require.NoError(t, area.Close())
	grown := f.files()
	require.Len(t, grown, 3)
	require.Greater(t, len(grown["data-1-2"]), len(recorded["data-1-2"]))

	// Opening the series again cuts the files to the record, also when the tail is torn.
	f.restart()
	f.hold()
	require.Equal(t, recorded, f.files())
	grown["data-1-2"] = grown["data-1-2"][:len(recorded["data-1-2"])+2]
	f.replaceFiles(grown)
	hold = f.hold()
	require.Equal(t, recorded, f.files())

	// The write goes on from there. A shorter shard cannot be repaired and is reported.
	f.write(hold, member, 2_500_000, true)
	require.NoError(t, hold.Wait(ctx, 1, nil))
	f.checkLocal(1)
	member = f.next(hold)
	f.write(hold, member, 1000, false)
	require.NoError(t, os.Truncate(filepath.Join(f.data, "data-2-1"), 500))
	_, err = f.exe.HoldSeries(ctx, seriesTestJob, f.series.ID)
	require.ErrorIs(t, err, errDataShard)
	require.ErrorContains(t, err, "shard data-2-1 failed, it holds 496 bytes and 1000 are recorded")
}

// backup keeps the Library's records of the series and the data areas as they are, and returns what puts them
// back, as the import of a backup into an installation with newer scratch directories does.
func (f *seriesFixture) backup() (restore func()) {
	f.t.Helper()
	var media []*library.Media
	var shards []*library.ParityShard
	require.NoError(f.t, f.exe.db.Find(&media).Error)
	require.NoError(f.t, f.exe.db.Find(&shards).Error)
	areas := make(map[int][]byte, len(f.areas))
	for number, area := range f.areas {
		areas[number] = bytes.Clone(area)
	}
	return func() {
		f.t.Helper()
		f.idle()
		require.NoError(f.t, f.exe.db.Where("1 = 1").Delete(&library.Media{}).Error)
		require.NoError(f.t, f.exe.db.Where("1 = 1").Delete(&library.ParityShard{}).Error)
		if len(media) != 0 {
			require.NoError(f.t, f.exe.db.Create(media).Error)
		}
		if len(shards) != 0 {
			require.NoError(f.t, f.exe.db.Create(shards).Error)
		}
		f.areas = areas
		f.restart()
	}
}

func TestSeriesComputesParityAgainAfterAnOlderBackupWasImported(t *testing.T) {
	// The scratch directories hold parity shards of data that the Library no longer records. register and
	// checkLocal compare every parity shard with the data areas that it does record.
	ctx := context.Background()
	const shard = 100_000
	member := func(f *seriesFixture) *library.Media {
		media, err := f.exe.lib.ListSeriesMembers(ctx, f.series.ID)
		require.NoError(t, err)
		return media[len(media)-1]
	}
	for name, grow := range map[string]int{"written on": 5_000, "sealed at once": 0} {
		t.Run(name, func(t *testing.T) {
			// The backup has less of the last member than fills the data shard that completes its group.
			f := newSeriesFixture(t, 2, 2, shard, false)
			hold := f.hold()
			f.write(hold, f.next(hold), 1000, false)
			restore := f.backup()
			f.idle() // A write computes its group beside itself only while no other computation runs.
			f.write(hold, member(f), shard, false)
			f.idle()
			f.checkLocal(1)
			restore()

			hold = f.hold()
			if grow > 0 {
				f.write(hold, member(f), grow, false)
			}
			last := f.next(hold)
			f.idle()
			f.write(hold, last, 2*shard, false)
			f.idle()
			f.checkLocal(2)
		})
	}

	for name, k := range map[string]int{"written again at the same length": 1, "closed again at the same length": 2} {
		t.Run(name, func(t *testing.T) {
			// The backup has no member at all, and the first one is written again with as many other bytes.
			f := newSeriesFixture(t, k, 2, shard, false)
			restore := f.backup()
			first := func() {
				hold := f.hold()
				f.writeWhole(hold, k*75_000)
				if k > 1 {
					_, err := hold.StartClosing(ctx)
					require.NoError(t, err)
				}
				f.idle()
				f.checkLocal(k)
			}
			first()
			restore()
			first()
		})
	}

	t.Run("before the last member", func(t *testing.T) {
		// The forgotten member carries parity shards whose data shards are gone, so nothing can make them again.
		f := newSeriesFixture(t, 2, 2, shard, false)
		hold := f.hold()
		f.write(hold, f.next(hold), 2*shard, true)
		require.NoError(t, hold.Wait(ctx, 1, nil))
		restore := f.backup()
		last := f.next(hold)
		f.idle()
		f.write(hold, last, shard, false)
		f.idle()
		f.checkLocal(2)
		restore()

		_, err := f.exe.HoldSeries(ctx, seriesTestJob, f.series.ID)
		require.ErrorIs(t, err, errDataShard)
		require.ErrorContains(t, err, "parity group 1 cannot be computed")
	})
}

func TestSeriesCrashAroundTheEndOfAComputation(t *testing.T) {
	ctx := context.Background()
	f, hold, _ := sealedMember(t, 2, 2, true)
	before := f.files()
	require.NoError(t, hold.Seal(ctx))
	require.NoError(t, hold.Wait(ctx, 1, nil))
	f.idle()
	after := f.files()
	require.ElementsMatch(t, []string{"data-1-2", "parity-1-1", "parity-1-2"}, names(after))

	// Between two parity files the group is not complete, and a new process computes both again.
	crashed := map[string][]byte{"data-1-1": before["data-1-1"], "data-1-2": before["data-1-2"],
		"parity-1-1": after["parity-1-1"], "parity-1-2.tmp": after["parity-1-2"]}
	f.restart()
	f.replaceFiles(crashed)
	require.NoError(t, f.exe.ResumeSeries(ctx))
	f.idle()
	require.Equal(t, after, f.files())

	// After the last rename only the data shards are left to delete, in the background or by an opening.
	delete(crashed, "parity-1-2.tmp")
	crashed["parity-1-2"] = after["parity-1-2"]
	for name, open := range map[string]func(){
		"restart": func() { require.NoError(t, f.exe.ResumeSeries(ctx)); f.idle() },
		"opening": func() { f.hold() },
	} {
		f.restart()
		f.replaceFiles(crashed)
		first, err := os.Stat(filepath.Join(f.parity, "parity-1-1"))
		require.NoError(t, err)
		open()
		require.Equal(t, after, f.files(), name)
		second, err := os.Stat(filepath.Join(f.parity, "parity-1-1"))
		require.NoError(t, err)
		require.True(t, os.SameFile(first, second), "%s computes nothing", name)
		f.idle()
	}

	// A local parity shard that a member's registration left behind goes at the next opening.
	f.next(f.hold())
	leftover := f.files()
	leftover["parity-1-1"] = after["parity-1-1"]
	f.replaceFiles(leftover)
	f.hold()
	require.ElementsMatch(t, []string{"data-1-2", "parity-1-2"}, names(f.files()))
}

func TestSeriesDataAreaTruncatesAndKeepsItsFailure(t *testing.T) {
	ctx := context.Background()
	f := newSeriesFixture(t, 3, 1, 1<<20, false)
	hold := f.hold()
	member := f.next(hold)
	f.write(hold, member, 1000, false)
	recorded := f.files()

	// Bytes the Media did not keep are cut wherever they end, and the write goes on from there.
	area, err := hold.OpenDataArea(ctx, member.ID)
	require.NoError(t, err)
	bytesWritten := f.random(3<<20 - 1000)
	require.NoError(t, area.Append(bytesWritten))
	require.ErrorIs(t, area.Append([]byte{1}), library.ErrInvalidSeries, "the data area is full")
	for _, length := range []int64{3 << 20, 2<<20 + 1, 2 << 20, 1<<20 + 77, 1000} {
		require.NoError(t, area.Truncate(length))
		require.Equal(t, length, area.Length())
	}
	require.Error(t, area.Truncate(999), "recorded bytes stay")
	require.Error(t, area.Truncate(1001))
	require.NoError(t, area.Sync())
	// The cut also ends the computation ahead of the write, which takes its temporary file away.
	f.idle()
	require.Equal(t, recorded, f.files())
	require.NoError(t, area.Append(bytesWritten[:2<<20]))
	require.NoError(t, area.Truncate(5000))

	// A failed local write stays an error, while its bytes can still be cut.
	require.NoError(t, os.Mkdir(filepath.Join(f.data, "data-1-2"), 0o755))
	for err = nil; err == nil && area.Length() < 3<<20; {
		err = area.Append(f.random(100_000))
	}
	if err == nil {
		err = area.Sync()
	}
	require.ErrorContains(t, err, "write the local data shards of member 1 failed")
	require.Error(t, area.Append([]byte{1}))
	_, err = area.Record(ctx, volumePlace("data", "failed.tar.zst"), false)
	require.Error(t, err)
	require.NoError(t, os.Remove(filepath.Join(f.data, "data-1-2")))
	require.NoError(t, area.Truncate(1000))
	require.Error(t, area.Append([]byte{1}))
	require.NoError(t, area.Close())
	f.idle()
	require.Equal(t, recorded, f.files())
	unchanged, err := f.exe.lib.GetMedia(ctx, member.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1000), unchanged.Profile.Series.DataAreaBytes())

	// Only the member that takes data has a data area.
	_, err = hold.OpenDataArea(ctx, member.ID+1)
	require.ErrorIs(t, err, library.ErrInvalidSeries)
	require.NoError(t, f.exe.lib.MarkMediaLost(ctx, member.ID))
	_, err = hold.OpenDataArea(ctx, member.ID)
	require.ErrorIs(t, err, library.ErrInvalidSeries, "a lost member takes no data")
	require.NoError(t, hold.Seal(ctx))
	_, err = hold.OpenDataArea(ctx, member.ID)
	require.ErrorIs(t, err, library.ErrInvalidSeries)
}

func TestSeriesDataAreaOutlivesACanceledJob(t *testing.T) {
	f := newSeriesFixture(t, 1, 1, 8<<20, false)
	hold := f.hold()
	member := f.next(hold)
	ctx, cancel := context.WithCancel(context.Background())
	area, err := hold.OpenDataArea(ctx, member.ID)
	require.NoError(t, err)

	// The Job is canceled while bytes its Media accepted wait for a turn of the disk.
	_, resume := f.pause()
	content := f.random(2<<20 - 1)
	appended := make(chan error)
	go func() { appended <- area.Append(content) }()
	cancel()
	resume()
	require.NoError(t, <-appended)
	require.NoError(t, area.Sync())
	require.NoError(t, area.Close())
	file, err := parity.OpenDataFile(f.data, parity.DataShard{Member: 1, Index: 1}, false)
	require.NoError(t, err)
	got, err := io.ReadAll(io.NewSectionReader(file, 0, file.Size()))
	require.NoError(t, errors.Join(err, file.Close()))
	require.True(t, bytes.Equal(content, got))
}

func TestRemoveSeriesScratchStopsTheComputation(t *testing.T) {
	ctx := context.Background()
	f, hold, _ := sealedMember(t, 2, 1, false)
	_, resume := f.pause()
	defer resume()
	require.NoError(t, hold.Seal(ctx))
	hold.Release()
	require.NoError(t, f.exe.RemoveSeriesScratch(ctx, f.series.ID))
	require.NoDirExists(t, f.data)
	require.NoDirExists(t, f.parity)
	require.DirExists(t, filepath.Dir(f.data))
	progress, stopped := f.exe.SeriesComputation(f.series.ID)
	require.Nil(t, progress)
	require.NoError(t, stopped)
}

func TestSeriesDataAreaOfAnUnregisteredMember(t *testing.T) {
	ctx := context.Background()
	f := newSeriesFixture(t, 2, 1, 1000, false)
	hold := f.hold()
	f.write(hold, f.next(hold), 1500, false)

	// A new member's data area opens only once the member before it is sealed.
	_, err := hold.OpenDataArea(ctx, 0)
	require.ErrorIs(t, err, library.ErrInvalidSeries)
	number, shards, err := hold.NextMember(ctx)
	require.NoError(t, err)
	require.NoError(t, hold.Wait(ctx, 1, nil))
	area, err := hold.OpenDataArea(ctx, 0)
	require.NoError(t, err)
	content := f.random(1300)
	require.NoError(t, area.Append(content))
	require.Zero(t, area.Recorded())
	_, err = area.Record(ctx, volumePlace("data", "1.tar.zst"), false)
	require.Error(t, err, "the Library knows no such member yet")

	// Once registered, it records like any other write.
	member := f.register(hold, number, shards, false)
	area.Bind(member.ID)
	_, err = area.Record(ctx, volumePlace("data", "2.tar.zst"), false)
	require.NoError(t, err)
	require.EqualValues(t, 1300, area.Recorded())
	require.NoError(t, area.Close())
	f.areas[number] = content

	// A process that dies before the registration leaves shards of no member. Opening the series removes them.
	number, _, err = hold.NextMember(ctx)
	require.NoError(t, err)
	require.NoError(t, hold.Wait(ctx, 2, nil))
	f.checkLocal(2)
	area, err = hold.OpenDataArea(ctx, 0)
	require.NoError(t, err)
	require.NoError(t, area.Append(f.random(1100)))
	require.NoError(t, area.Sync())
	require.NoError(t, area.Close())
	stale := filepath.Join(f.data, parity.DataShard{Member: number, Index: 2}.FileName())
	require.FileExists(t, stale)
	f.exe.endAttempt(seriesTestJob)
	f.restart()
	require.NoError(t, f.exe.ResumeSeries(ctx))
	f.begin(seriesTestJob)
	hold = f.hold()
	require.NoFileExists(t, stale)
	require.NoFileExists(t, filepath.Join(f.data, parity.DataShard{Member: number, Index: 1}.FileName()))
	f.write(hold, f.next(hold), 900, true)
	require.NoError(t, hold.Wait(ctx, 3, nil))
	f.checkLocal(3)
}

func TestSeriesStateSeesAShardThatMovesToItsMedia(t *testing.T) {
	// The background looks at the series while the next member is registered, which records the parity shards
	// it carries and then deletes their local copies. The shard is always at one of the two places.
	ctx := context.Background()
	f := newSeriesFixture(t, 2, 2, 1000, false)
	hold := f.hold()
	f.write(hold, f.next(hold), 1500, true)
	require.NoError(t, hold.Wait(ctx, 1, nil))
	f.idle()
	number, shards, err := hold.NextMember(ctx)
	require.NoError(t, err)
	f.idle()
	registered := false
	require.NoError(t, f.exe.db.Callback().Query().After("gorm:query").Register("test:series-registration", func(tx *gorm.DB) {
		if tx.Statement.Table != "parity_shards" || registered {
			return
		}
		registered = true
		f.register(hold, number, shards, false)
	}))
	state, err := f.exe.loadSeries(ctx, f.series.ID)
	require.NoError(t, err)
	require.True(t, registered)
	require.NoFileExists(t, filepath.Join(f.parity, "parity-1-1"))
	require.True(t, state.computed(1))
}

func TestSeriesClosingShards(t *testing.T) {
	ctx := context.Background()
	f := newSeriesFixture(t, 2, 1, 1000, true)
	_, err := f.exe.ClosingShards(ctx, f.series.ID)
	require.ErrorIs(t, err, library.ErrInvalidSeries, "nothing to protect")
	hold := f.hold()
	f.write(hold, f.next(hold), 1200, false)

	// The answer has the payload lengths before anything is sealed or computed.
	shard := func(group int, bytes int64) ClosingShard {
		return ClosingShard{ParityShard: parity.ParityShard{Group: group, Index: 1}, PayloadBytes: bytes}
	}
	media, err := f.exe.ClosingShards(ctx, f.series.ID)
	require.NoError(t, err)
	require.Equal(t, [][]ClosingShard{{shard(1, 1000), shard(2, 200)}}, media)
	state, err := f.exe.loadSeries(ctx, f.series.ID)
	require.NoError(t, err)
	require.True(t, state.writing())

	// The series ends only once its closing Media hold everything, and keeps its scratch until then.
	shards, err := hold.StartClosing(ctx)
	require.NoError(t, err)
	require.NoError(t, hold.Wait(ctx, 2, nil))
	require.ErrorContains(t, hold.Close(ctx), "closing Media 1 of series 1 still has 2 parity shards to hold")
	require.DirExists(t, f.parity)
	f.register(hold, 2, shards[0], true)
	media, err = f.exe.ClosingShards(ctx, f.series.ID)
	require.NoError(t, err)
	require.Equal(t, [][]ClosingShard{nil}, media)
	require.NoError(t, hold.Close(ctx))
	require.NoDirExists(t, f.parity)
	_, err = f.exe.ClosingShards(ctx, f.series.ID)
	require.ErrorContains(t, err, "is closed")
}

func TestSeriesPayloadReadsWholeTurns(t *testing.T) {
	// The payload is several turns long, and the last one is short.
	f := newSeriesFixture(t, 1, 1, 5<<20, true)
	hold := f.hold()
	f.write(hold, f.next(hold), 3<<20+500, true)
	require.NoError(t, hold.Wait(context.Background(), 1, nil))
	shard, err := hold.OpenParityShard(context.Background(), parity.ParityShard{Group: 1, Index: 1}, false)
	require.NoError(t, err)
	defer shard.Close()
	reader := shard.Payload(context.Background())
	content, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.True(t, bytes.Equal(f.want(1)[0], content))
	_, err = reader.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)

	// The next turn is read while the first one's bytes are taken, and no turn after it.
	ctx, cancel := context.WithCancel(context.Background())
	reader = shard.Payload(ctx)
	_, err = io.ReadFull(reader, make([]byte, 10))
	require.NoError(t, err)
	ahead := reader.(*payloadReader)
	require.Eventually(t, func() bool { return len(ahead.ahead) == 1 }, 5*time.Second, time.Millisecond)
	require.EqualValues(t, 2<<20, ahead.offset)

	// A canceled Job reads no further turn.
	cancel()
	content, err = io.ReadAll(reader)
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, content, 2<<20-10)
}
