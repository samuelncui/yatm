package transfer

import (
	"fmt"
	"io/fs"
	"time"

	"github.com/samuelncui/yatm/internal/fileio"
)

type stat struct {
	info    fs.FileInfo // source facts collected once by indexing or enumeration
	size    int64       // length in bytes for regular files; system-dependent for others
	mode    fs.FileMode // file mode bits
	modTime time.Time   // modification time
	attrs   fileio.Attributes
}

func newStatWithContent(path string, fi fs.FileInfo, bounded bool) (*stat, error) {
	attrs, err := fileio.ReadAttributes(path, fi, bounded)
	if err != nil {
		return nil, fmt.Errorf("read sys stat failed, %w", err)
	}

	return &stat{
		info:    fi,
		size:    fi.Size(),
		mode:    fi.Mode(),
		modTime: fi.ModTime(),
		attrs:   attrs,
	}, nil
}

// restore applies the observed metadata to a written output.
func (j *stat) restore(name string) error {
	return fileio.SetMetadata(name, j.mode, j.modTime, j.attrs)
}

// nativeContentMetadata is the metadata snapshot a native source hands to content targets.
func nativeContentMetadata(j *stat) ContentMetadata {
	metadata := ContentMetadata{Info: j.info}
	for _, attr := range j.attrs.Xattrs {
		if metadata.Xattrs == nil {
			metadata.Xattrs = make(map[string][]byte)
		}
		metadata.Xattrs[attr.Name] = attr.Value
	}
	return metadata
}

// contentStat describes a content source from its snapshot. Endpoint ownership stays unknown while
// portable metadata and ordinary attributes are kept.
func contentStat(metadata ContentMetadata) *stat {
	attrs := make([]fileio.Xattr, 0, len(metadata.Xattrs))
	for name, value := range metadata.Xattrs {
		if !fileio.OrdinaryXattr(name) {
			continue
		}
		attrs = append(attrs, fileio.Xattr{Name: name, Value: value})
	}
	return &stat{
		info: metadata.Info, size: metadata.Info.Size(), mode: metadata.Info.Mode(),
		modTime: metadata.Info.ModTime(), attrs: fileio.Attributes{Xattrs: attrs},
	}
}
