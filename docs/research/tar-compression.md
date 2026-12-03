# Tar Compression

Status: Research reviewed on 2026-11-23 for the per-file compression item in [TODO](../../TODO.md).

Sources:

- **YATM:** read from the v1 development line at commit `51d1f8e4`, together with ACP `v0.2.9` and `github.com/klauspost/compress` `v1.17.0`.
- **Formats and tools:** RFC 8878, the Zstandard seekable format 0.1.0, the Zstandard `v1.5.6` documentation, pigz 2.8, xz 5.6.2, afio 2.5-5 and 2.5.2-1, the draft dar format 3 (revision 1.8) and PKWARE APPNOTE 6.3.10.
- **Backup software:** the Bareos 25 and Amanda 3.5.1 documentation, plus the tool documentation cited in place.

No Tape was written for this study. The only measurements are in-memory compressor runs on one development computer.

This study describes what is known and what remains open. It does not authorize implementation, schema, API or on-tape format changes. It does not define a product guarantee.

## Objective

Choose how Tape Media store compressed files under these confirmed requirements:

- Files are compressed by default, except for a case-insensitive extension exclusion list.
- Each file is compressed independently.
- The Library keeps the uncompressed state. The decision does not depend on the Media kind.
- A Device setting provides the default, and an Archive Job can override it.
- Compression streams on multiple cores through bounded buffers, with no file size limit.
- Tape copies need not be recoverable with standard tar tools, and a new on-tape format is acceptable. Recovery without YATM still needs a documented route.

Tar has no deployed Media, so its on-tape behavior may change without migration. LTFS keeps its compatibility.

This study evaluates these approaches:

- per-member staging;
- per-member segments;
- tar inside a compressed stream with a frame per member;
- a YATM record format;
- streaming ZIP;
- drive compression;
- additions to the tar-inside-zstd approach.

## Vocabulary Note

"Frame", "block", "record", "segment" and "staging" are used here as plain words for codec and implementation structures. They are not proposed domain terms; any product term needs explicit developer authorization under the [glossary](../../CONTEXT.md).

## Current YATM Constraints

