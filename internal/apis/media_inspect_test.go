package apis_test

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/apis"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/disc/disctest"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestMediaInspectTapePrefersDeviceBarcodeAndReturnsLibraryStats(t *testing.T) {
	// Simulate only barcode inspection; no physical Tape device is opened.
	ctx := context.Background()
	root := t.TempDir()
	executorDB := resourcetest.OpenCatalog(t)
	libraryDB := resourcetest.OpenCatalog(t)
	lib := library.New(libraryDB)
	require.NoError(t, lib.AutoMigrate())
	readInfo := filepath.Join(root, "read-info")
	require.NoError(t, os.WriteFile(readInfo, []byte("#!/bin/sh\nset -eu\nprintf '%s\\n' '{\"barcode\":\"ABC001\"}' > \"$OUT\"\n"), 0o755))
	exe := executor.New(executorDB, lib, nil, []string{"/dev/nst0"}, executor.Paths{Work: filepath.Join(root, "work")}, executor.Scripts{Tapes: devicepkg.TapeScripts{ReadInfo: readInfo}}, nil)
	require.NoError(t, exe.AutoMigrate())
	api := apis.New(lib, exe, nil)

	// Publish inventory facts for the barcode returned by the script.
	hash := sha256.Sum256([]byte("fixture"))
	written := time.Unix(20, 123456789)
	order := make([]byte, 17)
	order[0] = 'b'
	media, err := lib.CommitMedia(ctx, &library.Media{
		Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ABC001", Name: "fixture",
		Profile:     entity.NewTapeProfile(nil, ""),
		CreatedAtNS: 10_123_456_789,
	}, func(_ context.Context, yield func(*library.MediaFile) error) error {
		return yield(&library.MediaFile{
			Path: "file.txt", Size: 7, Mode: 0o644, WriteTime: written, Hash: hash[:],
			StorageMetadata: (&entity.LtfsMetadata{Extents: []*entity.LtfsExtent{{
				Partition: "b", StartBlock: 1, ByteCount: 7,
			}}}).Pack(),
		})
	})
	require.NoError(t, err)

	// Observed identity wins over a caller fallback and resolves the matching catalog statistics.
	fallback := "ZZZ999"
	request := &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0", Identity: &fallback}
	reply, err := entity.NewMediaServiceClient(domainConnection(t, api)).Inspect(ctx, request)
	require.NoError(t, err)
	require.Equal(t, "ABC001", reply.Identity)
	require.NotNil(t, reply.Profile.GetTape())
	require.NotNil(t, reply.Media)
	require.Equal(t, media.ID, reply.Media.Id)
	require.EqualValues(t, 10_123_456_789, reply.Media.CreatedAtNs)
	require.NotNil(t, reply.Media.Profile.GetTape().GetLtfs())
	require.Equal(t, int64(1), reply.FileCount)
	require.NotNil(t, reply.LastWrittenAtNs)
	require.Equal(t, written.UnixNano(), *reply.LastWrittenAtNs)
}

func TestMediaInspectTapeUsesManualBarcodeWhenDeviceHasNone(t *testing.T) {
	// An isolated inspection script reports no physical barcode.
	ctx := context.Background()
	root := t.TempDir()
	executorDB := resourcetest.OpenCatalog(t)
	libraryDB := resourcetest.OpenCatalog(t)
	lib := library.New(libraryDB)
	require.NoError(t, lib.AutoMigrate())
	readInfo := filepath.Join(root, "read-info")
	require.NoError(t, os.WriteFile(readInfo, []byte("#!/bin/sh\nset -eu\nprintf '%s\\n' '{\"barcode\":\"\"}' > \"$OUT\"\n"), 0o755))
	exe := executor.New(executorDB, lib, nil, []string{"/dev/nst0"}, executor.Paths{Work: filepath.Join(root, "work")}, executor.Scripts{Tapes: devicepkg.TapeScripts{ReadInfo: readInfo}}, nil)
	require.NoError(t, exe.AutoMigrate())
	api := apis.New(lib, exe, nil)

	// Read-only inspection may show a normalized caller fallback without inventing Media metadata.
	barcode := "abc001"
	request := &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0", Identity: &barcode}
	reply, err := entity.NewMediaServiceClient(domainConnection(t, api)).Inspect(ctx, request)
	require.NoError(t, err)
	require.Equal(t, "ABC001", reply.Identity)
	require.Nil(t, reply.Media)
	require.Nil(t, reply.LastWrittenAtNs)
}

// discInspectAPI serves an executor whose only Disc device is the given image or path, identified by
// the disc_info stand-in.
func discInspectAPI(t *testing.T, device string) (*library.Library, entity.MediaServiceClient, *executor.Executor) {
	t.Helper()
	return discInspectAPIWith(t, device, disctest.DiscInfo(t))
}

func discInspectAPIWith(t *testing.T, device, discInfo string) (*library.Library, entity.MediaServiceClient, *executor.Executor) {
	t.Helper()
	db := resourcetest.OpenCatalog(t)
	lib := library.New(resourcetest.OpenCatalog(t))
	require.NoError(t, lib.AutoMigrate())
	exe := executor.NewWithCatalog(db, db, lib, nil, nil, []string{device}, executor.Paths{Work: t.TempDir()}, executor.Scripts{Discs: devicepkg.DiscScripts{Info: discInfo}}, nil)
	require.NoError(t, exe.AutoMigrate())
	return lib, entity.NewMediaServiceClient(domainConnection(t, apis.New(lib, exe, nil))), exe
}

