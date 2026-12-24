package transfer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/internal/fileio"
)

func TestMetadataThatDoesNotFitFailsItsFileAlone(t *testing.T) {
	// A filesystem answers ENOSPC to an extended attribute above its own limit, however empty it is. That
	// file fails for its metadata, and no other file takes the device for full.
	const files = 40
	for name, target := range map[string]Option{"random": SetToDevice(DeviceThreads(1)), "linear": SetToDevice(LinearDevice(true))} {
		for _, refusal := range []error{syscall.ENOSPC, syscall.E2BIG} {
			t.Run(fmt.Sprintf("%s/%v", name, refusal), func(t *testing.T) {
				sources, outputs := t.TempDir(), t.TempDir()
				items := make([]Item, files)
				for i := range items {
					base := fmt.Sprintf("file-%02d", i)
					items[i] = &SimpleJob{Path: writeSourceFile(t, sources, base, []byte("content")), Dsts: []string{filepath.Join(outputs, base)}}
				}
				refused := items[1].(*SimpleJob)
				mode := os.FileMode(0o600)
				if err := os.Chmod(refused.Path, mode); err != nil {
					t.Fatal(err)
				}
				restore := withFS(fsHooks{restore: func(path string, info *stat) error {
					if info.mode == mode {
						return fmt.Errorf("write xattr fail, %w", &os.PathError{Op: "setxattr", Path: path, Err: refusal})
					}
					return info.restore(path)
				}})
				onResults, snapshot := collectResults()
				if err := runStream(context.Background(), onResults, items, target, restore, SetFromDevice(DeviceThreads(1)),
					WithLogger(benchmarkLogger), WithHashPolicy(HashRead)); err != nil {
					t.Fatal(err)
				}

				// The refused file says what did not fit, and not that the device is full.
				results := resultsByItem(t, snapshot())
				if len(results) != files {
					t.Fatalf("results = %d, want %d", len(results), files)
				}
				err := results[refused].Targets[0].Err
				if !errors.Is(err, ErrTargetMetadata) || errors.Is(err, ErrTargetNoSpace) || errors.Is(err, syscall.ENOSPC) {
					t.Errorf("refused file = %v, want %v alone", err, ErrTargetMetadata)
				}
				if _, err := os.Stat(refused.Dsts[0]); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the refused file was published, %v", err)
				}
				for _, item := range items {
					if result := results[item]; item != refused && (result.Err != nil || result.Targets[0].Err != nil) {
						t.Errorf("%s was not written, %v, %v", item.Source(), result.Err, result.Targets[0].Err)
					}
				}
			})
		}
	}
}

func TestEndedTargetGivesItsOwnReasonToLaterFiles(t *testing.T) {
	// A device that takes no more files refuses the later ones for that alone: neither the path of the file that
	// ended it nor the failure of that file's source is theirs.
	for refusal, reason := range map[error]error{syscall.EROFS: ErrTargetDropToReadonly, syscall.ENOSPC: ErrTargetNoSpace} {
		for name, target := range map[string]Option{"random": SetToDevice(DeviceThreads(1)), "linear": SetToDevice(LinearDevice(true))} {
			t.Run(fmt.Sprintf("%v/%s", reason, name), func(t *testing.T) {
				sources, outputs := t.TempDir(), t.TempDir()
				first := &SimpleJob{Path: writeSourceFile(t, sources, "first", []byte("content")), Dsts: []string{filepath.Join(outputs, "first")}}
				later := &SimpleJob{Path: writeSourceFile(t, sources, "later", []byte("content")), Dsts: []string{filepath.Join(outputs, "later")}}
				refuse := withFS(fsHooks{commit: func(*fileio.Output, bool) error {
					return errors.Join(&os.PathError{Op: "write", Path: first.Dsts[0], Err: refusal}, ErrSourceRead)
				}})
				ended := make(chan struct{})
				var once sync.Once
				results := make(map[Item]Result)
				stream, err := NewStream(context.Background(), func(batch []Result) error {
					for _, result := range batch {
						results[result.Job] = result
					}
					once.Do(func() { close(ended) })
					return nil
				}, target, refuse, SetFromDevice(DeviceThreads(1)), WithLogger(benchmarkLogger))
				if err != nil {
					t.Fatal(err)
				}
				if err := stream.Submit(first); err != nil {
					t.Fatal(err)
				}
				<-ended

				// A linear target ends the feed, and a random one only refuses its own files.
				err = stream.Submit(later)
				if closeErr := stream.Close(); closeErr != nil {
					t.Fatalf("Close() = %v, want nil: an ended target is an item outcome", closeErr)
				}
				if name == "random" {
					err = results[later].Targets[0].Err
				}
				for _, other := range []error{ErrTargetNoSpace, ErrTargetDropToReadonly} {
					if errors.Is(err, other) != (other == reason) {
						t.Errorf("later file = %v, want %v alone", err, reason)
					}
				}
				if errors.Is(err, ErrSourceRead) || strings.Contains(err.Error(), outputs) {
					t.Errorf("later file = %v, which states the failure of the first one", err)
				}
			})
		}
	}
}
