package library

import (
	"bytes"
	"context"
	"encoding/binary"
	"slices"
)

type TrackingKind string

const (
	TrackingNative TrackingKind = "native_object"
)

// NativeKeyValue is the key value of a native_object key: the inode number, the file's own birth time
// and the inode generation, 8 bytes each, so a reused inode number gives a different value.
func NativeKeyValue(inode uint64, birthNS int64, generation uint64) []byte {
	value := make([]byte, nativeKeyValueSize)
	binary.BigEndian.PutUint64(value, inode)
	binary.BigEndian.PutUint64(value[8:], uint64(birthNS))
	binary.BigEndian.PutUint64(value[16:], generation)
	return value
}

// SplitNativeKeyValue reads the parts of a native_object key value; ok is false for any other length.
func SplitNativeKeyValue(value []byte) (inode uint64, birthNS int64, generation uint64, ok bool) {
	if len(value) != nativeKeyValueSize {
		return 0, 0, 0, false
	}
	return binary.BigEndian.Uint64(value), int64(binary.BigEndian.Uint64(value[8:])), binary.BigEndian.Uint64(value[16:]), true
}

const nativeKeyValueSize = 24

// Equal reports whether two keys are the same: equal kind, scope and value. Keys of different
// scopes prove nothing, and a key without a scope names nothing.
func (k *FileTrackingKey) Equal(other *FileTrackingKey) bool {
	return k.Kind == other.Kind && k.Scope != "" && k.Scope == other.Scope && bytes.Equal(k.KeyValue, other.KeyValue)
}

// NativeReplaced reports whether observed native evidence proves that the recorded object was replaced:
// an observation in the same filesystem names another object. Another filesystem proves nothing.
func NativeReplaced(recorded, observed []*FileTrackingKey) bool {
	for _, old := range recorded {
		if old.Kind != TrackingNative || old.Scope == "" || len(old.KeyValue) == 0 {
			continue
		}
		for _, key := range observed {
			if key.Kind == TrackingNative && key.Scope == old.Scope && !bytes.Equal(key.KeyValue, old.KeyValue) {
				return true
			}
		}
	}
	return false
}

// SameTrackingKeys reports whether an observation names exactly the stored keys, so the current
// content is the recorded one and publishing the observation would change nothing.
func SameTrackingKeys(stored, observed []*FileTrackingKey) bool {
	if len(stored) != len(observed) {
		return false
	}
	for _, key := range observed {
		if !slices.ContainsFunc(stored, key.Equal) {
			return false
		}
	}
	return true
}

// FileTrackingKey supplies candidates, not unique ownership of an observed identifier.
type FileTrackingKey struct {
	FileID int64        `gorm:"primaryKey;autoIncrement:false" json:"file_id"`
	Kind   TrackingKind `gorm:"primaryKey;type:varchar(32);index:idx_file_tracking_lookup,priority:1" json:"kind"`
	// Scope is the filesystem's own identity; keys of different scopes never match.
	Scope string `gorm:"type:varchar(256);index:idx_file_tracking_lookup,priority:2" json:"scope"`
	// KeyValue is the object's identity as its kind defines it; see NativeKeyValue.
	KeyValue []byte `gorm:"type:varbinary(256);index:idx_file_tracking_lookup,priority:3" json:"key_value"`
}

// ReadFileTrackingKeys reads the retained evidence of several Files at once, keyed by File ID, so a
// caller that already holds recorded associations does not query once per row.
func (l *Library) ReadFileTrackingKeys(ctx context.Context, fileIDs []int64) (map[int64][]*FileTrackingKey, error) {
	result := make(map[int64][]*FileTrackingKey, len(fileIDs))
	if len(fileIDs) == 0 {
		return result, nil
	}
	var keys []*FileTrackingKey
	if err := l.readDB().WithContext(ctx).Where("file_id IN ?", fileIDs).Find(&keys).Error; err != nil {
		return nil, err
	}
	for _, key := range keys {
		result[key.FileID] = append(result[key.FileID], key)
	}
	return result, nil
}
