// Package framedtar writes and reads framed PAX tar objects.
//
// An object is a PAX tar stored entirely in Zstandard or LZ4 frames, which the public zstd or lz4 tool
// and tar read together. Each file is one member: its header chain, its content, the zero padding of its
// last 512-byte block and its trailer, a PAX global header whose only record is a comment that holds the
// file's signature entry in text form. A member's frames hold nothing else. A frame starts at each
// member, after each frame size of plaintext and where a voided member turns from Raw to compressed
// frames. Tar's two zero blocks follow the last member in a frame of their own.
package framedtar

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/fileio/signature"
)

const (
	blockBytes = 512
	// maxHeaderBytes bounds a member's encoded header chain. Go's archive/tar bounds each extension
	// payload to 1 MiB, so a chain within it is readable.
	maxHeaderBytes = 1<<20 + 1024
	// trailerBytes is the size of every trailer the Writer emits: a header block and one payload block,
	// which holds the longest signature text.
	trailerBytes = 2 * blockBytes
	// endBytes is the size of tar's end-of-archive blocks.
	endBytes = 2 * blockBytes

	xattrRecord   = "SCHILY.xattr."
	commentRecord = "comment"
	voidKey       = "void"
)

// ErrHeader reports a file whose facts the header cannot hold. The Writer has then emitted nothing for
// it and takes further members.
var ErrHeader = errors.New("unsupported tar member header")

// Options is one object's frozen Compression choice. Its zero value is Compression off: Zstandard frames
// with every file Raw.
type Options struct {
	// Rule decides which files are compressed; the others go into Raw frames.
	Rule compression.Rule
	// Stream holds the algorithm of every frame in the object, the level, the workers and the frame size.
	// An empty algorithm is Zstandard.
	Stream compression.StreamOptions
}

// stream returns the codec options of the object.
func (o Options) stream() compression.StreamOptions {
	stream := o.Stream
	if stream.Algorithm == "" {
		stream.Algorithm = compression.Zstd
	}
	return stream
}

// Check refuses options that no object can have.
func (o Options) Check() error {
	stream := o.stream()
	if stream.Algorithm != compression.Zstd && stream.Algorithm != compression.LZ4 {
		return fmt.Errorf("framed tar requires the zstd or lz4 algorithm, algorithm=%q", stream.Algorithm)
	}
	if stream.FrameBytes == 0 {
		return nil
	}
	return compression.CheckFrameBytes(int64(stream.FrameBytes))
}

// Bound returns the most bytes a member's frames can occupy, finished or voided at any point. It refuses
// the headers Writer.Open refuses.
func (o Options) Bound(header Header) (uint64, error) {
	encoded, err := encodeHeader(header)
	if err != nil {
		return 0, err
	}

	return o.stream().Bound(plainBytes(encoded, header)), nil
}

// EndBound returns the most bytes the frame that Writer.Close adds can occupy.
func (o Options) EndBound() uint64 { return o.stream().Bound(endBytes) }

// Extent is a run of bytes, from Start up to but not including End.
type Extent struct{ Start, End uint64 }

// Size returns the bytes the extent spans.
func (e Extent) Size() uint64 { return e.End - e.Start }

// compressedBy returns the algorithm that compressed a member: the format of its frames when they take
// fewer bytes than the plain bytes of tar they hold, and none otherwise. Raw frames always take more.
func compressedBy(format compression.Algorithm, extent Extent, plain uint64) compression.Algorithm {
	if extent.Size() < plain {
		return format
	}
	return ""
}

// Header holds the facts of a file that its tar header records.
type Header struct {
	// Name is the member's relative path.
	Name string
	// Info gives the size, mode and modification time of a regular file.
	Info fs.FileInfo
	// Xattrs holds the extended attributes with their raw values.
	Xattrs map[string][]byte

	encoded []byte // the header chain, once Encode made it
}

// Encode makes the header's encoding once for the Bound and the Open that follow, which otherwise each
// make it. The facts must not change after it.
func (h *Header) Encode() (err error) {
	h.encoded, err = encodeHeader(*h)
	return err
}

// Trailer is what a member's trailer records after its content.
type Trailer struct {
	// Signature describes the file; its SHA256 is empty when the hash is unknown, as for a voided member.
	Signature signature.Entry
	// Void reports a member whose source failed: zeros stand for the content that could not be read, and
	// the member holds no copy of the file.
	Void bool
}

