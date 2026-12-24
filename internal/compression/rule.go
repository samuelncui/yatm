package compression

import (
	"path"
	"strings"

	"github.com/samuelncui/yatm/entity"
)

// MinContentBytes is the smallest content compressed; smaller files are written as is.
const MinContentBytes = 4 << 10

// Suffix returns the name suffix of a compressed LTFS, Volume or Disc copy of an algorithm; an unknown
// algorithm has none.
func Suffix(algorithm Algorithm) string {
	switch algorithm {
	case Zstd:
		return ".yatm.zst"
	case LZ4:
		return ".yatm.lz4"
	}
	return ""
}

// builtinExclusions lists already-compressed formats, lowercase without dots.
var builtinExclusions = []string{
	// Archives and compressed streams.
	"7z", "ace", "apk", "arc", "arj", "br", "bz2", "cab", "crx", "deb", "dmg", "ear", "gz", "jar", "lha", "lrz",
	"lz", "lz4", "lzh", "lzma", "lzo", "msix", "nupkg", "rar", "rpm", "rz", "rzip", "sit", "sitx", "squashfs",
	"sz", "tbz", "tbz2", "tgz", "tlz", "txz", "tzo", "tzst", "war", "whl", "xpi", "xz", "z", "zip", "zipx",
	"zoo", "zst",
	// Images.
	"avif", "gif", "heic", "heif", "jp2", "jpe", "jpeg", "jpg", "jxl", "png", "webp",
	// Audio.
	"aac", "ape", "flac", "m4a", "m4b", "m4p", "m4r", "mka", "mp1", "mp2", "mp3", "mpa", "oga", "ogg", "opus",
	"spx", "wma", "wv",
	// Video.
	"3g2", "3gp", "avi", "f4v", "flv", "m1v", "m2ts", "m2v", "m4v", "mkv", "mov", "mp4", "mpeg", "mpg", "mpv",
	"mts", "ogm", "ogv", "qt", "rm", "rmvb", "vob", "webm", "wmv",
	// Zip-based documents.
	"3mf", "docm", "docx", "epub", "kmz", "odb", "odf", "odg", "odi", "odm", "odp", "ods", "odt", "otg", "oth",
	"otp", "ots", "ott", "oxt", "pptm", "pptx", "sxc", "sxd", "sxg", "sxm", "sxw", "xlsm", "xlsx",
	// Encrypted.
	"age", "gpg", "kdbx", "pgp",
}

// BuiltinExclusions returns a copy of the built-in excluded extensions.
func BuiltinExclusions() []string { return append([]string(nil), builtinExclusions...) }

// Rule decides, for one Media operation, which files have their content compressed.
type Rule struct {
	suffix   string
	enabled  bool
	excluded map[string]struct{}
	only     map[string]struct{} // empty allows every extension the excluded list allows
}

// NewRule freezes an operation's algorithm, switch, excluded extensions and only-compress extensions.
func NewRule(algorithm Algorithm, enabled bool, excluded, only []string) Rule {
	return Rule{suffix: Suffix(algorithm), enabled: enabled, excluded: extensionSet(excluded), only: extensionSet(only)}
}

// Enabled reports whether the operation compresses files at all.
func (r Rule) Enabled() bool { return r.enabled }

func extensionSet(extensions []string) map[string]struct{} {
	set := make(map[string]struct{}, len(extensions))
	for _, extension := range extensions {
		set[strings.ToLower(extension)] = struct{}{}
	}
	return set
}

// Content reports whether a file's content is compressed. name is the target path; only its base
// name's extension matters. An excluded extension is never compressed, and a non-empty only list
// compresses nothing outside it, including names without an extension.
func (r Rule) Content(name string, size int64) bool {
	if !r.enabled || size < MinContentBytes {
		return false
	}
	extension, ok := fileExtension(name)
	if _, excluded := r.excluded[extension]; ok && excluded {
		return false
	}
	if len(r.only) == 0 {
		return true
	}
	_, listed := r.only[extension]
	return ok && listed
}

// Suffixed reports whether an LTFS, Volume or Disc copy is stored compressed as name plus the algorithm's
// suffix. An original whose suffixed base name would exceed the component limit is written as is.
// An original ending in `.zst` or `.lz4` is excluded only while the built-in excluded list is in
// use; no name decides what a copy is, since its signature entry does.
func (r Rule) Suffixed(name string, size int64) bool {
	if len(path.Base(name))+len(r.suffix) > entity.MaxNameBytes {
		return false
	}
	return r.Content(name, size)
}

// fileExtension returns the lowercase extension of a path's base name: the part after its last dot. A
// base name whose only dot is its first character, and one ending in a dot, have none.
func fileExtension(name string) (string, bool) {
	base := path.Base(name)
	dot := strings.LastIndexByte(base, '.')
	if dot <= 0 || dot == len(base)-1 {
		return "", false
	}
	return strings.ToLower(base[dot+1:]), true
}

// ParseAlgorithm returns the algorithm a stored or requested name states, "zstd" or "lz4"; any other
// name, the empty one included, states none.
func ParseAlgorithm(name string) (Algorithm, bool) {
	switch algorithm := Algorithm(name); algorithm {
	case Zstd, LZ4:
		return algorithm, true
	}
	return "", false
}

// LevelOf maps a wire level to its codec level; an unspecified or unknown value has none.
func LevelOf(value entity.CompressionLevel) (Level, bool) {
	switch value {
	case entity.CompressionLevel_COMPRESSION_LEVEL_FASTEST:
		return LevelFastest, true
	case entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT:
		return LevelDefault, true
	case entity.CompressionLevel_COMPRESSION_LEVEL_BETTER:
		return LevelBetter, true
	case entity.CompressionLevel_COMPRESSION_LEVEL_BEST:
		return LevelBest, true
	}
	return 0, false
}