func TestMediaInspectDiscReturnsFactsAndExistingMedia(t *testing.T) {
	ctx := context.Background()
	image := disctest.WriteDisc(t, "2024-03-04-05-06-07-08", "PHOTOS")
	lib, client, _ := discInspectAPI(t, image)
	request := &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: " " + image + " "}

	// A disc not yet in the Library reports its label and its UUID as the identity only.
	reply, err := client.Inspect(ctx, request)
	require.NoError(t, err)
	require.Equal(t, "PHOTOS", reply.Profile.GetLabel())
	identity := reply.Identity
	require.Equal(t, "2024-03-04-05-06-07-08", identity)
	require.Nil(t, reply.Media)
	require.Nil(t, reply.LastWrittenAtNs)

	// Once a Disc with that identity exists, the reply carries it with its file facts.
	stored, err := lib.CreateMedia(ctx, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_DISC, Identity: identity, Name: "photos", Profile: reply.Profile})
	require.NoError(t, err)
	reply, err = client.Inspect(ctx, request)
	require.NoError(t, err)
	require.NotNil(t, reply.Media)
	require.Equal(t, stored.ID, reply.Media.Id)
	require.Equal(t, entity.MediaKind_MEDIA_KIND_DISC, reply.Media.Kind)
	require.Equal(t, int64(0), reply.FileCount)
}

func TestMediaInspectDiscWithoutUUIDReturnsFactsWithoutIdentity(t *testing.T) {
	image := disctest.WriteDisc(t, "", "NOUUID")
	_, client, _ := discInspectAPI(t, image)

	reply, err := client.Inspect(context.Background(), &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: image})
	require.NoError(t, err)
	require.Empty(t, reply.Identity)
	require.Equal(t, "NOUUID", reply.Profile.GetLabel())
	require.Nil(t, reply.Media)
}

func TestMediaInspectDiscRejectsUnusableTargets(t *testing.T) {
	ctx := context.Background()
	image := disctest.WriteDisc(t, "2024-03-04-05-06-07-08", "BUSY")
	info, hold := holdableScript(t, disctest.DiscInfo(t))
	_, client, _ := discInspectAPIWith(t, image, info)

	// A busy device reports busy instead of waiting.
	release := hold.hold(t, func() error {
		_, err := client.Inspect(ctx, &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: image})
		return err
	})
	_, err := client.Inspect(ctx, &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: image})
	require.ErrorContains(t, err, "inspect Disc device is busy")
	require.NoError(t, release())
	_, err = client.Inspect(ctx, &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: image})
	require.NoError(t, err)

	// Unconfigured and empty device names fail without reading anything.
	_, err = client.Inspect(ctx, &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: "/dev/other"})
	require.ErrorContains(t, err, "Disc device is not configured")
	_, err = client.Inspect(ctx, &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: "  "})
	require.ErrorContains(t, err, "inspect Disc device is empty")
}

func TestMediaInspectDiscReportsReadFailures(t *testing.T) {
	// A drive whose disc_info script fails, as the bundled one does without a readable disc, is an error.
	failing := filepath.Join(t.TempDir(), "disc_info")
	require.NoError(t, os.WriteFile(failing, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	missing := filepath.Join(t.TempDir(), "missing")
	_, client, _ := discInspectAPIWith(t, missing, failing)
	_, err := client.Inspect(context.Background(), &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: missing})
	require.ErrorContains(t, err, "inspect Disc failed")
}

func TestMediaInspectEmptyDeviceIsInvalidArgumentForEveryKind(t *testing.T) {
	// Every kind reports an empty device name as invalid input before it reads anything.
	db := resourcetest.OpenCatalog(t)
	lib := library.New(resourcetest.OpenCatalog(t))
	require.NoError(t, lib.AutoMigrate())
	exe := executor.NewWithCatalog(db, db, lib, nil, []string{"/dev/nst0"}, []string{os.DevNull}, executor.Paths{Work: t.TempDir()}, executor.Scripts{}, nil)
	client := entity.NewMediaServiceClient(domainConnection(t, apis.New(lib, exe, nil)))

	for _, kind := range []entity.MediaKind{entity.MediaKind_MEDIA_KIND_TAPE, entity.MediaKind_MEDIA_KIND_DISC, entity.MediaKind_MEDIA_KIND_VOLUME} {
		_, err := client.Inspect(context.Background(), &entity.InspectMediaRequest{Kind: kind, Device: " "})
		require.Equal(t, codes.InvalidArgument, status.Code(err), kind.String())
		require.ErrorContains(t, err, "device is empty", kind.String())
	}
}

func TestMediaInspectDiscDefaultNameNeedsAValidLabel(t *testing.T) {
	// A burn uses a suggested name only when it is a valid volume label, so Inspect reports the same default.
	for _, test := range []struct{ name, suggested, want string }{
		{"valid label", "Family Photos", "Family Photos"},
		{"label over 32 bytes", strings.Repeat("a", 33), "2024-03-04-05-06-07-08"},
	} {
		t.Run(test.name, func(t *testing.T) {
			image := disctest.WriteDiscSuggesting(t, "2024-03-04-05-06-07-08", "PHOTOS", test.suggested)
			_, client, _ := discInspectAPI(t, image)
			reply, err := client.Inspect(context.Background(), &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: image})
			require.NoError(t, err)
			require.Equal(t, test.want, reply.DefaultName)
		})
	}
}
