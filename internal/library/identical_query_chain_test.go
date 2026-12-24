package library

import (
	"context"
	"fmt"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
)

func TestIdenticalLongTransitiveChain(t *testing.T) {
	// Adjacent saved signatures connect the endpoints without a popular shared signature.
	db, lib := newTestLibrary(t)
	const length = 129
	files := make([]*File, length)
	for i := range files {
		files[i] = &File{Name: fmt.Sprintf("chain-%03d", i), Kind: entity.FileKind_FILE_KIND_REGULAR}
	}
	createFileRows(t, db, files...)
	versions := make([]FileVersion, 0, 2*length-2)
	for i, file := range files {
		if i > 0 {
			versions = append(versions, FileVersion{FileID: file.ID, Signature: []byte(fmt.Sprintf("edge-%03d", i-1))})
		}
		if i+1 < length {
			versions = append(versions, FileVersion{FileID: file.ID, Signature: []byte(fmt.Sprintf("edge-%03d", i))})
		}
	}
	require.NoError(t, db.CreateInBatches(&versions, identicalBatch).Error)

	// Full Find and targeted validation must agree on the complete chain and its last row.
	scope := IdenticalScope{Source: IdenticalLibrary}
	full, err := lib.OpenIdenticalSnapshot(context.Background(), scope)
	require.NoError(t, err)
	defer full.Close()
	require.Equal(t, int64(1), full.GroupCount)
	require.Equal(t, int64(length+1), full.AllRows)
	groups := listIdenticalGroups(t, full)
	require.Len(t, groups, 1)
	require.Equal(t, int64(length), groups[0].Count)
	rows, _, err := full.SortedRows(length, 1, true, entity.IdenticalSortKey_IDENTICAL_SORT_KEY_FILE_ID, entity.IdenticalSortOrder_IDENTICAL_SORT_ORDER_UNSPECIFIED)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, files[length-1].ID, rows[0].FileID)
	targeted, err := lib.OpenIdenticalComponent(context.Background(), scope, files[length-1].ID)
	require.NoError(t, err)
	defer targeted.Close()
	group, err := targeted.Group(groups[0].ID)
	require.NoError(t, err)
	require.Equal(t, groups[0], *group)
}

func TestIdenticalDisconnectedGraphOracle(t *testing.T) {
	// Two components have branches and cycles, a third is one pair, and one File stands alone.
	db, lib := newTestLibrary(t)
	files := make([]*File, 17)
	for i := range files {
		files[i] = &File{Name: fmt.Sprintf("graph-%02d", i), Kind: entity.FileKind_FILE_KIND_REGULAR}
	}
	createFileRows(t, db, files...)
	links := [][2]int{
		{0, 1}, {1, 2}, {2, 3}, {3, 4}, {4, 5}, {5, 6}, {1, 4}, {2, 7},
		{8, 9}, {9, 10}, {10, 11}, {11, 12}, {12, 13}, {9, 12},
		{14, 15},
	}
	adjacent := make(map[int64][]int64, len(files))
	versions := make([]FileVersion, 0, 2*len(links))
	for i, link := range links {
		left, right := files[link[0]].ID, files[link[1]].ID
		signature := []byte(fmt.Sprintf("link-%02d", i))
		versions = append(versions, FileVersion{FileID: left, Signature: signature}, FileVersion{FileID: right, Signature: signature})
		adjacent[left] = append(adjacent[left], right)
		adjacent[right] = append(adjacent[right], left)
	}
	require.NoError(t, db.CreateInBatches(&versions, identicalBatch).Error)

	// Independently walk each graph component to obtain its minimum File ID.
	want := make(map[int64]int64, len(files))
	for _, file := range files {
		if _, ok := want[file.ID]; ok {
			continue
		}
		members := []int64{file.ID}
		seen := map[int64]bool{file.ID: true}
		minimum := file.ID
		for i := 0; i < len(members); i++ {
			for _, peer := range adjacent[members[i]] {
				if seen[peer] {
					continue
				}
				seen[peer] = true
				members = append(members, peer)
				if peer < minimum {
					minimum = peer
				}
			}
		}
		for _, id := range members {
			want[id] = minimum
		}
	}

	// Compare every staged File with the oracle; the isolated one shares nothing and is not staged.
	snapshot, err := lib.OpenIdenticalSnapshot(context.Background(), IdenticalScope{Source: IdenticalLibrary})
	require.NoError(t, err)
	defer snapshot.Close()
	require.Equal(t, int64(3), snapshot.GroupCount)
	var nodes []identicalNode
	require.NoError(t, snapshot.db.Order("file_id").Find(&nodes).Error)
	require.Len(t, nodes, len(files)-1)
	for _, node := range nodes {
		require.Equal(t, want[node.FileID], node.Component, "File ID %d", node.FileID)
	}
}
