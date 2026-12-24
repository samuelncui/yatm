//go:build darwin || linux

package fileio

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestXattrLimitsPrecedeBufferAllocation(t *testing.T) {
	for _, stage := range []string{"name list", "name", "value", "count", "aggregate"} {
		t.Run(stage, func(t *testing.T) {
			// Intercept the syscall's size probes to prove rejection before the offending allocation.
			previousList, previousRead := listOrdinaryXattrs, readOrdinaryXattr
			t.Cleanup(func() { listOrdinaryXattrs, readOrdinaryXattr = previousList, previousRead })
			var names []byte
			count, size := 1, 0
			if stage == "count" {
				count = MaxXattrCount + 1
			}
			if stage == "aggregate" {
				count, size = 4, MaxXattrValueBytes
			}
			if stage == "value" {
				size = MaxXattrValueBytes + 1
			}
			for i := 0; i < count; i++ {
				names = append(names, []byte("user."+strings.Repeat("a", i+1))...)
				names = append(names, 0)
			}
			if stage == "name" {
				names = append([]byte(strings.Repeat("n", MaxXattrNameBytes+1)), 0)
			}
			listCalls, valuesAllocated := 0, 0
			listOrdinaryXattrs = func(_ string, data []byte) (int, error) {
				listCalls++
				if stage == "name list" {
					if data != nil {
						t.Error("oversized list buffer allocated")
					}
					return MaxXattrCount*(MaxXattrNameBytes+1) + 1, nil
				}
				if data != nil {
					copy(data, names)
				}
				return len(names), nil
			}
			readOrdinaryXattr = func(_, _ string, data []byte) (int, error) {
				if data != nil {
					valuesAllocated++
					clear(data)
				}
				return size, nil
			}

			// Each boundary fails explicitly; earlier valid values remain bounded.
			if _, err := readXattrs("unused", true); err == nil {
				t.Fatal("oversized metadata accepted")
			}
			if stage == "name list" && listCalls != 1 {
				t.Fatalf("list calls=%d", listCalls)
			}
			wantAllocations := 0
			if stage == "aggregate" {
				wantAllocations = 3
			}
			if valuesAllocated != wantAllocations {
				t.Fatalf("value allocations=%d, want=%d", valuesAllocated, wantAllocations)
			}
		})
	}
}

func TestOrdinaryXattrWithUnsupportedValueIsSkipped(t *testing.T) {
	for _, failure := range []error{unix.ENOTSUP, unix.EOPNOTSUPP} {
		for _, stage := range []string{"size", "value"} {
			t.Run(failure.Error()+"/"+stage, func(t *testing.T) {
				// A value read that reports an unsupported facility leaves that attribute out of the capture.
				previousList, previousRead := listOrdinaryXattrs, readOrdinaryXattr
				t.Cleanup(func() { listOrdinaryXattrs, readOrdinaryXattr = previousList, previousRead })
				names := []byte("user.unsupported\x00user.kept\x00")
				listOrdinaryXattrs = func(_ string, data []byte) (int, error) {
					copy(data, names)
					return len(names), nil
				}
				readOrdinaryXattr = func(_, name string, data []byte) (int, error) {
					if name == "user.unsupported" && (stage == "size") == (data == nil) {
						return 0, failure
					}
					if data != nil {
						copy(data, "v")
					}
					return 1, nil
				}

				xattrs, err := readXattrs("unused", false)
				if err != nil || len(xattrs) != 1 || xattrs[0].Name != "user.kept" || string(xattrs[0].Value) != "v" {
					t.Fatalf("xattrs=%v, err=%v", xattrs, err)
				}
			})
		}
	}
}

func TestAttributesRoundTripWithoutTheManagedEntry(t *testing.T) {
	// Capture keeps ordinary empty and binary attributes, never the managed signature entry, and
	// SetMetadata applies them with the observed mode and modification time.
	name := "user.binary"
	if runtime.GOOS == "darwin" {
		name = "binary"
	}
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.WriteFile(source, []byte("abc"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(source, name, []byte{0, 10, 255}, 0); err != nil {
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EPERM) {
			t.Skipf("ordinary xattrs unavailable: %v", err)
		}
		t.Fatal(err)
	}
	if err := signature.WritePath(source, signature.Entry{Size: 3, MtimeNS: 1}); err != nil {
		t.Skipf("signature xattrs unavailable: %v", err)
	}
	info, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	attrs, err := ReadAttributes(source, info, true)
	if err != nil {
		t.Fatal(err)
	}
	captured := false
	for _, xattr := range attrs.Xattrs {
		if signature.IsAttribute(xattr.Name) {
			t.Fatalf("captured the managed entry: %#v", attrs)
		}
		captured = captured || (xattr.Name == name && bytes.Equal(xattr.Value, []byte{0, 10, 255}))
	}
	if attrs.Owner == nil || !captured {
		t.Fatalf("attributes = %#v", attrs)
	}

	target := filepath.Join(root, "target")
	if err := os.WriteFile(target, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	modTime := time.Unix(1_700_000_000, 123_456_789)
	if err := SetMetadata(target, 0o640, modTime, attrs); err != nil {
		t.Fatal(err)
	}
	restored, err := os.Stat(target)
	if err != nil || restored.Mode().Perm() != 0o640 || !restored.ModTime().Equal(modTime) {
		t.Fatalf("restored = %v / %v", restored, err)
	}
	value := make([]byte, 8)
	n, err := unix.Getxattr(target, name, value)
	if err != nil || !bytes.Equal(value[:n], []byte{0, 10, 255}) {
		t.Fatalf("restored %q = %v / %v", name, value[:n], err)
	}
	if _, status, err := signature.Read(target); err != nil || status != signature.Missing {
		t.Fatalf("target signature = %v / %v, want missing", status, err)
	}
}

func TestSetMetadataGivesNoOwnerModeBitsWithoutAnOwner(t *testing.T) {
	// A source that records no owner leaves the file with its creator, whom a program must not run as.
	filename := filepath.Join(t.TempDir(), "program")
	require.NoError(t, os.WriteFile(filename, []byte("program"), 0o600))
	require.NoError(t, SetMetadata(filename, os.ModeSetuid|os.ModeSetgid|os.ModeSticky|0o751, time.Unix(1, 0), Attributes{}))

	info, err := os.Stat(filename)
	require.NoError(t, err)
	require.Equal(t, os.ModeSticky|0o751, info.Mode())
}
