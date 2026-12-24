package preview

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
)

// The channels belong to the synctest bubble of the test, which knows only goroutines blocked on its own.
var (
	blockingCalls                    int64
	blockingStarted, blockingRelease chan struct{}
)

type blockingGenerator struct{ testGenerator }

func (g *blockingGenerator) Generate(ctx context.Context, source string, outputDir string) ([]*Asset, error) {
	blockingStarted <- struct{}{}
	<-blockingRelease
	return g.testGenerator.Generate(ctx, source, outputDir)
}

func init() {
	RegisterGenerator("test-fixture-blocking", func(map[string]any) (Generator, error) {
		return &blockingGenerator{testGenerator{calls: &blockingCalls, marker: "blocking"}}, nil
	})
}

func TestMissingOnlyGenerationReusesTheBundleItWaitedFor(t *testing.T) {
	// A missing-only request queued behind a forced generation reuses its published bundle.
	content := []byte("waiting source")
	sourcePath := filepath.Join(t.TempDir(), "source.fixture")
	require.NoError(t, os.WriteFile(sourcePath, content, 0o644))
	hash := sha256.Sum256(content)
	root, work := t.TempDir(), t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		blockingStarted, blockingRelease = make(chan struct{}, 1), make(chan struct{})
		atomic.StoreInt64(&blockingCalls, 0)
		manager, err := New(Config{Root: root, Generators: []GeneratorConfig{{Kind: "test-fixture-blocking", Extensions: []string{"fixture"}}}}, work)
		require.NoError(t, err)
		generate := func(force bool) chan error {
			done := make(chan error, 1)
			go func() {
				_, err := manager.Generate(context.Background(), sourcePath, hash[:], int64(len(content)), 0, force, nil)
				done <- err
			}()
			return done
		}

		// The second request queues behind the running generation; arriving later it would only reuse the bundle.
		forced := generate(true)
		<-blockingStarted
		waiting := generate(false)
		synctest.Wait()
		close(blockingRelease)
		require.NoError(t, <-forced)
		require.NoError(t, <-waiting)
		require.Equal(t, int64(1), atomic.LoadInt64(&blockingCalls))
	})
}

// Settings are a database read; a long queue must not repeat it in every waiter for every change.
func TestWaitingGenerationsReadSettingsInTurn(t *testing.T) {
	const waiters = 20
	root, work := t.TempDir(), t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		manager, err := New(Config{Root: root}, work)
		require.NoError(t, err)
		var reads atomic.Int64
		manager.settings = func(context.Context) (*entity.PreviewSettings, error) {
			reads.Add(1)
			return &entity.PreviewSettings{Enabled: true, Concurrency: 1, Generators: []*entity.PreviewGeneratorSettings{
				{Enabled: true, Extensions: []*entity.PreviewExtension{{Name: "png", Enabled: true}}},
			}}, nil
		}

		// One generation holds the capacity while the others queue behind it, the first of them with the turn.
		type admission struct {
			key     string
			pending *generation
			err     error
		}
		admitted := make(chan admission, waiters+1)
		begin := func(key string) {
			pending, _, err := manager.beginGeneration(context.Background(), key, key+".png", "image")
			admitted <- admission{key, pending, err}
		}
		begin("first")
		running := <-admitted
		require.NoError(t, running.err)
		for i := range waiters {
			go begin(strconv.Itoa(i))
		}
		synctest.Wait()
		require.Len(t, manager.pending, waiters+1)
		require.EqualValues(t, 2, reads.Load(), "the running generation and the waiter with the turn")

		// Releasing the capacity admits that waiter after another read and passes the turn to one more.
		manager.finishGeneration(running.key, running.pending, true, nil)
		running = <-admitted
		require.NoError(t, running.err)
		synctest.Wait()
		require.EqualValues(t, 4, reads.Load())

		// Every queued request is admitted in the end.
		for range waiters - 1 {
			manager.finishGeneration(running.key, running.pending, true, nil)
			running = <-admitted
			require.NoError(t, running.err)
		}
		manager.finishGeneration(running.key, running.pending, true, nil)
	})
}
