# Media Series

How Media written one after another protect each other with erasure-coded parity: what each member
carries, what YATM keeps locally until later members are written, what the Library records, and how
Archive, Restore and Media Scan use it. The [glossary](../../CONTEXT.md) defines the words;
[Tape formats](tape-formats.md#framed-pax-tar) owns the container every member uses and
[Media and file I/O](media-io.md#transfer-layer) the transfer layer that writes it.

A Media series is an optional protection chosen for each new Media; Media outside a series take part in
nothing described here. [Archive](archive.md#media-series-writes) writes members and closes a series, a
[Media Scan](#media-scan) checks members, and [Restore](#restore) uses a series for files without a
usable copy. A series does not protect against losing every Media at once, which needs an offsite copy.

## Layout

- A series fixes its parameters when it is created: k data shards and m parity shards per parity
  group, the shard size S and the code, Cauchy Reed–Solomon over GF(2^8). k ≥ 1, m ≥ 1 and
  k + m ≤ 256. S is the user's estimated Media capacity divided by k + m, rounded down to a whole
  MiB so shard boundaries align with tar blocks and Tape records. The default is 4+2.
- The code is fixed in [the parity package](../../internal/parity/coder.go), not taken from a library:
  parity r of a group is the sum over data positions q of C[r][q] × d_q, with
  C[r][q] = 1 / ((k + r − 1) XOR (q − 1)) in GF(2^8) under the polynomial x^8 + x^4 + x^3 + x^2 + 1,
  and a golden test pins its output.
- Each member holds, in order, its Media header, a parity area of at most m parity shards and a data
  area of k data shards.
- Parity group g is numbered by the member whose sealing completes it: it has one data shard on each
  of the members g−k+1 … g, data position q on member g−k+q, and parity shard r on member g+r for
  r = 1 … m. Member i's data shard j belongs to group i+j−1. A member's k data shards therefore
  belong to k different groups, and its parity area protects earlier members. The newest member of a group
  gives its first data shard, the oldest its last one, so a group is computed as soon as the newest member
  has filled one shard, and the next member, which carries that parity, does not wait for a whole Media.
  The other direction survives the same losses and needs the same scratch, but waits at every change of Media.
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
  [Tape](tape-formats.md#tar-writes). A file that does not fit the rest of the k × S bytes stops the write as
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
it writes the other. Each series keeps its files in its own `series-<id>` directory within each, and each
Restore its [intermediate results](restore.md#intermediate-results) in a `restore-<job>` directory within
the parity-shard one. The service moves none of these: whoever changes a configured directory moves them
while the service is stopped.

Each step checks the free space of the directory it fills before it starts: a member write, a computation
and closing a series. Both directories must be configured and exist before a Job starts a member or
closes a series. The service starts without them, and creates only the directories of series and Restores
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
  series creates its row.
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

## Writing Members

- Each new Media (FORMAT) chooses its series in a searchable, clearable select with a create button;
  empty means none. The default is the previous Media's series, and for a Job's first Media the series
  written most recently; one that is closed or has a closing Media is never the default, while one whose
  [closing](#closing-a-series) has only begun can be, and refuses the write. Creating asks for the name, k, m and
  estimated capacity. A series without members can be deleted.
- An APPEND continues only the unsealed last member of a series, which needs no series choice; a
  sealed, lost or closing member refuses it with that reason. Starting a new member after one that is
  not full seals that member, and the dialog says so.
- One Job writes to a series at a time, closing included; another one is refused at once and names the
  writer. A member is written one file at a time, because its data area follows write order.
- A file whose frames can exceed k × S bytes fits no member. As the first file to write it refuses the
  write before anything is sealed or formatted, naming the file, its size and the limit; behind other
  files it ends the write as a full Media does.
- The data object of a write is recorded, with the seal when the write ended at a full data area or
  Media, before its files are published. A recorded data object without files is harmless, while a file
  outside the recorded data area would have no parity.
- A series may mix Media kinds, with a warning: S is fixed, so capacities should match, and an
  unencrypted member exposes data that encrypted Tapes protect. A Media whose capacity differs by more
  than a twentieth from the one S assumes also gets a warning. The Job log holds them. A Media too small
  for its parity area is the user's choice.
- Deleting a member keeps it registered and marks it, its copies and its parity shards lost, until a
  [Media Scan](scan.md#series-members) finds it again; selecting every member of the series deletes them
  and their scratch files, which is refused while a Job writes the series. The member is marked first, so a
  write in progress to it publishes nothing from then on. A lost last member takes no more data; the next
  member seals it and follows it, and its local data shards still give their parity.

## Closing a Series

Closing is optional. It gives the last members full protection on Media, ends the series' scratch use,
or retires a series, for example at a new Tape generation. The Archive creation form offers it instead
of a file selection, and the series page opens that form prefilled; it is not a new Job kind.

The [Archive Job](archive.md#closing-a-media-series) writes every unwritten parity shard and computes
unfinished groups with their absent data shards as zeros. All first parity shards go to the first
closing Media, the r-th ones to the r-th, so m closing Media hold mk + m(m−1)/2 shards and no two shards
of a group share a Media. Closing Media r holds k−1+r shards, at most k+m−1: 5 for 4+2, about 1.25 TB or
five sixths of an LTO-5. A series with fewer than r data members gives closing Media r one shard per
group that has data. Closing Media are always FORMAT targets and follow the last member in series
number.

Creating the Job alone changes nothing, so members may still be added until the first closing Media is
started. The last groups are then computed without later data and their data shards are deleted, which goes
on when that write fails or is canceled. The series refuses a data member while this computation runs, once
the scratch directories hold a parity shard of a group after the last data member, and once a closing Media
is registered. Nothing else records that closing began, so a series accepts data again when closing left none
of these: k = 1 has no such group, and otherwise the service stopped or the computation failed before the
first of those parity shards was complete. Nothing is lost then, and closing later starts from there. Once all
closing Media are written, the series' scratch directories are removed and the series is recorded as
closed, in this order, so an interruption leaves an open series with nothing left to write, which
another closing Job ends without a Media.

## Failures

Series writes keep the existing failure behavior:

- A write that publishes nothing (a drive or hardware error, an uncertain result, a power loss) counts
  as never written: no Library record, no data-area object, local shards truncated back. The next
  write follows the existing rules: a Tape that passes the [tail proof](tape.md#append-tail-proof)
  continues at its end, and a member that cannot be appended is sealed when the next member starts,
  its unused data area counting as zeros.
- A capacity stop, early warning, cancellation or failure outside the drive publishes only complete
  files, and the whole object stays in the data area.
- A FORMAT that wrote only its parity area registers its Media.

## Restore

- A version with a copy that Restore accepts under [Copy Health](library.md#copy-health) reads
  it. Without one, Restore makes the version's stored bytes from the series, without a choice by the user:
  at the tail it reads the raw copy that is still in the data-shard scratch directory, and otherwise it
  rebuilds them from the recorded equations. [Restore](restore.md#series-fallback) owns the choice of
  sources, the intermediate results and what happens when a source fails.
- The sources of a rebuild are other members' data areas read raw from their Media, raw copies and parity
  shards in the scratch directories, and parity shards on Media, closing Media included. Those on Media
  must be healthy. Only files the Library records are restored; data-area bytes that belong to no file are
  skipped.
- Each loaded Media adds its part to a local intermediate result in the parity-shard scratch directory, as
  large as the copy's stored bytes. Restoring a whole member therefore needs its size there, beside what the
  series itself keeps.
- `allow_damaged_copies` remains the last resort for Media outside a series and after a failed
  rebuild.
- One file needs k loads (4 for 4+2); a whole member needs 2k−m (6 for 4+2, reading about 4 TB, about
  7.9 hours on LTO-5).
- The newest k+m−1 members are fully protected on Media only after later members are written or the
  series closes. Until then scratch protects them with raw copies of incomplete groups' data shards
  and computed parity shards not yet written.

## Media Scan

A Media Scan of a member checks its files as on any Media, and also its Media header and each parity
shard; [Scan](scan.md#series-members) owns the checks, what they record and what happens to a member
without a Library record. Findings are recorded, never repaired.

On every kind the read has one lane and reads the Media once, front to back, here for an LTO-5 member of a
4+2 series at 140 MB/s:

| Part, in Media order | Size | Time |
| --- | --- | --- |
| Media header and parity area | 0.5 TB | 1 hour |
| Data area, whose listing reads the content | 1 TB | 2 hours |

A file the listing could not settle is read once more by its locator ([Scan](scan.md#one-read-of-packed-media)).

## Limits

- Scratch failing together with a member at the tail loses data; recovery after lost scratch is later
  work.
- A series lasts for years, so an encoding error would persist in later groups; automated tests
  compare the parity on Media with a direct encoding, also after a stop at any step.
- S is fixed: a worn Tape with less capacity ends its data area early.
- Members written back to back wait for what the scratch disks could not compute beside the write.

## Later Work

These follow Media series and are tracked in [TODO](../../TODO.md):

- Recovery after a lost Library from Media headers and parity shards.
- Recovery after lost scratch, and repair of a local data shard from Media.
- A shortcut that restores a failed member's files and archives them again.
- Replacing a failed member by rebuilding it onto a new Media in its place.
