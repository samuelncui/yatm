package framedtar

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/stretchr/testify/require"
)

// TestWalkReadsContent compares a walk that reads the content with one that passes over it, on an intact
// object, on every kind of damage and on a cut object: they differ in the hashes alone, and a member has one
// only when a read of it succeeds and returns that content.
func TestWalkReadsContent(t *testing.T) {
	files := []testFile{
		{name: "large", data: text(2*mib+100, 1)}, {name: "small", data: text(700, 2)}, {name: "noise", data: noise(mib+7, 3)},
		{name: "empty"}, {name: "last", data: text(5000, 5)},
	}
	type found struct {
		members  []*WalkedMember
		complete bool
		err      error
	}
	// With content, count is what the walk reported to have read of it.
	var count int64
	read := func(object []byte, readContent bool) (result found) {
		var content func(int)
		if count = 0; readContent {
			content = func(read int) { count += int64(read) }
		}
		result.complete, result.err = Walk(bytes.NewReader(object), content, func(m *WalkedMember) error {
			result.members = append(result.members, m)
			return nil
		})
		return result
	}
	for _, format := range frameFormats {
		t.Run(format.name, func(t *testing.T) {
			object, extents := writeObject(t, testOptions(format.algorithm, format.enabled, mib), files)
			intact := read(object, true)
			require.NoError(t, intact.err)
			require.Len(t, intact.members, len(files))
			var size int64
			for _, file := range files {
				size += int64(len(file.data))
			}
			require.Equal(t, size, count)
			for i, member := range intact.members {
				sum := sha256.Sum256(files[i].data)
				require.Equal(t, sum[:], member.SHA256, files[i].name)
				require.Equal(t, extents[i], member.Extent, files[i].name)
			}

			unhashed := 0
			check := func(changed []byte, at int) {
				with, without := read(changed, true), read(changed, false)
				require.Equal(t, without.complete, with.complete, at)
				for _, target := range []error{compression.ErrCorrupt, compression.ErrTruncated} {
					require.Equal(t, errors.Is(without.err, target), errors.Is(with.err, target), "at %d: %v, %v", at, without.err, with.err)
				}
				require.Equal(t, without.err == nil, with.err == nil, "at %d: %v, %v", at, without.err, with.err)
				require.Len(t, with.members, len(without.members), at)
				for i, member := range with.members {
					other := *without.members[i]
					require.Equal(t, other.Extent, member.Extent, at)
					require.Equal(t, other.Damage == nil, member.Damage == nil, "at %d: %v, %v", at, other.Damage, member.Damage)
					if member.Damage != nil {
						require.Equal(t, other.Damage.Frame, member.Damage.Frame, at)
						require.Nil(t, member.SHA256, at)
						continue
					}
					if member.SHA256 == nil {
						unhashed++
						continue
					}
					r, err := OpenMember(bytes.NewReader(changed[member.Extent.Start:]), int64(member.Extent.Size()))
					require.NoError(t, err, at)
					data, err := io.ReadAll(r)
					require.NoError(t, err, at)
					sum := sha256.Sum256(data)
					require.Equal(t, sum[:], member.SHA256, at)
				}
			}
			for at := 0; at < len(object); at += 1 + len(object)/60 {
				changed := slices.Clone(object)
				changed[at] ^= 0x55
				check(changed, at)
				check(object[:at], at)
			}
			// What lies around the ends of the first two members, a large and a small one.
			for _, extent := range extents[:2] {
				for _, offset := range []int{int(extent.Start), int(extent.End)} {
					for at := max(offset-8, 0); at < min(offset+24, len(object)); at++ {
						changed := slices.Clone(object)
						changed[at] ^= 0x55
						check(changed, at)
					}
				}
			}
			require.Positive(t, unhashed, "damage to a frame between a member's ends was met")
		})
	}
}
