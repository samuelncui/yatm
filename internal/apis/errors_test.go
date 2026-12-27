package apis_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/samuelncui/yatm/internal/apis"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/files"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestErrorInterceptorsMapSentinelsAndKeepStatuses(t *testing.T) {
	// Unary and stream handlers share one mapping; existing statuses are never rewritten.
	created := status.Error(codes.OutOfRange, "created deep inside")
	tests := []struct {
		name    string
		err     error
		code    codes.Code
		message string
	}{
		{name: "sentinel", err: executor.ErrJobNotFound, code: codes.NotFound, message: executor.ErrJobNotFound.Error()},
		{name: "wrapped sentinel", err: fmt.Errorf("get job failed, id=7, %w", executor.ErrJobNotFound), code: codes.NotFound,
			message: "get job failed, id=7, job not found"},
		{name: "invalid request", err: fmt.Errorf("%w: log cursor must not be negative", executor.ErrInvalidRequest), code: codes.InvalidArgument,
			message: "invalid request: log cursor must not be negative"},
		{name: "invalid device input", err: fmt.Errorf("%w: inspect Tape device is empty", devicepkg.ErrInvalidInput), code: codes.InvalidArgument,
			message: "invalid request: inspect Tape device is empty"},
		{name: "Location root taken", err: fmt.Errorf("%w, root_path=%q", library.ErrLocationRootTaken, "/data"), code: codes.Aborted,
			message: `another Location has this root path, root_path="/data"`},
		{name: "merging Location files", err: files.ErrMergeFilesLocation, code: codes.InvalidArgument},
		{name: "copying Location files", err: files.ErrCopyLocation, code: codes.InvalidArgument},
		{name: "copying a File without a saved version", err: files.ErrNoSavedVersion, code: codes.FailedPrecondition},
		{name: "invalid Library page", err: fmt.Errorf("list Tags failed, %w, cursor is truncated", library.ErrInvalidPage), code: codes.InvalidArgument,
			message: "list Tags failed, invalid page, cursor is truncated"},
		{name: "status", err: created, code: codes.OutOfRange, message: "created deep inside"},
		{name: "wrapped status", err: fmt.Errorf("refresh failed: %w", created), code: codes.OutOfRange},
		{name: "status beside sentinel", err: errors.Join(created, library.ErrLocationUnverified), code: codes.OutOfRange},
		{name: "unknown", err: errors.New("plain failure"), code: codes.Unknown, message: "plain failure"},
		{name: "sentinel with a user text", err: fmt.Errorf("start failed, %w", executor.ErrSeriesBusy), code: codes.FailedPrecondition,
			message: "Another Job writes this Media series now. Start again when that Job ends.\nDetails: start failed, Media series is being written"},
		{name: "unknown with a user text", err: usertext.With(errors.New("plain failure"), "Do this."), code: codes.Unknown, message: "Do this.\nDetails: plain failure"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, unary := apis.UnaryServerInterceptor(context.Background(), nil, &grpc.UnaryServerInfo{},
				func(context.Context, any) (any, error) { return nil, test.err })
			stream := apis.StreamServerInterceptor(nil, nil, &grpc.StreamServerInfo{},
				func(any, grpc.ServerStream) error { return test.err })
			for _, err := range []error{unary, stream} {
				require.Equal(t, test.code, status.Code(err))
				if test.message != "" {
					require.Equal(t, test.message, status.Convert(err).Message())
				}
			}
		})
	}
	_, err := apis.UnaryServerInterceptor(context.Background(), nil, &grpc.UnaryServerInfo{},
		func(context.Context, any) (any, error) { return nil, nil })
	require.NoError(t, err)
}
