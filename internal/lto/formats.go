// Package lto is the one table of what differs between the LTO formats. Whatever depends on the generation of
// a cartridge or drive takes its values from here.
package lto

// Format is one recorded LTO format: its cartridges, and the drives that read them as published by their
// makers. docs/research/tape-read-ordering.md gives the source of each value.
type Format struct {
	// DensityCode is what a drive reports for a cartridge recorded in the format. It names the format of
	// the cartridge, not the generation of the drive, because a drive also reads earlier formats.
	DensityCode uint32
	Name        string

	// NativeBytes is the capacity without compression, and CompressionRatio what the makers assume of it.
	NativeBytes      float64
	CompressionRatio float64

	// Wraps is how many times the tape passes the head from one end to the other, shared evenly by the four
	// data bands, and Tracks how many tracks one pass records.
	Wraps, Tracks int
	// Partitions is the most partitions a cartridge can have.
	Partitions int

	// BytesPerSecond is the native rate that every drive reaches, and FullHeightBytesPerSecond that of a
	// full-height drive.
	BytesPerSecond, FullHeightBytesPerSecond float64
	// RewindSeconds is the time to rewind the whole length of the tape, and UnloadSeconds that to unload it
	// once it is rewound.
	RewindSeconds, UnloadSeconds float64

	// Directory is the layout of the tape directory in the cartridge memory; the zero value is unknown.
	Directory Directory
}

// Bands is the number of data bands of every format.
const Bands = 4

// Directory describes the tape directory, page 0x103 of the cartridge memory: a header and one entry for
// each wrap, or for each half wrap, with its data set ID, its write pass and its record and filemark counts.
type Directory struct {
	// Version is the page version nibble observed on hardware, or zero where none was observed.
	Version byte
	// HeaderBytes and EntryBytes are the lengths of the header and of one entry.
	HeaderBytes, EntryBytes int
	HalfWraps               bool
	// Records and Filemarks are the offsets of the counts in an entry, which add up.
	Records, Filemarks []int
	// PassAndDataSet tells that an entry starts with the write pass before the data set ID.
	PassAndDataSet bool
}

// directory returns the layout that all formats after LTO-1 share, but for the header and entry lengths.
func directory(version byte, header, entry int) Directory {
	return Directory{Version: version, HeaderBytes: header, EntryBytes: entry, Records: []int{8, 12}, Filemarks: []int{16, 20}, PassAndDataSet: true}
}

// Formats lists the formats by density code, which is also the order of the generations.
var Formats = []Format{
	{DensityCode: 0x40, Name: "LTO-1", NativeBytes: 100e9, CompressionRatio: 2, Wraps: 48, Tracks: 8, Partitions: 1,
		BytesPerSecond: 20e6, FullHeightBytesPerSecond: 20e6, RewindSeconds: 142, UnloadSeconds: 13,
		Directory: Directory{HeaderBytes: 16, EntryBytes: 16, HalfWraps: true, Records: []int{4}, Filemarks: []int{8}}},
	{DensityCode: 0x42, Name: "LTO-2", NativeBytes: 200e9, CompressionRatio: 2, Wraps: 64, Tracks: 8, Partitions: 1,
		BytesPerSecond: 30e6, FullHeightBytesPerSecond: 30e6, RewindSeconds: 88, UnloadSeconds: 13, Directory: directory(0, 16, 28)},
	{DensityCode: 0x44, Name: "LTO-3", NativeBytes: 400e9, CompressionRatio: 2, Wraps: 44, Tracks: 16, Partitions: 1,
		BytesPerSecond: 80e6, FullHeightBytesPerSecond: 80e6, RewindSeconds: 78, UnloadSeconds: 19, Directory: directory(0, 16, 32)},
	{DensityCode: 0x46, Name: "LTO-4", NativeBytes: 800e9, CompressionRatio: 2, Wraps: 56, Tracks: 16, Partitions: 1,
		BytesPerSecond: 120e6, FullHeightBytesPerSecond: 120e6, RewindSeconds: 93, UnloadSeconds: 19, Directory: directory(0, 16, 32)},
	{DensityCode: 0x58, Name: "LTO-5", NativeBytes: 1500e9, CompressionRatio: 2, Wraps: 80, Tracks: 16, Partitions: 2,
		BytesPerSecond: 140e6, FullHeightBytesPerSecond: 140e6, RewindSeconds: 96, UnloadSeconds: 19, Directory: directory(4, 16, 32)},
	{DensityCode: 0x5a, Name: "LTO-6", NativeBytes: 2500e9, CompressionRatio: 2.5, Wraps: 136, Tracks: 16, Partitions: 4,
		BytesPerSecond: 160e6, FullHeightBytesPerSecond: 160e6, RewindSeconds: 98, UnloadSeconds: 19, Directory: directory(5, 48, 32)},
	{DensityCode: 0x5c, Name: "LTO-7", NativeBytes: 6000e9, CompressionRatio: 2.5, Wraps: 112, Tracks: 32, Partitions: 4,
		BytesPerSecond: 300e6, FullHeightBytesPerSecond: 300e6, RewindSeconds: 114, UnloadSeconds: 17, Directory: directory(0, 48, 32)},
	{DensityCode: 0x5d, Name: "LTO-M8", NativeBytes: 9000e9, CompressionRatio: 2.5, Wraps: 168, Tracks: 32, Partitions: 4,
		BytesPerSecond: 300e6, FullHeightBytesPerSecond: 300e6, RewindSeconds: 114, UnloadSeconds: 24, Directory: directory(0, 48, 32)},
	{DensityCode: 0x5e, Name: "LTO-8", NativeBytes: 12000e9, CompressionRatio: 2.5, Wraps: 208, Tracks: 32, Partitions: 4,
		BytesPerSecond: 300e6, FullHeightBytesPerSecond: 360e6, RewindSeconds: 114, UnloadSeconds: 24, Directory: directory(0, 48, 32)},
	{DensityCode: 0x60, Name: "LTO-9", NativeBytes: 18000e9, CompressionRatio: 2.5, Wraps: 280, Tracks: 32, Partitions: 4,
		BytesPerSecond: 300e6, FullHeightBytesPerSecond: 400e6, RewindSeconds: 123, UnloadSeconds: 28, Directory: directory(0, 48, 32)},
	{DensityCode: 0x62, Name: "LTO-10", NativeBytes: 30000e9, CompressionRatio: 2.5, Wraps: 472, Tracks: 32, Partitions: 4,
		BytesPerSecond: 400e6, FullHeightBytesPerSecond: 400e6, RewindSeconds: 118, UnloadSeconds: 27},
	{DensityCode: 0x63, Name: "LTO-10P", NativeBytes: 40000e9, CompressionRatio: 2.5, Wraps: 472, Tracks: 32, Partitions: 4,
		BytesPerSecond: 400e6, FullHeightBytesPerSecond: 400e6, RewindSeconds: 144, UnloadSeconds: 27},
}

// ByDensity returns the format of a density code, or nil for a code that is no LTO format known here.
func ByDensity(code uint32) *Format {
	for i := range Formats {
		if Formats[i].DensityCode == code {
			return &Formats[i]
		}
	}
	return nil
}

// WrapBytes is the native capacity of one wrap.
func (f *Format) WrapBytes() float64 { return f.NativeBytes / float64(f.Wraps) }