// encodeHeader returns a member's encoded header chain. Every refusal wraps ErrHeader.
func encodeHeader(header Header) ([]byte, error) {
	if header.encoded != nil {
		return header.encoded, nil
	}

	// Only a regular file of a representable size with a readable path has a header.
	info := header.Info
	if info == nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w, not a regular file", ErrHeader)
	}
	if info.Size() < 0 || info.Size() > math.MaxInt64-(blockBytes-1) {
		return nil, fmt.Errorf("%w, size=%d", ErrHeader, info.Size())
	}
	if err := entity.ValidateRelativePath(header.Name); err != nil {
		return nil, fmt.Errorf("%w, %w", ErrHeader, err)
	}

	// Standard tar permission bits encode Go's special mode flags separately from Perm.
	mode := info.Mode()
	h := &tar.Header{Name: header.Name, Typeflag: tar.TypeReg, Format: tar.FormatPAX, Size: info.Size(),
		Mode: int64(mode.Perm()), ModTime: info.ModTime(), PAXRecords: make(map[string]string, len(header.Xattrs))}
	if mode&fs.ModeSetuid != 0 {
		h.Mode |= 04000
	}
	if mode&fs.ModeSetgid != 0 {
		h.Mode |= 02000
	}
	if mode&fs.ModeSticky != 0 {
		h.Mode |= 01000
	}
	for name, value := range header.Xattrs {
		if err := checkXattrName(name); err != nil {
			return nil, fmt.Errorf("%w, %w", ErrHeader, err)
		}
		h.PAXRecords[xattrRecord+name] = string(value)
	}

	// The standard writer encodes the chain, which must stay within what a reader accepts.
	encoded, err := encodeChain(h)
	if err != nil {
		return nil, fmt.Errorf("%w, %w", ErrHeader, err)
	}
	if len(encoded) > maxHeaderBytes {
		return nil, fmt.Errorf("%w, metadata takes %d bytes, more than %d", ErrHeader, len(encoded), maxHeaderBytes)
	}
	return encoded, nil
}

// plainBytes returns the bytes of tar a member holds: its encoded header chain, its padded content and
// its trailer.
func plainBytes(encoded []byte, header Header) uint64 {
	return uint64(len(encoded)) + paddedBytes(header.Info.Size()) + trailerBytes
}

// trailerHeader is the header block of every trailer, as the standard writer emits it. Only its size and
// checksum fields differ between trailers.
var trailerHeader = func() []byte {
	encoded, err := encodeChain(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Format: tar.FormatPAX,
		PAXRecords: map[string]string{commentRecord: "x"}})
	if err != nil {
		panic(err)
	}
	return encoded[:blockBytes]
}()

// encodeTrailer returns a member's encoded trailer, the bytes the standard writer emits for its global
// header. Every small file has one, and that writer takes longer for it than the file's content does.
func encodeTrailer(trailer Trailer) ([]byte, error) {
	text, err := formatTrailer(trailer)
	if err != nil {
		return nil, err
	}

	// A PAX record starts with its own length in decimal, that number included.
	rest := " " + commentRecord + "=" + text + "\n"
	length := len(rest) + len(strconv.Itoa(len(rest)))
	length = len(rest) + len(strconv.Itoa(length))
	if length > trailerBytes-blockBytes {
		return nil, fmt.Errorf("tar trailer takes %d bytes, more than its block", length)
	}

	// Fill the size and then the checksum, which counts its own field as spaces.
	encoded := make([]byte, trailerBytes)
	copy(encoded, trailerHeader)
	copy(encoded[blockBytes:], strconv.Itoa(length)+rest)
	copy(encoded[124:136], fmt.Sprintf("%011o\x00", length))
	copy(encoded[148:156], "        ")
	sum := 0
	for _, value := range encoded[:blockBytes] {
		sum += int(value)
	}
	copy(encoded[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return encoded, nil
}

// encodeChain returns the whole blocks the standard writer emits for one header.
func encodeChain(header *tar.Header) ([]byte, error) {
	var encoded bytes.Buffer
	if err := tar.NewWriter(&encoded).WriteHeader(header); err != nil {
		return nil, fmt.Errorf("encode tar header failed, %w", err)
	}

	// The standard writer leaves the payload of a global header unpadded until the next header.
	padded := paddedBytes(int64(encoded.Len()))
	return append(encoded.Bytes(), make([]byte, padded-uint64(encoded.Len()))...), nil
}

// formatTrailer returns a trailer's comment: the signature's text form, then " void=1" for a voided
// member.
func formatTrailer(trailer Trailer) (string, error) {
	text, err := signature.FormatText(trailer.Signature)
	if err != nil {
		return "", err
	}
	if trailer.Void {
		text += " " + voidKey + "=1"
	}
	return text, nil
}

// parseTrailer reads a global header's comment. found is false for a comment that holds no signature,
// which belongs to another program.
func parseTrailer(comment string) (trailer Trailer, found bool, err error) {
	entry, found, err := signature.ParseText(comment)
	if err != nil || !found {
		return Trailer{}, found, err
	}

	// The signature leaves the container's own token to this package.
	trailer.Signature = entry
	for token := range strings.SplitSeq(comment, " ") {
		key, value, _ := strings.Cut(token, "=")
		if key != voidKey {
			continue
		}
		if value != "1" || trailer.Void {
			return Trailer{}, true, fmt.Errorf("parse tar trailer failed, token=%q", token)
		}
		trailer.Void = true
	}
	return trailer, true, nil
}

func checkXattrName(name string) error {
	if len(name) == 0 || strings.ContainsAny(name, "\x00\n=") || !utf8.ValidString(name) {
		return fmt.Errorf("unsupported tar xattr name, name=%q", name)
	}
	return nil
}

// paddedBytes returns size rounded up to whole tar blocks.
func paddedBytes(size int64) uint64 {
	return (uint64(size) + blockBytes - 1) / blockBytes * blockBytes
}
