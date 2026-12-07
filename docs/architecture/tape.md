# Tape

Tape device observation, the configured script contract, cartridge lifecycle, the sequential tar
format and capacity admission. [Media backends](media-io.md) own the shared Session, Volume and
integrity boundaries; [read planning](read-planning.md) owns read order.

## Device Observation and Raw Transport

[Device discovery](../../internal/device/tapes.go), owned by the device layer's Tape drives (the Executor only attaches the last prepared read to a report), accepts only configured Tape entries.
The configured spelling remains the request and script input; passive Linux sysfs resolution unifies
st, nst, SG and configured symlink aliases under one device resource, which a name without a resolved
identity replaces with its own spelling. An attempt resolves each configured name once, when it first
leases it, and keeps that lease key and identity for its raw access and for retaining the drive after
an uncertain cleanup. Failure to resolve raw access
does not prevent the existing LTFS adapters from using their configured entry.

ListDevices reports every configured entry with its busy status and reason, using configuration,
sysfs and Executor lease state without SCSI commands. InspectDevice takes a non-waiting lease and
checks ownership before opening raw access. A busy device returns that reason without probing it.
Raw access requires a clean negative holder check. This observation
uses the supported same-host namespace and does not coordinate another operator's device access.
Inspection reports identity, readiness, block limits, current mode facts, non-secret encryption state
and available READ POSITION/LOCATE form observations. REPORT DENSITY SUPPORT with MEDIA clear
reports the primary density codes the drive supports, independent of the loaded cartridge; an
unsupported or malformed reply leaves them unknown without failing inspection. It sends no positioning, write, mode-setting, key-loading
or measurement command.
Cartridge Inspect remains the distinct LTFS adapter action and can load the cartridge.

Feature reports separate support and current availability, with typed reasons, limits
and evidence. Missing or unreadable facts remain absent or explicitly unknown. A clean unsupported
optional query does not invalidate other observations. Passive queries do not qualify write, seek,
recovery or cleanup behavior, and carry no physical validation claim. Reports are transient observations, not Library facts or saved configuration.
Archive displays optional-query diagnostics without treating unsupported, malformed or unimplemented
optional observations as a blanket write veto. Known busy, missing-medium, write-protection and
readiness/ownership failures still block its form; leased Executor preparation owns final admission.
The Tape transport owns command status, sense and residual classification, including clean optional
rejection and qualified WRITE warnings. Format backends consume that evidence and retain their
own stop, framing and publication decisions; an incompatible joined error cannot become a safe warning.

