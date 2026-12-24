package parity

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// ShardReader reads the valid bytes of one data shard; bytes at or beyond Size count as zeros.
// *io.SectionReader and *bytes.Reader satisfy it, and a reader that checks the CRC32C of a scratch
// file can wrap one.
type ShardReader interface {
	io.ReaderAt
	Size() int64
}

// EncodeGroup computes the m parity shards of one parity group and writes parity index r to
// parity[r−1]. data holds the group's k data shards in position order, nil for an absent position.
//
// It proceeds by window: it reads each data shard's window one after another, never concurrently,
// and adds it to m parity buffers. A second set of buffers is written meanwhile, in index order, so data
// and parity on two disks keep both busy. It holds 2m+1 windows in memory. Every parity shard is written
// up to the longest data shard's size, which EncodeGroup returns.
func (c *Coder) EncodeGroup(ctx context.Context, data []ShardReader, parity []io.Writer, window int) (int64, error) {
	if len(data) != c.k || len(parity) != c.m {
		return 0, fmt.Errorf("encode group got %d data and %d parity shards, want %d and %d",
			len(data), len(parity), c.k, c.m)
	}
	if window <= 0 {
		return 0, fmt.Errorf("encode group needs a positive window, bytes=%d", window)
	}

	// The parity payload ends with the longest data shard, so a shorter group needs smaller buffers.
	var size int64
	for _, d := range data {
		if d != nil {
			size = max(size, d.Size())
		}
	}
	window = int(min(int64(window), size))
	buf := make([]byte, window)

	// The writer hands each set of buffers back with what became of it.
	type written struct {
		sums [][]byte
		err  error
	}
	free, full, ended := make(chan written, 2), make(chan [][]byte), make(chan struct{})
	for range cap(free) {
		sums := make([][]byte, c.m)
		for r := range sums {
			sums[r] = make([]byte, window)
		}
		free <- written{sums: sums}
	}
	go func() {
		defer close(ended)
		var off int64
		var err error
		for sums := range full {
			if err == nil {
				err = writeWindow(parity, sums, off)
			}
			off += int64(len(sums[0]))
			free <- written{sums: sums, err: err}
		}
	}()
	// Nothing writes to the caller's shards any more once this returns.
	defer func() {
		close(full)
		<-ended
	}()

	for off := int64(0); off < size; off += int64(window) {
		// Add the data shards' windows one at a time.
		n := int(min(int64(window), size-off))
		last := <-free
		if last.err != nil {
			return 0, last.err
		}
		sums := last.sums
		for r := range sums {
			sums[r] = sums[r][:n]
			clear(sums[r])
		}
		for q, d := range data {
			if d == nil || d.Size() <= off {
				continue
			}
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			b := buf[:min(int64(n), d.Size()-off)]
			if err := readFull(d, b, off); err != nil {
				return 0, fmt.Errorf("read data position %d at offset %d failed, %w", q+1, off, err)
			}
			if err := c.add(q, b, sums); err != nil {
				return 0, err
			}
		}
		full <- sums
	}

	// The last windows are written once both sets are back.
	for range cap(free) {
		if last := <-free; last.err != nil {
			return 0, last.err
		}
	}
	return size, nil
}

// writeWindow writes the window at off of every parity shard.
func writeWindow(parity []io.Writer, sums [][]byte, off int64) error {
	for r, w := range parity {
		if _, err := w.Write(sums[r]); err != nil {
			return fmt.Errorf("write parity index %d at offset %d failed, %w", r+1, off, err)
		}
	}
	return nil
}

// readFull reads len(b) bytes at off; io.EOF counts only after a full read.
func readFull(r io.ReaderAt, b []byte, off int64) error {
	n, err := r.ReadAt(b, off)
	if n < len(b) && (err == nil || errors.Is(err, io.EOF)) {
		return io.ErrUnexpectedEOF
	}
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}
