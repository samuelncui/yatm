# Media Backends and File I/O

What `internal/media/` and `internal/compression/` decide for every Media kind: the Backend and Session contract, the Volume and Disc Backends, the transfer layer and the compressed streams. [Tape formats](tape-formats.md) own the Tape Backends, [Devices](devices.md) the device layer under them and [Jobs](jobs.md#media-admission) the Executor's side of admission.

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
by identity and of a recorded path, the facts of a
[Media series member's write](media-series.md#writing-the-objects) or the lookup that gives them for an APPEND, and, for a Tape, the resolver of the scripts' `WORK_DIR`, the Device
settings of the drive frozen at admission and the hook that publishes a prepared read. A Backend never
receives a Job database or the Settings and never reads or writes the Library other than through those
lookups. LTFS and tar compose [one Tape helper](../../internal/media/tape_backend.go) for what they
share: the Device settings, the identity rule, the record lookup and admission of a FORMAT or APPEND, the
descriptor of a new Tape, the unload after a failure and the prepared-read record. Each runs its own
Encrypt step: tar also generates or restores its key and hands the raw drive to the script and back.
Sessions prepare physical access, resolve content references,
report capabilities and finalize; Archive, Restore and Scan retain manifest paging, transfer orchestration, item
transitions and Library publication. Behavior only one medium has stays inside its Backend.

A write opens in this order in each Backend:

| Backend | Order in `OpenWrite` |
| --- | --- |
| LTFS | acquire the drive, look up the record of the barcode and check FORMAT or APPEND eligibility, FORMAT checks the drive's LTFS density, `scripts.tape.info`, identity check, key, Encrypt, format (FORMAT), mount |
| tar | acquire the drive, look up the record and check eligibility (immutable profile and key for APPEND), `scripts.tape.info`, Device settings, identity check, raw load, FORMAT initializes the partition, Encrypt, APPEND checks the first record of Tape file 0 and the end of data |
| Volume | acquire the disk, `scripts.volume.info`, identity guard and record lookup (APPEND), identity lease, leftover-mount recovery, FORMAT safety checks and format, mount |
| Disc | acquire the device, `scripts.disc.info`, blank and capacity checks, staging; the burn happens in Finalize |

Media Scan and device inspection describe a medium without a record through its Backend's `Describe`, from what
identification reported and the profile the user gave. Restore and Media Scan identify their medium once through
`IdentifyDevice`, whatever its kind, and select the Library or frozen record by identity.

The end of a Tape write, whatever its outcome, hands the attempt the drive's [write report](tape.md#write-reports) just before
it unloads or unmounts the Tape.

Every Session implements the whole of its interface, and the flows never ask a Session for optional behavior. A
Media that has nothing to offer returns the natural value: a read Session with no planned read order returns no
provider, an empty order key and no captured Index, and a write Session that reserves no capacity returns no open
reservation. A read Session reports the capacity of its medium in its descriptor, which a Media Scan records. Only
LTFS captures an Index (returned by its read Session's Finalize, once the Tape is unmounted) and orders a copy by
the start the mounted LTFS reports. Every read Session can also open the stored bytes of a
[Media series member's objects](media-series.md#reading-the-objects).

The three flows copy the same way for every kind. They take the engine's options from the Session's
capabilities and feed it [through one loop](../../internal/media/copy_pages.go), which drains what the engine
accepted. The Media layer tells [which error is the Media's, the file's or the target's](../../internal/media/backend.go)
and [when a run of failures stops a read](../../internal/media/read_failures.go); [Jobs](jobs.md#read-failures) own the rule.

LTFS, Volume and Disc Sessions share [one helper](../../internal/media/files.go) for the files of a mounted
filesystem: reading and listing them, the [directory `.yatm`](media-series.md#member-layout) at the root excepted, validating, naming and encoding the files of a write, and the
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
  or has none for a FORMAT and for a Volume without a record. A new record is
  [named](#naming-a-new-media), and the publication that adds a Volume's first files creates its record.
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
reference contains exactly one native path or transfer content endpoint; constructing it performs no
content I/O. LTFS and Volume retain native paths outside a [Media series](media-series.md). Endpoint identifiers come from the caller's Media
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
| [Media series member](media-series.md) of any kind | Sequential | Sequential | No | No |

With concurrent random access the transfer engine reads or writes up to eight files at once, random access uses a single device thread, and sequential access uses one lane in request order. Read access determines storage-order requirements. [Device leases](devices.md#device-leases) reserve a Tape, Disc or Hard disk exclusively. Archive's Backend acquires its drive, Disc device or Hard disk before it looks the Media record up under the lease (a Tape APPEND also looks it up once before, to pick its Backend, holding nothing), and a Session relies on the lease the attempt already holds rather than taking it; only raw tar Tape access checks it and refuses without it (a Volume Session still takes the lease of the filesystem identity it reports).

## Naming a New Media

A new Tape, Disc or Volume record (a Tape's FORMAT, a Disc burn, the first write to a Volume without a
record, a [Media Scan](scan.md#media-scans) of a medium without one) takes the name the user gave,
else its default name: the `name` its identification script suggests, else the kind's own default, a
Tape's barcode or a Disc's or Volume's identity. A suggested name that is not a valid Media name is no
suggestion. A Disc's name is also its burned volume label, so there a suggested name that is not a
valid label is no suggestion either.

## Volume

A Volume is the filesystem of a [Hard disk](devices.md#hard-disks): the Volume Sessions mount it with a Script group's scripts for one Job attempt, and its identity is the filesystem UUID the disk reports. The UUID alone matches a Volume to its record; the reported type, serial number and label are shown, never compared with the record's. A disk with a filesystem but no record is archived to directly: the publication that adds its first files creates the record, [named](#naming-a-new-media) then, and applying a [Media Scan](scan.md#media-scans) of such a disk creates it too. [FORMAT](#volume-format-and-probe) erases a whole disk and gives it a new filesystem; a FORMAT that publishes no file registers no Media, so the disk stays formatted and a later APPEND creates the record. [Media file paths](../../internal/media/path.go) reject symlink components and escapes. Files already on the disk are neither read nor changed by a write. The kernel owns whether a disk is attached; YATM mounts a disk only under its own lease and unmounts it when the attempt ends. Runtime mounted/available-space state is not persisted as a Library fact, and Media List reports none: a Volume's remaining capacity is its capacity minus its written bytes, as for a Tape.

Volume admission uses filesystem free space with reserve `max(1 GiB, filesystem capacity * 1%)`. Archive selects the deterministic pending prefix that fits the remaining allowance. A [compressed copy](#compressed-streams) reserves the codec's bound on its plaintext size, the most its frames can occupy, and returns the part its copy did not use once the transfer engine closes its encoder, so the allowance a later file meets depends on how many earlier compressed copies have finished; [Archive](archive.md) waits out open reservations before it stops a Volume for one. Tape writes reserve nothing, so they stop at the first refusal. Actual no-space errors are normalized by the Backend; capacity prediction remains advisory, with no independent `full` flag. Media file counts and last-write information derive from indexed physical Positions rather than duplicate summary columns.

Volume Finalize returns the already-opened session result and unmounts the disk and keeps successfully copied files eligible for publication, including after an ordinary copy error or ENOSPC; an unmount that fails makes the result unusable and publishes nothing from that write. It does not scan, roll back, or delete a directory. Media Delete removes metadata only and leaves the disk's files unchanged.

### Volume FORMAT and Probe

The [Volume Backend](../../internal/media/volume_backend.go) serves Archive, Restore and Media Scan through the flat `ArchiveMediaTarget` and `ReadMediaTarget` ([Media targets](jobs.md#media-targets)) on the [Hard disk](devices.md#hard-disks) the device layer leases, identifies and mounts.

A FORMAT runs between steps 3 and 4 of the [device steps](devices.md#hard-disks). It lists the existing filesystems, partition tables and member data of the disk and of each partition (`wipefs --no-act --json`; Inspect lists the same before any FORMAT is requested) and writes each to the Job log, refuses any `*_member` or `crypto_LUKS` entry and any disk whose filesystem UUID, as reported or listed, is a registered Volume (its Media metadata must be deleted first), runs the group's `format` script with `DEVICE` and `MEDIA_NAME` (the given name, possibly empty) and identifies again; a disk that then reports no identity or a registered Volume's identity fails the FORMAT, and the new identity's lease is held. A refusal, a failed or canceled format script and an empty identity fail the attempt before anything is mounted or published, and the Archive returns to its pre-Media state for another explicit choice; the disk is left as the format script left it. The device-name confirmation is the client's: the web interface and `--confirm-format` require the exact device name before they submit, and the server refuses member storage and registered disks whatever the client confirmed. A FORMAT never has a Media record before publication; the new record is [named](#naming-a-new-media) like any other.

After the mount, a `user.yatm.probe` extended attribute is set on the mount root and removed. Where the filesystem has no user extended attributes, a write stores every copy as is and keeps no signature cache, a read offers none, and the Job log says so; any other probe error fails the Session.

## Disc

The [device layer](devices.md#disc-devices) lists, leases and identifies the Disc devices and runs their scripts; the Backend below serves Archive, Restore and Media Scan on top of it.

The [Disc read Session](../../internal/media/disc_backend.go) takes a `ReadMediaTarget` of kind DISC that names only the configured device. It holds the device lease and requires the selected Media to be a Disc whose identity is the one the attempt's identification reported; a mismatch, an empty drive or a disc without a UUID fails before any mount script runs. It then runs `scripts.disc.mount`, through the [leased Disc handle](../../internal/device/disc.go) the device layer gives the Session, with `DEVICE`, `MOUNT_POINT` (a temporary directory) and `MEDIA_FORMAT` (the reported `format`) and trusts only the exit code. A failed or canceled mount runs the unmount script before failing. Source paths resolve under the mount point and the inventory uses the same bounded walker as a Volume. Finalize runs `scripts.disc.umount` and reads nothing from the drive; an unmount failure retains the device as unavailable, and success removes the mount point.

The [Disc write Session](../../internal/media/disc_backend.go) composes the Disc handle with the staging and capacity planning below, and takes an `ArchiveMediaTarget` of kind DISC and mode FORMAT that names the configured device, the given name of the new Disc, which may be blank, whether the burn reads its files back and the write's concrete Compression choice, which is off with the built-in values unless the user changes it; it always creates a new Disc. There is no Disc number: the Disc's name is its volume label. A name must be a valid ISO 9660 label (at most 32 bytes, no control characters) and `WriteMedia` rejects a name that is not one as an invalid request, before any attempt starts; a target without a name takes the [default name](#naming-a-new-media), for which the UUID the burn will use stands as the identity. Before any file is copied, Archive holds the device lease, identifies the disc with `scripts.disc.info` (blank and capacity are required, and a disc that is not blank is refused before anything is copied) and asks the [burn](devices.md#disc-burn) for a planned filesystem UUID. The Disc's identity is not that planned UUID but what the burned disc reports, and the Library's unique identity index rejects an identity that is already taken when the Disc is published. A copy stored as is is not staged: the transfer engine reads and hashes its original and writes nothing (the Target is `Listed`), and the burn reads the original again. Only a [compressed copy](#compressed-streams) is written, to the `files` directory of a temporary directory under the work directory (the path list is beside it, so no Library folder name meets it), whose filesystem must support user extended attributes because the transfer engine marks each compressed copy with one; the session checks that when it opens and fails at once naming the work directory. It is staged because the burner needs every file's size before it writes the directory; it takes the suffixed name `name.yatm.zst` or `name.yatm.lz4` (the naming function numbers a taken name, as for a Volume) and reserves the codec's bound until its encoder closes and returns what it did not use, and a refused file waits for those reservations as a Volume's does. Each Target is admitted while it fits the disc's reported capacity, less 4 MiB for descriptors, path tables, root directories and padding, counting whole 2048-byte blocks, one directory record per 4 GiB extent and three blocks for each new directory, and, for a compressed copy, the staging filesystem's free space less the Volume reserve. Finalize burns only after copying ended normally or at a capacity boundary and when a copy was accepted, through the [burn](devices.md#disc-burn). A copy counts as accepted when its result was; a failed copy is not listed. It then identifies the burned disc once through `scripts.disc.info`: the Disc takes the identity, label and format it reports, with no comparison with the planned UUID, and a disc that reports no identity makes the result unusable. Without read-back it then runs `scripts.disc.umount`, which releases the drive like a read Session's Finalize does; with read-back it mounts the disc with the reported format. Any other stop, a failed burn or a burned disc without an identity make the result unusable: no Disc is created and every staged file returns to pending. A successful burn creates the Disc with the reported capacity, as a Tape FORMAT does. Without read-back it publishes every staged file. With read-back (the required `ArchiveMediaTarget.read_back`) Finalize mounts the disc with `scripts.disc.mount` and returns the mounted disc's read Session as the result's `ReadBack`; [Archive's read-back loop](archive.md) reads it. The Session's `Finalize` runs `scripts.disc.umount`; a failed unmount returns every staged file to pending. The staging directory and the path list are removed in every case.

## Transfer Layer

Every content copy and content read goes through the transfer layer: Archive's writes and Disc read-back,
Restore, Scan and Analyze, and the check of an existing Restore output.

- [`internal/transfer`](../../internal/transfer) is the engine. It buffers, hashes, applies the
  signature-cache policy, reads sources, writes targets, takes [disk turns](#disk-scheduling) and delivers
  result batches. It imports neither the Media package, the Library nor Settings.
- [`internal/fileio`](../../internal/fileio) is ordinary file I/O: source opens, temporary outputs and their
  renames, portable metadata and, in `signature/`, the managed signature record.
- The Job runners own their items, manifest paging, item transitions, failure consequences and
  persistence. The Media Backends own the endpoints, names, capacity and physical finalization.
- [`internal/transfer/framedtar`](../../internal/transfer/framedtar) is the codec of
  [framed PAX tar](tape-formats.md#framed-pax-tar): it writes files into a tar object in frames of the
  [compression codec](#compressed-streams), and opens one member or lists an object's members.

A source or target is a native path or a content endpoint. Tar uses endpoints for Archive and Restore/Scan;
LTFS, Volume and Disc use native paths, with their metadata, cache and output behavior. An endpoint
requires the engine's linear mode only in its own direction; the native side keeps its configured options.
An opened source is a standard `fs.File`. The engine observes its Stat and optional Xattrs once in the
ordered lane, then copies portable metadata before creating any target. Tar supplies its actual parsed
header and raw PAX attributes; the engine owns ordinary-xattr selection, managed-cache exclusion and
snapshot limits. External `Info.Sys` does not establish native ownership. Failed or panicking metadata
observation fails that item before output creation and still closes its acquired source. The tar codec
keeps its bounded decoding and PAX-specific representation checks, and native xattr reads probe sizes
before allocating; each provider bounds its own allocations before the engine receives its snapshot.

A tar content source opens its member once and the engine observes that file. Its open takes the run's
context, so tar positioning stays cancelable. Source Close must succeed before native output publication
and before the next content source opens; target Finish runs once after writes, source closure and hashing
settle, retaining their causes, before the next content target opens, and it receives the SHA-256 the engine
computed, which a tar member's trailer holds. A source returned with an Open error
still closes once. Native linear completion keeps its overlap. Endpoint identifiers never enter native
stat, cache, capacity or cleanup operations, and native paths keep their absolute, arbitrary-byte names.

Native sources are read by [a few readers](../../internal/transfer/copy.go), eight on concurrent
random-access storage and one on any other, which take the files from one queue in the order of the
manifest. A hard disk sorts that many waiting requests to its advantage, while hundreds would only wait
longer, and files of at least one [disk turn](#disk-scheduling) are read one at a time. The readers run
ahead of the targets within the buffer memory, also for a tar Tape or another packed object, whose
members still open and finish one after another.

Content moves through shared 1 MiB buffers bounded by the run's buffer memory, with backpressure. One read
fills a buffer, and hashing and every target share it without copying; every byte is hashed, so kernel
zero-copy does not apply. Source reading, hashing, target writing and file completion can overlap. Linear
source reads remain ordered through EOF; linear targets keep one application write lane in request order.
The next file can advance while the preceding file's Close and metadata work finish. Each result still
waits for its own hash, source and target closure, cache and publication dependencies. Conflicting output
paths keep their required publication order; independent paths can finish concurrently. Terminal target
errors stop new source work once observed while draining and closing bounded prefetched work, and every file
that no longer starts reports whether the target was full or had turned read-only. An endpoint
failure the endpoint settles with `transfer.ErrMemberSettled`, such as a voided tar member or a medium error
on a tar read, ends only its own member, and the engine reads a content source to the end of each member.
The engine tags every source failure with `transfer.ErrSourceRead`, so a runner tells a failed source from a
failed target even where the failure is reported as the target's. This application ordering does not
prescribe physical LTFS extent placement; its final Index remains authoritative.

Location configuration selects the source read mode for original content in Archive preparation and copying
and in Scan content reads; buffered is the default. Archive applies the setting of each item's current
Location without reordering the Media write. Scan applies it per Location scope, including indexed original
content reads. Media sources and Restore output verification keep their own read behavior. On Linux buffered
reads first attempt `O_NOATIME` and fall back to an ordinary open when permissions refuse it; mapped reads
use a different open path. Avoiding access-time updates is therefore best effort, not an operation
guarantee. A mapped page that the kernel cannot read raises a fault instead of an error; the reader turns
it into the I/O error an ordinary read returns, so it fails that file and never the service.

Callers own their items: the runner pages the Job manifest into the engine one bounded page per submission,
and every accepted item is reported exactly once through one results callback, called from one goroutine;
only a fatal pipeline failure ends that accounting. A result that carries any error reaches the callback
immediately, while results without an error wait in the engine's result queue until a delivery holds the
result batch, the result flush interval elapses, or the run closes. The callback only starts a write of the
batch it received, through the [result writer](jobs.md#result-writer), whose terminal error is reported back
as the callback's cancellation and finally by the drain. A result carries one outcome per requested target
in request order, so an item whose every target failed is still a completion, and target errors keep their
identity for classification. A missing or unreadable source remains an observable item failure rather than a
silent omission. `Close` drains the run, flushes what its buffer holds and returns the run's terminal error,
the same one `Wait` returns. Page/Submit failures and that terminal error are retained independently; a
single failure is returned unchanged and multiple failures use the existing multierror aggregation, without
another error classification.

### Transfer and Integrity

Archive and Restore always hash real source bytes in the engine. Completed targets are not reread for
hashing. Every read, native or from an endpoint, copied or only hashed, must end at exactly the size observed
for its file when it was submitted or its endpoint opened, because the result, a member's header, the
reserved space and the signature entry all state that size. A file that ends earlier or goes on, such as a
log that a program appends to, fails as its own source failure at the first byte that shows it: no output is
published and no signature entry is written. Ordinary targets, including LTFS files, are written to an
exclusively created `.tmp_*` file beside the final path. The engine completes metadata, signature-cache work
and required closure before renaming and reporting success against the final path. Random outputs complete
their metadata before Close; linear outputs close after their data writing, then finish metadata and cache
work on the owned temporary path.
No output is flushed to the disk by itself: a Volume is flushed as a whole before it is unmounted and its files are
published, and the operating system writes Restore outputs in its own time.
Archive never replaces an existing destination. Archive targets that alias on the Volume filesystem compete
through exclusive rename: only the completed file is published, and the refused file remains pending for
another Media choice. Restore assigns distinct logical output paths during preparation without reserving
case or Unicode aliases, creates each output exclusively before submitting it and lets the engine replace
only that empty file ([Restore](restore.md#destination-and-output)), so an aliasing output never replaces an
existing destination. Failed copies clean up only their owned temporary output and preserve existing
destinations; cleanup failures remain alongside the copy error without losing no-space error identities.
A filesystem reports an extended attribute above its own limit as it reports a full device, and LTFS
allows 4 KiB for each. An output whose metadata does not fit therefore fails alone, with
`transfer.ErrTargetMetadata`; a device that is really full refuses the content of the next file.
A random output reserves its space before it is written, unless its filesystem has no `fallocate`, as NFSv3
has none; a lack of space then shows during the write. Linear targets skip preallocation; successful LTFS
unmount and the final Index still govern LTFS publication. Tar uses its physical complete-member gate
([Tape formats](tape-formats.md#sequential-tar-tape)). Staging adds no filesystem transaction or power-loss
durability guarantee: a power loss can leave the last files of a Restore incomplete although the Job
records them as restored.

The managed signature xattr, `user.acp.signature` on Linux, is a disposable cache keyed by size and
nanosecond mtime, never an immutable identity or transfer-integrity proof. Its name and encoding stay as
they are, so entries already written on Volumes and LTFS Tapes stay readable. Scan's KNOWN_ONLY uses the
cache-only read without hash fallback; FILL_MISSING hashes misses, and FORCE_READ reads every selected file.
A Media Scan compares what it read with the record only after the read, and a hash answered from a cache
entry is no check of the copy. The managed key is excluded from ordinary xattr copying. Native cache lookup
uses the source's descriptor and indexed facts. Source Close can finish before hashing; cache refresh then
uses the source path and finishes before result delivery. This follows the supported operating model in
which selected files remain unchanged during an operation. A mismatch with previously recorded content is
reported as a content result rather than retried or reconciled. Each Archive and Scan Job's
[signature cache choice](scan.md#reads-and-publication) selects a refreshing or non-refreshing hash policy;
without refresh it writes no cache onto sources or targets, except a [compressed copy's](#compressed-streams)
marker, which the engine always writes, and lookups are unchanged. A failed cache write is counted, never a
Job failure. Read-only or unsupported xattrs do not fail copying. Content sources have no native cache reuse
or refresh; their optional Xattrs supplies ordinary metadata only. Tar stores no such cache; each member's
trailer holds its signature record instead. Restore hashes actual bytes and recreates a supported native output's cache under its
selected policy. Its source choice writes the cache only onto Media with a signature cache, Volumes, so a
Restore never changes an LTFS Tape, whose Index a cache write would rewrite, or a Disc. Applying the
selected FileVersion's metadata can subsequently invalidate this disposable cache; the
[Restore contract](restore.md#media-operation) owns that behavior.

Finalize performs physical cleanup and identity validation; Archive then applies the returned facts,
publishes verified successes and returns the original or normalized error. [Archive](archive.md) defines the
no-space normalization before Finalize and these publication checkpoints;
[E2E](../development/e2e-test.md) defines physical validation coverage.

### Buffers

A Tape that waits for data stops, rewinds a little and starts again, which costs seconds and wears Tape
and heads. Buffers therefore stand between it and everything that can falter, and they count bytes, not
files. The buffer memory of the [Job execution settings](settings.md#execution-settings), 1 GiB for each
running operation by default, bounds them all, and [one place](../../internal/executor/buffers.go)
divides it:

| Buffer | Size | Holds |
| --- | --- | --- |
| Transfer run | All of it; a quarter, at least two disk turns, beside the next ones | Content between the sources and the targets of the run |
| Session of a tar Tape or a Media series member | The rest | What the codec packed for the Tape file or object, the [parity area](media-series.md#writing-the-objects) included, or records read ahead |

At the default size a Tape of 140 MB/s goes on for more than 5 seconds without its source, and a member's
also without its scratch disk.

A parity area is written before the run reads any file. Each parity shard then takes two disk turns of the
run's share: one is read from the scratch disk while the other is hashed and packed.

The Session's buffer is the only one between the codec and the Media, and holds whole records on a Tape. A
content byte is copied once in each direction: from the engine's buffer to its place in this one, or from there
to the engine's buffer. Compressed content is copied once more, because an encoder needs a whole frame.

- [In front of the Media](../../internal/media/object_sink.go) the codec's output goroutine fills the ring,
  and one goroutine writes the object straight out of it. A ring that ran empty fills up before the next
  write, so a source slower than the Tape stops it once for each buffer of data, not for each record. A
  cancellation or a failure drops what the Media has not taken, and those files stay pending.
- For a member a third goroutine follows with what the Media accepted and writes the
  [local data shards](media-series.md#local-encoding) from it, a disk turn at a time. The space is free again
  behind it, so the Media waits for the scratch disk only when that is the whole buffer behind.
- [Behind a Tape](../../internal/media/record_ahead.go) records are read ahead into the buffer up to the next
  filemark, and at most as many as the Session has read in a row, so scattered files cost little extra
  reading. A full buffer drains by half before the Tape starts again. The Session borrows each record where it
  lies until it asks for the next one, and content it only passes over is not copied at all. A record goes
  where the last one read was, so a target that keeps up with the Tape uses a few records' memory, and the
  rest of the buffer only while it falls behind.
- Files written to or read from a mounted LTFS have only the buffer of the run, which prepares at most 256
  files at once, and what LTFS holds itself.

### Disk Scheduling

When several files are read or written at once, those on one disk take turns and those on different
disks run in parallel. One [scheduler](../../internal/transfer/scheduler.go) serves every Job of the
Executor, and a [run](../../internal/transfer/turn.go) of the transfer layer asks it for turns before
it reads or writes native files. Media endpoints without a native file, such as tar, need no turn,
and neither does a linear target, which one lane writes on a device of its own.

- **Groups.** [Paths are grouped by disk](../../internal/transfer/group.go). Linux resolves a path's
  device to its whole disk through partitions, device-mapper, LVM and md; macOS groups the volumes of
  one APFS container. Anything else, including filesystems spanning several disks such as ZFS and
  btrfs, network filesystems, FUSE (LTFS) and other operating systems, is one group per mount point
  without special handling. The Job log names each group once. Scratch on the same ZFS pool as the
  originals therefore forms a separate group; keep scratch on its own disk.
- **Turns.** Each group has one token. Its holder does one turn of sequential I/O and is never
  preempted; the token passes by smooth weighted round robin among the streams that wait for it, and a
  stream with nothing to do does not wait. A turn covers disk I/O alone: no file holds one while it waits
  for a buffer, a consumer or another file. A file read ahead of a linear target waits until every file
  before it is written, so a turn held meanwhile would keep the disk from the very file the target needs
  next, and the run, with every other Job on that disk, would stand still. A source therefore asks for a
  turn only when its buffers have room for all of it, and gives it up when they are full or a consumer is
  behind; a small file leaves the turn it shares as soon as its read ends. An
  encoded source takes its turns beneath the decoder, so no turn waits for decoding. An output collects
  its bytes first and then writes them within one turn; on Linux a large file also
  waits for their writeback, because the kernel would otherwise write them at some later moment.
- **Streams.** A file of at least one turn is one stream. A run's smaller files share one stream per
  direction and device: they join its turn until the turn's bytes are spent, so small files keep the
  run's concurrency and a turn covers several of them.
- **Weights** are set in code: 1, and 16 for the reads that feed a Tape and for the
  [local data shards](media-series.md#local-encoding) it waits for. Those streams ask for turns only
  while their buffer has room or data, so the high weight keeps the Tape moving and leaves the rest of
  the disk's time to others.
- **Sizes.** The [Job execution settings](settings.md#execution-settings) hold the turn size, 64 MiB by
  default. Hard disks and SSDs are treated alike.

[`BenchmarkScheduler`](../../internal/transfer/scheduler_bench_test.go) measures real directories: on
one disk, whether a simulated 140 MB/s Tape keeps its speed beside other readers and writers for each
turn size, and on two disks, whether groups run in parallel.

## Compressed streams

The [compression codec](../../internal/compression/writer.go) writes and reads Zstandard and LZ4
streams as sequences of independently decodable frames, so the standard `zstd -d` or `lz4 -d` decodes
a whole stream of its format and a reader can start at any frame boundary. A stream uses one
algorithm, chosen with a level; the reader accepts both formats, mixed, in one stream.

- Every data frame declares its content size, holds at most the write's
  [frame size](settings.md#compression-settings) of plaintext and carries one checksum of its content. The
  writer starts a new compressed frame at each mark or change to Raw frames that has pending plaintext and
  after each frame size. Readers accept up to 128 MiB in one frame, the largest frame size, so files written
  with any setting stay readable.
- [Raw frames](../../internal/compression/raw.go) store content as it is. The writer learns the length of
  what goes into them first, so it knows each frame's size before the frame's first byte: it holds no
  frame, and puts headers, content and checksums straight into the destination. A Raw frame that has begun
  is always completed.
- A reader knows a Raw frame by its header and hands its content from the source straight to the caller, or
  passes over the whole frame by its size. A compressed block may refer back to the blocks before it, so
  the blocks themselves would tell too late.
- Zstandard ([RFC 8878](https://www.rfc-editor.org/rfc/rfc8878)) compressed frames are single-segment
  frames encoded from one chunk. Raw frames hold Raw blocks of 128 KiB and declare a window of one block
  and a four-byte content size instead of a single segment.
- LZ4 ([frame format](https://github.com/lz4/lz4/blob/dev/doc/lz4_Frame_format.md)) compressed frames
  hold independent blocks of at most 4 MiB; a block that does not shrink is stored. Raw frames hold
  uncompressed blocks and declare blocks of at most 1 MiB.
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
  worker count, frame size and file rule when the write's Compression choice is on. A compressed copy's target has the
  suffix, and the transfer engine writes it through a target encoder named `zstd` or `lz4` whose writer is the
  codec's stream writer. Before the rename the engine writes the signature entry whose `decoded` part
  marks the copy and which holds the SHA-256 of both the stored bytes and the plaintext, under either
  signature cache choice. Archive stages the suffixed path as the copy's Media path, the algorithm in its
  storage metadata, the engine's stored size as its [stored size](library.md#archive-inventory) and the
  signature of its stored bytes from the engine's hash of them, beside its content signature; a copy
  stored as is has none of them, and a tar member keeps its own frame checksums and trailer instead. The LTFS final Index attaches extents to that storage metadata and keeps
  the algorithm. A compressed Disc copy carries no marker, because ISO 9660 has no extended
  attributes, so the Library's algorithm, stored size and stored signature are what know it; the stored
  bytes the burn writes are the staged file's, whose signature the engine hashed as it wrote them.
- [`InspectCopy`](../../internal/media/compressed_copy.go) decides whether a file found without
  Library records is a compressed copy, from its managed signature entry alone and whatever its name: the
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
  through the transfer engine's source decoder of that algorithm, with the plaintext size the Library
  records, or that the inventory reports for a file without records. Hashes and sizes describe the
  plaintext, so a Media Scan compares the plaintext SHA-256. The engine requires the decoded bytes to equal that
  size, and a copy that cannot be decoded, including one whose plaintext size differs, is the
  file's own read failure, never an I/O error; a Restore records it as a failed read of that copy and marks the copy unreadable
  ([Restore outcomes](restore.md#restore-outcomes)), as it does a tar member whose frames cannot be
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
the destination. It uses one worker per GOMAXPROCS unless configured, so at most workers + 3 chunks of one
frame size and their frames are buffered: (workers + 3) × 2 × the frame size. This memory is beside the
[buffer memory](#buffers), and Raw frames need none of it. The settings state this and set no limit beyond
the field ranges. A write's workers bound the whole write, not each file: the
files written at once share them, each compressed copy getting max(1, workers / files at once)
workers. A Volume on concurrent random-access Media writes up to eight files at once, so its
compression buffers at most 8 × (max(1, workers / 8) + 3) chunks and their frames, with 16 MiB frames about 1 GiB with
up to fifteen workers and 256 MiB more for each further eight, and runs at most max(workers, 8)
compressing goroutines. LTFS and a sequential Volume write one file at a time with all the workers,
and a tar write runs one stream for its Tape file, whether its Compression is on or off. Ordered marks report the destination byte count once every earlier
frame is written. A destination write failure is sticky: nothing more is written and later marks are
not reported. Aborting stops the writer without writing pending frames. The writer signals when it
calls no further mark, after a failure, Abort or Close; a mark not called by then is never called.
The most bytes plaintext written from a frame boundary can occupy counts every block stored as is
plus each frame's largest header, its block headers and its checksums.

Readers walk each compressed frame by its block headers (for LZ4 the frame descriptor, block size words,
block checksums, end mark and content checksum) and never read beyond the frame end, so they report each
frame's physical offset and length and its algorithm whether or not they decode it. Decoding verifies
the content checksum, the LZ4 header and any block checksums, that the output equals the declared
content size and, in a Raw frame, that every header is the one its size asks for, and rejects a Zstandard frame whose window exceeds 128 MiB. The reader decodes only the
frames the writer produces: a data frame that declares no content size, or more than 128 MiB, is
corrupt at its header, so frames from other tools with those properties are not read; the public
`zstd` and `lz4` tools remain the recovery route for the writer's streams. A source ending inside a frame is truncation, reported
separately from corruption because a Tape file cut at early warning ends that way; a clean end falls only between frames. An unknown magic
number, a reserved header bit or block type, an unknown LZ4 version, an LZ4 dictionary ID, a block above
the frame's maximum (128 KiB for Zstandard, the declared maximum for LZ4), a size or checksum mismatch
and a decoding failure are corruption. A source read failure is
returned as that error, neither corruption nor truncation, so the caller can classify a medium error.
Copies already written may have other frames, which read as well: Raw content in single-segment frames, also
without a checksum, whose bytes then stay unverified, and LZ4 blocks with checksums of their own.
