package device

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

const (
	// keyBits is the size of a Tape encryption key.
	keyBits = 256
	// keyV1Header starts the encoded form of a Tape encryption key that LTFS and tar share.
	keyV1Header = "v1:"
)

// ValidateTapeKey checks a user-supplied Tape key against the retained key representation, the
// same for LTFS and tar, without keeping the decoded key.
func ValidateTapeKey(encoded string) error {
	key, err := DecodeTapeKey(encoded)
	clear(key)
	if err != nil {
		return usertext.With(fmt.Errorf("a Tape encryption key is %q followed by 64 hexadecimal digits", keyV1Header), "The key is not valid. Enter %s followed by 64 hexadecimal digits.", keyV1Header)
	}
	return nil
}

// DecodeTapeKey decodes the retained key representation. Raw tar accepts it without weakening the
// legacy LTFS adapter. The caller clears the returned key.
func DecodeTapeKey(encoded string) ([]byte, error) {
	if !strings.HasPrefix(encoded, keyV1Header) || len(encoded) != len(keyV1Header)+keyBits/4 {
		return nil, fmt.Errorf("tar encryption key requires the v1 256-bit hexadecimal representation")
	}
	key, err := hex.DecodeString(encoded[len(keyV1Header):])
	if err != nil {
		clear(key)
		return nil, fmt.Errorf("tar encryption key has invalid hexadecimal encoding")
	}
	return key, nil
}

// RestoreKey writes the disposable key file of an encoded key and returns its path and the callback
// that removes it. Returning the key transfers its immediate cleanup to the admitted Media operation.
func (t *Tapes) RestoreKey(encoded string) (_ string, _ func(), rerr error) {
	// Hold the disposable key directory through the physical operation's recycle callback.
	temporary, err := resource.NewTemporaryDirectory(t.work, resource.TemporaryKeyPrefix)
	if err != nil {
		return "", nil, fmt.Errorf("restore key, create temporary directory, %w", err)
	}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, temporary.Close())
		}
	}()
	path := filepath.Join(temporary.Directory, "key")
	value := ""
	if strings.HasPrefix(encoded, keyV1Header) {
		value = encoded[len(keyV1Header):]
	}
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		return "", nil, fmt.Errorf("restore key, write key, %w", err)
	}

	return path, func() {
		if err := temporary.Close(); err != nil {
			logrus.WithError(err).Warn("remove temporary Tape key failed")
		}
	}, nil
}

// NewKey generates a key and returns its encoded form, the path of its key file and the callback that
// removes it. Both raw tar and the existing LTFS adapter use the same encoded 256-bit key representation.
func (t *Tapes) NewKey() (string, string, func(), error) {
	buf := make([]byte, keyBits/8)
	defer clear(buf)
	if _, err := rand.Reader.Read(buf); err != nil {
		return "", "", nil, fmt.Errorf("gen key fail, %w", err)
	}
	encoded := keyV1Header + hex.EncodeToString(buf)
	path, recycle, err := t.RestoreKey(encoded)
	if err != nil {
		return "", "", nil, err
	}
	return encoded, path, recycle, nil
}
