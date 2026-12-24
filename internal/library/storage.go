package library

import (
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
)

// validateStorageMetadata checks a Position's physical placement and stored size against its Media.
func validateStorageMetadata(tape *entity.TapeProfile, metadata *entity.StorageMetadata,
	storedSize *int64, directory bool,
) error {
	// Derived directories have no independent physical member address.
	if directory {
		if metadata != nil {
			return fmt.Errorf("directory Position has physical storage metadata")
		}
		return nil
	}
	// A copy YATM compressed names its algorithm and records its stored size and, when it hashed them,
	// the signature of its stored bytes; any other copy has none of them, except that every tar copy
	// records its stored size.
	stored := metadata.GetStoredSignature()
	if algorithm := metadata.GetCompression(); algorithm == "" {
		if storedSize != nil && tape.GetTar() == nil || len(stored) != 0 {
			return fmt.Errorf("Position has a stored size or signature without a compression algorithm")
		}
	} else if _, ok := compression.ParseAlgorithm(algorithm); !ok {
		return fmt.Errorf("Position compression algorithm is unknown, compression=%q", algorithm)
	} else if storedSize == nil || *storedSize <= 0 {
		return fmt.Errorf("compressed Position has no stored size")
	} else if len(stored) != 0 {
		if err := entity.ValidateFileSignature(stored); err != nil {
			return fmt.Errorf("Position stored signature is invalid, %w", err)
		}
		if size := entity.SignatureContentSize(stored); size != *storedSize {
			return fmt.Errorf("Position stored signature size differs from its stored size, signature_size=%d, stored_size=%d", size, *storedSize)
		}
		if metadata.GetTar() != nil {
			return fmt.Errorf("tar member Position has a stored signature")
		}
	}
	if tape == nil {
		if metadata.GetBackend() != nil {
			return fmt.Errorf("random-readable Position has sequential storage metadata")
		}
		return nil
	}
	if tape.GetTar() == nil {
		if metadata.GetTar() != nil {
			return fmt.Errorf("LTFS Position has tar storage metadata")
		}
		return nil
	}

	// Every tar member, including an empty file, has a locator and a stored size.
	return entity.ValidateTarMember(metadata.GetTar(), storedSize)
}
