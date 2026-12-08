package files

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// keepFixture records three copies of the same content, two of them with the same name, and returns
// the Keep request for the survivor keep.txt, its group's seed and the Files of the other two.
func keepFixture(t *testing.T, f *fixture) (library.IdenticalScope, *entity.KeepIdenticalRequest, int64, []int64) {
	t.Helper()
	return keepFixtureNamed(t, f, "x/same.txt", "y/same.txt")
}

// keepFixtureNamed is keepFixture with the two removed copies at the given paths.
func keepFixtureNamed(t *testing.T, f *fixture, first, second string) (library.IdenticalScope, *entity.KeepIdenticalRequest, int64, []int64) {
	t.Helper()
	ctx := context.Background()
	hash := sha256.Sum256([]byte("same content"))
	signature, err := entity.NewFileSignature(hash[:], int64(len("same content")))
	require.NoError(t, err)
	tracker := executor.NewTracker()
	var ids []int64
	for _, name := range []string{"keep.txt", first, second} {
		f.write(t, name, "same content")
		file := &library.File{Name: path.Base(name), Kind: entity.FileKind_FILE_KIND_REGULAR}
		if name != "keep.txt" {
			file.Name = path.Dir(name) + "-" + file.Name
		}
		require.NoError(t, f.exe.Lib().SaveFile(ctx, file))
		full := filepath.Join(f.root, name)
		// The Executor's Lstat carries the Linux birth time its tracking keys include; os.Lstat does not.
		info, err := executor.Lstat(full)
		require.NoError(t, err)
		require.NoError(t, f.libDB.Create(&library.FileLocation{FileID: file.ID, LocationID: f.location.ID, Path: name,
			Size: info.Size(), Mode: uint32(info.Mode()), MtimeNS: info.ModTime().UnixNano(), Signature: signature}).Error)
		for _, key := range tracker.Observe(full, info) {
			key.FileID = file.ID
			require.NoError(t, f.libDB.Create(key).Error)
		}
		ids = append(ids, file.ID)
	}
	scope := library.IdenticalScope{Source: library.IdenticalLocations, Roots: []library.IdenticalRoot{{LocationID: f.location.ID}}}
	snapshot, err := f.exe.Lib().OpenIdenticalSnapshot(ctx, scope)
	require.NoError(t, err)
	defer func() { require.NoError(t, snapshot.Close()) }()
	group, err := snapshot.Group(strconv.FormatInt(ids[0], 10))
	require.NoError(t, err)
	return scope, &entity.KeepIdenticalRequest{GroupId: group.ID, Fingerprint: group.Fingerprint,
		Keep: &entity.FileOperationRef{Target: &entity.FileOperationRef_Location{Location: &entity.LocationEntryRef{LocationId: f.location.ID, Path: "keep.txt"}}}}, ids[0], ids[1:]
}

func TestKeepIdenticalMovesBatchToOneTrashContainer(t *testing.T) {
	// One batch shares a new container; an equal name takes the next numbered name inside it.
	f := setup(t)
	ctx := context.Background()
	scope, req, seed, removed := keepFixture(t, f)
	before, err := f.exe.Lib().GetLocation(ctx, f.location.ID)
	require.NoError(t, err)
	stream := &operationStream{ctx: ctx}
	require.NoError(t, KeepIdentical(f.exe, scope, seed, req, stream))
	require.True(t, stream.summary().Completed)
	require.EqualValues(t, 2, stream.summary().SucceededCount)
	var targets []string
	for _, update := range stream.updates {
		if update.Entry != nil {
			targets = append(targets, update.Entry.TargetPath)
		}
	}
	require.Len(t, targets, 2)
	require.Equal(t, path.Dir(targets[0]), path.Dir(targets[1]))
	require.True(t, library.IsLocationTrashContent(targets[0]))
	require.ElementsMatch(t, []string{"same.txt", "same.1.txt"}, []string{path.Base(targets[0]), path.Base(targets[1])})
	for _, target := range targets {
		require.FileExists(t, filepath.Join(f.root, target))
	}
	require.FileExists(t, filepath.Join(f.root, "keep.txt"))

	// The batch retires the moved copies' originals and publishes one Location revision.
	for _, id := range removed {
		original, err := readOriginal(ctx, f.exe.Lib(), id)
		require.NoError(t, err)
		require.Nil(t, original)
	}
	after, err := f.exe.Lib().GetLocation(ctx, f.location.ID)
	require.NoError(t, err)
	require.Greater(t, after.Revision, before.Revision)
}

func TestKeepIdenticalLetsTheFilesystemDecideEqualNames(t *testing.T) {
	// On a case-insensitive filesystem names that differ only in case are equal: the second copy
	// takes the next numbered name instead of failing.
	f := setup(t)
	probe := filepath.Join(f.root, "Case-Probe")
	require.NoError(t, os.WriteFile(probe, nil, 0o644))
	if _, err := os.Lstat(filepath.Join(f.root, "case-probe")); err != nil {
		t.Skip("the temporary filesystem is case-sensitive")
	}
	require.NoError(t, os.Remove(probe))
	ctx := context.Background()
	scope, req, seed, _ := keepFixtureNamed(t, f, "x/Same.txt", "y/same.txt")
	stream := &operationStream{ctx: ctx}
	require.NoError(t, KeepIdentical(f.exe, scope, seed, req, stream))
	require.EqualValues(t, 2, stream.summary().SucceededCount)
	require.Zero(t, stream.summary().FailedCount)
}

func TestKeepIdenticalPublicationFailureLeavesBatchPending(t *testing.T) {
	// A failed batch publication keeps the moved copies and their originals and reports both pending.
	f := setup(t)
	ctx := context.Background()
	scope, req, seed, removed := keepFixture(t, f)
	require.NoError(t, f.libDB.Callback().Update().Before("gorm:update").Register("reject-keep-publication", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*library.Location); ok {
			tx.AddError(errors.New("injected metadata failure"))
		}
	}))
	stream := &operationStream{ctx: ctx}
	require.NoError(t, KeepIdentical(f.exe, scope, seed, req, stream))
	require.True(t, stream.summary().Completed)
	require.EqualValues(t, 2, stream.summary().PublicationPendingCount)
	for _, update := range stream.updates {
		if update.Entry != nil {
			require.FileExists(t, filepath.Join(f.root, update.Entry.TargetPath))
			require.Contains(t, update.Entry.Error, "Library publication failed")
		}
	}
	for _, id := range removed {
		original, err := readOriginal(ctx, f.exe.Lib(), id)
		require.NoError(t, err)
		require.NotNil(t, original)
	}
}
