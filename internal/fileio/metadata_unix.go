//go:build darwin || linux

package fileio

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"time"

	"github.com/samuelncui/yatm/internal/fileio/signature"
	"golang.org/x/sys/unix"
)

// listOrdinaryXattrs and readOrdinaryXattr are variables so a test can observe buffer sizes.
var (
	listOrdinaryXattrs = unix.Listxattr
	readOrdinaryXattr  = unix.Getxattr
)

// ReadAttributes captures the native ownership in info and the ordinary attributes of path once.
// A bounded capture applies the metadata limits before allocating attribute buffers.
func ReadAttributes(path string, info fs.FileInfo, bounded bool) (Attributes, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return Attributes{}, fmt.Errorf("stat sys failed, %T", info.Sys())
	}

	// Capture ordinary attributes once alongside the native ownership observation.
	xattrs, err := readXattrs(path, bounded)
	if err != nil {
		return Attributes{}, fmt.Errorf("read xattrs failed, %w", err)
	}
	return Attributes{Owner: &Owner{UID: int(stat.Uid), GID: int(stat.Gid)}, Xattrs: xattrs}, nil
}

// SetMetadata applies the observed metadata to name. The owner comes first, only when it was observed and the
// process runs as root: Linux clears setuid bits and file capabilities when a file changes its owner. The
// ordinary attributes precede restrictive permissions, and the timestamp comes last so the other changes
// cannot move it. Without an observed owner the file gets no setuid or setgid bit, as after `cp -p`: it would run
// as whoever the file belongs to now.
func SetMetadata(name string, mode fs.FileMode, modTime time.Time, attrs Attributes) error {
	// Preserve native ownership when observed; endpoint ownership stays with the creating user.
	if attrs.Owner != nil && os.Geteuid() == 0 {
		if err := os.Chown(name, attrs.Owner.UID, attrs.Owner.GID); err != nil {
			return fmt.Errorf("chown fail, %w", err)
		}
	}

	// A program must not come back as one that runs as another user than its own.
	if attrs.Owner == nil {
		mode &^= fs.ModeSetuid | fs.ModeSetgid
	}

	// Attributes may need the permissions the file was created with.
	if err := writeXattrs(name, attrs.Xattrs); err != nil {
		return fmt.Errorf("write xattr fail, %w", err)
	}
	if err := os.Chmod(name, mode); err != nil {
		return fmt.Errorf("chmod fail, %w", err)
	}

	// Restore the observed timestamp after every other change.
	if err := os.Chtimes(name, modTime, modTime); err != nil {
		return fmt.Errorf("chtimes fail, %w", err)
	}
	return nil
}

func readXattrs(path string, bounded bool) ([]Xattr, error) {
	// Refuse unbounded name lists before allocating their buffers.
	size, err := listOrdinaryXattrs(path, nil)
	if err != nil {
		if signature.Ignorable(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("count xattrs failed, %w", err)
	}
	if size == 0 {
		return nil, nil
	}

	if bounded && size > MaxXattrCount*(MaxXattrNameBytes+1) {
		return nil, fmt.Errorf("content xattr name list exceeds metadata limits")
	}
	keyBuf := make([]byte, size)
	n, err := listOrdinaryXattrs(path, keyBuf)
	if err != nil {
		if signature.Ignorable(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list xattrs failed, %w", err)
	}
	keyBuf = keyBuf[:n]

	// Capture each selected attribute once, validating value sizes before allocation.
	start, total := 0, 0
	xattrs := make([]Xattr, 0)
	for i, b := range keyBuf {
		if b != 0 {
			continue
		}
		if i <= start {
			start = i + 1
			continue
		}

		if bounded && i-start > MaxXattrNameBytes {
			return nil, fmt.Errorf("content xattr name exceeds metadata limits")
		}
		name := string(keyBuf[start:i])
		start = i + 1
		if name == "" || !OrdinaryXattr(name) {
			continue
		}

		valSize, err := readOrdinaryXattr(path, name, nil)
		if err != nil {
			if signature.Ignorable(err) {
				continue
			}
			return nil, err
		}
		if bounded {
			total, err = CheckXattr(name, valSize, len(xattrs)+1, total)
			if err != nil {
				return nil, err
			}
		}
		if valSize == 0 {
			xattrs = append(xattrs, Xattr{Name: name, Value: []byte{}})
			continue
		}

		val := make([]byte, valSize)
		n, err := readOrdinaryXattr(path, name, val)
		if err != nil {
			if signature.Ignorable(err) {
				continue
			}
			return nil, err
		}

		xattrs = append(xattrs, Xattr{Name: name, Value: val[:n]})
	}

	return xattrs, nil
}

func writeXattrs(path string, xattrs []Xattr) error {
	for _, xattr := range xattrs {
		if err := unix.Setxattr(path, xattr.Name, xattr.Value, 0); err != nil {
			if errors.Is(err, unix.ENOTSUP) ||
				errors.Is(err, unix.EPERM) ||
				errors.Is(err, unix.EROFS) {
				continue
			}
			return fmt.Errorf("name=%q size=%d, %w", xattr.Name, len(xattr.Value), err)
		}
	}
	return nil
}
