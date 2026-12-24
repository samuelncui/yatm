# Tape Formats

What the media layer decides for a Tape: the choice between the LTFS and `tar_pax_v1` profiles, the LTFS Backend with its Index, reads and capacity, the sequential tar format with its locators, reads, inventory, compressed Tape files and capacity admission, and the place of encryption in a Backend's sequence. [Tape](tape.md) owns the device layer under it, [Media I/O](media-io.md) the Backend and Session contract every kind shares, and [read planning](read-planning.md) the read order.

## Tape Profile

The immutable Tape profile selects LTFS or `tar_pax_v1`; LTFS has one format, so a Tape migrated from v0.1.x is appended to like any LTFS Tape. FORMAT takes the concrete format and tar record
policy its submitter chose, copied from the selected device's saved settings by default ([Device settings](settings.md#device-settings) own the built-in values);
APPEND and reads use the stored profile. LTFS needs the partitions of LTO-5 or later: an LTFS FORMAT on a drive whose reported supported
densities are known and contain no LTO-5 (0x58) or later code is refused under the attempt lease,
from a passive report taken before any script or motion. Unknown densities, including unavailable
raw access, leave LTFS allowed. The loaded cartridge's generation is not checked. Native record and transport limits remain mandatory: an incompatible choice fails preparation rather than silently changing the mode or size.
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
gives. LTFS reports neither attribute for an empty file or a directory. An empty file occupies no block:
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

The [codec](../../internal/media/tar_write.go) packs members across records without per-member device
flush/sync. It uses standard Go PAX framing, regular files, permissions including special mode bits,
subsecond mtime and local `SCHILY.xattr` records with raw empty/binary values. The transfer engine excludes its managed
cache keys before supplying ordinary metadata; the codec owns PAX representation and encoded-header
limits. Metadata/header allocation is bounded; non-regular or oversized metadata, an unsupported
path or xattr name and a header chain beyond the encoded-header envelope are refused before member
emission. That refusal wraps the transfer engine's `ErrMemberSettled`: it fails only that member, and the engine keeps
admitting later ones. Reference construction may run ahead of writing; dynamic admission belongs to
the ordered target Open lane, without reading mutable writer state from the feeder. A prepared
warning can reject references immediately. Global PAX state, sparse extensions and links are unsupported.

Every Tape file ends with a full record in both record modes: the final record
is padded to the profile's record bytes, with zeros in plain tar. A locator contains the actual Tape file ordinal
(the first Tape file is 0) and the member's first byte and exclusive end, both counted on Tape from the beginning of partition
zero, the earlier Tape files' bytes included. The logical object holding byte offset `o` of Tape file `n` is
therefore `n + o / record_bytes` (the filemarks and full records before it), and `o % record_bytes`
is the byte's position inside that record. These are computed at use; no logical object or other
block fact is stored.

The writer counts the bytes it writes from its Tape file's first byte, which FORMAT places at BOT (offset 0) and
APPEND derives from the proven EOD; it needs no drive-reported position. Member
boundaries are retained on existing target references and included in Archive's ordinary staged item
results; there is no second member inventory, whole-Tape record map or per-member position query.
With an eligible navigator, the writer also checks one fresh start position against its Tape file's
first object before content emission and, after its synchronized terminating filemark, the next
object and the file ordinal when the device reports them exactly. These checks record nothing. A
clean unsupported observation or a valid unknown address skips them, as does a completed object
beyond a 32-bit pair's range; contradictory or uncertain position evidence makes finalization
unusable. An observed early-warning position closes content admission under the same physical
completion rules.

Successful member Finish proves complete header/payload/zero padding, separately from physical record acceptance.
Archive's existing item results retain provisional positioning after the transfer and member framing succeed.
A staged member survives exactly when the drive accepted the record holding its last byte,
`end_offset_bytes - 1`; an active unfinished member has no staged position. Finalize requires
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
ends only that member while the session has not stopped, is usable and is not cancelled. As GNU tar does for a file that shrank,
Finish writes zeros up to the declared size and the normal padding, then a void marker: a zero-size
regular PAX member with the same name, mode and mtime carrying the record `YATM.void=1`, whose
encoded header chain capacity admission reserves before it is written. Finish returns the cause
wrapped in `ErrMemberSettled` and records no storage, so the member is never published and its
Archive item stays pending while later members continue; the attempt reports the file after
Finalize has ended the archive normally. If padding, the marker's reservation or its
write fails, Finish stops the archive as below without the marker. Accepted records may then already
hold the complete padded member, which inventory reports like any other member; this edge is
accepted.

A capacity/EW stop, a cancellation, or an independent failure the drive did not cause (a source
failure that cannot void its member, a result-persistence failure or another error outside the drive)
closes admission and discards the unsubmitted suffix, including complete members still in the
unwritten final record, without adding payload or a tar trailer. Its completed filemark, position
check and unload admit only fully accepted, complete members; the interrupted member is never
published. The Tape file then ends with the accepted bytes, possibly a truncated member, no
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
the runner as the stop reason without discarding completed members. Normal completion writes two
zero tar blocks and pads the final record in both record modes.

The Job log records each tar Tape file completion with whether the end-of-archive blocks were
written (`end_of_archive`) and the closing filemark result; a stopped stream writes no end-of-archive
blocks, and readers end the archive at the filemark.
An EW first observed during the final buffered WRITE remains a no-space result. Unaccepted staged
members return to pending under that known stop; missing evidence on normal completion remains an error.
A no-space stop under this rule advances no content progress. Failed physical completion or cleanup publishes no usable result.

### Compressed Tape Files

A tar write Session writes its Tape file compressed when the write's Compression choice is on, and a Tape file is plain or compressed throughout. A compressed Tape file is the tar
stream inside a Zstandard or LZ4 stream of independent frames written by the
[codec](media-io.md#compressed-streams) with the Session's frozen algorithm, level, worker count and
file rule. Every member starts a new frame. Its header chain is always in a compressed frame; its
content follows in the same compressed frames when the rule compresses it (at least 4 KiB and an
extension the excluded and only-compress lists allow), otherwise in Raw frames. Content beyond
16 MiB continues in further frames, compressed in parallel. A member's locator holds the on-Tape
offsets of its first frame's first byte and its last frame's end, and its stored size is their
difference; neither offset need be 512-byte aligned. The end-of-archive blocks form a final
compressed frame, and one padding frame fills the final record, running through one more full
record when fewer than eight bytes remain in it.

Member Finish queues the end of the member's last frame and returns, so small files compress in
parallel. The member's storage position and stored size, which Archive reads with its copy result,
are final once the codec has written that frame, and reading them waits for it. A member whose last
frame is never written because the stream stopped first ends past every accepted record, so
finalization excludes it under the same cutoff rule. The codec's output packs frames into records
like the plain writer; a record failure it meets stops the Tape file in the same way, and the next
member operation reports it. Finalize stops the codec before any filemark: a normal end writes every
queued frame first, and an interrupted one drops the frames not yet written. A source failure in a
compressed member pads it with zeros through the codec, then writes the void marker as a member
with frames of its own.

### Tar Capacity Admission

Admission uses a cached native-space allowance. Preparation observes the current partition's
recorded-EOD-to-EW estimate from page 0C parameters 4 and 5; head position, nominal capacity and
logical object counts cannot substitute. Without a usable value the sequential baseline applies.
A conflicting partition observation leaves capacity unknown.

Ordered target Open reserves the member's actual metadata size, encoded PAX/header chain and 512-byte
payload padding before the first header. In a compressed Tape file it reserves the most those bytes
can occupy as frames and releases the unused part once the member's last frame is written; a refusal
while earlier members' last frames are still queued waits for them once and checks again. Reference
creation performs no reservation or query. Reservations count native bytes, and failed members do not
reclaim Tape space. A separate reserve covers the tar end blocks and the final record's padding, and
in a compressed Tape file the end blocks' frame and a padding frame of up to one record and seven
bytes; the filemark costs no bytes. A refusal admits no bytes of the next member and closes a normal
tar from that reserve. EW during WRITE overrides the budget and stops further data and trailer writes.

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
only when a LOCATE quote exists, instead reads the records and filemarks before the member's Tape
file and discards them unparsed.
Reads parse the PAX/header chain at the stored first byte, compare its path and exclusive end with
the locator, stream actual payload and require observed legal padding at Close. A member whose first
bytes are a Zstandard or LZ4 frame magic rather than a tar header is compressed: the reader decodes
its frames one by one from there, compares the header path, delivers the plaintext content, checks
its padding at Close and requires the frames to end exactly at the locator's end; earlier members of
a compressed Tape file are passed over frame by frame without decoding. Every record must be a full
record of the recorded record bytes; a shorter one stops the source lane.

A current MEDIUM ERROR with a known outcome while reading a member, including its header record or
the padding Close reads, is that member's own failure: Read, Close or Open returns it wrapped in
the engine's `ErrMemberSettled`, so the engine fails only that item and keeps admitting later members, and the
session no longer trusts its physical
cursor and withdraws later read-order estimates. The next
selected member is then reached only from a known position: LOCATE to the object holding its first
byte or, without one, REWIND and SPACE from BOT as above, never through the retained record or the
untrusted cursor; loading that record restores a trusted cursor. A medium error in an earlier member,
or in an earlier Tape file during a continued read, before Open reaches the selected member makes
Open position at it once that way. Every other failure stops the source lane without that marker, so
the transfer engine stops the stream, and later unstarted reads issue no retry or fallback commands: failed motion,
a SPACE that disagrees with the locator, any other device error or unknown outcome, framing, path or
locator mismatches, short members or records, a different member end, and a failed LOCATE, which
never falls back to SPACE. Session-wide unavailability does not create per-file corruption findings; it does not
by itself imply an uncertain hardware outcome.
A compressed member's decode failure (a corrupt frame, or a truncated one, as a frame crossing the
locator's end is) is damage to that member's content, not a medium error. Open, Read or Close
returns it wrapped in the engine's `ErrMemberSettled`, so it ends only that member and is no I/O failure.
The record cursor stays trusted, but the next member is reached by its own locator through the
positioning ladder, never by walking on from the damaged frame. A Restore records the member as a failed read and marks its copy unreadable
([Restore outcomes](restore.md#restore-outcomes)), and no stored bytes are saved. Frames continuing past the locator's
end disagree with it and stop the source lane, as a different plain member end does. Read cleanup remains a separate publication gate for
previously successful reads.
Fresh inventory rewinds and traverses every Tape file from BOT, counting
bytes from BOT to record the same locators as the writer; it excludes a readable incomplete tail at a clean
filemark and every member immediately followed by its void marker, together with that marker; a
marker without that member is a framing error that fails enumeration. This framing support is not an interrupted-write recovery workflow. A Tape file whose first member
is compressed is walked frame by frame: the frames holding header chains are decoded, content
frames are passed over undecoded, each member must end at a frame boundary, and each member's
extent and stored size are recorded. After its end blocks only padding frames may follow. No locator addresses a marker,
and a read that passes over earlier members of a Tape file skips one as an ordinary zero-size member. Actual I/O faults or an unterminated
recorded tail fail enumeration; complete inventory and successful read Finalize are both required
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
policy, and refuses before any write when that record cannot be read or, in variable mode, is not a
full record of the saved size; a filemark or recorded EOD at the beginning of tape holds no data to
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