**Operating model**
- The [supported operating model](../architecture/overview.md#supported-operating-model) assumes that the operator does not alter selected files while an operation uses them. [Media I/O](../architecture/media-io.md#content-stability) does not recover from such a change.

**Writing tar**
- A tar member header carries the member size before the payload. The writer takes that size from ACP's file metadata and emits each header once ([`tar_write.go`](../../internal/media/tar_write.go)).
- A source failure after a member opens stops the tar stream. Source-open failures happen before the member opens.
- Members pass through one active lane. Full records are assembled across member boundaries, with no device flush per member; only the closing filemark synchronizes buffered data.
- A staged Position survives Finalize exactly when the drive accepted the record holding the member's last byte; later ones return to pending ([`media_finalize.go`](../../internal/executor/archive/media_finalize.go)).
- Capacity admission debits each member's header and padded payload once, before its first byte. The budget is cumulative, and it has no release operation ([`tar_capacity.go`](../../internal/media/tar_capacity.go)).

**Locating and reading**
- The tar locator records the Tape file and the member's 512-byte-aligned first byte and exclusive end, counted on Tape from BOT ([`storage.proto`](../../entity/storage.proto), [`tar.go`](../../entity/tar.go)).
  - Every Tape file ends with a full record, so the reader computes the logical object of an offset as `tape_file + offset / record_bytes` ([`tar_read.go`](../../internal/media/tar_read.go)).
- ACP treats a content source's `Stat` size as the exact length it will read ([ACP `transfer_read.go`](https://github.com/samuelncui/acp/blob/v0.2.9/transfer_read.go)).
- ACP releases the next data producer before it calls `Finish` on the previous target ([`transfer.go`](https://github.com/samuelncui/acp/blob/v0.2.9/transfer.go), [`transfer_target.go`](https://github.com/samuelncui/acp/blob/v0.2.9/transfer_target.go)). It delivers results on a separate goroutine ([`cleanup.go`](https://github.com/samuelncui/acp/blob/v0.2.9/cleanup.go)).
- Archive reads each target's storage position in that result callback ([`stream.go`](../../internal/executor/archive/stream.go)) and reconciles it at Finalize.
- Tar read planning computes its ranges from those offsets ([`tar_read_cost.go`](../../internal/media/tar_read_cost.go), [`tar_read_order.go`](../../internal/media/tar_read_order.go)).

**Names, drive settings and Inventory**
- Each path component is limited to 255 bytes ([`job.go`](../../entity/job.go)).
- Writes force drive compression off ([Tape contract](../architecture/tape.md#drive-compression)). Preparation accepts the drive's current buffered-write mode 0, 1 or 2 ([`device.go`](../../internal/device/tape/device.go)).
- Inventory emits one entry per tar member, using that member's header facts. It omits only a readable incomplete tail that ends at a clean filemark.

**Recovery without YATM**
- The [recovery guide](../operations/tar-tape-recovery.md) copies each Tape file to disk before running GNU tar.
- The checks that cover this route are a GNU tar extraction test ([`tar_gnu_test.go`](../../internal/media/tar_gnu_test.go)) and the public-tool step of [physical tar acceptance](../release/physical-tar-acceptance.md).

## Sourced Findings

### Zstandard format and tools

[RFC 8878](https://www.rfc-editor.org/rfc/rfc8878.txt) (§3.1) defines the format:

- Decompressing concatenated frames yields the concatenation of their contents.
- A frame header may carry `Frame_Content_Size`.
- Each frame may carry its own optional 4-byte `Content_Checksum`.

The 3-byte block header has three fields: `Last_Block`, `Block_Type` and `Block_Size`.

| Block type | Content that follows the header |
| --- | --- |
| Raw | `Block_Size` bytes |
| RLE | One byte |
| Compressed | `Block_Size` bytes |
| Reserved (type 3) | None; the type is reserved |

A frame's end can therefore be found by walking its block headers, without decoding.

Skippable frames use magic numbers `0x184D2A50` to `0x184D2A5F` with a 4-byte little-endian size (§3.1.2), and decoders skip them. The magic range also appears in [zstd.h v1.5.6](https://github.com/facebook/zstd/blob/v1.5.6/lib/zstd.h).

The [seekable format](https://github.com/facebook/zstd/blob/dev/contrib/seekable_format/zstd_seekable_compression_format.md) 0.1.0 appends a seek table in a skippable frame (magic `0x184D2A5E`, footer magic `0x8F92EAB1`). Each entry holds a frame's compressed and decompressed sizes, plus an optional checksum, and ordinary decoders ignore the table. The specification is published on the development branch.

The [zstd v1.5.6 manual](https://github.com/facebook/zstd/blob/v1.5.6/programs/zstd.1.md) says two relevant things:

- Concatenated `.zst` files decompress as one.
- `-t` tests integrity.

It does not document how trailing bytes that are not a frame (such as zero padding) decode, or what happens after an error in the middle of a multi-frame file. It has no option to skip a corrupt frame. The [xz 5.6.2 manual](https://github.com/tukaani-project/xz/blob/v5.6.2/src/xz/xz.1), by contrast, documents null-byte stream padding and `--single-stream`.

zstd.h does not state how many frames multithreaded compression emits:

- Its `ZSTD_c_nbWorkers` and `ZSTD_c_jobSize` descriptions are silent on frame count.
- Its wording elsewhere implies a single frame.
- The manual says different job sizes produce non-identical frames.

For klauspost/compress v1.17.0:

- The [README](https://github.com/klauspost/compress/blob/v1.17.0/zstd/README.md) says streaming encoding has "light" concurrency, up to two goroutines.
- [`EncodeAll`](https://github.com/klauspost/compress/blob/v1.17.0/zstd/encoder.go) writes the input length as the frame content size. The streaming encoder writes it only after `ResetContentSize`.
- The package parses a single frame header ([`decodeheader.go`](https://github.com/klauspost/compress/blob/v1.17.0/zstd/decodeheader.go)). Its streaming decoder continues across concatenated frames.

### Other parallel compressors

- **pigz 2.8:** The [manual](https://github.com/madler/pigz/blob/v2.8/pigz.1) splits input into 128 KB chunks. Each chunk is primed with the previous 32 KB as a dictionary, and `--independent` removes that dependency.
- **xz 5.6.2:** Multithreaded mode cuts independent blocks. Their default size is the larger of three times the LZMA2 dictionary size and 1 MiB, and the block headers store the sizes.

### Archivers and backup formats

| Tool | Compression unit | How sizes are recorded | Reading without the tool |
| --- | --- | --- | --- |
| [afio 2.5-5](https://sources.debian.org/data/main/a/afio/2.5-5/afio.1) and [2.5.2-1](https://sources.debian.org/src/afio/2.5.2-1/afio.1/) `-Z` | One gzip stream per file | Staged in memory up to `-M`: 2 MB in 2.5-5, 250 MB in 2.5.2-1 (which caps `-M` at 1.5 GB). Beyond that, gzip runs twice: once to measure, once to write ([2.5.2-1 `compfile.c`](https://sources.debian.org/data/main/a/afio/2.5.2-1/compfile.c)) | No |
| [dar format 3](http://darbinding.sourceforge.net/specs/dar3.html) (draft revision 1.8) | Compression flushed after each file | Size, offset, storage size and CRC only in the end catalog | No |
| [ZIP APPNOTE 6.3.10](https://pkwaredownloads.blob.core.windows.net/pkware-general/Documentation/APPNOTE-6.3.10.TXT) | Per entry | General-purpose bit 3 moves the CRC and sizes into a data descriptor after the data (§4.4.4). The central directory sits at the end | ZIP readers |
| [Bareos 25](https://docs.bareos.org/DeveloperGuide/mediaformat.html) | Per-file data streams in records inside blocks | Each record header has FileIndex, Stream and DataSize. Compressed data has its own stream types | No |
| [Amanda 3.5.1](https://manpages.debian.org/bookworm/amanda-common/amanda.conf.5.en.html) | Whole dump image | The `compress` dumptype option selects client or server compression and fast, best or custom programs | Dump format tools |
| [t2sz](https://github.com/martinellimarco/t2sz) (README, no release cited) | One zstd frame per tar file in seekable format; `-s` groups and `-S` splits. Frames are smaller than 2 GiB | Seek table | Any zstd decoder, then tar |
| [ratarmount](https://github.com/mxmlnkn/ratarmount) (README) | Reads t2sz-style output | A SQLite index of names and offsets; seeks at frame boundaries | Not applicable |
| [pixz](https://github.com/vasi/pixz) (README) | xz blocks with an index for tarballs | Index | `pixz -x` with tar |
| [tarzan 0.2.2](https://docs.rs/crate/tarzan/0.2.2) | Independent zstd chunks of about 4 MB. Small members share a chunk; large members span several | A JSON table of contents in a skippable frame | `zstd -d \| tar x`, per its README |

The surveyed tools that keep files readable without their own software compress the whole tar stream (t2sz, tarzan). Formats that record the size after the data rely on their own readers (dar, Bareos) or on a central directory (ZIP).

### Alternative algorithms

A selectable algorithm must have a pure-Go encoder and decoder, must decode as concatenated independent frames with its stock command-line tool, must carry each frame's or block's compressed length so a reader can skip it undecoded, and must check integrity. The C speeds below come from [lzbench](https://raw.githubusercontent.com/inikep/lzbench/master/README.md) on one AMD EPYC 9555P thread with silesia.tar, where Zstandard levels 2 and 5 compress at about 350 and 126 MB/s to 32.7% and 29.6%.

| Format | Go library | Stock tool, concatenation | Skips undecoded | Integrity | C speed and size |
| --- | --- | --- | --- | --- | --- |
| [LZ4 frame](https://raw.githubusercontent.com/lz4/lz4/dev/doc/lz4_Frame_format.md) | [pierrec/lz4/v4](https://pkg.go.dev/github.com/pierrec/lz4/v4), pure Go | [`lz4`](https://raw.githubusercontent.com/lz4/lz4/dev/programs/lz4.1.md) decodes concatenated frames as one file | 4-byte block size; optional content size; skippable frames `0x184D2A5X` | Optional xxHash32 per block and per frame, both off by default | About 550 MB/s, decoding about 3800 MB/s, 47.6% |
| [S2 and Snappy framing](https://raw.githubusercontent.com/google/snappy/main/framing_format.txt) | [klauspost/compress/s2](https://raw.githubusercontent.com/klauspost/compress/master/s2/README.md), pure Go, same module as Zstandard | Only the module's own `s2d`; concatenation of S2 streams is not documented, and indexed streams cannot be concatenated | 3-byte chunk length; skippable and padding chunks | CRC-32C per chunk | Go, one goroutine, author's corpus: 937 MB/s at 73.6% reduction, against 236 MB/s at 80.2% for Go Zstandard fastest |
| gzip, multiple members | [klauspost/compress/gzip](https://pkg.go.dev/github.com/klauspost/compress/gzip) | [`gunzip`](https://www.gnu.org/software/gzip/manual/gzip.html) extracts all members | No compressed length in the header or the deflate stream | CRC32 and size modulo 2^32 | zlib level 6: 26.8 MB/s, decoding 314 MB/s, 32.2% |
| [BGZF](https://www.htslib.org/doc/bgzip.html) gzip members | [biogo/hts/bgzf](https://pkg.go.dev/github.com/biogo/hts/bgzf); not checked for pure Go | `gunzip` and `bgzip` | A `BC` extra field holds each member's size; members are under 64 KiB | As gzip | As gzip |
| [xz](https://tukaani.org/xz/xz-file-format.txt) | [ulikunitz/xz](https://github.com/ulikunitz/xz), pure Go, self-described as slower than `xz` and unstable | [`xz`](https://man.archlinux.org/man/xz.1) decodes concatenated files | Optional block sizes and an index | CRC32, CRC64 or SHA-256 | Level 1: 19 MB/s, decoding 105 MB/s, 27.8% |
| bzip2 | [dsnet/compress/bzip2](https://pkg.go.dev/github.com/dsnet/compress/bzip2), unreleased since 2019 | [`bunzip2`](https://sourceware.org/bzip2/manual/manual.html) decodes concatenated files | No: blocks are bit-aligned without a length | CRC32 | Level 9: 12.7 MB/s, decoding 35.5 MB/s, 25.8% |
| [Brotli](https://datatracker.ietf.org/doc/html/rfc7932) | [andybalholm/brotli](https://github.com/andybalholm/brotli), pure Go | `brotli` only with a recent `-K` option | No compressed length | None | Level 2: 139 MB/s, decoding 378 MB/s, 32.1% |

Plain Snappy framing, which S2 can also write, keeps chunks to 64 KiB of input; older LZ4 READMEs ([v1.9.0](https://fuchsia.googlesource.com/third_party/lz4/+/dfad84ca3eca2fb89a1cdb5adf829975035827d5/README.md)) measured Snappy 1.1.4 at about the LZ4 ratio on Silesia (2.091 against 2.101) but slower in both directions (565 against 780 MB/s compressing, 1950 against 4970 MB/s decoding), and its tools are third-party ([snzip](https://github.com/kubo/snzip), Ubuntu's [snappy-tools](https://manpages.ubuntu.com/manpages/noble/man1/snappy.1.html)) with no documented handling of concatenated streams. Only LZ4 and S2 meet all four requirements, and only LZ4 has a stock tool; BGZF is the only gzip form that can be skipped undecoded. The [klauspost Zstandard README](https://raw.githubusercontent.com/klauspost/compress/master/zstd/README.md) maps its levels Fastest, Default, Better and Best to about levels 1, 3, 7 and 11.

### Selection of files to compress in other tools

| Tool | Decision inputs | Lists and precedence | Defaults |
| --- | --- | --- | --- |
| rsync `--skip-compress` | Basename suffixes, `[...]` classes only | Skip list only; the [manual](https://download.samba.org/pub/rsync/rsync.1) says the option currently has no effect | Built-in suffix list |
| Kopia compression policy | Last extension with its dot, case-sensitive; minimum and maximum size | [`CompressorForFile`](https://raw.githubusercontent.com/kopia/kopia/master/snapshot/policy/compression_policy.go): size limits, then the only-compress list, then the never-compress list, otherwise compress, so the only list never excludes other extensions | Empty lists, compression off; lists merge down the [policy tree](https://kopia.io/docs/reference/command-line/common/policy-set/) |
| BorgBackup | An lz4 trial of each chunk under `--compression auto` | No file lists: `--compression-from` was removed in [1.1](https://borgbackup.readthedocs.io/en/1.1.0/changes.html) | lz4 |
| Bacula FileSet `Options` | `wild`, `wildfile`, `wilddir`, `regex` (POSIX extended), `ignorecase`, `compression` | [Blocks](https://www.bacula.org/15.0.x-manuals/en/main/Configuring_Director.html) are tried in order and the first match decides; an unmatched file takes the last block, so a whitelist is a matching block followed by a catch-all. The manual recommends `wild` over `regex` for CPU cost | No skip list |
| rclone compress remote | MIME detection and a trial compression of up to 1 MiB, kept when the ratio reaches 1.1 ([source](https://raw.githubusercontent.com/rclone/rclone/master/backend/compress/compress.go)) | No compression filter; its general [filters](https://rclone.org/filtering/) are first-match globs with optional `{{regex}}` | Heuristic only |
| Duplicati `--compression-extension-file` | One extension per line | Skip list only ([options](https://duplicati.readthedocs.io/en/latest/06-advanced-options/)) | A bundled default file |
| [Btrfs](https://btrfs.readthedocs.io/en/latest/Compression.html) | Mount option and a per-file or per-directory property; an entropy heuristic unless `compress-force` | A `no` property marks a file never compressed; an empty value returns to the mount default | Mount-wide |

Skip lists of extensions dominate, and several tools ship one as the default. Only Kopia and Bacula offer both an only list and a never list, and they resolve conflicts differently: Kopia by a fixed order that is not a true whitelist, Bacula by first match in written order. Regular expressions appear only in Bacula and rclone, which both also offer globs. Case sensitivity and double extensions such as `.tar.gz` differ between tools: Kopia compares exactly and uses only the last extension.

### Drive compression

ECMA publishes [ECMA-321](https://ecma-international.org/publications-and-standards/standards/ecma-321/), "Streaming Lossless Data Compression algorithm (SLDC)", 1st edition, June 2001. Only its landing page was reviewed for this study.

[Tar on Tape](tar-tape.md#hardware-compression-controls) covers three related topics: how drive compression affects positioning, the LTO-DC pass-through behavior, and the drive's compression controls.

## Community Observations

- [zstd issue 2327](https://github.com/facebook/zstd/issues/2327) reported multithreaded output that depended on the thread count. The maintainer stated that only streaming multithreaded output is independent of the thread count. The one-pass shortcut that caused the difference was removed in October 2020.
- t2sz and tarzan choose different frame sizes for the same goal. t2sz defaults to one frame per file. tarzan packs small members together for a better ratio, which would conflict with YATM's confirmed per-file independence.

## YATM Fit Assessment

Each assessment comes from reading the code listed under Current YATM Constraints. None of these approaches is implemented or tested.

### Per-member staging

Each file is compressed completely before its header, and its stored bytes are written as `name.yatm.zst`. Staging can use memory, temporary disk, or two compression passes as in afio.

- **What stays the same:** the locator, capacity reservation, cutoff, reader and Inventory keep their one-member shape.
- **Why it fails the requirements:** a bounded buffer with no size limit forces either temporary disk or a second pass, which doubles source reads and CPU for large files. Members stay serial, so small files compress on one core. Only the two-pass form meets the requirements, and only at that cost.

### Per-member segments

Compressed output fills a fixed write buffer. A large file is written as consecutive members, `name.yatm.zst.000001` onward.

What stays the same:

- The locator fields and the cutoff can represent the span.

What it needs:

- **Total stored length at Open.** ACP needs this length when the source opens.
- **Per-segment reservation.** Capacity must be reserved segment by segment, and a refusal in the middle of a file must stop the stream like early warning does.
- **A completeness rule.** For example: each non-final segment is exactly the buffer size, and an empty final member ends a stream that stops on a boundary.
- **Reserved names.** Names ending in the segment pattern must be reserved.
- **Shorter names.** Compression is limited to names of at most 239 bytes.
- **A recovery step.** Recovery must concatenate the segments.

What remains a cost:

- Small files stay serial.
- The segment size is visible to every reader.

### Tar inside a compressed stream, with a frame per member

The tar session compresses its own output byte stream and starts a new zstd frame at each member's first header byte.

- **Large members** are cut into internal frames for parallel compression. Their size is a tuning value, not a structure that readers depend on.
- **Excluded members** use Raw blocks.
- **Switch off:** a Tape file written with the switch off is plain tar. Readers tell the two apart by the zstd magic number at a frame start; a tar header there begins with the member name instead.

What stays the same:

- Member names keep their original form.
- Headers keep the original size, and `Stat` stays the original size.
- ACP needs no change. Archive must not request per-file encoding for tar targets.

Locator:

- The current locator records each member's first byte and exclusive end as byte offsets on Tape from BOT, with every Tape file padded to full records ([Tape](../architecture/tape.md)). In a compressed Tape file those bytes are frames, so the offsets would bound the member's first frame and the end of its last frame, and the record holding the start still follows from `tape_file + offset / record_bytes`.
- Open question: once a compression layer wraps the stream, an on-Tape byte offset and the offset in the decompressed tar stream no longer coincide. Inventory, the plain-tar 512-byte alignment check and any reader that derives tar positions from the locator must then use the on-Tape extent, not tar-stream arithmetic.

Capacity:

- Each member reserves the compressor's upper bound plus frame overhead, and releases the difference when its last frame is appended.
- The completion reserve also covers the trailer frame and the fixed-record padding.

Cutoff:

- A member stays when its end offset lies within the records the drive accepted; for a compressed member that end is the end of its last frame.
- That offset is known once the last frame is appended, without waiting for the drive.

Small files:

- `Finish` can return once it has queued the frame end.
- The storage position that Archive reads later can wait for that member's last frame.
- Small files therefore compress in parallel with no ACP change.

Early warning, trailer and padding:

- Early warning inside a frame leaves a truncated tail.
- The trailer gets its own frame.
- The final record's padding must be a skippable frame; every Tape file ends with a full record in both record modes.

Reading:

- A framing layer walks block headers and decodes each frame on its own.
- Skipped members are passed over by checking frame structure and adding up their frames' content sizes; their tar headers are not parsed.
- The writer must guarantee that every frame carries its content size, every member starts and ends on frame boundaries, and frames have a size limit.

Inventory and planning:

- Inventory decodes only the first frame of each member.
- Read planning is unchanged.

Recovery without YATM:

- The route remains standard: copy with `dd`, decompress with `zstd -d`, then extract with GNU tar.
- The recovery guide gains one step.
- After damage, decoding can probably resume at a later frame start; see Hypotheses.

### YATM record format

Each record carries a sync magic, type, file ID, length and CRC:

- **Start record:** carries the metadata.
- **Data records:** carry independent zstd frames, or raw bytes for excluded files.
- **End record:** carries the original size, stored size, SHA-256 and an aborted flag.

Its claimed advantages, checked against YATM:

| Claimed advantage | Fit for YATM |
| --- | --- |
| Aborting a file that changes while it is read, instead of stopping the stream | Defends a situation outside the supported operating model, so it is not a capability to add |
| Size written after the data | No gain: ACP already knows the size before the first byte, and the size must not change. Tar padding compresses away inside a frame |
| Hash written after the data | Saves hashing CPU during Inventory, but not Tape reading time |
| Exact resync and holes | Real, but marginal. Medium errors usually make a whole Tape record unreadable, and the tar-inside-zstd approach also resynchronizes at frame starts with exact plaintext offsets |
| Inventory that walks records without decoding | Real, but small, because the tar-inside-zstd approach decodes only the first frame of each member |

Costs:

- **Lost standard tools.** Standard-tool recovery goes away entirely.
- **New format code.** A new format specification is needed, with a format identifier in the Library and either a new locator type or relaxed validation.
- **A tool to maintain.** A standalone recovery tool must be released and kept for the life of the Tapes.
- **Rewritten tests and documents.** The codec tests, the GNU tar test, the recovery guide and physical acceptance all need rewriting.

Positions, capacity, cutoff and planning need the same work as in the tar-inside-zstd approach. Its physical record offset is also unknown when a file opens while earlier files are still compressing.

### Streaming ZIP

The variant evaluated uses local headers with data descriptors, Zstandard as method 93, and ZIP64.

What works:

- Offsets are physical and have a single meaning.
- Sizes arrive after the data.

What fails:

- **No central directory after early warning.** Every Tape file that stops at early warning ends with only a filemark, so the last file of a full Tape has no central directory. Most ZIP readers need that directory.
- **Variable completion reserve.** The directory grows with every entry, so the completion reserve is no longer fixed.
- **Metadata gaps.** ZIP has no standard field for Linux xattrs, and nanosecond modification times are limited.
- **Multi-frame entries.** An entry that holds several zstd frames must be walked frame by frame to find its data descriptor.
- **Unconfirmed reader support.** Method 93 support in common readers was not verified for this study.

It is not competitive with the tar-inside-zstd approach.

### Drive compression

Writes currently force drive compression off.

What it would give:

- It is transparent to standard tools.
- It costs no host CPU.
- It passes incompressible records through.

Why it does not fit:

- It is a drive feature, not a write capability that works the same on every Media kind. The exclusion list and Job override can map only to one setting per Tape file, and Volume has no equivalent.
- Its variable density weakens read-order interpolation ([Tar on Tape](tar-tape.md#hardware-compression-controls)).

It does not meet the confirmed requirement that compression be a write capability independent of the Media kind.

### Additions to the tar-inside-zstd approach

Standard decoders ignore skippable frames, so two YATM additions are possible:

- a frame after each member carrying its stored size and SHA-256;
- an index per Tape file in the style of the seekable format.

Neither is needed for the confirmed requirements:

- The frame walk already yields the stored size.
- Scan and Verify hash the content while reading it.
- An end index is missing from every Tape file stopped at early warning, which includes the last file of every full Tape.

An index could later shorten Inventory when only names and sizes are needed.

### Comparison

| Criterion | Staging | Segments | Tar inside zstd | YATM records | Streaming ZIP | Drive |
| --- | --- | --- | --- | --- | --- | --- |
| Bounded buffers, no size limit | Only with temporary disk or two passes | Yes | Yes | Yes | Yes | Yes |
| Small files on several cores | No | No | Yes | Yes | Yes | Not applicable |
| Recovery without YATM | Standard tools | Standard tools plus concatenation | Standard tools plus one decode step | Specification and YATM tool | ZIP tools if the directory survives | Unchanged |
| New on-tape naming rules | Reserved suffix | Suffix, index pattern, name length | None | None | None | None |
| Change to tar codec and checks | Small | Medium | Medium | Large | Large | None |
| Locator semantics | Unchanged | Unchanged | On-Tape frame extent | New locator meaning | On-Tape offset | Unchanged |
| ACP read needs the stored size | Yes | Yes | No | No | No | No |
| Same stored form as LTFS and Volume | Yes | Yes | No | No | No | No |

With any of the tar-inside-zstd, YATM-record or ZIP approaches, the `.yatm.zst` stored name would apply only to LTFS and Volume.

## Local Measurements

One in-memory run on an Apple M3 Pro used klauspost/compress v1.17.0 at the default level, with an 8 MiB window, on a 300 MiB source-text corpus.

| Mode | Throughput (input) | Compressed size |
| --- | --- | --- |
| One stream, encoder concurrency 1 | 225 MB/s | 28.0% |
| One stream, encoder concurrency 4 | 315 MB/s | 28.0% |
| Independent 4 MiB frames, four workers | 902 MB/s | 28.8% |
| Independent 16 MiB frames, four workers | 923 MB/s | 28.1% |

The concatenated frames decoded with the standard stream decoder.

### Deployment host

One run on the deployment host measured the [compression codec](../../internal/compression/writer.go) benchmarks from commit `16afc682`, built for Linux x86-64 with klauspost/compress v1.17.0 at the default level. The host has 8 hardware threads and 62 GB of RAM. It was not idle: the load average was about 3.7, and the ZFS ARC held 44 GB. The run used `GOMEMLIMIT=2GiB`, one worker per hardware thread and synthetic in-memory data, with output counted rather than written.

| Benchmark | Throughput (input) | Compressed size |
| --- | --- | --- |
| Large files, text | 665 MB/s | 18.5% |
| Large files, random | 891 MB/s | 100% |
| One frame per 4 KiB text file | 358 MB/s | 23.5% |
| One frame per 64 KiB text file | 713 MB/s | 19.0% |
| One frame per 1 MiB text file | 693 MB/s | 18.6% |
| Decoding, text | 779 MB/s | |
| Decoding, random | 3953 MB/s | |

The drive receives compressed bytes, so its feed rate is the input throughput times the compressed size: about 84 MB/s for 4 KiB files and 123 MB/s for large text. Both stay within the 47–140 MB/s data-rate-matching range that an HPE forum post quotes from the LTO-5 QuickSpecs ([HPE Community](https://community.hpe.com/t5/storeever-tape-storage/lto6-and-ats-data-rate-matching/m-p/6253053)); the QuickSpecs document itself was not retrieved. Halving the workers would roughly halve the 4 KiB feed to about 42 MB/s, below that floor, so the codec defaults to one worker per hardware thread. No Tape or end-to-end Archive with ACP hashing was measured.

## Hypotheses

- **Drive buffer.** With buffered writes, the drive buffer absorbs short gaps between members. The serial cost per byte then uses the host-interface rate rather than the tape rate, but the long-run average must stay above the drive's speed-matching floor.
- **Small compressible files.** When each file compresses on one core, small compressible files may approach that floor: the local single-core input rate times the compressed fraction is about 63 MB/s. Parallel compression across members addresses this.
- **Frame overhead.** A frame per member adds a few bytes per member; the main cost is the lower ratio of compressing tiny files independently.
- **Zero padding.** The zstd CLI probably rejects zero padding after the last frame.
- **Salvage after damage.** Searching a Tape-file copy for the frame magic number after a corrupt frame, and decoding from each candidate, can recover later members. The magic number can also occur inside compressed data. GNU tar may skip to the next valid header when decoded data starts in the middle of a member.
- **Frame tracking.** A short block-header walker, combined with per-frame decoding in klauspost/compress, can track frame boundaries; the library's streaming decoder does not report input offsets.

## Open Questions

- How does the recorded zstd version handle trailing zero bytes, a truncated final frame and a corrupt middle frame? What are its exit status and output in each case?
- What message and exit status does GNU tar give when its input starts in the middle of a member? This study did not retrieve the GNU tar manual.
- Which common ZIP readers decode method 93? This matters only for the ZIP approach.
- What end-to-end Archive throughput does the deployment host reach? The run should include ACP's per-member hashing and cover:
  - a small-file text corpus;
  - large compressible files;
  - incompressible files;
  - buffered-write modes 0 and 1.
- Should Tape preparation require buffered writes for compressed tar?
- Does ECMA-321 reset its history per record? This matters only for drive compression.

## Evaluation Criteria

An approach is acceptable only when it meets every confirmed requirement in the Objective and leaves a documented route to recover without YATM. Automated checks on Tape-file images must cover:

- extraction with the recorded zstd and GNU tar versions, following the recovery guide;
- an early-warning stop inside a member and inside a frame;
- fixed-record and variable-record files;
- a corrupt frame and the documented salvage steps;
- Inventory of a Tape file without Catalog facts;
- capacity accounting across reservation and release;
- read planning with and without LOCATE.

Physical acceptance must also show end-to-end throughput on the supported host for the corpora above.
