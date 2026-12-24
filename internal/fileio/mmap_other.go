//go:build !darwin && !linux

package fileio

import "os"

// mappedReader reads through the descriptor on platforms without a mapping implementation.
type mappedReader struct {
	*os.File
	file *os.File
}

func openMapped(filename string, _ os.FileInfo) (*mappedReader, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	return &mappedReader{File: file, file: file}, nil
}