A zero reported maximum block length leaves the maximum absent; it is not a zero-byte limit.
The SG descriptor's reserved buffer grows for a selected record, so no transport maximum is
reported. Preparation requests the selected size and checks the actual readback; an insufficient
allocation fails before record I/O.
Position overflow/unknown flags prevent treating a returned object address as exact. Navigation
selects a reported READ POSITION/LOCATE pair before motion, checks its address width and partition,
and never retries another LOCATE form after a real command failure. These follow
the [SSC-3 Revision 01c](https://www.13thmonkey.org/documentation/SCSI/ssc3r01c.pdf) block-limit contract
and the applicable [IBM 2026 reference](https://www.ibm.com/support/pages/system/files/inline-files/LTO%20SCSI%20Reference%20GA32-0928-08%20%28EXTERNAL%29.pdf)
position forms. Holders are observed with
[psmisc 23.7 fuser](https://gitlab.com/psmisc/psmisc/-/blob/v23.7/doc/fuser.1).

The [raw Tape provider](../../internal/device/tape) uses Linux SG v3 and a serialized data/control lane.
Recurring capacity observations alone use a private descriptor under the same attempt lease;
ordinary passive inspection remains separate.
Read/write access submits each command header once and receives its matching response separately;
restarting an interrupted receive cannot submit the CDB again. Submission errors and short headers
are never retried. Passive inspection retains read-only SG_IO access and its idempotent query
allowlist. It does not require write permission. The split exchange avoids SG_IO's post-submission
`ERESTARTSYS` behavior under signal handlers with `SA_RESTART`.

Cancellation before admission issues no command. Once issued, the owner retains the lane and waits
for the native response and any failure settlement before returning or closing its descriptor.
The header timeout remains the kernel request timeout, including its error handling; it is not an
independent wall-clock cancellation deadline. Read/write transports own reusable anonymous memory
for command, sense and record bytes. The kernel retains those stable addresses instead of caller
Go buffers; only a correlated response with valid counts copies returned bytes to the caller.
Normal close clears and releases the allocation. Unknown settlement retains both it and the fd.
These private CLOEXEC descriptors are never forwarded or used across credential changes.
Host/driver failures, invalid accepted-count evidence and unknown completion prevent later command
grants. On a read/write descriptor, which every Job lease opens (passive inspection opens read-only), a settled NO MEDIUM or NOT READY response also fails its command, unless
a control flow that expects it validates it. With concurrent capacity observation, the sole WRITE granted before a fatal query result
may still reach native submission afterward. It must settle, and the attempt publishes nothing.
The Executor retains the affected resource as unavailable until it stops; these failures do not
create Position health findings. Closing a raw transport sends no unload, reset or filemark.

Record commands distinguish fixed-record counts from variable-record byte counts. Current/deferred
sense, residuals and warning scope govern acceptance; an unexplained residual cannot prove a complete
write. A current MEDIUM ERROR on READ without filemark, EOM or ILI flags is a known failure that
leaves the lane open: READ transfers nothing to the medium, and its reader re-establishes position
from a known one, by LOCATE or by REWIND and SPACE, instead of trusting the cursor. Deferred sense and every other unexplained READ
completion remain unknown outcomes. A SPACE that stops at a filemark while spacing over records, or
at end of data while moving forward, reports that boundary with its valid residual, the requested
count minus the objects spaced over, which must lie between one and the count (SSC-3 §6.6); the
position is then known. Every other SPACE stop, including early warning, either end of the
partition and a MEDIUM ERROR, is an unknown outcome. EW handling uses an applicable provider contract, not an LTO-generation assumption. Filemark
completion uses non-immediate commands: count one synchronizes prior data and records the terminating
mark; count zero synchronizes without adding a mark. A qualified current completion warning must prove
the entire requested count completed and remains observable as EW. Other completion errors withhold
publication. These primitives and their synthetic tests do not establish physical qualification.
LTFS and Volume retain their native I/O paths; tar uses the raw provider under the same attempt lease.

## Tape Script Compatibility

Configured scripts are a long-lived user interface. Preserve previously supported adapters wherever
possible, including their helpers, input variables, output format, working directory and exit-status
meaning. LTFS distribution and hardware differences remain inside those adapters. A necessary
incompatible change requires explicit developer approval, an actionable installer notice before
upgrade and regression checks of the changed boundary. Installation preserves customized adapters
and their execution context instead of replacing them automatically. This contract applies
independently of the pre-stable API/data policy and preserves the [Tape lifecycle](#tape-lifecycle).

Tape scripts read the input names every Media kind shares ([Media I/O](media-io.md#session-boundary)):
`MEDIA_IDENTITY` (the barcode), `MEDIA_NAME` and `WORK_DIR` (the Tape artifact directory), beside
`DEVICE`, `OUT`, `MOUNT_POINT` and `KEY_FILE`. A Tape script that receives
one of these inputs also receives it under its earlier name with the same value: `TAPE_BARCODE` and
`TAPE_NAME` (v0.1.x) for `format` and `encrypt`, and `TAPE_DIR` (earlier v1 builds, never v0.1.x) for
`format`, `encrypt`, `mount` and `umount`; `info` receives none of them. A v0.1.x script still needs the
[Tape Script Adaptation](../operations/migration.md#tape-script-adaptation). The bundled templates read the common names. `config.yaml` names the Tape scripts under `scripts.tape`
(`info`, `mount`, `umount`, `format`, `encrypt`), and the bundled templates live in `scripts/tape/`. The
upgrade rewrites the flat v0.1.x keys into that group after its backup, keeping every configured path
as it is ([configuration review](../operations/migration.md#configuration-review)); it never moves or
edits a script.

Script changes require automated checks of the published interface and representative unchanged
historical adapters. Physical acceptance checks the selected host adapter separately; it does not
replace the historical compatibility checks.

LTFS Archive requires a completed per-Job captured Index; historical adapters without that output
need manual adaptation for Archive. This required incompatibility is described in the
[upgrade notice](../operations/migration.md#tape-script-adaptation) displayed by the installer.

## Tape

The immutable Tape profile selects LTFS or `tar_pax_v1`; LTFS has one format, so a Tape migrated from v0.1.x is appended to like any LTFS Tape. FORMAT takes the concrete format and tar record
policy its submitter chose, copied from the selected device's saved settings by default;
APPEND and reads use the stored profile. LTFS needs the partitions of LTO-5 or later: an LTFS FORMAT on a drive whose reported supported
densities are known and contain no LTO-5 (0x58) or later code is refused under the attempt lease,
from a passive report taken before any script or motion. Unknown densities, including unavailable
raw access, leave LTFS allowed. The loaded cartridge's generation is not checked. The built-in tar choice, used when the device saves none, is variable records with a 512 KiB (524288-byte) maximum, which the form and the CLI copy into the FORMAT target;
device/transport limits remain mandatory.
APPEND and reads retain the recorded policy. Tar options cannot be supplied to LTFS, and conflicting
APPEND options fail before access.
Tar data is always written with [drive compression off](#drive-compression), which is neither an
option nor a profile fact; [compressed Tape files](#compressed-tape-files) are YATM's own
Compression. [Encryption](#encryption) has no per-device or per-write switch.

The Device capacity-polling interval is an execution preference for tar FORMAT and APPEND,
independent of the cartridge profile. Its admitted snapshot resolves omission to five seconds,
explicit zero to Off, and other values to an interval of at least five seconds. Saving it performs
no hardware operation and cannot change an active attempt.

Configured Tape scripts are the anti-corruption boundary for environment-specific executable paths, device mapping, vendor options and helper logic. The service supplies operation inputs and validates identity, content and final Index output; it does not absorb those local decisions into configuration switches. The [Tape scripts guide](../operations/tape-scripts.md) owns their inputs, outputs and completion requirements; the [upgrade guide](../operations/migration.md#tape-script-adaptation) owns v0.1.x adaptation. Installer preflight never invokes these scripts.

Operators may edit configured scripts and their helpers to match local software versions,
platforms and hardware. Bundled commands are starting points; local changes retain the
published inputs, outputs, exit-status meaning and physical finalization requirements.

A FORMAT whose Tape name is blank names the new Tape after its barcode, in the server, the CLI and
the Archive form alike. The format script passes the resolved device, barcode and complete Tape name as separate literal
arguments to `mkltfs`; spaces and shell pattern characters in the name do not split or expand it.
Regression checks execute the shipped script with a stub LTFS command, while physical acceptance
uses the packaged script with only the host executable path and test placement rule adapted.

The Linux `get_device` adapter, which the bundled Tape templates call from their own directory, resolves the Tape node through the kernel's sysfs mapping to its
SCSI generic node. This lookup does not open the drive, so it still works while LTFS owns the
device and during unmount; an absent or ambiguous mapping fails explicitly.

The [Tape scripts guide](../operations/tape-scripts.md#bundled-templates) describes the bundled templates and
the file-backend test adapters.

An attempt identifies its Tape once, through the configured `scripts.tape.info` script ([Tape scripts](../operations/tape-scripts.md#inputs-and-outputs)), under the device lease and before any raw descriptor or Session exists: an Archive write's Backend does it when it opens the write, after it decides FORMAT or APPEND eligibility from the barcode's record; Restore and Scan do it to select the Media. The Session receives the result, checks it against the requested identity and never identifies again; the tar Session does not read the cartridge memory barcode, which only FORMAT writes when the result reported none. The result also carries the facts the script reports (type, serial number, label and capacity). FORMAT, a Disc burn and a Media Scan that creates a record store the reported type, serial number and label in the new record's profile; APPEND keeps the stored profile; the reported capacity is not stored yet.

The [LTFS Backend](../../internal/media/ltfs_backend.go) holds the drive, decides FORMAT or APPEND eligibility from the record of the barcode, checks the density of a FORMAT before the identification script, and its Sessions use that identification and the [leased Tape drive](../../internal/device/tape.go), which runs the Encrypt, format, mount and unmount scripts, and compose configuring encryption, formatting when requested, mounting LTFS, and unmounting/finalizing. FORMAT accepts a successful probe reporting an empty cartridge memory barcode and uses the explicit user-supplied six-character barcode; the format script passes that identity to `mkltfs` to write it during initialization. A non-empty device barcode must match the requested identity, and probe failures stop the Session before encryption or formatting. An empty barcode does not establish that the cartridge contains no data: FORMAT remains an explicit destructive operation. Archive admission rejects a FORMAT barcode already in the Library while holding the drive; explicit metadata deletion is required before creating a new Media identity.

LTFS APPEND and Restore require a non-empty valid device barcode before encryption or mounting; APPEND also requires an exact match with the requested identity. Device inspection may use its documented read-only manual identity fallback when automatic MAM lookup is unavailable, but that fallback does not authorize a write or Restore. APPEND requires compatible `ltfs_v1`, preserves Media ID/key/Positions, and writes each file at its target path, numbered by the naming function when the Tape already holds the name. A Media Scan of an LTFS Tape without a record runs the encryption adapter with the key the user gave, or with an empty key file when none was given, as for a Media without a saved key.

### Tape Lifecycle

The configured LTFS adapter lifecycle remains:

1. For an uninitialized cartridge, the operator chooses its six-character barcode and explicitly
   submits FORMAT. The cartridge memory barcode may be empty; the formatting script writes the supplied
   identity and name while initializing LTFS. An empty barcode does not establish empty content.
2. Archive writes files, normally unmounts and waits for device release, then validates the final
   captured Index and publishes Media and Positions. The Library records the Tape's identity and key.
3. On later loads, APPEND verifies the existing barcode and compatible Library Media, reuses its key
   and adds files without replacing earlier Positions. Restore verifies the loaded Tape against its
   recorded identity, uses its key and reads the selected saved content.
4. Metadata deletion leaves the cartridge's bytes intact. Reinitialization requires explicit FORMAT
   after deleting the registered Media; formatting erases the old physical contents.

Script and caller changes must keep every step available, including FORMAT before a cartridge memory
barcode exists. Tar FORMAT follows the same first step natively, writing the supplied barcode into
the cartridge memory as described in [Sequential tar Tape](#sequential-tar-tape). Per-operation
identity and finalization rules remain defined above and below.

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
synchronous UNLOAD tar uses; no Tape script changes. A mount script failure instead runs the unmount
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
mounted, and recognizes a compressed copy by its ACP signature entry. It completes only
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

### Sequential tar Tape

The [tar Backend](../../internal/media/tar_backend.go) holds the drive, decides FORMAT or APPEND eligibility from the record of the barcode, identifies the cartridge, and its Sessions use the same leased Tape drive for raw access (open, load, close, unload, with or without a descriptor) and its Encrypt script, and a known single data partition and fixed or
variable records; the [preparation helpers](../../internal/media/tar_prepare.go) (capacity, member seek,
first-record check, barcode assignment) are shared Media code, and the read parameters come from the
[Device settings](../../internal/settings/device_read_select.go). Physical Tape files number from 0 at BOT; nothing YATM-specific precedes the content. Each physical Tape file is an independent PAX archive for one Archive attempt.
The record policy and the key come from the Tape's Library record, or from the user for a Media Scan
of a Tape without one; the Tape itself carries neither.
Members use the frozen target path, numbered by the naming function when the Tape already holds the
name, so separate saved versions stay distinct during independent extraction and a member's Tape file
comes from its copy record, never from its name. The [recovery guide](../operations/tar-tape-recovery.md)
owns the public-tool procedure.

Every tar FORMAT, APPEND and read runs the configured encryption adapter; there is no plaintext tar
path. Writes turn drive compression off for the attempt.
Writes also require known rewritable, unprotected media and applicable buffering/EOD generation;
the baseline does not offer WORM writes.
Known-absent features need no unsupported control command. Reads require the record policy
without writable-media or compression prerequisites and leave compression controls untouched. New tar FORMAT generates a key and invokes the configured Encrypt script;
APPEND and reads restore the stored key, and a tar Media without one is refused before device access.
Software read ordering uses the qualified
provider boundary below and otherwise retains logical order.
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

APPEND takes the record policy from the registered profile. After the encryption adapter hands the
device back it rewinds and reads the first data record of Tape file 0 with the saved key and record
policy, and refuses before any write when that record cannot be read or, in variable mode, is not a
full record of the saved size; a filemark or recorded EOD at the beginning of tape holds no data to
prove. Then it proves the physical tail. It
tries the positioning methods from the fastest the drive supports to the slowest, and no method needs
a drive-reported position. With the long READ POSITION/LOCATE pair it issues SPACE to EOD (an optional
SSC-3 form) without a support query and reads the actual object and filemark counters at EOD. With
the short pair it rewinds and counts the filemarks by SPACE over filemarks, which stops at EOD with
the count it did not space over, then reads the EOD object from READ POSITION. Without a pair it
rewinds and spaces over records: each stop after a filemark or at EOD reports the records not spaced
over, which counts the records and filemarks before EOD, and records after the last filemark are an
unterminated tail. With a pair, the proof then locates the preceding object and checks its reported
position (with the long form, its filemark count too), verifies a zero-byte filemark followed by
zero-byte EOD, and restores and checks the proven post-filemark position. Without one, it spaces back
over the final filemark and makes the same two READs; the READ that meets EOD leaves the device
immediately after the last recorded object (SSC-3 §6.4), the write position. Either way two boundary
READs follow, regardless of the written prefix, before write controls are enabled. A drive that
cleanly rejects a command of the long or short method (ILLEGAL REQUEST for an invalid operation code
or CDB field) moves the proof to the next slower method, which starts again from BOT; the counting
method has no slower one. Any other failure, an EOD position without the counters its method reads,
an unexpected SPACE stop, failed motion or a contradictory tail fails APPEND without retry or another
method. Because every earlier Tape file ends with full records, the new Tape file's first byte offset
on every method is the records before EOD times the record bytes,
`(eod_object - filemarks) * record_bytes`.
The proof never uses CM or catalog counts as write authority or rewrites the previous tar terminator. An archive closed by a capacity/EW stop, cancellation or
independent failure ends at a proven filemark and can precede another archive. Unterminated trailing records, unreadable required
boundary data and unresolved final position refuse APPEND. Existing Media and Positions are preserved.

The [codec](../../internal/media/tar_write.go) packs members across records without per-member device
flush/sync. It uses standard Go PAX framing, regular files, permissions including special mode bits,
subsecond mtime and local `SCHILY.xattr` records with raw empty/binary values. ACP excludes its managed
cache keys before supplying ordinary metadata; the codec owns PAX representation and encoded-header
limits. Metadata/header allocation is bounded; non-regular or oversized metadata, an unsupported
path or xattr name and a header chain beyond the encoded-header envelope are refused before member
emission. That refusal wraps ACP's `ErrMemberSettled`: it fails only that member, and ACP keeps
admitting later ones. Reference construction may run ahead of writing; dynamic admission belongs to
the ordered target Open lane, without reading mutable writer state from the feeder. A prepared
warning can reject references immediately. Global PAX state, sparse extensions and links are unsupported.

Every Tape file ends with a full record in both record modes: the final record
is padded to the profile's record bytes, with zeros in plain tar. A locator contains the actual Tape file ordinal
(the first Tape file is 0) and the member's first byte and exclusive end, both counted on Tape from the beginning of partition
zero, the earlier Tape files' bytes included. The logical object holding byte offset `o` of Tape file `n` is
therefore `n + o / record_bytes` (the filemarks and full records before it), and `o % record_bytes`
is the byte's position inside that record. These are computed at use; no logical object or other
block fact is stored. The Tape provider owns eligibility for the positively reported
standard READ POSITION/LOCATE pairing and address width; tar addresses partition zero only and its record access requires a single partition; Calibration, which transfers no record, alone is prepared on a multipartition cartridge and addresses another partition. Its logical-object
contract counts records and filemarks. Missing
pairing or applicable failed evidence withdraws optional navigation. Physical validation remains
outside passive reports until its own acceptance; it is not another protocol-eligibility switch.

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
Archive's existing item results retain provisional positioning after ACP and member framing succeed.
A staged member survives exactly when the drive accepted the record holding its last byte,
`end_offset_bytes - 1`; an active unfinished member has no staged position. Finalize requires
synchronized count-one filemark completion, the completed
position check, verified cleanup and synchronous unload before its frozen validator admits staged
positions, whether the stream completed normally, stopped at capacity/EW, or was interrupted by
cancellation or an independent failure. Archive applies it in the existing path-update pass. Staged rows cannot authorize
restart publication; a new attempt resets them. The runner retains its original content/stop result.
Archive joins those path/size/storage facts with successful STAGED content results. Complete members
can survive source-open gaps and voided members; they need not form a continuous manifest prefix.
A FORMAT attempt that publishes no member registers no Media, as an LTFS FORMAT that publishes no
file does: the cartridge
keeps the cartridge memory barcode FORMAT wrote, its generated key is discarded with the
attempt, and a later FORMAT initializes it again.

A source failure after a member's header, meaning a Finish cause that wraps ACP's `ErrSourceRead`,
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

#### Compressed Tape Files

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

#### Tar Capacity Admission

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

Unless the query is confirmed unsupported or the interval is Off, one worker keeps the allowance
current. It issues its first query immediately and then follows a ticker; a query in progress delays
the next one, missed ticks are dropped, and there is no retry backlog or backoff. On Linux the first
query opens a private SG descriptor with its own native buffers; only the exact current-value page 0C
query may use it, so the writer never waits for it, although the kernel, HBA and drive stay shared and
physical delay is not ruled out. Each query starts from the cumulative bytes of WRITEs already known
to have returned full acceptance. Its absolute sample replaces the allowance after deducting every
reservation beyond that prefix and the end reserve, saturating at zero; a WRITE returning during the
query stays charged, so a conservative double debit is possible. Finalization joins the worker before
physical completion, control/key cleanup or descriptor release.

Queries use the LTFS LTO LOG SENSE native timeout of sixty seconds, with no shorter sample deadline;
cancellation never releases an issued request early. A settled timeout or busy response, undecodable
counters or an unknown counter value is a miss: the cached debits and EW handling stay and polling
continues at the same cadence. A clean unsupported response, or a clean failure to open the private
descriptor (permission, missing support, descriptor or memory exhaustion), ends polling for the
attempt without affecting WRITE. Every other failure (unknown native outcome, reset, deferred write
error, medium loss or not-ready) latches the Tape transport's shared terminal gate for both
descriptors, and the worker stops. The next device command is refused, the attempt publishes nothing, and one WRITE already
granted may still settle. Misses log at warning level with the consecutive failure count and recovery
logs at info level; shutdown cancellation is quiet.

The provider supplies estimates with unknown error, buffer lag and physical overhead, so admission
cannot promise that a member fits. The [capacity study](../research/tape-capacity.md) explains the
measurement limits.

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
continued read the [read planner](read-planning.md#position-maps) chose, which crosses a filemark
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
ACP's `ErrMemberSettled`, so ACP fails only that item and keeps admitting later members, and the
session no longer trusts its physical
cursor and withdraws later read-order estimates. The next
selected member is then reached only from a known position: LOCATE to the object holding its first
byte or, without one, REWIND and SPACE from BOT as above, never through the retained record or the
untrusted cursor; loading that record restores a trusted cursor. A medium error in an earlier member,
or in an earlier Tape file during a continued read, before Open reaches the selected member makes
Open position at it once that way. Every other failure stops the source lane without that marker, so
ACP stops the stream, and later unstarted reads issue no retry or fallback commands: failed motion,
a SPACE that disagrees with the locator, any other device error or unknown outcome, framing, path or
locator mismatches, short members or records, a different member end, and a failed LOCATE, which
never falls back to SPACE. Session-wide unavailability does not create per-file corruption findings; it does not
by itself imply an uncertain hardware outcome.
A compressed member's decode failure (a corrupt frame, or a truncated one, as a frame crossing the
locator's end is) is damage to that member's content, not a medium error. Open, Read or Close
returns it wrapped in ACP's `ErrMemberSettled`, so it ends only that member and is no I/O failure.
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
Restore identifies a tar Tape as it does an LTFS one: the configured `scripts.tape.info` adapter, with its
`mt load`, reports the loaded Tape's barcode under the lease, and the barcode selects the frozen
candidate. The read Session receives that identification and checks the barcode against the Media.

Every tar Archive, Restore, Scan and Calibration Media step first issues one synchronous LOAD
(LOAD UNLOAD with LOAD set and IMMED clear) on its first descriptor under the attempt lease, before
passive inspection, as the bundled Tape info adapter's `mt load` does; the identity check precedes it, on the attempt's identification. It
threads a cartridge an earlier step ejected and positions a loaded one at the beginning of
partition zero, which every step reaches anyway. A current unit attention reports that LOAD was not
performed, so it is reissued; TEST UNIT READY then consumes any remaining unit attention and polls
every two seconds while the drive reports that it is becoming ready, within one minute in total.
An empty drive returns its NOT READY medium-not-present rejection without an unload. A reset or
another unexplained completion is an unknown outcome: the transport refuses every later command
and the device stays unavailable. Descriptors reopened after the Encrypt script or between
Calibration test-data chunks do not load again.

Preparation captures touched non-secret session controls before the first mutation, uses MODE SELECT
with SP clear and verifies readback. Both session and partition selection preserve buffering and speed.
Cleanup restores captured record/compression controls and uncommitted pending partition controls after
commands settle; it never saves defaults or resets. Every tar Archive, Restore, Scan and Calibration
Media step then issues one synchronous UNLOAD, which owns rewind/unthread/eject; no extra REWIND is
added. It unloads whether the step succeeded, failed or was canceled, as the LTFS unmount adapter
does. A cartridge that fails the identity check (a different or missing cartridge memory barcode,
or a registered barcode for Calibration test data) stays loaded, as it does for LTFS. A failure
while the Encrypt script holds the drive, with no descriptor open, unloads through a new raw
descriptor under the attempt lease once the script has exited, as an LTFS failure before mounting
does; when raw access is unavailable the cartridge stays loaded and the reason is logged. Passive inspection, the LTFS FORMAT
density check, the pre-mount LTFS geometry observation, each handoff to the Encrypt script and
transport Close never load or unload. After an unknown command outcome the transport refuses every later
command, so no unload follows; restoration failure also prevents it. A failed unload is reported
with the work's own error. Required release failure or preserved command uncertainty retains
device unavailability.
Synthetic record/SG tests and GNU tar disk interoperability establish software behavior. Physical
acceptance separately covers initialization, EW/count/completion, reload-stable seek, cleanup and
Linux public-reader recovery for each tested record policy and device path. Discovery, a local
commit or disk extraction does not establish those gates.

### Drive Compression

Tar FORMAT and APPEND force the drive's compression off through the same checked MODE SELECT as the
record controls: the SSC data-compression page's DCE write setting and the legacy
device-configuration compression selector are both cleared. APPEND first proves the
recorded tail under read controls, then turns compression off for its writes. Algorithm identifiers
are preserved, never selected. Changing a control requires known changeability and exact readback,
and the write readback must show compression off. Unknown active compression settings fail
preparation; a drive with no compressor, or one already off, needs no compression control. READ
never changes compression controls; uncompressed records need no decoder setup. Cleanup restores
only touched controls, preserving actual partition state and any last-read decompression algorithm,
and never saves power-on defaults. Unexpected write-algorithm drift cannot count as verified cleanup.
Drive compression is not [Compression](#compressed-tape-files), and the capacity estimate grants no
drive compression savings.

### Encryption

The configured `scripts.tape.encrypt` adapter owns encryption setup for both LTFS and tar, using the
`DEVICE`, `KEY_FILE`, `MEDIA_IDENTITY` and `MEDIA_NAME` inputs (also passed as `TAPE_BARCODE` and
`TAPE_NAME`), `WORK_DIR` and the service working directory.
FORMAT generates the existing `v1:` plus 64-hex-digit key; successful publication retains it in
Media and the normal Job profile. APPEND and reads restore that saved key for the adapter. The
Executor supplies an owner-only (0600) temporary key file and removes it through ordinary cleanup.
There is no additional persistent recovery descriptor, key copy or failed-FORMAT recovery store.

The native tar provider owns records, partition/buffering and compression controls, not secret
keys or encryption commands. Read-only encryption diagnostics report available modes, algorithm
and counters; a counter is not key presence. A present encryption protocol with an unnamed
algorithm remains partially observed, rather than unsupported. Malformed optional algorithm
reports retain their diagnostic reason without preventing script-prepared record access. A script-prepared session is not subjected to a second
native key setup/verification/clearing state machine. The saved key needs no observed algorithm,
and read parameters do not depend on one.

The adapter runs under the attempt lease with raw descriptors closed. FORMAT first finishes
its partition initialization and barcode assignment on the raw descriptor, closes it, invokes Encrypt,
then opens a fresh descriptor and reapplies record controls before
writing content. APPEND/read check the attempt's identification before opening the raw device,
close the raw descriptor, run Encrypt with the saved key, then
reopen a fresh raw session. Script failure stops preparation
and unloads the cartridge. The cartridge memory
barcode selects one saved Media and therefore one key; selection never tries candidate keys. The Tape carries no key.
Normal independent recovery uses the existing protected Library export and a compatible reader,
as described in the [public-tool guide](../operations/tar-tape-recovery.md). Media deletion removes
its saved profile; Job deletion removes its attachments, including old key files if present. Those
are existing deletion operations, not a new key-retention or recovery workflow.

### Tape Capacity

Capacity management must preserve continuous data supply during normal Archive. It must not
introduce recurring pause/drain/synchronize/resume cycles per file or batch; normal finalization
when ending use of the current Tape remains necessary. The
[capacity study](../research/tape-capacity.md#streaming-and-mechanical-wear) explains the mechanical
wear concern and the limits of the available evidence.

For LTFS, ACP checks a cached available-space estimate immediately before starting each positive-size
linear target, debiting that target's logical size. One independent worker per filesystem starts
an observation immediately and refreshes every five seconds, with at most one query in flight.
Copying does not wait for a query: unknown initial capacity permits a file, while a completed
query error is returned to subsequent targets until a successful refresh. A refresh deducts
admissions that overlapped its query; it does not reserve the outstanding bytes of files already
in progress. Tape target-path resolution can run ahead of copying and does not perform a second
capacity decision. The estimate can refuse a file before output creation, but cannot guarantee
that an admitted file will finish or interrupt it when a later observation falls. ACP does not
credit failed-output cleanup as reclaimed Tape space. Stream shutdown joins outstanding queries.

Capacity observations have three distinct boundaries: bytes accepted by LTFS, bytes accepted by
the drive, and bytes physically written. A successful file Close does not establish that the
drive's remaining-capacity counter includes every accepted byte. Reading `statfs` does not itself
flush either buffer. LTFS can also adjust the reported capacity for its Index and warning state;
raw drive capacity is not interchangeable with filesystem available space.

Actual write, Close and finalization errors remain authoritative. On exhaustion, retain the
complete error chain and publish only the files the final Index confirms, as described above. Removing an LTFS
temporary file is a namespace cleanup, not proof that its written Tape capacity was reclaimed.
YATM does not automatically roll back LTFS history, shorten cartridges, configure hardware early
warning thresholds, or force recurring Index synchronization for capacity management. The public
[Tape capacity study](../research/tape-capacity.md) owns the supporting hardware/source evidence,
community reports and unresolved prevention/recovery questions. Authorized experiments follow the
[physical acceptance procedure](../release/physical-measurements.md#capacity-measurement).
