package framedtar

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/stretchr/testify/require"
)

// packedPayload writes an object of three files whose second one is Raw, as a parity shard's payload is.
func packedPayload(t *testing.T, size int) (object []byte, files []testFile) {
	t.Helper()
	files = []testFile{
		{name: "one/header.json", data: text(9000, 1)}, {name: "one/payload", data: noise(size, 2)}, {name: "one/files.jsonl", data: text(3*mib, 3)},
	}
	options := Options{Rule: compression.NewRule(compression.Zstd, true, nil, []string{"json", "jsonl"}),
		Stream: compression.StreamOptions{Workers: 2, FrameBytes: mib}}
	object, _ = writeObject(t, options, files)
	return object, files
}

func TestReaderReadsMembersInOrder(t *testing.T) {
	object, files := packedPayload(t, 5*mib/2)
	r := NewReader(bytes.NewReader(object))
	for _, file := range files {
		m, err := r.Next()
		require.NoError(t, err)
		require.Equal(t, file.name, m.Header().Name)
		_, err = r.Next()
		require.ErrorContains(t, err, "not read to its end")
		content, err := io.ReadAll(m)
		require.NoError(t, err)
		require.True(t, bytes.Equal(file.data, content), file.name)
		trailer, err := m.Trailer()
		require.NoError(t, err)
		requireMember(t, file, m.Header(), trailer)
	}
	_, err := r.Next()
	require.Equal(t, io.EOF, err)

	// An object cut between two members is truncated, not ended.
	extents, _, err := walk(object)
	require.NoError(t, err)
	r = NewReader(bytes.NewReader(object[:extents[0].Extent.End]))
	m, err := r.Next()
	require.NoError(t, err)
	_, err = io.ReadAll(m)
	require.NoError(t, err)
	_, err = r.Next()
	require.ErrorIs(t, err, compression.ErrTruncated)
}

func TestRawFrameLocatesAnyRange(t *testing.T) {
	const size = 7*mib/2 + 11
	object, files := packedPayload(t, size)
	r := NewReader(bytes.NewReader(object))
	header, err := r.Next()
	require.NoError(t, err)
	_, err = io.ReadAll(header)
	require.NoError(t, err)
	payload, err := r.Next()
	require.NoError(t, err)

	// The tar header takes the start of the first frame, so frame and payload boundaries differ.
	content := files[1].data
	for _, at := range []struct{ offset, length int }{
		{0, 1}, {0, size}, {size - 1, 1}, {size, 0}, {5, 0}, {mib - 2000, 4000}, {mib, mib}, {2*mib - 1536, 1536}, {3*mib + 5, size - 3*mib - 5},
	} {
		start, before := payload.RawFrame(uint64(at.offset), mib)
		require.Less(t, before, uint64(mib))
		source := &countingReader{Reader: bytes.NewReader(object[start:])}
		got, err := io.ReadAll(OpenRange(source, before, uint64(at.length)))
		require.NoError(t, err, at)
		require.True(t, bytes.Equal(content[at.offset:at.offset+at.length], got), at)
		require.LessOrEqual(t, source.read, at.length+2*mib+4096, "only the frames of the range are read")
	}

	// A flipped byte fails a range that reads its frame, behind the range too, and no other.
	damagedAt, _ := payload.RawFrame(uint64(2*mib), mib)
	damaged := bytes.Clone(object)
	damaged[damagedAt+compression.RawFrameBytes(mib)-100] ^= 1
	for offset, fails := range map[int]bool{mib / 2: false, 2 * mib: true, 3*mib + 5: false} {
		start, before := payload.RawFrame(uint64(offset), mib)
		_, err := io.ReadAll(OpenRange(bytes.NewReader(damaged[start:]), before, 1000))
		if !fails {
			require.NoError(t, err, offset)
			continue
		}
		var damage *DamageError
		require.ErrorAs(t, err, &damage)
		require.ErrorIs(t, err, compression.ErrCorrupt)
	}

	// A source failure and an early end keep their own errors.
	start, before := payload.RawFrame(0, mib)
	failure := errors.New("cannot read")
	_, err = io.ReadAll(OpenRange(io.MultiReader(bytes.NewReader(object[start:start+5000]), failingReader{failure}), before, mib))
	require.ErrorIs(t, err, failure)
	_, err = io.ReadAll(OpenRange(bytes.NewReader(object[start:start+5000]), before, mib))
	require.ErrorIs(t, err, compression.ErrTruncated)
}

type countingReader struct {
	io.Reader
	read int
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.read += n
	return n, err
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }
