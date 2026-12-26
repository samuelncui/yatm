# Tape Formats

What the media layer decides for a Tape: the choice between the LTFS and `tar_pax_v1` profiles, the LTFS Backend with its Index, reads and capacity, the sequential tar format with its framed container, locators, writes, capacity admission, reads and inventory, and the place of encryption in a Backend's sequence. [Tape](tape.md) owns the device layer under it, [Media I/O](media-io.md) the Backend and Session contract every kind shares, and [read planning](read-planning.md) the read order.

## Tape Profile

The immutable Tape profile selects LTFS or `tar_pax_v1`; LTFS has one format, so a Tape migrated from v0.1.x is appended to like any LTFS Tape. FORMAT takes the concrete format and tar record
policy its submitter chose, copied from the selected device's saved settings by default ([Device settings](settings.md#device-settings) own the built-in values);
APPEND and reads use the stored profile. LTFS needs the partitions of LTO-5 or later: an LTFS FORMAT on a drive whose reported supported
densities are all [formats](tape.md#lto-formats) with a single partition is refused under the attempt lease,
from a passive report taken before any script or motion. Unknown densities, including unavailable
raw access, leave LTFS allowed. The loaded cartridge's generation is not checked. [Device settings](settings.md#device-settings) own the sizes a tar record can have. Native record and transport limits remain mandatory: an incompatible choice fails preparation rather than silently changing the mode or size.
APPEND and reads retain the recorded policy. Tar options cannot be supplied to LTFS, and conflicting
APPEND options fail before access. Tar data is written with [drive compression off](tape.md#drive-compression), which is neither an option nor a profile fact.

## LTFS

### Backend

The [LTFS Backend](../../internal/media/ltfs_backend.go) holds the drive, decides FORMAT or APPEND eligibility from the record of the barcode, checks the density of a FORMAT before the identification script, and its Sessions use that identification and the [leased Tape drive](../../internal/device/tape.go), which runs the Encrypt, format, mount and unmount scripts, and compose configuring encryption, formatting when requested, mounting LTFS, and unmounting/finalizing. FORMAT accepts a successful probe reporting an empty cartridge memory barcode and uses the explicit user-supplied six-character barcode; the format script passes that identity to `mkltfs` to write it during initialization. A non-empty device barcode must match the requested identity, and probe failures stop the Session before encryption or formatting. An empty barcode does not establish that the cartridge contains no data: FORMAT remains an explicit destructive operation. Archive admission rejects a FORMAT barcode already in the Library while holding the drive; explicit metadata deletion is required before creating a new Media identity.

LTFS APPEND and Restore require a non-empty valid device barcode before encryption or mounting; APPEND also requires an exact match with the requested identity. Device inspection may use its documented read-only manual identity fallback when automatic MAM lookup is unavailable, but that fallback does not authorize a write or Restore. APPEND requires compatible `ltfs_v1`, preserves Media ID/key/Positions, and writes each file at its target path, numbered by the naming function when the Tape already holds the name. A Media Scan of an LTFS Tape without a record runs the encryption adapter with the key the user gave, or with an empty key file when none was given, as for a Media without a saved key.

### Index and Unmount

The final captured LTFS Index is the physical fact source. [LTFS processing](../../internal/media) retains backend extents in the typed storage-metadata envelope and stores opaque binary order from partition/block/offset. A Position without extents, such as a migrated one, keeps path order; one with them has validated LTFS order/extents. LTFS has one format and every LTFS Tape supports append, so no second version field exists.

After physical Finalize, Archive matches staged files against the returned Index by actual Media path,
the bytes the file occupies (a compressed copy's stored size, otherwise its size) and valid extents. On normal completion every staged result must match. On target-full it submits
each file the Index confirms, whatever its position, and resets every other staged file to PENDING. A successful normal unmount
includes waiting up to ten minutes for the LTFS process to release the SG device and for `mt status` to
report `DR_OPEN`; the Job attempt, device lease and Job bundle remain owned throughout this wait. An
unmount timeout or invalid/missing final Index publishes no unverified result. An uncertain device
remains unavailable for that Executor lifetime. Force and lazy unmount are manual stopped-service
recovery tools whose write result must be discarded. Ordinary LTFS files stay readable without a
YATM-specific segmented format.

LTFS Read Sessions validate the expected Tape before mounting and keep the attempt's device lease
through normal unmount. Finalize does not run `scripts.tape.info` again: that script loads the cartridge,
which must not occur while LTFS owns it. Successful reads become publishable only after normal
unmount succeeds; a failed unmount still withholds publication and keeps the device unavailable.

An LTFS read or write Session that fails or is cancelled after its identity check but before its
mount script runs (Media and key preparation, the Encrypt script, the pre-mount geometry observation
or the format script) ends like failed tar work: the cartridge is unloaded. Every script has exited
by then, because the Executor waits for all holders of a script's output. The Executor then opens a
raw descriptor under the attempt lease, which requires a clean holder check, and issues the same
[synchronous UNLOAD](tape.md#load-unload-and-mode-controls) tar uses; no Tape script changes. A mount script failure instead runs the unmount
adapter, because the script may have mounted LTFS, and later failures release through it as before.
A barcode that differs from or is missing for the requested identity leaves the cartridge loaded.
A preserved unknown native outcome issues no unload. When raw access is unavailable (for example no
SG mapping or permission, or a visible holder), the cartridge stays loaded and
the reason is logged. A failed unload is reported with the work's error and keeps the device
unavailable.

### LTFS Reads

An LTFS read lists and orders files through the mounted filesystem. Only Archive and a Tape Scan
read the Index LTFS captures, after unmount: LTFS 2.4.8.4 writes it only then, so a read never
waits for it. A copy whose record has extents is ordered and planned by them. One without, such as
a migrated v0.1.x copy, and every file a Scan lists, takes its start from the `ltfs.partition` and
`ltfs.startblock` attributes the mounted LTFS reports for it (`user.ltfs.*` on Linux); they are
read by name, since LTFS does not list them. The read orders such files by partition and start
block, as LTFS's own `ltfs_ordered_copy` does, in the same order key a recorded copy's first extent
gives. The copies of a [Media series member](media-series.md#reading-the-objects) lie in data objects, which are
the files of its Tape, and are ordered by object and offset without these attributes. LTFS reports neither attribute for an empty file or a directory. An empty file occupies no block:
a Scan and a Restore read it first, which moves no Tape, and its missing start never makes the read
unavailable. A Restore creates each output's directories without reading the Tape. [Read planning](read-planning.md#software-read-ordering)
owns how a Restore and a Scan use these keys.

A Tape Scan lists the mounted filesystem as a Volume Scan does instead of parsing an Index while
mounted, and recognizes a compressed copy by its managed signature entry. It completes only
after unmounting: it then loads the extents from the Index captured at unmount, with the loader
Archive uses to verify what it wrote, into the entries the read observed that Index lists, so the
copies the Scan creates or keeps carry them. A file the Index does not list, a file the read did
not observe, and every file when the mount script captured no Index, has none; applying such a
result keeps the extents an unchanged copy's record holds, and a moved copy takes none. The Scan
waits for no Index: one that is absent after unmount, or that cannot be read or parsed, leaves
the result without extents, with the reason in the Job log, and the Scan continues, also when its
read stopped early; the extents load in one transaction, so a failure midway leaves none.
A start that cannot be read is never replaced by path order. A Scan listing and a Restore treat it
alike: a file whose start fails with an I/O error, a missing or inaccessible file, or a path that is
no longer a regular file fails alone, as a failed read does (a Scan records its `MISSING` or
`UNREADABLE` finding and goes on listing, a Restore fails that copy), and an I/O error counts toward
the [read failure limit](jobs.md#read-failures) with the other file failures: a Scan counts its listing in
listing order, and a Restore counts its start lookups in manifest path order ahead of its reads,
a successful lookup resetting the run ([Restore](restore.md#restore-outcomes)). A nonempty file without the attributes, as on a mount that is not LTFS,
makes the read unavailable: a Scan applies what it listed as an incomplete result and then fails, as it does
for a device stop, and a Restore ends the attempt.

## Sequential tar Tape

The [tar Backend](../../internal/media/tar_backend.go) holds the drive, decides FORMAT or APPEND eligibility from the record of the barcode, identifies the cartridge (the attempt's [identification](jobs.md#media-admission) runs before any raw descriptor or Session exists, and the Session never reads the cartridge memory barcode, which only FORMAT writes when the identification reported none), and its Sessions use the same leased Tape drive for raw access (open, load, close, unload, with or without a descriptor) and its Encrypt script, and a known single data partition and fixed or
variable records; the [preparation helpers](../../internal/media/tar_prepare.go) (capacity, member seek,
first-record check, barcode assignment) are shared Media code, and the read parameters come from the
[Device settings](../../internal/settings/device_read_select.go). Physical Tape files number from 0 at BOT; nothing YATM-specific precedes the content. Each physical Tape file is an independent PAX archive for one Archive attempt.
The record policy and the key come from the Tape's Library record, or from the user for a Media Scan
of a Tape without one; the Tape itself carries neither.
Members use the frozen target path, numbered by the naming function when the Tape already holds the
name, so separate saved versions stay distinct during independent extraction and a member's Tape file
comes from its copy record, never from its name.

Every tar FORMAT, APPEND and read runs the configured encryption adapter; there is no plaintext tar
path. Writes turn drive compression off for the attempt.
Writes also require known rewritable, unprotected media and applicable buffering/EOD generation;
the baseline does not offer WORM writes.
Known-absent features need no unsupported control command. Reads require the record policy
without writable-media or compression prerequisites and leave compression controls untouched. New tar FORMAT generates a key and invokes the configured Encrypt script;
APPEND and reads restore the stored key, and a tar Media without one is refused before device access.
Software read ordering uses the qualified
[provider boundary](tape.md#device-observation-and-raw-transport) and otherwise retains logical order.
Optional cached capacity admission
does not replace EW/error handling; unknown capacity does not prevent writing. Record choices must fit observed block limits
and the selected transport allocation. Generic applicable SSC forms can establish eligibility without
an exact-model allowlist, but unknown required semantics or failed safety evidence refuses access.
Passive observations establish no physical validation.

FORMAT remains explicit and destructive and rejects a registered barcode. Its record profile and
key use the existing Media/Job publication path; failure does not create a separate recovery copy. As in LTFS, the
cartridge memory barcode is the Tape identity. FORMAT accepts an absent barcode, which does not imply a blank cartridge, and a
reported conflicting barcode fails. After initialization, FORMAT writes a barcode the identification reported absent as the
requested identity with WRITE ATTRIBUTE, as `mkltfs -s` does: attribute 0806h in ASCII format, a
32-byte value left-aligned and space-padded. It reads the attribute back and requires equality
before the Encrypt script; a present matching barcode is not rewritten. A write or
readback failure stops FORMAT before any data write, without retry or fallback. APPEND and reads
require a matching cartridge memory barcode. A Media Scan of a Tape without a record reads with the record policy and key the user gave, which the new record keeps; a policy the Tape was not written with fails when its records are read.
Actual partition-list evidence confirms committed layout; mode-page counts may remain unchanged until
FORMAT. A required transition from multipartition media or a nonzero active partition needs an
applicable supported form before mutation. Initialization establishes partition zero/BOT and a known single partition;
the first Tape file's synchronized terminating filemark establishes the fresh recorded boundary. This
replaces the recorded archive layout rather than claiming to erase every physical byte. A FORMAT
Session that admits no member writes nothing and registers no Media.

### Framed PAX tar

Each Tape file is one tar object: a PAX archive stored entirely in Zstandard or LZ4 frames, which the
[framed tar codec](../../internal/transfer/framedtar/framedtar.go) writes and reads in the
[frames](media-io.md#compressed-streams) of the compression codec. A complete Tape file is a valid
`tar.zst` or `tar.lz4`. One that was cut, at capacity for example, ends incomplete, and standard tools
report an error at its end.

- Each file is one member: its tar header, its content padded to whole 512-byte blocks and a following
  PAX global header, the `'g'` trailer. The trailer holds the signature record of the
  [transfer layer](media-io.md#transfer-layer) (SHA-256, size and nanosecond mtime, plus a void flag)
  in text form as one `comment` record, a standard key that tar reads without warnings. It takes two
  blocks.
- The write's Compression choice decides the frames. When it is on, a file its rule compresses is
  stored in compressed frames of the chosen algorithm and any other file in Raw frames of the same
  format. When it is off, every file is stored in Raw Zstandard frames. A file's header, content and
  trailer share its frames.
- A new frame starts at each file and after each [frame size](settings.md#compression-settings) of
  plaintext; no frame spans two files. Every frame decodes and checks on its own, and readers take each
  frame's declared length.
- A file whose original could not be read to its end, or grew while it was read, is voided: zeros stand for
  the missing content up to its declared size, and its trailer carries the void flag and no hash. The Raw
  frame that the failure met keeps the size it declared, so its rest is stored zeros, and the frames behind
  it are compressed (1 GiB of zeros takes about 117 KB with zstd and 4.2 MB with lz4). Standard tar extracts
  the file with its declared size.
- A complete Tape file ends with tar's two zero blocks in a frame of their own and a skippable frame
  that fills its last record in both record modes, running through one more full record when fewer
  than eight bytes remain. Locating a copy needs full records, and zeros there would break `zstd -d`.
- A copy's locator holds the actual Tape file ordinal (the first Tape file is 0) and the first byte of
  the member's first frame, counted on Tape from the beginning of partition zero, the earlier Tape
  files' bytes included. Its stored size runs from there to its last frame's end, tar header and
  trailer included. Neither needs any alignment. The logical object holding byte offset `o` of Tape
  file `n` is `n + o / record_bytes` (the filemarks and full records before it), and
  `o % record_bytes` is the byte's position inside that record. These are computed at use; no logical
  object or other block fact is stored. A copy in a [Media series member's](media-series.md#member-layout) data
  object on a Media with files has that object's path in its locator instead of a Tape file, and its byte
  counts from the object's first one.
- A copy names its [algorithm](library.md#archive-inventory) only when its frames took fewer bytes than
  the bytes of tar in them, so the writer and an inventory of the Tape agree. A file stored Raw names
  none, and neither does one that did not shrink.
- A healthy Tape reads without YATM: set the record size (`mt setblk 0` for variable records), space
  to the Tape file, then `dd bs=<record size> | zstd -dc | tar -xvf -`, or `lz4 -dc` for lz4. GNU tar 1.34,
  busybox tar 1.35 and bsdtar 3.6.2 list and extract such archives without warnings or extra files,
  and the zstd and lz4 versions that [test-decoders.sh](../../dev/test-decoders.sh) lists decode every
  frame and skip skippable ones.

### Tar Writes

The [write Session](../../internal/media/tar_write.go) packs files into one tar object and hands its
frames to an [object writer](../../internal/media/tar_object.go), which knows no member. A
[Media series member](media-series.md#writing-the-objects) takes several objects in one write, on Tape each as a
Tape file with its own filemark and position checks and all under one capacity allowance, and on Media
with files each as a [file](../../internal/media/file_object.go). On Tape the
object writer writes whole records, which members share without per-member device flush or sync, straight
from the [buffer](media-io.md#buffers) between them, which ends with a skippable frame that fills the last
record. It owns the capacity allowance, early warning, the position checks, the closing filemark and how
much the drive accepted.

A member's header uses standard Go PAX framing: regular files, permissions including special mode bits,
subsecond mtime and local `SCHILY.xattr` records with raw empty/binary values. The transfer engine excludes its managed
cache keys before supplying ordinary metadata; the codec owns PAX representation and encoded-header
limits. Metadata/header allocation is bounded; non-regular or oversized metadata, an unsupported
path or xattr name and a header chain beyond the encoded-header envelope are refused before member
emission. That refusal wraps the transfer engine's `ErrMemberSettled`: it fails only that member, and the engine keeps
admitting later ones. Reference construction may run ahead of writing; dynamic admission belongs to
the ordered target Open lane, without reading mutable writer state from the feeder. A prepared
warning can reject references immediately. Sparse extensions and links are unsupported.

Frames are encoded in parallel and written in order behind the lane. A member's Finish receives the
SHA-256 the engine computed, writes it in the trailer, queues the member's last frame and returns, so
small files encode in parallel; a failed record stops the Tape file and reaches the next member
operation or Finalize. The member's storage position and stored size, which Archive reads with its copy
result, are final once its last frame is written, and reading them waits for it. A member whose last
frame is never written reaches past every accepted record, so finalization excludes it.

The writer counts the bytes it writes from its Tape file's first byte, which FORMAT places at BOT (offset 0) and
APPEND derives from the proven EOD; it needs no drive-reported position. Member
extents are retained on existing target references and included in Archive's ordinary staged item
results; there is no second member inventory, whole-Tape record map or per-member position query.
With an eligible navigator, the writer also checks one fresh start position against its Tape file's
first object before content emission and, after its synchronized terminating filemark, the next
object and the file ordinal when the device reports them exactly. These checks record nothing. A
clean unsupported observation or a valid unknown address skips them, as does a completed object
beyond a 32-bit pair's range; contradictory or uncertain position evidence makes finalization
unusable. An observed early-warning position closes content admission under the same physical
completion rules.

Successful member Finish proves complete header, content and trailer, separately from physical record acceptance.
Archive's existing item results retain provisional positioning after the transfer and member framing succeed.
A staged member survives exactly when its start plus its stored size lies within the bytes the drive
accepted; an active unfinished member has no staged position. Finalize requires
synchronized count-one filemark completion, the completed
position check, verified cleanup and synchronous unload before its frozen validator admits staged
positions, whether the stream completed normally, stopped at capacity/EW, or was interrupted by
cancellation or an independent failure. Archive applies it in the existing path-update pass. Staged rows cannot authorize
restart publication; a new attempt resets them. The runner retains its original content/stop result.
Archive joins those path/size/storage facts with successful STAGED content results. Complete members
can survive source-open gaps and voided members; they need not form a continuous manifest prefix.
A FORMAT attempt that publishes no member registers no Media ([Archive](archive.md) states the rule for every kind):
the cartridge
keeps the cartridge memory barcode FORMAT wrote, its generated key is discarded with the
attempt, and a later FORMAT initializes it again.

A source failure after a member's header, meaning a Finish cause that wraps the engine's `ErrSourceRead`,
[voids](#framed-pax-tar) only that member while the session has not stopped, is usable and is not
cancelled. Finish returns the cause wrapped in `ErrMemberSettled` and records no storage, so the
member is never published and its
Archive item stays pending while later members continue; the attempt reports the file after
Finalize has ended the archive normally. If voiding fails, Finish stops the archive as below.

A capacity/EW stop, a cancellation, or an independent failure the drive did not cause (a source
failure that cannot void its member, a result-persistence failure or another error outside the drive)
closes admission and discards the frames not yet written and the unwritten final record, including
complete members still in them, without adding payload or end blocks. Its completed filemark, position
check and unload admit only fully accepted, complete members; the interrupted member is never
published. The Tape file then ends with the accepted bytes, possibly inside a frame, no
end-of-archive blocks and the proven filemark, which a later APPEND accepts as its tail.
Completed command observations remain diagnostic facts; they do not authorize publication. Unknown
or partial acceptance, WRITE and deferred/hardware errors, an unknown command outcome, contradictory
position evidence and failed filemark, position check, cleanup or unload withhold all publication;
no filemark is added after a device failure, and a new attempt never resumes the interrupted stream. Qualified non-immediate count-zero synchronization or
count-one filemark EW can establish completion from current NO SENSE/EOM command semantics;
absent sense information does not contradict that success, while a valid remainder must be zero.
Data WRITE acceptance still requires qualified valid transferred-unit evidence. Contradictory native
status/residuals or mixed errors remain failures. The runner retains the copy/stop cause independently
when physical finalization succeeds. An EW first reported by the completing filemark also reaches
the runner as the stop reason without discarding completed members.

The Job log records each tar Tape file completion with whether the end-of-archive blocks were
written (`end_of_archive`) and the closing filemark result; a stopped stream writes no end-of-archive
blocks, and readers end the archive at the filemark.
An EW first observed during the final buffered WRITE remains a no-space result. Unaccepted staged
members return to pending under that known stop; missing evidence on normal completion remains an error.
A no-space stop under this rule advances no content progress. Failed physical completion or cleanup publishes no usable result.

### Tar Capacity Admission

Admission uses a cached native-space allowance. Preparation observes the current partition's
recorded-EOD-to-EW estimate from page 0C parameters 4 and 5; head position, nominal capacity and
logical object counts cannot substitute. Without a usable value the sequential baseline applies.
A conflicting partition observation leaves capacity unknown.

Ordered target Open reserves, before the member's first byte, the most its frames can occupy for its
actual metadata, finished or voided at any point, and releases the unused part once the member's last
frame is written. A refusal while earlier members' last frames are still queued waits for them once and
checks again. Reference
creation performs no reservation or query. Reservations count native bytes, and failed members do not
reclaim Tape space. A separate reserve covers the end blocks' frame and a skippable frame of up to one
record and seven bytes; the filemark costs no bytes. A refusal admits no bytes of the next member and
ends the Tape file normally from that reserve. EW during WRITE overrides the budget and stops further writes.

The [capacity query worker](tape.md#capacity-query-worker) keeps the allowance current.

The provider supplies estimates with unknown error, buffer lag and physical overhead, so admission
cannot promise that a member fits. The [capacity study](../research/tape-capacity.md) explains the
measurement limits.

### Tar Reads and Inventory

[Reads](../../internal/media/tar_read.go) start at Tape file 0 and track their
position by counting the records and filemarks they read or space over; they never query it, and
no read needs a drive-reported position. A selected member needs no motion when its first byte lies
in the retained record or the next unread one. Otherwise the reader positions to the record holding
that byte: LOCATE(16) with a long pair, else LOCATE(10) with a short pair when the object fits its
32-bit range, else SPACE over records. SPACE starts from the tracked position, or from BOT after
REWIND when the cursor is untrusted or the member lies in an earlier Tape file. Inside one Tape file
it spaces forward or backward over records alone. Toward a later Tape file it asks for one record
more than the offsets put between, so the drive must stop after each filemark before the member's
Tape file and report the records it did not space over; the records left are then spaced over. A
completion where a filemark is due, a filemark beyond those, end of data or a residual outside the
count disagrees with the locator and stops the lane. SPACE reads no record of another Tape file. A
continued read the [read planner](read-planning.md#tar-planning) chose, which crosses a filemark
only when a LOCATE quote exists, instead reads the records and filemarks before the member's first
byte and discards them unparsed.
Reads decode the member's frames one by one from its first byte, compare its header's path with the
record and deliver its content. A member counts as read only once its padding, its trailer and its last
frame's checksums verify and its frames end exactly at its stored size, at the latest at Close; a
voided member never counts as one. Every record must be a full
record of the recorded record bytes; a shorter one stops the source lane.

A current MEDIUM ERROR with a known outcome while reading a member, whether for its header, content or
trailer, is that member's own failure: Read, Close or Open returns it wrapped in
the engine's `ErrMemberSettled`, so the engine fails only that item and keeps admitting later members, and the
session no longer trusts its physical
cursor and withdraws later read-order estimates. The next
selected member is then reached only from a known position: LOCATE to the object holding its first
byte or, without one, REWIND and SPACE from BOT as above, never through the retained record or the
untrusted cursor; loading that record restores a trusted cursor. A medium error in a record before the
one that holds the selected member's first byte, during a continued read, makes
Open position at it once that way. Every other failure stops the source lane without that marker, so
the transfer engine stops the stream, and later unstarted reads issue no retry or fallback commands: failed motion,
a SPACE that disagrees with the locator, any other device error or unknown outcome, framing, path or
locator mismatches, short records, frames that end before the stored size, and a failed LOCATE, which
never falls back to SPACE. Session-wide unavailability does not create per-file corruption findings; it does not
by itself imply an uncertain hardware outcome.
A frame that fails to decode or verify, or that is cut short, by the stored size included, is damage to
that member, not a medium error. Open, Read or Close
returns it wrapped in the engine's `ErrMemberSettled`, naming the damaged frame and the part of the
content in it, so it ends only that member and is no I/O failure. A device failure met while passing
over the rest of the damaged frame keeps its own consequence.
The record cursor stays trusted, but the next member is reached by its own locator through the
positioning ladder, never by walking on from the damaged frame. A Restore records the member as a failed read and marks its copy unreadable
([Restore outcomes](restore.md#restore-outcomes)), and no stored bytes are saved. Read cleanup remains a separate publication gate for
previously successful reads.
The records of a Tape file can also be read as they are, from any byte up to its filemark, which is how
the [objects of a Media series member](media-series.md#reading-the-objects) are read. Such a read takes the lane
like a member and positions and fails like one, but a Tape file that ends before the byte is a missing
object and leaves the lane usable.

Fresh inventory rewinds and walks every Tape file from BOT, counting
bytes from BOT to record the same locators, stored sizes and algorithms as the writer. Where the Scan
reads content, it decodes every frame and hashes each member's content ([Scan](scan.md#one-read-of-packed-media));
otherwise it decodes the frames that hold each member's header and trailer and passes over the content
frames between undecoded, which in a data object on a mounted filesystem it does by seeking.
It omits every voided member and a readable incomplete tail at a clean
filemark; this is not an interrupted-write recovery workflow. After the end blocks only skippable
frames may follow. A member with a damaged frame among those that hold its header or trailer is listed
with that failure, so only its copy is unreadable, as long as its header still parses and its end is
found; damage that hides either fails enumeration, as actual I/O faults or an unterminated recorded
tail do. A read of one recorded copy starts at its own locator and does not depend on the members
before it. The inventory of a recorded Media series member walks only its recorded
data Tape files. On a Tape whose record has no series facts, a Tape file 0 that holds nothing but this
Tape's own Media header makes it a member: the inventory passes over that Tape file and spaces over the
parity shards behind it, counting their records from the SPACE residuals, instead of reading them. Complete inventory and successful read Finalize are both required
before replacement publication. Reads emit no filemark.

Synthetic record/SG tests and GNU tar disk interoperability establish software behavior. Physical
acceptance separately covers initialization, EW/count/completion, reload-stable seek, cleanup and
Linux public-reader recovery for each tested record policy and device path. Discovery, a local
commit or disk extraction does not establish those gates.

## Backend Sequencing

A Backend opens a write in the order [Media I/O](media-io.md#session-boundary) tabulates; these are its Tape-specific steps.

Every tar Archive, Restore, Scan and Calibration Media step first issues one [LOAD](tape.md#load-unload-and-mode-controls) on its first descriptor under the attempt lease, before passive inspection; the identity check precedes it, on the attempt's identification. The step then issues one synchronous UNLOAD whether it succeeded, failed or was canceled, as the LTFS unmount adapter does. A cartridge that fails the identity check (a different or missing cartridge memory barcode, or a registered barcode for Calibration test data) stays loaded, as it does for LTFS. A failure while the Encrypt script holds the drive, with no descriptor open, unloads through a new raw descriptor under the attempt lease once the script has exited, as an LTFS failure before mounting does; when raw access is unavailable the cartridge stays loaded and the reason is logged. Passive inspection, the LTFS FORMAT density check, the pre-mount LTFS geometry observation, each handoff to the Encrypt script and transport Close never load or unload.

A tar write uses the encryption adapter without the LTFS format and mount workflow. The adapter runs under the attempt lease with raw descriptors closed. FORMAT first finishes
its partition initialization and barcode assignment on the raw descriptor, closes it, invokes Encrypt,
then opens a fresh descriptor and reapplies record controls before
writing content. APPEND/read check the attempt's identification before opening the raw device,
close the raw descriptor, run Encrypt with the saved key, then
reopen a fresh raw session. Script failure stops preparation
and [unloads the cartridge](tape.md#load-unload-and-mode-controls).

APPEND takes the record policy from the registered profile. After the encryption adapter hands the
device back it rewinds and reads the first data record of Tape file 0 with the saved key and record
policy, and refuses before any write when that record cannot be read, is not a
full record of the saved size or starts no tar member; it reads on only for the rest of the block that
holds the member's header. A filemark or recorded EOD at the beginning of tape holds no data to
prove. The [tail proof](tape.md#append-tail-proof) follows.

## Tape Capacity

Capacity management must preserve continuous data supply during normal Archive. It must not
introduce recurring pause/drain/synchronize/resume cycles per file or batch; normal finalization
when ending use of the current Tape remains necessary. The
[capacity study](../research/tape-capacity.md#streaming-and-mechanical-wear) explains the mechanical
wear concern and the limits of the available evidence.

For LTFS, the transfer engine checks a cached available-space estimate immediately before starting each positive-size
linear target, debiting that target's logical size. One independent worker per filesystem starts
an observation immediately and refreshes every five seconds, with at most one query in flight.
Copying does not wait for a query: unknown initial capacity permits a file, while a completed
query error is returned to subsequent targets until a successful refresh. A refresh deducts
admissions that overlapped its query; it does not reserve the outstanding bytes of files already
in progress. Tape target-path resolution can run ahead of copying and does not perform a second
capacity decision. The estimate can refuse a file before output creation, but cannot guarantee
that an admitted file will finish or interrupt it when a later observation falls. The engine does not
credit failed-output cleanup as reclaimed Tape space. Stream shutdown joins outstanding queries.

Capacity observations have three distinct boundaries: bytes accepted by LTFS, bytes accepted by
the drive, and bytes physically written. A successful file Close does not establish that the
drive's remaining-capacity counter includes every accepted byte. Reading `statfs` does not itself
flush either buffer. LTFS can also adjust the reported capacity for its Index and warning state;
raw drive capacity is not interchangeable with filesystem available space.

Actual write, Close and finalization errors remain authoritative. On exhaustion, retain the
complete error chain and publish only the files the final Index confirms, as [Index and Unmount](#index-and-unmount) describes. Removing an LTFS
temporary file is a namespace cleanup, not proof that its written Tape capacity was reclaimed.
YATM does not automatically roll back LTFS history, shorten cartridges, configure hardware early
warning thresholds, or force recurring Index synchronization for capacity management. The public
[Tape capacity study](../research/tape-capacity.md) owns the supporting hardware/source evidence,
community reports and unresolved prevention/recovery questions. Authorized experiments follow the
[physical acceptance procedure](../release/physical-measurements.md#capacity-measurement).
