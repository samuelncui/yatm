package apis_test

import (
	"context"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestLibraryPagedReadsRejectMalformedBounds(t *testing.T) {
	// A page limit or cursor the Library refuses is the caller's to correct, whichever read takes it.
	ctx := context.Background()
	conn := domainConnection(t, newContentFixture(t).api)
	files, tags, locations := entity.NewFilesServiceClient(conn), entity.NewLibraryServiceClient(conn), entity.NewLocationServiceClient(conn)
	signature := []byte("content")
	for name, call := range map[string]func() error{
		"Tag limit below range": func() error {
			_, err := tags.ListTags(ctx, &entity.ListTagsRequest{Limit: proto.Int64(-1)})
			return err
		},
		"Tag limit above range": func() error {
			_, err := tags.ListTags(ctx, &entity.ListTagsRequest{Limit: proto.Int64(501)})
			return err
		},
		"Tag prefix above range": func() error {
			_, err := tags.ListTags(ctx, &entity.ListTagsRequest{Prefix: proto.String(strings.Repeat("a", 129))})
			return err
		},
		"Tag cursor": func() error {
			_, err := tags.ListTags(ctx, &entity.ListTagsRequest{Cursor: proto.String("not-a-cursor")})
			return err
		},
		"Library search limit above range": func() error {
			_, err := files.Search(ctx, &entity.SearchFilesRequest{Directory: fileRef(0), Limit: 501})
			return err
		},
		"Library search cursor": func() error {
			_, err := files.Search(ctx, &entity.SearchFilesRequest{Directory: fileRef(0), Cursor: "not-a-cursor"})
			return err
		},
		"version after_id": func() error {
			_, err := files.ListVersions(ctx, &entity.ListFileVersionsRequest{FileId: 1, AfterId: -1})
			return err
		},
		"copy after_id": func() error {
			_, err := files.ListCopies(ctx, &entity.ListContentCopiesRequest{Signature: signature, AfterId: -1})
			return err
		},
		"duplicate after_file_id": func() error {
			_, err := files.ListDuplicates(ctx, &entity.ListContentDuplicatesRequest{Signature: signature, AfterFileId: -1})
			return err
		},
		"Location after_id": func() error {
			_, err := locations.List(ctx, &entity.ListLocationsRequest{AfterId: -1})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := call()
			require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
		})
	}
}
