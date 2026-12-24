package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/internal/fileio"
	"github.com/samuelncui/yatm/internal/fileio/signature"
)

func TestSourceOfAnotherLengthFailsAndLeavesNothing(t *testing.T) {
	// A file that became shorter or longer since it was described, as a log does, fails as its own read
	// failure: no output is published and no signature entry is written, whatever the target and the read
	// mode. The file beside it is copied.
	const size = 2*batchSize + 5000
	content := bytes.Repeat([]byte("line of a log\n"), size/14+1)[:size]
	for _, change := range []struct {
		name   string
		length int64
	}{{"empty", 0}, {"shorter within a page", size - 10}, {"shorter", batchSize}, {"one byte longer", size + 1}, {"longer", size + 2*batchSize}} {
		for _, target := range []struct {
			name    string
			targets int
			options []Option
		}{
			{"hash only", 0, nil},
			{"random target", 1, nil},
			{"linear target", 1, []Option{SetToDevice(LinearDevice(true))}},
		} {
			for _, mode := range []ReadMode{ReadBuffered, ReadMapped} {
				t.Run(fmt.Sprintf("%s/%s/%s", change.name, target.name, mode), func(t *testing.T) {
					sources, outputs := t.TempDir(), t.TempDir()
					changed, steady := &SimpleJob{Path: writeSourceFile(t, sources, "changed.log", content)},
						&SimpleJob{Path: writeSourceFile(t, sources, "steady.log", content)}
					for _, job := range []*SimpleJob{changed, steady} {
						if target.targets != 0 {
							job.Dsts = []string{filepath.Join(outputs, filepath.Base(job.Path))}
						}
					}

					// The length changes after Submit described the file and before its content is read.
					resize := withFS(fsHooks{open: func(path string, mode ReadMode, info os.FileInfo) (fileio.Input, error) {
						if path == changed.Path {
							if err := os.Truncate(path, change.length); err != nil {
								return fileio.Input{}, err
							}
						}
						return fileio.Open(path, mode, info)
					}})
					onResults, snapshot := collectResults()
					if err := runStream(context.Background(), onResults, []Item{changed, steady}, append(target.options, resize,
						WithLogger(benchmarkLogger), WithHashPolicy(HashReadRefresh), SetFromDevice(WithReadMode(mode)))...); err != nil {
						t.Fatal(err)
					}
					results := resultsByItem(t, snapshot())
					failure := results[changed].Err
					for _, outcome := range results[changed].Targets {
						failure = outcome.Err
					}
					if !errors.Is(failure, ErrSourceRead) {
						t.Errorf("result of the changed file = %+v, want a source failure", results[changed])
					}
					if result := results[steady]; result.Err != nil || result.Size != size || len(result.SHA256) != 32 {
						t.Errorf("result of the file beside it = %+v", result)
					}

					// Neither an output, a temporary nor a signature entry of the changed file remains.
					entries, err := os.ReadDir(outputs)
					if err != nil || len(entries) != target.targets {
						t.Errorf("outputs = %v, %v, want %d", entries, err, target.targets)
					}
					if entry, status, err := signature.Read(changed.Path); status == signature.Fresh || len(entry.SHA256) != 0 {
						t.Errorf("signature entry = %+v, %v, %v, want none", entry, status, err)
					}
				})
			}
		}
	}
}
