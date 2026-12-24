package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/samuelncui/yatm/entity"
	"golang.org/x/sys/unix"
)

// minimumReserve is the smallest free space a write leaves on a mounted filesystem.
const minimumReserve int64 = 1 << 30

// sessionInfo is the Media and the access pattern a Session was opened for.
type sessionInfo struct {
	Descriptor *Descriptor
	Caps       Capabilities
}

func (s *sessionInfo) Capabilities() Capabilities { return s.Caps }

func (s *sessionInfo) Media() *Descriptor { return s.Descriptor }

// MountedFiles reads the files of a mounted filesystem below Root: an LTFS, a Volume or a Disc.
type MountedFiles struct {
	Root string
	// member reports a Media series member, whose files are packed in its data objects. objects are the
	// paths of those: the recorded ones, or on a Media without series facts those it holds.
	member  bool
	objects []string
	// lane keeps the object read last open until closeObjects.
	lane *objectLane
}

// Source resolves the file of request below the mount root without following links. A copy whose record
// has a tar locator is read from its data object instead.
func (f MountedFiles) Source(request ReadRequest) (SourceRef, error) {
	if request.Storage.GetMetadata().GetTar() != nil {
		locator, err := tarLocator(request)
		if err != nil {
			return SourceRef{}, err
		}
		if locator.ObjectPath == "" {
			return SourceRef{}, errors.New("tar locator names no data object")
		}
		place := &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: locator.ObjectPath}}
		return NewMemberSource(request.Path, locator.stored, func(ctx context.Context) (io.ReadCloser, error) {
			return f.OpenObject(ctx, place, locator.OffsetBytes)
		}), nil
	}
	filename, err := ResolveSourcePath(f.Root, request.Path)
	return SourceRef{Path: filename}, err
}

// RandomAccessOrder is the read order of a random-access Media: no copy is cheaper to read before
// another, so a read follows the listing order and has no planned route.
type RandomAccessOrder struct{}

// ReadOrder reports that a read in listing order has no planned route.
func (RandomAccessOrder) ReadOrder(context.Context) (ReadOrderProvider, string, error) {
	return nil, "LOGICAL: access-cost provider unavailable", nil
}

// ReadOrderPlanned has no planner to inform.
func (RandomAccessOrder) ReadOrderPlanned(entity.TapeReadOrder, string) {}

// OrderKey is empty: a random-access Media places no copy before another.
func (RandomAccessOrder) OrderKey(ReadRequest) ([]byte, error) { return nil, nil }

// WalkInventory enumerates the ordinary files below the root in bounded directory pages without
// following links or interpreting an unreadable directory as empty: a directory it cannot open or
// list, or a child it cannot stat, is reported through yield as an entry with Err, and the walk
// continues past it unless yield returns an error. A compressed copy reports its plaintext size and
// stored size. A filesystem that keeps no signature entries, such as ISO 9660, reports every file as
// is. The directory of a Media series member's objects is never listed; the files packed in them are, on
// a member alone.
func (f MountedFiles) WalkInventory(ctx context.Context, content func(read int), yield func(*InventoryEntry) error) error {
	if f.member {
		return f.walkObjects(ctx, content, yield)
	}
	return walkFiles(ctx, f.Root, func(entry *InventoryEntry) error {
		if entry.Err != nil {
			return yield(entry)
		}
		InspectCopy(filepath.Join(f.Root, filepath.FromSlash(entry.Path)), entry)
		return yield(entry)
	})
}

func walkFiles(ctx context.Context, root string, yield func(*InventoryEntry) error) error {
	var walk func(string, int) error
	walk = func(relative string, depth int) (returnErr error) {
		// Reject canceled or over-depth traversal before opening another directory.
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > 256 {
			return fmt.Errorf("Media inventory exceeds 256 directory levels")
		}

		// Each recursive frame releases its own handle when a child or callback fails.
		dir, err := os.Open(filepath.Join(root, filepath.FromSlash(relative)))
		if err != nil {
			return yield(&InventoryEntry{Path: relative, Err: err})
		}
		defer func() {
			if err := dir.Close(); err != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf(
					"close Media inventory directory failed, path=%q, %w", relative, err,
				))
			}
		}()

		// Cancellation also stops the current page, keeping entries already accepted by yield.
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			children, err := dir.ReadDir(256)
			if err != nil && !errors.Is(err, io.EOF) {
				return yield(&InventoryEntry{Path: relative, Err: err})
			}
			for _, child := range children {
				if err := ctx.Err(); err != nil {
					return err
				}
				name := child.Name()
				if relative != "" {
					name = relative + "/" + name
				}
				info, err := child.Info()
				if err != nil {
					if err := yield(&InventoryEntry{Path: name, Err: err}); err != nil {
						return err
					}
					continue
				}
				if info.IsDir() {
					if name == entity.SeriesDirectory {
						continue
					}
					if err := walk(name, depth+1); err != nil {
						return err
					}
					continue
				}
				if !info.Mode().IsRegular() {
					continue
				}
				if err := yield(&InventoryEntry{Path: name, Info: info}); err != nil {
					return err
				}
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
		}
	}
	return walk("", 0)
}

