package library

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNativeReplacedComparesOnlyWithinOneScope(t *testing.T) {
	recorded := []*FileTrackingKey{{Kind: TrackingNative, Scope: "local/fs/1", KeyValue: NativeKeyValue(42, 7, 0)}}
	observed := func(scope string, inode uint64, birth int64) []*FileTrackingKey {
		return []*FileTrackingKey{{Kind: TrackingNative, Scope: scope, KeyValue: NativeKeyValue(inode, birth, 0)}}
	}
	require.False(t, NativeReplaced(recorded, observed("local/fs/1", 42, 7)))
	require.True(t, NativeReplaced(recorded, observed("local/fs/1", 43, 7)))
	require.True(t, NativeReplaced(recorded, observed("local/fs/1", 42, 8)))
	require.False(t, NativeReplaced(recorded, observed("local/fs/2", 43, 8)))
	require.False(t, NativeReplaced(recorded, observed("local/fs/2", 42, 7)))
	require.False(t, NativeReplaced(recorded, nil))
	require.False(t, NativeReplaced(nil, observed("local/fs/1", 43, 7)))
}

func TestSingleAndBatchObservationPreserveTrackingDecisions(t *testing.T) {
	for _, single := range []bool{true, false} {
		name := "batch"
		if single {
			name = "single"
		}
		t.Run(name, func(t *testing.T) {
			// Both entry points publish the same observation and preserve the caller's evidence values.
			ctx := context.Background()
			_, lib := newTestLibrary(t)
			location := locationTestSource(t, lib)
			key := &FileTrackingKey{Kind: TrackingNative, Scope: "filesystem", KeyValue: []byte("native")}
			entry := observedTestEntry("file", "content")
			entry.TrackingKeys = []*FileTrackingKey{key}
			admit := func() (*FileLocation, error) {
				if single {
					return admitOne(ctx, lib, location.ID, entry)
				}
				rows, err := lib.AdmitObservations(ctx, location.ID, []*ObservedEntry{entry})
				if err != nil {
					return nil, err
				}
				return rows[0], nil
			}
			original, err := admit()
			require.NoError(t, err)
			require.Zero(t, key.FileID)
			before, err := lib.GetLocation(ctx, location.ID)
			require.NoError(t, err)

			// Missing tracking input retains evidence and an unchanged observation does not publish a revision.
			entry.TrackingKeys = nil
			_, err = admit()
			require.NoError(t, err)
			tracking, err := lib.ReadFileTrackingKeys(ctx, []int64{original.FileID})
			require.NoError(t, err)
			keys := tracking[original.FileID]
			require.Len(t, keys, 1)
			after, err := lib.GetLocation(ctx, location.ID)
			require.NoError(t, err)
			require.Equal(t, before.Revision, after.Revision)

			// An explicit empty replacement clears evidence while keeping the same original and File.
			entry.TrackingKeys = []*FileTrackingKey{}
			cleared, err := admit()
			require.NoError(t, err)
			require.Equal(t, original.FileID, cleared.FileID)
			tracking, err = lib.ReadFileTrackingKeys(ctx, []int64{original.FileID})
			require.NoError(t, err)
			keys = tracking[original.FileID]
			require.Empty(t, keys)
		})
	}
}

func admitOne(ctx context.Context, lib *Library, locationID int64, p *ObservedEntry) (*FileLocation, error) {
	originals, err := lib.AdmitObservations(ctx, locationID, []*ObservedEntry{p})
	if err != nil {
		return nil, err
	}
	return originals[0], nil
}
