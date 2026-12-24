package signature

import (
	"errors"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
)

// The stored entry is the Protobuf encoding of these proto3 messages:
//
//	message SignatureEntry { int64 size = 1; int64 mtime_ns = 2; bytes sha256 = 3; Decoded decoded = 4; }
//	message Decoded { string encoding = 1; int64 size = 2; bytes sha256 = 3; }
//
// A write omits zero values and orders fields by number, as proto3 marshaling does, so entries keep
// the bytes earlier releases wrote. A read follows Protobuf decoding: an unknown field, or a known
// one of another wire type, is skipped; a repeated scalar keeps its last value; repeated messages
// merge.
const (
	entrySize    protowire.Number = 1
	entryMtimeNS protowire.Number = 2
	entrySHA256  protowire.Number = 3
	entryDecoded protowire.Number = 4

	decodedEncoding protowire.Number = 1
	decodedSize     protowire.Number = 2
	decodedSHA256   protowire.Number = 3
)

var errInvalidUTF8 = errors.New("string field contains invalid UTF-8")

// marshal returns the stored form of an entry.
func marshal(entry Entry) ([]byte, error) {
	var encoded []byte
	encoded = appendInt64(encoded, entrySize, entry.Size)
	encoded = appendInt64(encoded, entryMtimeNS, entry.MtimeNS)
	encoded = appendBytes(encoded, entrySHA256, entry.SHA256)
	if decoded := entry.Decoded; decoded != nil {
		if !utf8.ValidString(decoded.Encoding) {
			return nil, errInvalidUTF8
		}
		var nested []byte
		nested = appendBytes(nested, decodedEncoding, []byte(decoded.Encoding))
		nested = appendInt64(nested, decodedSize, decoded.Size)
		nested = appendBytes(nested, decodedSHA256, decoded.SHA256)
		encoded = protowire.AppendTag(encoded, entryDecoded, protowire.BytesType)
		encoded = protowire.AppendBytes(encoded, nested)
	}
	return encoded, nil
}

func appendInt64(encoded []byte, number protowire.Number, value int64) []byte {
	if value == 0 {
		return encoded
	}
	encoded = protowire.AppendTag(encoded, number, protowire.VarintType)
	return protowire.AppendVarint(encoded, uint64(value))
}

func appendBytes(encoded []byte, number protowire.Number, value []byte) []byte {
	if len(value) == 0 {
		return encoded
	}
	encoded = protowire.AppendTag(encoded, number, protowire.BytesType)
	return protowire.AppendBytes(encoded, value)
}

// unmarshal decodes the stored form of an entry without validating its facts.
func unmarshal(encoded []byte) (Entry, error) {
	var entry Entry
	err := eachField(encoded, func(f field) error {
		switch {
		case f.number == entrySize && f.typ == protowire.VarintType:
			entry.Size = int64(f.varint)
		case f.number == entryMtimeNS && f.typ == protowire.VarintType:
			entry.MtimeNS = int64(f.varint)
		case f.number == entrySHA256 && f.typ == protowire.BytesType:
			entry.SHA256 = append([]byte(nil), f.bytes...)
		case f.number == entryDecoded && f.typ == protowire.BytesType:
			if entry.Decoded == nil {
				entry.Decoded = new(Decoded)
			}
			return unmarshalDecoded(f.bytes, entry.Decoded)
		}
		return nil
	})
	return entry, err
}

// unmarshalDecoded merges one encoded decoded description into decoded.
func unmarshalDecoded(encoded []byte, decoded *Decoded) error {
	return eachField(encoded, func(f field) error {
		switch {
		case f.number == decodedEncoding && f.typ == protowire.BytesType:
			if !utf8.Valid(f.bytes) {
				return errInvalidUTF8
			}
			decoded.Encoding = string(f.bytes)
		case f.number == decodedSize && f.typ == protowire.VarintType:
			decoded.Size = int64(f.varint)
		case f.number == decodedSHA256 && f.typ == protowire.BytesType:
			decoded.SHA256 = append([]byte(nil), f.bytes...)
		}
		return nil
	})
}

// field is one field of a stored message with its varint or length-delimited value; other wire
// types carry no value a known field uses.
type field struct {
	number protowire.Number
	typ    protowire.Type
	varint uint64
	bytes  []byte
}

// eachField calls use for every field of one message in stored order.
func eachField(encoded []byte, use func(field) error) error {
	for len(encoded) > 0 {
		number, typ, n := protowire.ConsumeTag(encoded)
		if n < 0 {
			return protowire.ParseError(n)
		}
		encoded = encoded[n:]
		f := field{number: number, typ: typ}
		switch typ {
		case protowire.VarintType:
			f.varint, n = protowire.ConsumeVarint(encoded)
		case protowire.BytesType:
			f.bytes, n = protowire.ConsumeBytes(encoded)
		default:
			n = protowire.ConsumeFieldValue(number, typ, encoded)
		}
		if n < 0 {
			return protowire.ParseError(n)
		}
		encoded = encoded[n:]
		if err := use(f); err != nil {
			return err
		}
	}
	return nil
}