// FileWriter names and encodes the files a write Session accepts below a mounted filesystem: an LTFS,
// a Volume or a Disc's staging directory. The Session adds its own capacity rule between Admit and
// Encoding.
type FileWriter struct {
	sessionInfo
	// Compression stores each file its rule suffixes as a compressed copy; nil writes every file as is.
	Compression *Compression
	// Namer keeps the directory of a Media series member's objects free, which no inventory lists.
	Namer PathNamer
	// Reserved tracks the compressed copies Encoding opened with a settle function.
	Reserved Reservations
}

// FileAdmission is one frozen file a write accepted.
type FileAdmission struct {
	Relative string
	// Suffix is the compressed copy's suffix, or "" for a file stored as is.
	Suffix string
	// Reserved is the bytes the file may take: its size, or the codec's bound for a compressed copy.
	Reserved int64
}

// ReservePaths gives the naming function the names of the files of the write ahead of the one it names.
func (w *FileWriter) ReservePaths(planned func(string, string) (bool, error)) {
	w.Namer.Planned = planned
}

// Reservations tracks the compressed copies Encoding opened with a settle function.
func (w *FileWriter) Reservations() *Reservations { return &w.Reserved }

// Admit validates the frozen item and decides how it is stored.
func (w *FileWriter) Admit(relative string, size int64) (FileAdmission, error) {
	if err := entity.ValidateRelativePath(relative); err != nil {
		return FileAdmission{}, err
	}
	if size < 0 {
		return FileAdmission{}, fmt.Errorf("Archive item size is negative, path=%q size=%d", relative, size)
	}

	// A compressed copy can exceed its plaintext slightly, so it reserves the codec's bound.
	admission := FileAdmission{Relative: relative, Suffix: w.Compression.Suffix(relative, size), Reserved: size}
	if admission.Suffix != "" {
		admission.Reserved = int64(w.Compression.Stream.Bound(uint64(size)))
	}
	return admission, nil
}

// Name chooses the Media path of the admitted file.
func (w *FileWriter) Name(admission FileAdmission) (string, error) {
	return w.Namer.Resolve(admission.Relative, admission.Suffix)
}

// Encoding returns the encoding of an admitted compressed copy, or nil for a file stored as is. settle
// receives the bytes the copy stored, once, and the copy counts in Reserved until then.
func (w *FileWriter) Encoding(admission FileAdmission, settle func(stored int64)) *Encoding {
	if admission.Suffix == "" {
		return nil
	}
	return w.Reserved.Encoding(w.Compression.FileStream(w.Caps.Write.Concurrency()), settle)
}

// UntrackedEncoding returns the encoding of an admitted compressed copy that reserves nothing, or nil
// for a file stored as is.
func (w *FileWriter) UntrackedEncoding(admission FileAdmission) *Encoding {
	if admission.Suffix == "" {
		return nil
	}
	return &Encoding{Stream: w.Compression.FileStream(w.Caps.Write.Concurrency())}
}

// filesystemCapacity returns the total and currently available bytes of the filesystem at root.
func filesystemCapacity(root string) (total, available int64, err error) {
	stat := new(syscall.Statfs_t)
	if err := syscall.Statfs(root, stat); err != nil {
		return 0, 0, fmt.Errorf("read filesystem capacity failed, root=%q, %w", root, err)
	}
	blockSize := int64(stat.Bsize)
	return int64(stat.Blocks) * blockSize, int64(stat.Bavail) * blockSize, nil
}

// writableCapacity returns the total bytes of the filesystem at root and the bytes a write may plan on
// it: the free bytes less a reserve of 1 GiB or 1% of the total, whichever is larger.
func writableCapacity(root string) (total, writable int64, err error) {
	total, available, err := filesystemCapacity(root)
	if err != nil {
		return 0, 0, err
	}
	return total, writableBytes(available, total), nil
}

// writableBytes is the free bytes less the reserve, never below zero.
func writableBytes(available, total int64) int64 {
	return max(available-max(total/100, minimumReserve), 0)
}

// probeUserXattr sets and removes a user extended attribute on path. An error that means "not
// supported" says the filesystem keeps no user xattrs.
func probeUserXattr(path string) error {
	if err := unix.Setxattr(path, "user.yatm.probe", []byte{1}, 0); err != nil {
		return err
	}
	return unix.Removexattr(path, "user.yatm.probe")
}
