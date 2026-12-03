package entity

import (
	"database/sql"
	"database/sql/driver"
	"encoding/binary"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

var (
	_ = sql.Scanner(&StorageMetadata{})
	_ = driver.Valuer(&StorageMetadata{})
	_ = sql.Scanner(&StoragePosition{})
	_ = driver.Valuer(&StoragePosition{})
)

func (x *StoragePosition) Scan(src any) error           { return Scan(x, src) }
func (x *StoragePosition) Value() (driver.Value, error) { return Value(x) }

func (x *StorageMetadata) Scan(src any) error {
	return Scan(x, src)
}

func (x *StorageMetadata) Value() (driver.Value, error) {
	if x == nil {
		return nil, nil
	}
	return Value(x)
}

func (x *StorageMetadata) MarshalJSON() ([]byte, error) {
	return protojson.Marshal(x)
}

func (x *StorageMetadata) UnmarshalJSON(data []byte) error {
	return protojson.Unmarshal(data, x)
}

// WithCompression returns metadata naming the algorithm YATM compressed its copy with: a copy of
// metadata, or new metadata holding only that part when it is nil. An empty algorithm returns
// metadata unchanged.
func WithCompression(metadata *StorageMetadata, algorithm string) *StorageMetadata {
	if algorithm == "" {
		return metadata
	}
	result := &StorageMetadata{}
	if metadata != nil {
		result = proto.Clone(metadata).(*StorageMetadata)
	}
	result.Compression = algorithm
	return result
}

// StorageOrder derives the key that sorts a copy's reads into physical order from its placement:
// the member's first Tape file and byte for tar, and the first extent of the file's content for
// LTFS. It is empty for a copy with no sequential placement. No table stores it except as an index
// column derived with this function.
func StorageOrder(metadata *StorageMetadata) []byte {
	if tar := metadata.GetTar(); tar != nil {
		return TarStorageOrder(tar)
	}
	extents := metadata.GetLtfs().GetExtents()
	if len(extents) == 0 {
		return []byte{}
	}
	first := extents[0]
	for _, extent := range extents[1:] {
		if extent.FileOffsetBytes < first.FileOffsetBytes {
			first = extent
		}
	}
	order := make([]byte, 17)
	if first.Partition != "" {
		order[0] = first.Partition[0]
	}
	binary.BigEndian.PutUint64(order[1:9], first.StartBlock)
	binary.BigEndian.PutUint64(order[9:17], first.ByteOffset)
	return order
}
