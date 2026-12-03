package entity

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
)

// SignatureSize is the encoded length of the Library v1 content identity.
const SignatureSize = 1 + sha256.Size + 8

// SignatureV1Header is the version byte of the Library v1 content identity.
var SignatureV1Header = []byte{0x01}

// NewFileSignature builds the stable content identity shared by Library files and derived artifacts.
func NewFileSignature(hash []byte, size int64) ([]byte, error) {
	if len(hash) != sha256.Size {
		return nil, fmt.Errorf("invalid file SHA-256 length, length=%d", len(hash))
	}
	if size < 0 {
		return nil, fmt.Errorf("invalid file size, size=%d", size)
	}

	signature := make([]byte, SignatureSize)
	signature[0] = SignatureV1Header[0]
	copy(signature[1:], hash)
	binary.BigEndian.PutUint64(signature[1+sha256.Size:], uint64(size))
	return signature, nil
}

// SignatureSHA256 decodes the SHA-256 of the content a version-1 signature names. The API shows
// content hashes through it; no table stores them separately.
func SignatureSHA256(signature []byte) ([]byte, error) {
	if err := ValidateFileSignature(signature); err != nil {
		return nil, err
	}
	return append([]byte(nil), signature[1:1+sha256.Size]...), nil
}

// SignatureContentSize returns the content size a valid version-1 signature names.
func SignatureContentSize(signature []byte) int64 {
	return int64(binary.BigEndian.Uint64(signature[1+sha256.Size:]))
}

// ValidateFileSignature verifies the current content identity encoding.
func ValidateFileSignature(signature []byte) error {
	if len(signature) != SignatureSize {
		return fmt.Errorf("invalid file signature length, length=%d", len(signature))
	}
	if signature[0] != SignatureV1Header[0] {
		return fmt.Errorf("invalid file signature version, version=%d", signature[0])
	}
	return nil
}
