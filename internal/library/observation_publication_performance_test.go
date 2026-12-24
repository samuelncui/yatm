package library

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// BenchmarkPublishObservations measures publishing one large live selection of a Location on a WAL
// Catalog: admitting it as new originals, publishing it again unchanged, with changed metadata and
// with every 32nd File relocated, and finally moving its directory as one file operation. Each case
// starts from the state the previous one left, so run them all, in order, with -benchtime=1x.
func BenchmarkPublishObservations(b *testing.B) {
	ctx := context.Background()
	count := observationPublicationPerfCount()
	lib, location := newObservationPublicationPerfFixture(b)
	var ids []int64
	// manifest yields the selection in path order; relocated entries move from f to g names.
	manifest := func(mtime int64, relocated func(int) bool) ObservationManifest {
		return func(_ context.Context, yield func(*ObservedEntry) error) error {
			for _, moved := range []bool{false, true} {
				for i := 0; i < count; i++ {
					if relocated(i) != moved {
						continue
					}
					entry := observationPublicationPerfEntry(b, i, mtime, ids)
					if moved {
						entry.Path = fmt.Sprintf("selected/g%07d", i)
					}
					if err := yield(entry); err != nil {
						return err
					}
				}
			}
			return nil
		}
	}
	none := func(int) bool { return false }
	run := func(name string, publish func() error) {
		b.Run(fmt.Sprintf("%s-%d", name, count), func(b *testing.B) {
			iterations := 0
			b.ReportAllocs()
			for b.Loop() {
				if iterations != 0 {
					b.Fatal("publication measurements require -benchtime=1x")
				}
				iterations++
				require.NoError(b, publish())
			}
		})
	}

	run("new", func() error {
		_, err := lib.PublishSelectedObservations(ctx, location.ID, manifest(1, none), nil)
		return err
	})
	// Later cases carry the File IDs a Scan's matching would supply.
	for after := (*FileLocation)(nil); ; {
		page, err := lib.LocationOriginalsPage(ctx, location.ID, after, 1000)
		require.NoError(b, err)
		for _, original := range page {
			ids = append(ids, original.FileID)
		}
		if len(page) < 1000 {
			break
		}
		after = page[len(page)-1]
	}
	require.Len(b, ids, count)
	run("unchanged", func() error {
		_, err := lib.PublishSelectedObservations(ctx, location.ID, manifest(1, none), nil)
		return err
	})
	run("changed", func() error {
		_, err := lib.PublishSelectedObservations(ctx, location.ID, manifest(2, none), nil)
		return err
	})
	run("relocated", func() error {
		_, err := lib.PublishSelectedObservations(ctx, location.ID, manifest(2, func(i int) bool { return i%32 == 0 }), nil)
		return err
	})
	run("move", func() error {
		return lib.PublishFileOperation(ctx, &FileOperation{LocationID: location.ID,
			Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE, SourcePath: "selected", TargetPath: "moved"})
	})
}

func observationPublicationPerfEntry(b *testing.B, index int, mtime int64, ids []int64) *ObservedEntry {
	hash := sha256.Sum256([]byte(strconv.Itoa(index)))
	size := int64(4096 + int(hash[0]))
	signature, err := entity.NewFileSignature(hash[:], size)
	require.NoError(b, err)
	entry := &ObservedEntry{Path: fmt.Sprintf("selected/f%07d", index), Size: size, Mode: 0644, MtimeNS: mtime, Signature: signature}
	if ids != nil {
		entry.FileID = ids[index]
	}
	return entry
}

// observationPublicationPerfCount is 100,000 originals for routine runs;
// YATM_OBSERVATION_PUBLICATION_PERF_COUNT sets a larger confirmation run.
func observationPublicationPerfCount() int {
	if count, err := strconv.Atoi(os.Getenv("YATM_OBSERVATION_PUBLICATION_PERF_COUNT")); err == nil && count > 0 {
		return count
	}
	return 100000
}

func newObservationPublicationPerfFixture(b *testing.B) (*Library, *Location) {
	b.Helper()
	catalog, err := resource.OpenCatalog("sqlite", filepath.Join(b.TempDir(), "catalog.db"), func(*gorm.DB) error { return nil })
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, catalog.Close()) })
	catalog.Write.Logger = logger.Discard
	catalog.Read.Logger = logger.Discard
	lib := NewWithCatalog(catalog.Write, catalog.Read, nil)
	require.NoError(b, lib.PrepareTemporary(b.TempDir()))
	require.NoError(b, lib.AutoMigrate())
	location := &Location{Name: "Daily", ExecutorID: "local", RootPath: filepath.Join(b.TempDir(), "source")}
	require.NoError(b, lib.CreateLocation(context.Background(), location))
	return lib, location
}
