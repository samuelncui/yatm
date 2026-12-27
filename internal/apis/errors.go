package apis

import (
	"context"
	"errors"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/files"
	"github.com/samuelncui/yatm/internal/library"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
)

// statusCodes maps domain sentinels to the gRPC codes every service returns for them.
var statusCodes = []struct {
	err  error
	code codes.Code
}{
	{executor.ErrAccessExcluded, codes.PermissionDenied},
	{library.ErrLocationConflict, codes.Aborted},
	{library.ErrLocationRootTaken, codes.Aborted},
	{library.ErrLocationUnverified, codes.FailedPrecondition},
	{settingspkg.ErrInvalid, codes.InvalidArgument},
	{settingspkg.ErrStored, codes.FailedPrecondition},
	{gorm.ErrRecordNotFound, codes.NotFound},
	{library.ErrFileNotFound, codes.NotFound},
	{library.ErrInvalidDirectory, codes.InvalidArgument},
	{library.ErrNotDirectory, codes.InvalidArgument},
	{library.ErrInvalidMediaName, codes.InvalidArgument},
	{library.ErrInvalidPage, codes.InvalidArgument},
	{library.ErrInvalidSeries, codes.InvalidArgument},
	{library.ErrSeriesHasMembers, codes.FailedPrecondition},
	{executor.ErrSeriesBusy, codes.FailedPrecondition},
	{executor.ErrJobNotFound, codes.NotFound},
	{executor.ErrInvalidRequest, codes.InvalidArgument},
	{devicepkg.ErrInvalidInput, codes.InvalidArgument},
	{executor.ErrMeasureExcluded, codes.FailedPrecondition},
	{files.ErrKeepNotMember, codes.InvalidArgument},
	{files.ErrMergeFilesLocation, codes.InvalidArgument},
	{files.ErrCopyLocation, codes.InvalidArgument},
	{files.ErrNoSavedVersion, codes.FailedPrecondition},
}

// StatusError maps a handler error to its gRPC status. An error that already carries a status,
// directly or wrapped with %w, keeps it; an unknown error is returned unchanged.
func StatusError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	for _, mapping := range statusCodes {
		if errors.Is(err, mapping.err) {
			return status.Error(mapping.code, usertext.Describe(err))
		}
	}
	if text := usertext.Describe(err); text != err.Error() {
		return status.Error(status.FromContextError(err).Code(), text)
	}
	return err
}

// UnaryServerInterceptor applies StatusError to every unary handler, including Job services, and
// runs a write to completion after its caller disconnects.
func UnaryServerInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if entity.WriteMethods[info.FullMethod] {
		var cancel context.CancelFunc
		ctx, cancel = detachWrite(ctx)
		defer cancel()
	}
	reply, err := handler(ctx, req)
	return reply, StatusError(err)
}

// StreamServerInterceptor applies StatusError to every streaming handler and runs a write to
// completion after its caller disconnects.
func StreamServerInterceptor(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if entity.WriteMethods[info.FullMethod] {
		ctx, cancel := detachWrite(stream.Context())
		defer cancel()
		stream = &writeStream{ServerStream: stream, ctx: ctx}
	}
	return StatusError(handler(srv, stream))
}
