//go:build linux || darwin

package apis

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor/executortest"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type identicalTestStream struct {
	grpc.ServerStream
	updates []*entity.FileOperationResult
	onSend  func(*entity.FileOperationResult)
}

func (s *identicalTestStream) Context() context.Context { return context.Background() }
func (s *identicalTestStream) Send(response *entity.KeepIdenticalResponse) error {
	update := response.Result
	if s.onSend != nil {
		s.onSend(update)
	}
	s.updates = append(s.updates, proto.Clone(update).(*entity.FileOperationResult))
	return nil
}

func TestIdenticalKeepAggregatesCrossLocationPartialFailure(t *testing.T) {
	// A later external failure cannot replay earlier Trash moves or remove the survivor.
	s, scope, dir := identicalFixture(t)
	ctx := context.Background()
	other := filepath.Join(filepath.Dir(dir), "other")
	require.NoError(t, os.Mkdir(other, 0755))
	locations := &locationService{api: s.api}
	created, err := locations.Create(ctx, &entity.CreateLocationRequest{Location: &entity.Location{Name: "Other", RootPath: other}})
	require.NoError(t, err)
	filename := filepath.Join(other, "last.txt")
	require.NoError(t, os.WriteFile(filename, []byte("same content"), 0644))
	cacheContentSignature(t, ctx, filename)
	admittedPage(t, locations, created.Location.Id)
	scope.Roots = append(scope.Roots, &entity.IdenticalRoot{LocationId: created.Location.Id})
	group, members := identicalGroupMembers(t, s, scope, 2)
	keep := members[0].Entry.Reference
	stream := &identicalTestStream{}
	stream.onSend = func(update *entity.FileOperationResult) {
		if len(stream.updates) == 0 {
			require.NoError(t, os.Remove(filename))
		}
	}
	require.NoError(t, s.KeepIdentical(&entity.KeepIdenticalRequest{Scope: scope, GroupId: group.Id, Fingerprint: group.Fingerprint, Keep: keep}, stream))
	result := stream.updates[len(stream.updates)-1].Summary
	require.True(t, result.Completed)
	require.Equal(t, int64(2), result.SucceededCount)
	require.Equal(t, int64(1), result.FailedCount)
	require.Zero(t, result.UnprocessedCount)
	require.FileExists(t, filepath.Join(dir, keep.GetLocation().Path))
}

// identicalGroupMembers finds the scope's first group and lists its members through the retained
// rows; limit counts rows including the group header, and zero takes the default page.
func identicalGroupMembers(t *testing.T, s *filesService, scope *entity.IdenticalScope, limit int32) (*entity.IdenticalGroup, []*entity.IdenticalMember) {
	t.Helper()
	ctx := context.Background()
	found, err := s.FindIdentical(ctx, &entity.FindIdenticalRequest{Scope: scope})
	require.NoError(t, err)
	defer s.CloseIdenticalResult(ctx, &entity.CloseIdenticalResultRequest{ResultId: found.ResultId})
	if found.GroupCount == 0 {
		return nil, nil
	}
	page, err := s.ListIdenticalRows(ctx, &entity.ListIdenticalRowsRequest{ResultId: found.ResultId, Limit: limit})
	require.NoError(t, err)
	var members []*entity.IdenticalMember
	for _, row := range page.Rows {
		if row.Member != nil {
			members = append(members, row.Member)
		}
	}
	return page.Rows[0].Group, members
}

func identicalFixture(t *testing.T) (*filesService, *entity.IdenticalScope, string) {
	t.Helper()
	api, locations, dir, id := admissionLocation(t)
	require.NoError(t, api.exe.AutoMigrate())
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		filename := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(filename, []byte("same content"), 0644))
		cacheContentSignature(t, context.Background(), filename)
	}
	admittedPage(t, locations, id)
	return &filesService{api: api}, &entity.IdenticalScope{Source: entity.IdenticalSource_IDENTICAL_SOURCE_LOCATIONS, Roots: []*entity.IdenticalRoot{{LocationId: id}}}, dir
}

func TestIdenticalKeepIncludesUnloadedMembersAndUsesTrash(t *testing.T) {
	// A one-row page must not limit the backend's complete Keep action.
	s, scope, dir := identicalFixture(t)
	group, members := identicalGroupMembers(t, s, scope, 2)
	require.Len(t, members, 1, "the page holds one member of three")
	keep := members[0].Entry.Reference
	stream := &identicalTestStream{}
	require.NoError(t, s.KeepIdentical(&entity.KeepIdenticalRequest{Scope: scope, GroupId: group.Id, Fingerprint: group.Fingerprint, Keep: keep}, stream))
	result := stream.updates[len(stream.updates)-1].Summary
	require.True(t, result.Completed)
	require.Equal(t, int64(2), result.SucceededCount)
	require.Zero(t, result.FailedCount)
	for _, update := range stream.updates {
		if update.Entry != nil {
			require.NotNil(t, update.Entry.FileId)
			require.Positive(t, update.Entry.GetFileId())
		}
	}
	require.FileExists(t, filepath.Join(dir, keep.GetLocation().Path))
	var trashFiles int
	require.NoError(t, filepath.WalkDir(filepath.Join(dir, ".trash"), func(_ string, item os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !item.IsDir() && (item.Name() == "a.txt" || item.Name() == "b.txt" || item.Name() == "c.txt") {
			trashFiles++
		}
		return nil
	}))
	require.Equal(t, 2, trashFiles)
}

