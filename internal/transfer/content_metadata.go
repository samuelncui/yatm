package transfer

import (
	"fmt"
	"io/fs"
	"time"

	"github.com/samuelncui/yatm/internal/fileio"
	"github.com/samuelncui/yatm/internal/fileio/signature"
)

type contentInfo struct {
	name    string
	size    int64
	mode    fs.FileMode
	modTime time.Time
}

func (i contentInfo) Name() string       { return i.name }
func (i contentInfo) Size() int64        { return i.size }
func (i contentInfo) Mode() fs.FileMode  { return i.mode }
func (i contentInfo) ModTime() time.Time { return i.modTime }
func (i contentInfo) IsDir() bool        { return i.mode.IsDir() }
func (i contentInfo) Sys() any           { return nil }

func snapshotContentMetadata(metadata ContentMetadata) (ContentMetadata, error) {
	// Record portable facts once; endpoint Sys never supplies native ownership metadata.
	if metadata.Info == nil {
		return ContentMetadata{}, fmt.Errorf("content source metadata has no file info")
	}
	info := contentInfo{
		name: metadata.Info.Name(), size: metadata.Info.Size(),
		mode: metadata.Info.Mode(), modTime: metadata.Info.ModTime(),
	}
	if !info.mode.IsRegular() || info.size < 0 {
		return ContentMetadata{}, fmt.Errorf("content source is not a regular file with a nonnegative size")
	}

	// Validate each allocation before copying and exclude both managed cache namespaces.
	result := ContentMetadata{Info: info}
	count, total := 0, 0
	for name, value := range metadata.Xattrs {
		if signature.IsAttribute(name) {
			continue
		}
		count++
		var err error
		total, err = fileio.CheckXattr(name, len(value), count, total)
		if err != nil {
			return ContentMetadata{}, err
		}
		if result.Xattrs == nil {
			result.Xattrs = make(map[string][]byte)
		}
		result.Xattrs[name] = append([]byte{}, value...)
	}
	return result, nil
}
