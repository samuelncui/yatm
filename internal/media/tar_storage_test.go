package media

import (
	"context"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestTarStorageSnapshotsAndFinalValidation(t *testing.T) {
	// One real target owns its snapshot; callers cannot modify the receipt before or after finalization.
	device := newTarWritePositionDevice()
	options := tarTestOptions(t, false, 4096)
	options.Navigator, options.TapeFile = device, 3
	device.start.File, device.start.Object = 3, 3
	session, err := NewTarWriteSession(device, options)
	require.NoError(t, err)
	target, err := session.Target("member", 1)
	require.NoError(t, err)
	require.Nil(t, storageOf(target))
	writer, err := target.Content.Open(context.Background(), transfer.ContentMetadata{
		Info: tarWritePositionInfo{tarTestInfo{name: "member", size: 1}},
	})
	require.NoError(t, err)
	_, err = writeContent(writer, []byte{1})
	require.NoError(t, err)
	require.NoError(t, writer.Finish(nil, nil))
	staged := storageOf(target)
	require.EqualValues(t, 3, staged.Metadata.GetTar().TapeFile)
	require.Zero(t, staged.Metadata.GetTar().OffsetBytes)
	stored := storedOf(target)
	require.EqualValues(t, tarRawSize(1), *stored)
	changed := storageOf(target)
	changed.Metadata.GetTar().TapeFile = 99
	changed.Order[0] = 0xff
	require.True(t, proto.Equal(staged, storageOf(target)))
	result, err := session.Finalize(context.Background(), nil)
	require.NoError(t, err)
	require.Nil(t, result.Inventory)
	final, err := result.FinalizeStorage(staged, stored)
	require.NoError(t, err)
	require.NotNil(t, final)
	require.NotSame(t, staged, final)
	final.Metadata.GetTar().OffsetBytes++
	require.True(t, proto.Equal(staged, storageOf(target)))

	// Missing or contradictory input is distinct from a valid but unaccepted tail.
	for _, test := range []struct {
		name   string
		change func(*entity.StoragePosition) *entity.StoragePosition
		stored *int64
	}{
		{"absent", func(*entity.StoragePosition) *entity.StoragePosition { return nil }, stored},
		{"native", func(value *entity.StoragePosition) *entity.StoragePosition { value.Metadata = nil; return value }, stored},
		{"foreign archive", func(value *entity.StoragePosition) *entity.StoragePosition {
			value.Metadata.GetTar().TapeFile++
			value.Order = entity.TarStorageOrder(value.Metadata.GetTar())
			return value
		}, stored},
		{"wrong order", func(value *entity.StoragePosition) *entity.StoragePosition { value.Order = nil; return value }, stored},
		{"no stored size", func(value *entity.StoragePosition) *entity.StoragePosition { return value }, nil},
		{"empty member", func(value *entity.StoragePosition) *entity.StoragePosition { return value }, new(int64)},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := result.FinalizeStorage(test.change(proto.Clone(staged).(*entity.StoragePosition)), test.stored)
			require.Error(t, err)
		})
	}

	// A member that reaches one byte past the accepted records was not kept whole.
	beyond := int64(4097)
	final, err = result.FinalizeStorage(staged, &beyond)
	require.NoError(t, err)
	require.Nil(t, final)
}

func TestNativeStorageStillRequiresExistingInventory(t *testing.T) {
	// Native targets supply no early receipt and a native result cannot turn absence into confirmation.
	require.Nil(t, storageOf(TargetRef{Path: "native"}))
	result := &WriteResult{}
	storage, err := result.FinalizeStorage(nil, nil)
	require.NoError(t, err)
	require.Nil(t, storage)
	native := &entity.StoragePosition{Metadata: (&entity.LtfsMetadata{}).Pack()}
	storage, err = result.FinalizeStorage(native, nil)
	require.NoError(t, err)
	require.Same(t, native, storage)
}
