# Media Series

How Media written one after another protect each other with erasure-coded parity: what each member
carries, what YATM keeps locally until later members are written, what the Library records, and how
Archive, Restore and Media Scan use it. The [glossary](../../CONTEXT.md) defines the words;
[Tape formats](tape-formats.md#framed-pax-tar) owns the container every member uses and
[Media and file I/O](media-io.md#transfer-layer) the transfer layer that writes it.

A Media series is an optional protection chosen for each new Media; Media outside a series take part in
nothing described here. A series does not protect against losing every Media at once, which needs an
offsite copy.

## Layout

- A series fixes its parameters when it is created: k data shards and m parity shards per parity
  group, the shard size S and the code, Cauchy Reed–Solomon over GF(2^8). k ≥ 1, m ≥ 1 and
  k + m ≤ 256. S is the user's estimated Media capacity divided by k + m, rounded down to a whole
  MiB so shard boundaries align with tar blocks and Tape records. The default is 4+2.
- The code is fixed in [the parity package](../../internal/parity/coder.go), not taken from a library:
  parity r of a group is the sum over data positions q of C[r][q] · d_q, with
  C[r][q] = 1 / ((k + r − 1) XOR (q − 1)) in GF(2^8) under the polynomial x^8 + x^4 + x^3 + x^2 + 1,
  and a golden test pins its output.
- Each member holds, in order, its Media header, a parity area of at most m parity shards and a data
  area of k data shards.
- Parity group g is numbered by the member whose sealing completes it: it has one data shard on each
  of the members g−k+1 … g, data position q on member g−k+q, and parity shard r on member g+r for
  r = 1 … m. Member i's data shard j belongs to group i+j−1. A member's k data shards therefore
  belong to k different groups, and its parity area protects earlier members.
- Member i carries min(m, i−1) parity shards, parity r of group i−r, in ascending group order. Data
  positions that would fall before member 1 count as zeros.
- Any window of k+m consecutive members survives the loss of up to m of them.
- The data area corresponds byte for byte to the Media, without filtering. Each write appends one
  tar object, a data Tape file on Tape and one file under `.yatm/data/` on other Media, and the data
  area is those objects in write order, with end blocks, padding, voided files and a truncated last
  file included. A write that publishes nothing adds no object: its Tape file stays in place and is
  never overwritten, and on other Media its file is removed. The Library records each member's data
  objects and their lengths, which map a data-area offset to a place on the Media.
- Data shard j is bytes (j−1)S to jS of the data area. Bytes a member never received, such as the
  unused end of a member that was not filled, count as zeros and are never written.
- Recovery uses the relations recorded when the members were written, never the layout or matrix
  formula: each parity shard records every data shard it covers together with that shard's
  coefficient, so the parity shard is a recorded linear equation over GF(2^8). A later layout, or
  another linear code such as one with local parity shards, therefore needs no change to how earlier
  members are read or rebuilt.

## Member Layout

On sequential Tape:

| Tape file | Content |
| --- | --- |
| 0 | Media header |
| 1 … P | One parity shard each, P = min(m, series number − 1) |
| P+1 onward | Data area: one Tape file per write |

A Tape outside a series has no Media header, and its data starts at Tape file 0.

On a Disc, Volume or LTFS Tape, a member keeps everything under `.yatm/` at its root, and each file
equals the corresponding Tape file byte for byte, apart from the padding that fills a Tape file's last
record:

| File | Content |
| --- | --- |
| `.yatm/header.tar.zst` | Media header |
| `.yatm/parity/<group>-<index>.tar.zst` | Parity shard |
| `.yatm/data/<write>.tar.zst` or `.tar.lz4` | Data area: one per write |

`<write>` counts the member's writes from 1; a number that an unrecorded object holds is passed over, so
no write replaces an object. A member's files cannot be browsed directly; YATM or tar extracts them.
Media outside a series keep writing ordinary files: the only difference is whether the transfer layer
packs files, which it already does for Tape. `.yatm` at the root is therefore YATM's own name on
every Media with files: no [inventory](media-io.md#session-boundary) lists what is in it, and an
ordinary copy whose path starts with it takes a [numbered name](contracts.md#numbered-names).

Every object is a [framed PAX tar](tape-formats.md#framed-pax-tar). The Media header and the shard
headers are JSON for people and programs, encoded from [protobuf messages](../../entity/media.proto)
with their field names, 64-bit integers as decimal strings and fields of zero value left out;
readers ignore fields and values they do not know. They allow recovery after a lost Library, which
is [later work](#later-work).

The Media header's object holds one tar member, `yatm/series/header.json`, a `SeriesMediaHeader`. It
records what is known when the member is written:

| Field | Content |
| --- | --- |
| `series` | The series' `id`, `name`, `k`, `m`, `shard_size_bytes`, `code` and `created_at_ns` |
| `series_number` | This member's series number |
| `media_kind`, `media_identity` | This Media |
| `tar` | The record policy, `record_mode` and `record_bytes`, of a tar Tape; absent on other Media |
| `parity_shards` | The `group`, `index` and `series_number` of each parity shard in the parity area, in its order |
| `closing` | Whether this is a closing Media |
| `written_at_ns` | The write time, also the modification time of every tar member of the header and parity objects |

Compression is not recorded there; each object's frames show it. Neither is an encryption key.

A parity shard's object holds three tar members in fixed order under
`yatm/series/parity/<group>-<index>/`, always in zstd frames:

1. `header.json`, the shard header, a `ParityShardHeader`: `series`, `group` and `index`; in
   `data_shards` each data shard of the group that holds data, with its member's `series_number`,
   `media_kind` and `media_identity`, its shard `index`, `valid_length_bytes` and `coefficient`, and that
   member's data object list `data_objects` (each a `place` and `length_bytes`); in
   `other_parity_shards` the members planned to hold the group's other parity shards; and
   `payload_bytes` with the hexadecimal `payload_sha256`.
2. `payload`, written up to the longest data shard's valid length, in Raw frames of 16 MiB whatever the
   [frame size](settings.md#compression-settings) is. All but the last have one size, so the payload's
   first frame and its tar header lead to the frame that holds any payload offset.
3. `files.jsonl`, the files the group's data shards cover, one Position record of a [Library JSONL
   backup](library.md#backup-and-legacy-compatibility) a line, data shard after data shard, the files of
   one directory together and by name. A file spanning two shards appears in both groups.

### Writing the Objects

The [Media layer](../../internal/media/series_write.go) writes a member when the Job gives it the
series facts of the write; without them no Backend behaves differently, and a plain write to a member
is refused. The Job gives the facts of a FORMAT with the attempt. Whether an APPEND continues a member
shows only in the record of the identified Media, so the Backend asks the Job for its facts then, under
the lease and before the Media changes. A FORMAT writes the Media header and the parity area first,
then records the member through the Job, then takes files; an APPEND only takes files.

- Each object goes to an object writer: a Tape file, or a file on a mounted Media that keeps a
  temporary name until it ends. One capacity budget covers the write's objects, so a Media too small
  for its parity area fails the FORMAT. A file list waits in a temporary file for its length.
- The member is recorded once its parity area is safe on the Media: on a tar Tape after the filemark
  of the last parity shard and on a Volume after its file is synced and renamed, both before any data;
  on an LTFS Tape after the unmount, from the captured Index, which must list the header and every parity
  shard whole; on a Disc after the burn.
- Files are packed one at a time into the write's data object, on every kind as on
  [Tape](tape-formats.md#tar-writes). A file that does not fit the rest of the k·S bytes stops the write as
  a full Media does.
- Every byte the Media accepted into the data object also goes to the Job, for the
  [local data shards](#local-encoding), with end blocks, the frame that fills a Tape file's last record and
  a cut tail. The result tells the data object's place and how many of those bytes the Media kept. A
  failure of the Job's copy withholds the publication of the write; its Tape file still ends normally.
- A filesystem without space keeps the object with the part it took, and the complete files before the
  cut are published. After any other write error nothing is, and the file goes. On LTFS the object is as
  long as the Index says, and files beyond that are dropped.
- A Disc stages the objects in the work directory, burns them together and must then report the
  identity its Media header names. With read-back, the parity shards are read back before the member is
  recorded, because their local copies go with that.

### Reading the Objects

Each kind's read Session reads the copies of a member by data object and offset, on one lane, in
storage order; a copy's path is its archive path. [Functions](../../internal/media/series_read.go) over
the Session read everything else a member holds:

- the Media header;
- the raw bytes of any part of a data object, which carry no checksum of their own;
- a parity shard's shard header and any range of its payload, verified by whole frames, whose bounds it tells;
- a whole parity shard as a check: the shard header is complete, the payload has its length and
  SHA-256, and the file list is readable.

A missing object, an I/O error, a lost device and content that does not decode or verify stay apart, as
for ordinary copies. The inventory of a recorded member lists the files of its recorded data objects.
On a Media whose record has no series facts, a Media header that names this Media makes it a member:
its inventory lists the files of the data objects it holds, passing over the parity area. Another
Media's header, or any other content of `.yatm/`, is ignored.

## Local Encoding

- While a member's data area is written, the Job also appends every byte the Media accepted to the
  data-shard scratch directory, one file per data shard. A [shard
  file](../../internal/parity/shard_file.go) holds the shard in blocks of 1 MiB, the last one
  possibly shorter, each followed by its CRC32C; a parity shard's file ends with a 76-byte footer of
  the payload length, the payload's SHA-256, a SHA-256 of the lengths of the k data shards it was computed
  from and the CRC32C of all three, and has a temporary name until
  it is complete. The local bytes always equal the Media's: they are truncated to what the Media
  accepted, and back to their earlier length after a write that published nothing. The local files are
  synced before the Library records the data object. They are written straight from the Session's
  [buffer](media-io.md#buffers), and their disk serves them like the reads that feed the Tape, so the Tape
  waits for the disk only when that falls the whole buffer behind.
- A member is sealed at the earliest of three events: its data area is full or its Media has no space,
  the next member starts, or the series closes. A sealed member accepts no more writes. Sealing
  completes exactly one parity group, whose m parity shards the background then computes unless they are
  there already.
- That group needs only the member's first data shard besides those of earlier members. Once a write has
  filled it, [the background computes the group](../../internal/executor/series_ahead.go) beside the write,
  with what time the write leaves of the scratch disks. The parity shards keep their temporary names until
  the Library records the write, and are dropped when the write keeps less than that data shard. It needs the
  free space for them beside the rest of the member's data area. Where it is skipped or fails, sealing the
  member starts the computation as usual.
- The computation proceeds by window, a disk turn unless 2m + 1 of them exceed the buffer memory: it
  reads the k data shards' window, checks CRC32C and accumulates m parity buffers in memory, while the
  buffers of the window before are written to the parity-shard scratch directory. Absent data shards
  count as zeros through the same step. It never reads the k shards concurrently.
- Once all m parity shards of the group are on disk and its last member is sealed, the group's k data
  shard files are deleted, whole files only. Until its parity shards reach later Media, the group is protected by the local parity
  shards and the members' data.
- A local parity shard counts only while the Library records data shards of the lengths it was computed from.
  After an older Library backup was imported, one that belongs to later data is removed, and its group is
  computed again from the data shards, or refused when they are gone.
- A process restart recomputes an unfinished group. A CRC32C mismatch reports an error, stops the
  computation and refuses later writes to the series; repairing local shards is later work. Damage in the
  last, partly filled block of the member that still takes data is not noticed, because a crash during a
  write leaves the same mismatch and opening the series therefore gives that block a new CRC32C. A local data
  shard that is missing or cannot be read, as while its disk is not mounted, stops the computation too, but
  the next write to the series looks at the disk again.
- The next member's parity area needs the first parity shard of the group the previous member
  completed, so the next member waits for that computation when it has not ended yet. The Media may already
  be loaded, but the Job holds no device while it waits, can be canceled, and reports the bytes and the
  remaining time: at most 0.5–1 hour per LTO-5 member written back to back on scratch disks that the write
  leaves no time, none when they could compute beside it or the previous member sealed long before.
- A member writes its parity area first and is registered in the Library once the parity area is
  written, even if no file follows. The local copies of those parity shards are deleted after that
  commit.
- LTFS Tapes and Discs register a member only when the write ends, so its local data shards exist before
  its record. Opening a series removes those of a member that was never registered.
- A failure of the data-shard scratch directory makes the write unusable: nothing of it is published and
  its files stay pending. Its message is that of the scratch directory, never that of a full Media.

The I/O passes, with v the Tape speed and everything on one pool; originals are read once:

| Step | I/O |
| --- | --- |
| Parity area | 1 read (v) |
| Data area | 1 read of originals and 1 local write (2v) |
| Computation beside the data area or after sealing | Reads k shards and writes m shards, one member's capacity in all (about 1.5 TB on LTO-5), not bound to the Tape speed |
| Amortized per data byte | 3 + 2m/k |

## Scratch Directories

The service's configuration names the data-shard and the parity-shard scratch directories,
`paths.data_shard_scratch` and `paths.parity_shard_scratch`; both are optional, and a change takes a
restart. They may be the same directory or on separate disks, so that a computation reads one disk while
it writes the other. Each series keeps its files in its own `series-<id>` directory within each. The
service moves none of these: whoever changes a configured directory moves them while the service is
stopped.

Each step checks the free space of the directory it fills before it starts: a member write, a computation
and closing a series. Both directories must be configured and exist before a Job starts a member or
closes a series. The service starts without them, and creates only the directories of series
within them: a missing one may be a disk that is not mounted. Scratch holds plaintext; Tape encryption
stays in the drive. Each open series needs its own scratch.

Peaks, in shards and for LTO-5:

| | Data-shard directory | Parity-shard directory | Parity-shard directory when closing | One shared directory | Between members |
| --- | --- | --- | --- | --- | --- |
| Formula | k(k+1)/2 | m(m+1)/2 | mk + m(m−1)/2 | k(k+1)/2 + m(m+1)/2 | k(k−1)/2 + m(m+1)/2 |
| 4+2 | 2.5 TB | 0.75 TB | 2.25 TB | 3.25 TB | 2.25 TB |
| 6+2 | 3.94 TB | 0.56 TB | 2.44 TB | 4.5 TB | 3.38 TB |
| 6+3 | 3.5 TB | 1.0 TB | 3.5 TB | 4.5 TB | 3.5 TB |
| 8+3 | 4.91 TB | 0.82 TB | 3.68 TB | 5.73 TB | 4.64 TB |

The ordinary peak occurs while a member's group is computed. Closing computes every unwritten
parity shard first, so a separate parity-shard directory needs the closing column; because each
group's data shards go as soon as it is computed, one shared directory stays within the ordinary peak
whenever k = 1 or k ≥ 2m − 2, which includes these configurations. An unsealed last member that waits
nearly full holds the ordinary peak all the time, k(k+1)/2 data shards and m(m+1)/2 parity shards: its group
was computed beside the write, and the group's data shards stay until the member is sealed.

## Library Records

Following [Persistence](persistence.md), only values queried on their own are columns, the rest are
typed fields, and derivable facts are not stored.

- The series table holds the ID, name, k, m, S, code, and the creation and closing times. Creating a
  series in the write dialog creates its row.
- The parity shard table holds one row per parity shard written to Media: its series, group and
  index; the holding Media and the shard's place there (a Tape file number, or a path under
  `.yatm/parity/`); the payload length and SHA-256; its health with check time and Job, which Media
  Scan records separately from Position health; and, in a typed field, the group's data shards with
  their Media, series numbers, shard indexes, valid lengths and coefficients; those without data are left
  out. Parity shards are not Positions,
  because they are no File's copy.
- The Media table has series and series-number columns. Its typed profile holds the write state
  (writing or sealed), whether it is a closing Media, whether it is lost, the data object list, and
  each data shard's group and valid length.
- A Position on a member locates its copy by tar object and offset: the Tape file number, or
  the object path under `.yatm/data/`.
- Which bytes of the data area a data shard holds follows from the data object list and S, and
  scratch state from the files present and the parity shard table; neither is stored.
- Library JSONL backups and imports carry these tables, columns and profile facts.

## Later Work

These follow Media series and are tracked in [TODO](../../TODO.md):

- Recovery after a lost Library from Media headers and parity shards.
- Recovery after lost scratch, and repair of a local data shard from Media.
- A shortcut that restores a failed member's files and archives them again.
- Replacing a failed member by rebuilding it onto a new Media in its place.