func TestIdenticalKeepRejectsChangedSurvivorBeforeAnyRemoval(t *testing.T) {
	s, scope, dir := identicalFixture(t)
	group, members := identicalGroupMembers(t, s, scope, 0)
	keep := members[0].Entry.Reference
	require.NoError(t, os.WriteFile(filepath.Join(dir, keep.GetLocation().Path), []byte("changed"), 0644))
	stream := &identicalTestStream{}
	require.Error(t, s.KeepIdentical(&entity.KeepIdenticalRequest{Scope: scope, GroupId: group.Id, Fingerprint: group.Fingerprint, Keep: keep}, stream))
	require.Empty(t, stream.updates)
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		require.FileExists(t, filepath.Join(dir, name))
	}
}

func TestIdenticalMergeValidatesTargetAndFingerprint(t *testing.T) {
	s, _, _ := identicalFixture(t)
	ctx := context.Background()
	scope := &entity.IdenticalScope{Source: entity.IdenticalSource_IDENTICAL_SOURCE_LIBRARY}
	group, members := identicalGroupMembers(t, s, scope, 2)
	target := members[0].Entry.Reference.GetFileId()
	_, err := s.MergeIdentical(ctx, &entity.MergeIdenticalRequest{Scope: scope, GroupId: group.Id, Fingerprint: "stale", TargetFileId: target})
	require.Error(t, err)
	_, err = s.MergeIdentical(ctx, &entity.MergeIdenticalRequest{Scope: scope, GroupId: group.Id, Fingerprint: group.Fingerprint, TargetFileId: 999999})
	require.Error(t, err)
	merged, err := s.MergeIdentical(ctx, &entity.MergeIdenticalRequest{Scope: scope, GroupId: group.Id, Fingerprint: group.Fingerprint, TargetFileId: target})
	require.NoError(t, err)
	require.Equal(t, int64(2), merged.RemovedFileCount)
	remaining, _ := identicalGroupMembers(t, s, scope, 0)
	require.Nil(t, remaining)
}

func TestIdenticalKeepRejectsStaleComponent(t *testing.T) {
	// A newly admitted peer invalidates the selected group's fingerprint before physical removal.
	s, scope, dir := identicalFixture(t)
	group, members := identicalGroupMembers(t, s, scope, 0)
	filename := filepath.Join(dir, "new.txt")
	require.NoError(t, os.WriteFile(filename, []byte("same content"), 0644))
	cacheContentSignature(t, context.Background(), filename)
	admittedPage(t, &locationService{api: s.api}, scope.Roots[0].LocationId)
	stream := &identicalTestStream{}
	err := s.KeepIdentical(&entity.KeepIdenticalRequest{Scope: scope, GroupId: group.Id,
		Fingerprint: group.Fingerprint, Keep: members[0].Entry.Reference}, stream)
	require.Equal(t, codes.Aborted, status.Code(StatusError(err)))
	require.Empty(t, stream.updates)
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "new.txt"} {
		require.FileExists(t, filepath.Join(dir, name))
	}
}

func TestIdenticalMemberObservationRejectsMetadataPreservingReplacement(t *testing.T) {
	// Native evidence detects a replaced inode without rehashing or trusting size and time alone.
	s, scope, dir := identicalFixture(t)
	executortest.SkipWithoutNativeIdentity(t, dir)
	ctx := context.Background()
	found, err := s.FindIdentical(ctx, &entity.FindIdenticalRequest{Scope: scope})
	require.NoError(t, err)
	defer s.CloseIdenticalResult(ctx, &entity.CloseIdenticalResultRequest{ResultId: found.ResultId})
	members := func() []*entity.IdenticalMember {
		page, err := s.ListIdenticalRows(ctx, &entity.ListIdenticalRowsRequest{ResultId: found.ResultId})
		require.NoError(t, err)
		var result []*entity.IdenticalMember
		for _, row := range page.Rows {
			if row.Member != nil {
				result = append(result, row.Member)
			}
		}
		return result
	}
	before := members()
	require.Len(t, before, 3)
	for _, member := range before {
		require.NotEmpty(t, member.Entry.Operations)
	}

	// Preserve length, mode and timestamps on a new inode; the recorded original remains historical.
	filename := filepath.Join(dir, "a.txt")
	info, err := os.Stat(filename)
	require.NoError(t, err)
	require.NoError(t, os.Rename(filename, filename+".old"))
	require.NoError(t, os.WriteFile(filename, []byte("diff content"), info.Mode()))
	require.NoError(t, os.Chtimes(filename, info.ModTime(), info.ModTime()))

	after := members()
	require.Len(t, after, 3)
	for _, member := range after {
		if member.Entry.Name == "a.txt" {
			require.Empty(t, member.Entry.Operations, "a changed original is not an actionable member")
			continue
		}
		require.NotEmpty(t, member.Entry.Operations)
	}
}
