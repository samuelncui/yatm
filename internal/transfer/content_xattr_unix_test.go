//go:build darwin || linux

package transfer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/internal/fileio/signature"
	"golang.org/x/sys/unix"
)

func TestContentNativeXattrsRoundTrip(t *testing.T) {
	// Native capture passes ordinary empty/binary attributes once and excludes cache namespaces.
	root := t.TempDir()
	source := writeSourceFile(t, root, "source", []byte("abc"))
	attrs := map[string][]byte{"user.empty": {}, "user.binary": {0, 10, 255}, "user.raw=key": {1}}
	for name, value := range attrs {
		if err := unix.Setxattr(source, name, value, 0); err != nil {
			if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EPERM) {
				t.Skipf("ordinary xattrs unavailable: %v", err)
			}
			t.Fatal(err)
		}
	}
	if err := unix.Setxattr(source, signatureAttribute, []byte("stale cache"), 0); err != nil {
		t.Fatal(err)
	}
	var captured ContentMetadata
	archive := &testContentItem{
		SimpleJob: &SimpleJob{Path: source, Dsts: []string{"member"}},
		targets: []ContentTarget{testContentTarget(func(
			_ context.Context, metadata ContentMetadata,
		) (ContentWriter, error) {
			captured = metadata
			return &testContentWriter{Writer: io.Discard, finish: func(error) error { return nil }}, nil
		})},
	}
	callback, _ := collectResults()
	if err := runStream(
		context.Background(),
		callback,
		[]Item{archive},
		SetToDevice(LinearDevice(true)),
		WithHashPolicy(HashRead),
	); err != nil {
		t.Fatal(err)
	}
	if _, ok := captured.Xattrs[signatureAttribute]; ok {
		t.Fatal("managed cache leaked into content metadata")
	}
	for name, value := range attrs {
		if !bytes.Equal(captured.Xattrs[name], value) {
			t.Fatalf("captured %q=%v", name, captured.Xattrs[name])
		}
	}

	// Restored native outputs apply attributes and regenerate their cache from actual bytes.
	captured.Xattrs["acp.signature"] = []byte("foreign cache")
	captured.Xattrs["user.acp.signature"] = []byte("foreign cache")
	destination := filepath.Join(root, "restored")
	restore := &testContentItem{
		SimpleJob: &SimpleJob{Path: "member", Dsts: []string{destination}},
		source: testContentSource(func(context.Context) (fs.File, error) {
			return &testContentFile{ReadCloser: io.NopCloser(strings.NewReader("abc")), metadata: captured}, nil
		}),
	}
	callback, batches := collectResults()
	if err := runStream(
		context.Background(),
		callback,
		[]Item{restore},
		SetFromDevice(LinearDevice(true)),
		WithHashPolicy(HashReadRefresh),
	); err != nil {
		t.Fatal(err)
	}
	if result := batches()[0][0]; result.Err != nil || result.Targets[0].Err != nil {
		t.Fatalf("result=%#v", result)
	}
	for name, value := range attrs {
		data := make([]byte, 10)
		n, err := unix.Getxattr(destination, name, data)
		if err != nil || !bytes.Equal(data[:n], value) {
			t.Fatalf("restored %q=%v, err=%v", name, data[:n], err)
		}
	}
	if _, valid, err := signature.ReadCached(destination); err != nil || !valid {
		t.Fatalf("destination cache not regenerated: valid=%v, err=%v", valid, err)
	}
}
