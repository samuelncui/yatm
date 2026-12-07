# Media Backends and File I/O

What `internal/media/` and `internal/compression/` decide for every Media kind: the Backend and Session contract, the Volume and Disc Backends, ACP integrity and the compressed streams. [Tape formats](tape-formats.md) own the Tape Backends, [Devices](devices.md) the device layer under them and [Jobs](jobs.md#media-admission) the Executor's side of admission.

## Session Boundary

The [Backend](../../internal/media/backend.go) is the format layer of one Media kind and, for a Tape, one
format (LTFS, tar, Disc, Volume), picked once by [`Backends`](../../internal/media/backends.go) (`For` for a
read, `ForWrite` for a write), the only places that pick a Backend by kind and format. The Executor's
[`devicesOf`](../../internal/executor/device.go) is the lookup of a kind's device layer for the operations
every kind shares: the configured-device check, Media inspection and a Restore or Scan's identification.
The Executor reaches a kind's devices directly only where no other kind has the operation: a Tape drive's
lease, the Tape-only device inspection answers and tar write check, and a Calibration's identity check and
drive session; and it lists the Tape and Disc devices, the Hard disks and the Script groups. The remaining per-kind edges map the data model: the
request checks (`CheckReadTarget`, `CheckWriteTarget`, and a Scan's configured-device check), a Scan's
capabilities before its medium is identified, the check of the Tape profile a Scan is given for a
medium without a record, and the placeholder profile of Media Inspect and its Tape barcode fallback. It is composed from the device layer's handles and the format-layer helpers,
and has three methods every Backend implements: `Describe` (the profile of a medium without a record), `OpenRead` and `OpenWrite`. A read arrives
with its medium identified by the Job, which needs the identity to find the record and match it. A write is
opened by the Backend, which does the device work through its own device handle, each step where its
scripts require it: it acquires the device, runs any check that must precede a script, identifies the
medium, looks the record of the identity up through the Attempt and checks FORMAT or APPEND eligibility,
all under the lease. A Tape's APPEND is routed by the format of the registered record looked up by its
barcode: it looks the record up once to pick its Backend, and the Backend looks it up again under the lease,
where the LTFS Backend refuses a record that is no longer LTFS and the tar Backend one that is no longer a
valid tar profile. The request check trims the target's device, identity and name once for every kind, and the flow passes the typed physical target
(and for a read the Media the Job resolved) and an
[`Attempt`](../../internal/media/backends.go) of the values it froze at admission: the Job, its leases,
logger and wait callback, the work directory, the write's Compression, the lookups of a Library record
by identity and of a recorded path, and, for a Tape, the resolver of the scripts' `WORK_DIR`, the Device
settings of the drive frozen at admission and the hook that publishes a prepared read. A Backend never
receives a Job database or the Settings and never reads or writes the Library other than through those
lookups. LTFS and tar compose [one Tape helper](../../internal/media/tape_backend.go) for what they
share: the Device settings, the identity rule, the record lookup and admission of a FORMAT or APPEND, the
descriptor of a new Tape, the unload after a failure and the prepared-read record. Each runs its own
Encrypt step: tar also generates or restores its key and hands the raw drive to the script and back.
Sessions prepare physical access, resolve content references,
report capabilities and finalize; Archive, Restore and Scan retain manifest paging, ACP orchestration, item
transitions and Library publication. Behavior only one medium has stays inside its Backend.

A write opens in this order in each Backend:

| Backend | Order in `OpenWrite` |
| --- | --- |
| LTFS | acquire the drive, look up the record of the barcode and check FORMAT or APPEND eligibility, FORMAT checks the drive's LTFS density, `scripts.tape.info`, identity check, key, Encrypt, format (FORMAT), mount |
| tar | acquire the drive, look up the record and check eligibility (immutable profile and key for APPEND), `scripts.tape.info`, Device settings, identity check, raw load, FORMAT initializes the partition, Encrypt, label or tail check |
| Volume | acquire the disk, `scripts.volume.info`, identity guard and record lookup (APPEND), identity lease, leftover-mount recovery, FORMAT safety checks and format, mount |
| Disc | acquire the device, `scripts.disc.info`, blank and capacity checks, staging; the burn happens in Finalize |

Media Scan and device inspection describe a medium without a record through its Backend's `Describe`, from what
identification reported and the profile the user gave. Restore and Media Scan identify their medium once through
`IdentifyDevice`, whatever its kind, and select the Library or frozen record by identity.

Every Session implements the whole of its interface, and the flows never ask a Session for optional behavior. A
Media that has nothing to offer returns the natural value: a read Session with no planned read order returns no
provider, an empty order key and no captured Index, and a write Session that reserves no capacity returns no open
reservation. A read Session reports the capacity of its medium in its descriptor, which a Media Scan records. Only
LTFS captures an Index (returned by its read Session's Finalize, once the Tape is unmounted) and orders a copy by
the start the mounted LTFS reports.

LTFS, Volume and Disc Sessions share [one helper](../../internal/media/files.go) for the files of a mounted
filesystem: reading and listing them, validating, naming and encoding the files of a write, and the
free-space allowance and extended-attribute probe of a writable filesystem. Device work (scripts, leases,
mounting) stays with each Session.

[Media admission](jobs.md#media-admission) is the Job's side of that boundary; the Backend's side is:

- Archive's Backend first holds the Tape drive, Disc device or Hard disk. A Tape's barcode is the requested one, so it
  resolves the barcode, the write format and tar options and decides eligibility before it identifies the
  cartridge. A Disc and a Hard disk are identified first, and a Volume's disk identity then selects its record.
  FORMAT requires an
  unregistered barcode, APPEND an available registered Tape whose immutable format, options and stored key
  are valid, and a Volume write a usable Hard disk whose filesystem has an identity, with or without a
  record. Holding the resource first keeps that decision valid for the Session.
- A read Backend receives the Media as a plain descriptor (the frozen expectation) and the identification
  the Job took. A write Backend takes the Media from the Library record of the identity it identified,
  or has none for a FORMAT and for a Volume without a record. A new Tape, Disc or Volume record (a Tape's
  FORMAT, a Disc burn, a Volume without a record) is named by the target, else by its identification
  script's suggested `name`, else after the kind's own default: a Tape's barcode, a Disc's or a Volume's
  identity. A Disc's name is also its burned volume label, so a suggested name that is not a valid label
  is no suggestion there. The publication that adds a Volume's first files creates its record.
  A Backend checks the identification of the Tape or the Hard disk
  against that record before encryption, mount or path exposure; tar establishes the required record mode
  from the record policy before content access. FORMAT generates the new key and profile and returns them
  in the Session's descriptor, which Archive publishes. A read Session keeps its Tape position map to
  itself; nothing writes it back to the Media.
- FORMAT, a Disc burn and a Media Scan that creates a
  record store the type, serial number and label that [identification](devices.md#identification-and-scripts) reported in the new record's profile; APPEND keeps the
  stored profile. A new Tape or Disc record takes the reported capacity, zero when the script reports none,
  and a new Volume record takes the size of its filesystem, which the Session measures once the disk is
  mounted (never the whole disk's size); an existing record keeps its capacity.

Read Finalize also receives the caller's read/stop error. Each Tape format's release is described in [Tape formats](tape-formats.md#index-and-unmount) for LTFS, [Tape formats](tape-formats.md#sequential-tar-tape) for tar, and [Tape](tape.md#load-unload-and-mode-controls). Volume has no Tape release action.

`Media` is a zero-I/O boundary descriptor on a prepared Session, not a Library persistence row.
Read resolution receives the frozen Media path and available storage facts. A source or target
reference contains exactly one native path or ACP content endpoint; constructing it performs no
content I/O. LTFS and Volume retain native paths. Endpoint identifiers come from the caller's Media
path and are never treated as filesystem paths. Write target resolution receives the Archive row's
frozen path and size, so Volume capacity planning does not query that row. Finalize receives the
error that stopped the stream, with a file's no-space outcome but never a file's own failure, and returns a `WriteResult`: the selected Media descriptor and,
for Tape, bounded completed path/size/storage facts after physical finalization. LTFS supplies its
captured Index after unmount; tar validates positions already retained in Archive item results. LTFS derives its
target-full behavior from that error. Both return a usable result after a cancellation or an
independent copy failure when the device confirms its contents: LTFS through normal unmount and its
final Index, tar as [Tape formats](tape-formats.md#sequential-tar-tape) describes. The returned finalization error describes physical completion;
the result separately retains a stop first discovered while settling buffered data or the trailer.
The runner combines that stop with the copy error before reconciliation, preserving a usable
physical result and its actual termination reason. The Archive runner reconciles that result with its
own `items` table in one transaction and then asks Library to publish it, in batches that each commit on
their own ([recovery boundary](persistence.md#recovery-boundary)). No Media implementation imports an Archive row,
changes a Job table or owns a Library transaction. A write Session that received no file writes nothing at
finalization on every Media kind, with no tar archive end, padding or filemark.

Capabilities derive in one place, `CapabilitiesForProfile`, from immutable [Media profiles](../../entity/media.proto), not duplicate database flags. Besides access they say whether recorded content can change in place and whether files can carry a [signature cache](scan.md#reads-and-publication) entry that a read may reuse; a Scan of Media without one neither reuses nor writes a cache entry:

| Profile | Read | Write | Changes in place | Signature cache |
| --- | --- | --- | --- | --- |
| HDD | Concurrent random | Concurrent random | Yes | Yes |
| HM-SMR (the Volume profile's `sequential_write`) | Concurrent random | Sequential | Yes | Yes |
| Tape | Sequential | Sequential | No | No |
| Disc | Random, one device thread | Sequential, one burn per Disc | No | No |

Concurrent random access uses configured ACP concurrency, random access uses a single device thread, and sequential access uses ACP's linear behavior. Read access determines storage-order requirements. [Device leases](devices.md#device-leases) reserve a Tape, Disc or Hard disk exclusively. Archive's Backend acquires its drive, Disc device or Hard disk before it looks the Media record up under the lease (a Tape APPEND also looks it up once before, to pick its Backend, holding nothing), and a Session relies on the lease the attempt already holds rather than taking it; only raw tar Tape access checks it and refuses without it (a Volume Session still takes the lease of the filesystem identity it reports).

## Volume

A Volume is the filesystem of a [Hard disk](devices.md#hard-disks): the Volume Sessions mount it with a Script group's scripts for one Job attempt, and its identity is the filesystem UUID the disk reports. The UUID alone matches a Volume to its record; the reported type, serial number and label are shown, never compared with the record's. A disk with a filesystem but no record is archived to directly: the publication that adds its first files creates the record, named by the [naming rule](#session-boundary), and applying a [Media Scan](scan.md#media-scans) of such a disk creates it too. [FORMAT](#volume-format-and-probe) erases a whole disk and gives it a new filesystem; a FORMAT that publishes no file registers no Media, so the disk stays formatted and a later APPEND creates the record. [Media file paths](../../internal/media/path.go) reject symlink components and escapes. Files already on the disk are neither read nor changed by a write. The kernel owns whether a disk is attached; YATM mounts a disk only under its own lease and unmounts it when the attempt ends. Runtime mounted/available-space state is not persisted as a Library fact, and Media List reports none: a Volume's remaining capacity is its capacity minus its written bytes, as for a Tape.

Volume admission uses filesystem free space with reserve `max(1 GiB, filesystem capacity * 1%)`. Archive selects the deterministic pending prefix that fits the remaining allowance. A [compressed copy](#compressed-streams) reserves the codec's bound on its plaintext size, the most its frames can occupy, and returns the part its copy did not use once ACP closes its encoder, so the allowance a later file meets depends on how many earlier compressed copies have finished; [Archive](archive.md) waits out open reservations before it stops a Volume for one. Tape writes reserve nothing, so they stop at the first refusal. Actual no-space errors are normalized by the Backend; capacity prediction remains advisory, with no independent `full` flag. Media file counts and last-write information derive from indexed physical Positions rather than duplicate summary columns.

Volume Finalize returns the already-opened session result and unmounts the disk and keeps successfully copied files eligible for publication, including after an ordinary copy error or ENOSPC; an unmount that fails makes the result unusable and publishes nothing from that write. It does not scan, roll back, or delete a directory. Media Delete removes metadata only and leaves the disk's files unchanged.

### Volume FORMAT and Probe

The [Volume Backend](../../internal/media/volume_backend.go) serves Archive, Restore and Media Scan through the flat `ArchiveMediaTarget` and `ReadMediaTarget` ([Media targets](jobs.md#media-targets)) on the [Hard disk](devices.md#hard-disks) the device layer leases, identifies and mounts.

A FORMAT runs between steps 3 and 4 of the [device steps](devices.md#hard-disks). It lists the existing filesystems, partition tables and member data of the disk and of each partition (`wipefs --no-act --json`; Inspect lists the same before any FORMAT is requested) and writes each to the Job log, refuses any `*_member` or `crypto_LUKS` entry and any disk whose filesystem UUID, as reported or listed, is a registered Volume (its Media metadata must be deleted first), runs the group's `format` script with `DEVICE` and `MEDIA_NAME` (the given name, possibly empty) and identifies again; a disk that then reports no identity or a registered Volume's identity fails the FORMAT, and the new identity's lease is held. A refusal, a failed or canceled format script and an empty identity fail the attempt before anything is mounted or published, and the Archive returns to its pre-Media state for another explicit choice; the disk is left as the format script left it. The device-name confirmation is the client's: the web interface and `--confirm-format` require the exact device name before they submit, and the server refuses member storage and registered disks whatever the client confirmed. A FORMAT never has a Media record before publication; the new record takes its name and capacity as [the Session Boundary](#session-boundary) states.

After the mount, a `user.yatm.probe` extended attribute is set on the mount root and removed. Where the filesystem has no user extended attributes, a write stores every copy as is and keeps no signature cache, a read offers none, and the Job log says so; any other probe error fails the Session.

## Disc

The [device layer](devices.md#disc-devices) lists, leases and identifies the Disc devices and runs their scripts; the Backend below serves Archive, Restore and Media Scan on top of it.

The [Disc read Session](../../internal/media/disc_backend.go) takes a `ReadMediaTarget` of kind DISC that names only the configured device. It holds the device lease and requires the selected Media to be a Disc whose identity is the one the attempt's identification reported; a mismatch, an empty drive or a disc without a UUID fails before any mount script runs. It then runs `scripts.disc.mount`, through the [leased Disc handle](../../internal/device/disc.go) the device layer gives the Session, with `DEVICE`, `MOUNT_POINT` (a temporary directory) and `MEDIA_FORMAT` (the reported `format`) and trusts only the exit code. A failed or canceled mount runs the unmount script before failing. Source paths resolve under the mount point and the inventory uses the same bounded walker as a Volume. Finalize runs `scripts.disc.umount` and reads nothing from the drive; an unmount failure retains the device as unavailable, and success removes the mount point.

The [Disc write Session](../../internal/media/disc_backend.go) composes the Disc handle with the staging and capacity planning below, and takes an `ArchiveMediaTarget` of kind DISC and mode FORMAT that names the configured device, the given name of the new Disc (the identification script's valid suggested label, else the burn's UUID, when blank), whether the burn reads its files back and the write's concrete Compression choice, which is off with the built-in values unless the user changes it; it always creates a new Disc. There is no Disc number: the Disc's name is its volume label. A name must be a valid ISO 9660 label (at most 32 bytes, no control characters) and `WriteMedia` rejects a name that is not one as an invalid request, before any attempt starts; a target without a name takes the script's valid suggested label, else the UUID the burn will use. Before any file is copied, Archive holds the device lease, identifies the disc with `scripts.disc.info` (blank and capacity are required, and a disc that is not blank is refused before anything is copied) and asks the [burn](devices.md#disc-burn) for a planned filesystem UUID. The Disc's identity is not that planned UUID but what the burned disc reports, and the Library's unique identity index rejects an identity that is already taken when the Disc is published. A copy stored as is is not staged: ACP reads and hashes its original and writes nothing (the Target is `Listed`), and the burn reads the original again. Only a [compressed copy](#compressed-streams) is written, to the `files` directory of a temporary directory under the work directory (the path list is beside it, so no Library folder name meets it), whose filesystem must support user extended attributes because ACP marks each compressed copy with one; the session checks that when it opens and fails at once naming the work directory. It is staged because the burner needs every file's size before it writes the directory; it takes the suffixed name `name.yatm.zst` or `name.yatm.lz4` (the naming function numbers a taken name, as for a Volume) and reserves the codec's bound until its encoder closes and returns what it did not use, and a refused file waits for those reservations as a Volume's does. Each Target is admitted while it fits the disc's reported capacity, less 4 MiB for descriptors, path tables, root directories and padding, counting whole 2048-byte blocks, one directory record per 4 GiB extent and three blocks for each new directory, and, for a compressed copy, the staging filesystem's free space less the Volume reserve. Finalize burns only after copying ended normally or at a capacity boundary and when a copy was accepted, through the [burn](devices.md#disc-burn). A copy counts as accepted when its result was; a failed copy is not listed. It then identifies the burned disc once through `scripts.disc.info`: the Disc takes the identity, label and format it reports, with no comparison with the planned UUID, and a disc that reports no identity makes the result unusable. Without read-back it then runs `scripts.disc.umount`, which releases the drive like a read Session's Finalize does; with read-back it mounts the disc with the reported format. Any other stop, a failed burn or a burned disc without an identity make the result unusable: no Disc is created and every staged file returns to pending. A successful burn creates the Disc with the reported capacity, as a Tape FORMAT does. Without read-back it publishes every staged file. With read-back (the required `ArchiveMediaTarget.read_back`) Finalize mounts the disc with `scripts.disc.mount` and returns the mounted disc's read Session as the result's `ReadBack`; [Archive's read-back loop](archive.md) reads it. The Session's `Finalize` runs `scripts.disc.umount`; a failed unmount returns every staged file to pending. The staging directory and the path list are removed in every case.

## ACP and Integrity

[ACP](https://github.com/samuelncui/acp) streams bounded shared buffers with backpressure. Source
reading, hashing, target writing and file completion can overlap. Linear source reads remain ordered
through EOF; linear targets retain one application Write lane in request order. The next file can
advance while the preceding file's Close and metadata work finish. Each result still waits for its
own hash, source/target closure, cache and publication dependencies. Conflicting output paths retain
their required publication order; independent paths can finish concurrently. Terminal target errors
stop new source work once observed while draining and closing bounded prefetched work. An endpoint
failure the endpoint settles with `acp.ErrMemberSettled`, such as a padded tar member or a medium
error on a tar read, ends only its own member, and ACP reads a content source to the end of each
member. ACP tags every source failure with `acp.ErrSourceRead`, so a runner tells a failed source
from a failed target even where ACP reports it as the target's error. This
application ordering does not prescribe physical LTFS extent placement; its final Index remains
authoritative.

ACP's optional content endpoints use the same transfer engine and require its linear mode only in
the endpoint's direction; the native side retains its configured options. An opened source is a
standard `fs.File`. ACP observes its Stat and optional Xattrs once in the ordered lane, then copies
portable metadata before creating any target. Tar supplies its actual parsed header and raw PAX
attributes; ACP owns ordinary-xattr selection, managed-cache exclusion and snapshot limits. External
Info.Sys does not establish native ownership. Failed or panicking metadata observation fails that
item before output creation and still closes its acquired source. The codec retains its bounded
decoding and PAX-specific representation checks; ACP retains native size probes before allocation. Each provider bounds its
own allocations before ACP receives its snapshot.

Source Close must succeed before native output publication and before the next content source opens;
target Finish runs once after writes, source closure and hashing settle, retaining their causes,
before the next content target opens. A source returned with an Open error still closes once.
Native linear completion
keeps its existing overlap. Endpoint identifiers never enter native stat, cache, capacity or cleanup
operations. Tar uses these endpoints for Archive and Restore/Scan; native LTFS/Volume paths retain
their applicable metadata/cache/output behavior.

A tar content source binds a real `fs.FS` and relative name without inventing a filesystem tree for
tar. It opens once and ACP observes that file, avoiding fs.Stat's possible extra Open/Close. Injected
filesystem paths follow io/fs rules and do not acquire native mmap or ownership guarantees. Native
paths retain their existing absolute/arbitrary-byte names and platform behavior. Context-aware tar
operations keep their command cancellation; wrapping an arbitrary fs.FS does not make blocking
Open/Read calls interruptible.

Location configuration selects ACP's source read mode for original content in Archive preparation/copying and Scan content reads; buffered is the default. Archive applies the setting of each item's current Location without reordering the Media write. Scan applies it per Location scope, including indexed original content reads. Media sources and Restore output verification keep their own read behavior. On Linux buffered ACP reads first attempt `O_NOATIME` and fall back to an ordinary open when the filesystem or permissions refuse it; mapped reads use a different open path. Avoiding access-time updates is therefore best effort, not an operation guarantee.

Callers own their items: the runner pages the Job manifest into ACP one bounded page per submission, and every accepted item is reported exactly once through one results callback, called from one goroutine. A result that carries any error reaches that callback immediately, while results without an error wait in the engine's result queue until a delivery holds the result batch, the result flush interval elapses, or the run closes. The caller's callback only starts a write of the batch it received, so ACP never waits for a database write; the caller's writer is where a persistence failure is recorded, reported back as the callback's cancellation and finally reported by the drain. A completion reports one outcome per requested target in request order, so an item whose every target failed is still a completion, and target errors keep their identity for classification. A missing or unreadable source remains an observable item failure rather than a silent omission. `Close` drains the run, flushes what its buffer holds and returns the run's terminal error, the same one `Wait` returns. Page/Submit failures and that terminal error are retained independently; a single failure is returned unchanged and multiple failures use the existing multierror aggregation, without introducing another error classification. ACP's older Job-based API is a compatibility shell over the same engine and the only path that publishes ACP's `Job` report rows; YATM's runners call the push engine directly.

Archive and Restore always hash real source bytes in ACP. Completed targets are not reread for hashing.
Ordinary targets, including LTFS files, are written to an exclusively created `.tmp_*` file beside the
final path. ACP completes metadata, signature-cache work and required closure before renaming and
reporting success against the final path. Random outputs complete metadata and Sync before Close;
linear outputs close after their data writing, then finish metadata/cache work on the owned temporary
path. Archive and Restore retain `Overwrite(false)`, so ACP never replaces an existing destination.
Archive targets that alias on the Volume filesystem compete through exclusive rename: only the
completed file is published, and the refused file remains pending for another Media choice. Restore
assigns distinct logical output paths during preparation without reserving case or Unicode aliases;
an aliasing output never replaces the existing destination. Failed copies clean up only their
owned temporary output and preserve existing destinations; cleanup failures remain alongside the copy
error without losing no-space error identities. Linear targets skip preallocation and per-file Sync;
successful LTFS unmount and the final Index still govern LTFS publication. Tar uses its physical
complete-member gate ([Tape formats](tape-formats.md#sequential-tar-tape)). Staging adds no filesystem
transaction or power-loss durability guarantee.

ACP's managed signature xattr is a disposable cache keyed by size and nanosecond mtime, never an
immutable identity or transfer-integrity proof. Scan's KNOWN_ONLY uses the cache-only read without
hash fallback; FILL_MISSING hashes misses, and FORCE_READ reads every selected file. A Media Scan
compares what it read with the record only after the read, and a hash answered from a cache entry is
no check of the copy. The managed key is excluded from ordinary
xattr copying. Native cache lookup uses the source's descriptor and indexed facts. Source Close can
finish before hashing; cache refresh then uses the source path and finishes before result delivery.
This follows the supported operating model in which selected files remain unchanged during an
operation. A mismatch with previously recorded content is reported as a content result rather than retried or reconciled. Each Archive and Scan Job's [signature cache choice](scan.md#reads-and-publication) selects a refreshing or
non-refreshing hash policy; without refresh it writes no cache onto sources or targets, except a
[compressed copy's](#compressed-streams) marker, which ACP always writes, and lookups are unchanged. A failed cache write is counted, never a Job failure. Read-only/unsupported xattrs do not
fail copying. Custom content sources have no native cache reuse/refresh capability; their optional
Xattrs supplies ordinary metadata only. Tar stores neither this cache nor a checksum manifest.
Restore hashes actual bytes and recreates a supported native output's cache under its selected policy.
Its source choice writes the cache only onto Media with a signature cache, Volumes, so a Restore never
changes an LTFS Tape, whose Index a cache write would rewrite, or a Disc.
Applying the selected FileVersion's metadata can subsequently invalidate this disposable cache;
the [Restore contract](restore.md#media-operation) owns that behavior.

Finalize performs physical cleanup and identity validation; Archive
then applies the returned facts, publishes verified successes and returns the original/normalized error.
[Archive](archive.md) defines the no-space normalization before Finalize and these publication checkpoints; [E2E](../development/e2e-test.md) defines physical
validation coverage.

## Compressed streams

The [compression codec](../../internal/compression/writer.go) writes and reads Zstandard and LZ4
streams as sequences of independently decodable frames, so the standard `zstd -d` or `lz4 -d` decodes
a whole stream of its format and a reader can start at any frame boundary. A stream uses one
algorithm, chosen with a level; the reader accepts both formats, mixed, in one stream.

- Every data frame declares its content size and holds at most 16 MiB of plaintext. The writer
  starts a new frame at each mark or mode change that has pending plaintext and after every 16 MiB.
- Zstandard ([RFC 8878](https://www.rfc-editor.org/rfc/rfc8878)) compressed frames are single-segment
  frames encoded from one chunk and carry the content checksum. Raw frames store excluded content in
  Raw blocks of at most 128 KiB, with the smallest content-size field and no checksum.
- LZ4 ([frame format](https://github.com/lz4/lz4/blob/dev/doc/lz4_Frame_format.md)) compressed frames
  hold independent blocks of at most 4 MiB with content size, block checksums and content checksum; a
  block that does not shrink is stored. Raw frames store the content in uncompressed blocks of at most
  4 MiB with the content size and no checksums.
- A mode change between compressed and Raw frames ends the pending frame first.
- Skippable frames (magic `0x184D2A50` to `0x184D2A5F`, shared by both formats) may appear anywhere;
  readers skip them. A padding frame is a skippable frame of any length from 8 bytes with a zero
  payload.
- Levels Fastest, Default (the zero value), Better and Best map to klauspost's `SpeedFastest`,
  `SpeedDefault`, `SpeedBetterCompression` and `SpeedBestCompression` for Zstandard. For LZ4
  ([pierrec/lz4](https://github.com/pierrec/lz4)) Fastest and Default use the fast mode, Better the
  high-compression mode at search depth `Level5` and Best at `Level9`, the deepest.
- A compressed LTFS, Volume or Disc copy of a file gets the suffix `.yatm.lz4` or `.yatm.zst`
  by its algorithm. An original whose base name with the suffix would exceed 255 bytes is written as
  is, and so is a file the rule does not compress: one under 4 KiB or with an extension the excluded
  and only-compress lists leave out. The built-in excluded list names `zst` and `lz4`, so an
  original ending in either is written as is by its extension, and no name makes a file a copy. A file whose
  suffixed path another file holds, in the same Archive or already on the Media, takes the next
  [numbered name](contracts.md#numbered-names) (`name.ext.yatm.1.zst`), as any taken Media path does.
- An LTFS, Volume or Disc write Session stores copies compressed with its frozen algorithm, level,
  worker count and file rule when the write's Compression choice is on. A compressed copy's target has the
  suffix, and ACP writes it through a target encoder named `zstd` or `lz4` whose writer is the
  codec's stream writer. Before the rename ACP writes the signature entry whose `decoded` part
  marks the copy and which holds the SHA-256 of both the stored bytes and the plaintext, under either
  signature cache choice. Archive stages the suffixed path as the copy's Media path, the algorithm in its
  storage metadata, ACP's stored size as its [stored size](library.md#archive-inventory) and the
  signature of its stored bytes from ACP's hash of them, beside its content signature; a copy
  stored as is has none of them, and a tar member keeps its own frame checksums instead. The LTFS final Index attaches extents to that storage metadata and keeps
  the algorithm. A compressed Disc copy carries no marker, because ISO 9660 has no extended
  attributes, so the Library's algorithm, stored size and stored signature are what know it; the stored
  bytes the burn writes are the staged file's, whose signature ACP hashed as it wrote them.
- [`InspectCopy`](../../internal/media/compressed_copy.go) decides whether a file found without
  Library records is a compressed copy, from its ACP signature entry alone and whatever its name: the
  entry has `decoded` with an encoding YATM writes (`zstd` or `lz4`) and a stored size equal to the
  file's size. The entry is the only marker, so a renamed or numbered copy is recognized and a
  file merely named like a copy, without an entry, is an ordinary file taken as is. A stale mtime
  still marks the file; a size mismatch, a missing entry or another encoding means it is stored as
  is. A compressed copy reports its plaintext size, names the algorithm its entry names in its storage
  metadata and records its own size as the stored size. A file whose entry cannot be read or is
  malformed has no marker to read and is taken as is. The one read of the entry, with its freshness and
  error, stays on the inventory entry, so a Scan reuses a cached hash, records a fresh marker's
  stored-bytes hash unless it is KNOWN_ONLY, and counts an I/O error of the read as that file's failure from it, without
  reading the file's entry again. The Volume, LTFS and Disc inventories, which list their
  mounted filesystem with the same bounded walker ([LTFS reads](tape-formats.md#ltfs-reads)), report their
  files through it. The walker reports a directory it cannot open or list, or a child it cannot
  stat, through the same callback as an entry with its error and continues past it, and the LTFS
  inventory does so for a file whose start it cannot read, keeping the file's facts, except that a
  start that makes the read unavailable ends the walk; for every other entry the Job decides whether
  that stops the listing ([Scan](scan.md#read-failures-and-incomplete-results)). A failed root has the empty path. A kernel ISO 9660 or UDF mount keeps no entries, so every file of a Disc inventory is
  reported as is; the walk still opens each file, reads its entry attribute (open, fstat, fgetxattr, close)
  and finds no marker, which is the price of one walk for every Media kind. Taking a copy as is applies only without Library records: a
  Media Scan whose entry has a baseline Position naming an algorithm reads the copy by that
  algorithm, with the observed bytes as its stored size and the Position's size as its uncompressed
  size. Such a copy that does not decode is the file's own read failure, so it is never published as
  plain content and keeps its Position; a decoding read refreshes only the decoded part of the
  entry and never rewrites it as a plain file's. A plain read of a file that carries the marker reuses
  the marker's stored-bytes hash and a decoding read only its plaintext hash; neither reuses the other.
- Restore and Scan read a native LTFS or Volume copy whose storage metadata names an algorithm
  through ACP's source decoder of that algorithm, with the plaintext size the Library
  records, or that the inventory reports for a file without records. Hashes and sizes describe the
  plaintext, so a Media Scan compares the plaintext SHA-256. ACP requires the decoded bytes to equal that
  size, and a copy that cannot be decoded, including one whose plaintext size differs, is the
  file's own read failure, never an I/O error; a Restore records it as a failed read of that copy and marks the copy unreadable
  ([Restore outcomes](restore.md#restore-outcomes)), as it does a compressed tar member that cannot be
  decoded. A copy whose storage metadata names no algorithm
  is read as is. A Scan's decoder also hashes the stored bytes as it reads them and, when it reached the end of
  the copy, records their signature in the entry's storage metadata, so applying the result keeps it. A copy
  that a cache entry answered takes it from the marker, whose top-level hash is that of the stored bytes, so
  an added copy and a new record have it; a moved copy keeps the recorded one when the marker has none. A
  Scan that reads a compressed copy as is, because its marker is missing (every Disc file has none), compares
  those bytes with the recorded stored signature after the read: equal means the copy is intact and
  unchanged, other bytes behind an equal stored size and mtime are likely damage, and a moved copy is paired
  by that signature ([Media Scans](scan.md#media-scans)). A copy recorded without a stored signature counts
  as changed. Such a copy that was not read, as under KNOWN_ONLY, is compared by its size and mtime with the
  recorded stored size and mtime and is then unchanged but unverifiable.

The writer compresses chunks on parallel workers through a bounded set of reused buffers and writes
frames in submission order from one goroutine; a submission blocks while workers + 2 frames wait for
the destination. It uses one worker per GOMAXPROCS unless configured, so at most workers + 3 chunks of 16 MiB and their frames are buffered,
about 352 MiB with eight workers. A write's workers bound the whole write, not each file: the
files written at once share them, each compressed copy getting max(1, workers / files at once)
workers. A Volume on concurrent random-access Media writes up to eight files at once, so its
compression buffers at most 8 × (max(1, workers / 8) + 3) chunks and their frames, about 1 GiB with
up to fifteen workers and 256 MiB more for each further eight, and runs at most max(workers, 8)
compressing goroutines. LTFS and a sequential Volume write one file at a time with all the workers,
and a tar write runs one stream for its Tape file. Ordered marks report the destination byte count once every earlier
frame is written. A destination write failure is sticky: nothing more is written and later marks are
not reported. Aborting stops the writer without writing pending frames. The writer signals when it
calls no further mark, after a failure, Abort or Close; a mark not called by then is never called.
The most bytes plaintext written from a frame boundary can occupy counts every block stored as is
plus each frame's largest header, its block headers and its checksums.

Readers walk each frame by its block headers (for LZ4 the frame descriptor, block size words, block
checksums, end mark and content checksum) and never read beyond the frame end, so they report each
frame's physical offset and length and its algorithm whether or not they decode it. Decoding verifies
the content checksum, the LZ4 header and block checksums, and that the output equals the declared
content size, and rejects a Zstandard frame whose window exceeds 16 MiB. The reader decodes only the
frames the writer produces: a data frame that declares no content size, or more than 16 MiB, is
corrupt at its header, so frames from other tools with those properties are not read; the public
`zstd` and `lz4` tools remain the recovery route for the writer's streams. A source ending inside a frame is truncation, reported
separately from corruption because a Tape file cut at early warning ends that way; a clean end falls only between frames. An unknown magic
number, a reserved header bit or block type, an unknown LZ4 version, an LZ4 dictionary ID, a block above
the frame's maximum (128 KiB for Zstandard, the declared maximum for LZ4), a size or checksum mismatch
and a decoding failure are corruption. A source read failure is
returned as that error, neither corruption nor truncation, so the caller can classify a medium error.
Raw frames have no checksum, so the codec does not verify their bytes.
