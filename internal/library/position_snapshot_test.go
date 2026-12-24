package library

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMediaCopyPagesKeepTheirOrderAcrossPages(t *testing.T) {
	// One Media holds several pages of copies whose path order runs against their ID order, beside a
	// directory and another Media's copy that no page may return.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	const copies = 2*batchSize + 50
	stored := make([]*Position, copies)
	for index := range stored {
		stored[index] = &Position{MediaID: 1, Path: fmt.Sprintf("files/%04d", copies-index)}
	}
	require.NoError(t, db.CreateInBatches(stored, batchSize).Error)
	directory := &Position{MediaID: 1, Path: "files/", IsDir: true}
	other := &Position{MediaID: 2, Path: "files/0001"}
	require.NoError(t, db.Create(directory).Error)
	require.NoError(t, db.Create(other).Error)

	// The inventory yields every copy once in ID order. A copy removed after the listing is left out.
	gone := stored[2*batchSize].ID
	var read []int64
	require.NoError(t, lib.SnapshotMediaPositions(ctx, 1, func(position *Position) error {
		if len(read) == 0 {
			require.NoError(t, db.Delete(&Position{}, gone).Error)
		}
		read = append(read, position.ID)
		return nil
	}))
	expected := make([]int64, 0, copies-1)
	for _, position := range stored {
		if position.ID != gone {
			expected = append(expected, position.ID)
		}
	}
	require.Equal(t, expected, read)

	// A read by ID returns only the file copies of the Media named.
	found, err := lib.ReadMediaPositions(ctx, 1, []int64{stored[0].ID, gone, directory.ID, other.ID})
	require.NoError(t, err)
	require.Len(t, found, 1)
	require.Equal(t, stored[0].Path, found[stored[0].ID].Path)
}
