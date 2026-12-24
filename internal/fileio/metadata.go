package fileio

import "fmt"

// Metadata limits bound one content endpoint's metadata snapshot and the native capture of a file
// that feeds one, before any attribute buffer is allocated. Each attribute counts its name, its
// value and a conservative 64-byte framing allowance toward the aggregate.
const (
	MaxXattrCount      = 256
	MaxXattrNameBytes  = 1 << 10
	MaxXattrValueBytes = 1 << 20
	MaxMetadataBytes   = 4 << 20
)

// CheckXattr admits the count-th attribute of a bounded snapshot, holding size value bytes, and
// returns the snapshot's new aggregate. Attribute representation belongs to the source or target
// codec; this bounds only the snapshot's size.
func CheckXattr(name string, size, count, total int) (int, error) {
	if len(name) > MaxXattrNameBytes {
		return total, fmt.Errorf("content xattr name exceeds metadata limit, name=%q", name)
	}
	if size < 0 || size > MaxXattrValueBytes || count > MaxXattrCount {
		return total, fmt.Errorf("content xattr exceeds metadata limits, name=%q, size=%d, count=%d", name, size, count)
	}
	total += len(name) + size + 64
	if total > MaxMetadataBytes {
		return total, fmt.Errorf("content xattrs exceed aggregate metadata limit")
	}
	return total, nil
}

// Xattr is one ordinary extended attribute.
type Xattr struct {
	Name  string
	Value []byte
}

// Owner is a file's native ownership.
type Owner struct {
	UID, GID int
}

// Attributes are what a copy restores beyond content, mode and modification time: the native
// ownership, known only for a native source, and the ordinary extended attributes.
type Attributes struct {
	Owner  *Owner
	Xattrs []Xattr
}
