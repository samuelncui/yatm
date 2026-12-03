package readplan

import (
	"iter"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
)

func keyedInput(values ...Keyed) iter.Seq2[Keyed, error] {
	return func(yield func(Keyed, error) bool) {
		for _, value := range values {
			if !yield(value, nil) {
				return
			}
		}
	}
}

func TestSortOrdersByKeyAndKeepsInputOrderAmongEqualKeys(t *testing.T) {
	// An empty key sorts first; equal keys keep their input order; pages follow the sorted ranks.
	sequence, err := Sort(t.Context(), t.TempDir(), "LOGICAL: sorted", keyedInput(
		Keyed{ID: 1, Key: []byte{2}}, Keyed{ID: 2, Key: []byte{1, 5}}, Keyed{ID: 3, Key: nil},
		Keyed{ID: 4, Key: []byte{1, 5}}, Keyed{ID: 5, Key: []byte{1}},
	))
	require.NoError(t, err)
	var ids []int64
	for {
		page, err := sequence.Next(t.Context(), 2)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		ids = append(ids, page...)
	}
	require.Equal(t, []int64{3, 5, 2, 4, 1}, ids)
	require.Equal(t, entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL, sequence.Order())
	require.Equal(t, "LOGICAL: sorted", sequence.Reason())
	_, _, known := sequence.Estimates()
	require.False(t, known)
	require.NoError(t, sequence.Close())
	_, err = sequence.Next(t.Context(), 1)
	require.Error(t, err)
}

func TestSortRejectsInvalidAndDuplicateIdentities(t *testing.T) {
	_, err := Sort(t.Context(), t.TempDir(), "", keyedInput(Keyed{ID: 0}))
	require.ErrorContains(t, err, "invalid identity")
	_, err = Sort(t.Context(), t.TempDir(), "", keyedInput(Keyed{ID: 1}, Keyed{ID: 1}))
	require.Error(t, err)
}
