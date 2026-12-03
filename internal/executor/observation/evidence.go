package observation

import (
	"encoding/binary"

	"github.com/samuelncui/yatm/internal/library"
)

// Evidence is private matching input, not a user-configurable identity policy.
type Evidence struct {
	Scope      string `gorm:"index:,composite:native,priority:1"`
	Key        []byte `gorm:"type:varbinary(256);index:,composite:native,priority:2"`
	BirthNS    int64  `json:"birth_ns,string"`
	Generation uint64
}

func FromKeys(keys []*library.FileTrackingKey) Evidence {
	// Convert known mechanisms explicitly; unsupported evidence never changes matching policy.
	var evidence Evidence
	for _, key := range keys {
		switch key.Kind {
		case library.TrackingNative:
			inode, birthNS, generation, ok := library.SplitNativeKeyValue(key.KeyValue)
			if !ok {
				continue
			}
			evidence.Scope, evidence.Key = key.Scope, binary.BigEndian.AppendUint64(nil, inode)
			evidence.BirthNS, evidence.Generation = birthNS, generation
		}
	}
	return evidence
}

func (e Evidence) Keys() []*library.FileTrackingKey {
	var keys []*library.FileTrackingKey
	if len(e.Key) > 0 {
		keys = append(keys, &library.FileTrackingKey{Kind: library.TrackingNative, Scope: e.Scope,
			KeyValue: library.NativeKeyValue(binary.BigEndian.Uint64(e.Key), e.BirthNS, e.Generation)})
	}
	return keys
}

// SameObject applies the Library's exact key equality to staged evidence.
func (e Evidence) SameObject(other Evidence) bool {
	left, right := e.Keys(), other.Keys()
	return len(left) == 1 && len(right) == 1 && left[0].Equal(right[0])
}
