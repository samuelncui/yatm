# Tape

What the Tape device layer decides: observation and raw transport of a Tape drive, the configured script boundary and its compatibility, the cartridge lifecycle, the APPEND tail proof, the capacity query worker, LOAD, UNLOAD and mode controls, drive compression, the encryption adapter and the position maps a drive reports. [Tape formats](tape-formats.md) own what is written on a cartridge, [Devices](devices.md) the lease queue and identification every Media kind shares, and [read planning](read-planning.md) the read order.

## Device Observation and Raw Transport

[Device discovery](../../internal/device/tapes.go), owned by the device layer's Tape drives (the Executor only attaches the last prepared read to a report), accepts only configured Tape entries.
The configured spelling remains the request and script input; passive Linux sysfs resolution unifies
st, nst, SG and configured symlink aliases under one device resource, which a name without a resolved
identity replaces with its own spelling. An attempt resolves each configured name once, when it first
leases it, and keeps that lease key and identity for its raw access and for retaining the drive after
an uncertain cleanup. Failure to resolve raw access
does not prevent the existing LTFS adapters from using their configured entry.

ListDevices uses sysfs and sends no SCSI command; [InspectDevice](devices.md#device-discovery) checks ownership before opening raw access.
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

The Tape provider owns eligibility for the positively reported
standard READ POSITION/LOCATE pairing and address width; tar addresses partition zero only and its record access requires a single partition; Calibration, which transfers no record, alone is prepared on a multipartition cartridge and addresses another partition. Its logical-object
contract counts records and filemarks. Missing
pairing or applicable failed evidence withdraws optional navigation. Physical validation remains
outside passive reports until its own acceptance; it is not another protocol-eligibility switch.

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
for command and sense bytes and for the data of every command but READ and WRITE; the kernel retains those
stable addresses, only a correlated response with valid counts copies returned bytes to the caller, and the
memory is cleared behind each command, because it can hold keys. A record moves between the kernel and its
caller's buffer directly, which stays pinned until the response is received.
Normal close clears and releases the allocation. Unknown settlement retains it, the pinned record buffer and the fd.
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

Tape scripts read the [input names every Media kind shares](devices.md#identification-and-scripts) and `KEY_FILE`. A Tape script that receives
`MEDIA_IDENTITY`, `MEDIA_NAME` or `WORK_DIR` also receives it under its earlier name with the same value: `TAPE_BARCODE` and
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

## Script Boundary

Configured Tape scripts are the anti-corruption boundary for environment-specific executable paths, device mapping, vendor options and helper logic. The service supplies operation inputs and validates identity, content and final Index output; it does not absorb those local decisions into configuration switches. The [Tape scripts guide](../operations/tape-scripts.md) owns their inputs, outputs and completion requirements; the [upgrade guide](../operations/migration.md#tape-script-adaptation) owns v0.1.x adaptation. Installer preflight never invokes these scripts.

Operators may edit configured scripts and their helpers to match local software versions,
platforms and hardware. Bundled commands are starting points; local changes retain the
published inputs, outputs, exit-status meaning and physical finalization requirements.

The format script passes the resolved device, barcode and complete Tape name as separate literal
arguments to `mkltfs`; spaces and shell pattern characters in the name do not split or expand it.
Regression checks execute the shipped script with a stub LTFS command, while physical acceptance
uses the packaged script with only the host executable path and test placement rule adapted.

The Linux `get_device` adapter, which the bundled Tape templates call from their own directory, resolves the Tape node through the kernel's sysfs mapping to its
SCSI generic node. This lookup does not open the drive, so it still works while LTFS owns the
device and during unmount; an absent or ambiguous mapping fails explicitly.

The [Tape scripts guide](../operations/tape-scripts.md#bundled-templates) describes the bundled templates and
the file-backend test adapters.

## Tape Lifecycle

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
the cartridge memory as described in [Tape formats](tape-formats.md#sequential-tar-tape). Per-operation
identity and finalization rules are defined in [Tape formats](tape-formats.md) and [Media admission](jobs.md#media-admission).

## APPEND Tail Proof

After its first-record check ([Backend sequencing](tape-formats.md#backend-sequencing)), APPEND proves the physical tail. It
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

## Capacity Query Worker

A tar write's [capacity allowance](tape-formats.md#tar-capacity-admission) is kept current from the drive, at the admitted
capacity-polling interval ([Device settings](settings.md#device-settings)).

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

## Write Reports

A drive reads everything back while it writes and writes a data set again further on when that check
fails. The data is good in the end, but a worn Tape or dirty heads show in how much was written again. The
drive counts it until the unload, so every Tape write that ends, whatever its outcome, first asks the drive
once, just before the unload. That includes a [Media series](media-series.md#member-layout) member that fails while its parity is written. The [write counters](../../internal/device/tape/write_counters.go)
come from these log pages:

| Value | Log page and parameter | Asked of |
| --- | --- | --- |
| Data put on the tape, after the drive's own compression | 0Ch, 0001h | Every drive |
| Native capacity up to the end of data | 0Ch, 0004h | Every drive |
| Whether the drive asks for a cleaning | 0Ch, 0100h | Every drive |
| Data sets written, written again and not written | 02h, 0005h, 0003h and 0006h | HP and HPE drives |
| Changes of direction per 100 MB written | 34h, 0000h | HP and HPE drives |
| TapeAlert flags | 2Eh | Every drive |

- SSC defines pages 0Ch and 2Eh. The other two follow the HP LTO manuals. IBM numbers page 02h alike but
  counts kibibytes in parameter 0005h, in six bytes instead of four, so only a four-byte counter is
  taken. Another vendor's pages are added once its counts are confirmed on a physical drive.
- The capacity a write took is the difference between the end of data before it and after it; a new Tape
  starts at zero.
- A value that is absent, has another size or is all ones stays unknown. An unsupported page, a malformed
  reply and a query that times out never fail the write: the primary command lane treats exactly these
  queries as optional, as it does the capacity query. After a timeout the drive is asked nothing more. An
  unknown command outcome keeps its [terminal effect](#device-observation-and-raw-transport).
- The queries move no tape. An idle HP LTO-5 drive answers each within a few milliseconds, and a writing one in a
  median of [0.13 seconds](../research/tape-capacity.md#continuous-archive-measurements).
- Reading page 2Eh clears its flags, so only the owner of the drive reads it: a passive inspection never does.

LTFS owns the drive while it is mounted. An [LTFS write](../../internal/media/tape_write_report.go) therefore
reads the pages through its `ltfs.vendor.IBM.logPage` attributes before the unmount, the flags through
`ltfs.mediaStorageAlert`, which leaves them to LTFS, and the capacity as the change of
`ltfs.mediaDataPartitionAvailableSpace` since the mount. What the installed LTFS does not provide stays unknown.
The vendor and serial number come from what the kernel keeps of the drive, so an LTFS write sends the drive no
command for its report. LTFS gives the same error for a page it lacks and for a drive that does not answer, but
waits for the drive, so a query that failed after more than ten seconds is the last one.

tar asks after the last data is synchronized. LTFS writes what it still holds back, and its Index, during the unmount,
so its values miss the end of the write: the shares of rewritten and written data sets agree with each other, while
the capacity can lag behind the data by [about one percent](../research/tape-capacity.md#continuous-archive-measurements) of a write of 90 GB.

The Job log records the values with the [verdict](library.md#tape-write-records) in one line at information level, which names
the pages the drive did not answer; the changes of direction appear only there. They show
whether the [buffers](media-io.md#buffers) kept the Tape moving. The Library keeps the other values with the
registered Tape. A FORMAT that registers no Media and the test data of a [Calibration](calibration.md) leave only the line.

**Decided, not implemented.** [TODO](../../TODO.md) tracks it: the same counters at the end of a Media read, and the
rewrites and changes of direction of other vendors' drives. The HP manuals define no count of direction changes
while reading and none of buffer underruns.

## Load, Unload and Mode Controls

A LOAD is one synchronous LOAD (LOAD UNLOAD with LOAD set and IMMED clear) on a descriptor under the attempt lease, as the bundled Tape info adapter's `mt load` does. It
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
commands settle; it never saves defaults or resets. An UNLOAD is one synchronous UNLOAD, which owns rewind/unthread/eject; no extra REWIND is
added. After an unknown command outcome the transport refuses every later
command, so no unload follows; restoration failure also prevents it. A failed unload is reported
with the work's own error. Required release failure or preserved command uncertainty retains
device unavailability. [Backend sequencing](tape-formats.md#backend-sequencing) states when a step loads and unloads.

## Drive Compression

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
Drive compression is not [Compression](media-io.md#compressed-streams), and the capacity estimate grants no
drive compression savings.

## Encryption

The configured `scripts.tape.encrypt` adapter owns encryption setup for both LTFS and tar, using the
[script inputs](#tape-script-compatibility) and the service working directory.
FORMAT generates the existing `v1:` plus 64-hex-digit key; successful publication retains it in
Media and the normal Job profile. APPEND and reads restore that saved key for the adapter. The
Executor supplies an owner-only (0600) temporary key file and removes it through ordinary cleanup.
There is no additional persistent recovery descriptor, key copy or failed-FORMAT recovery store. Encryption has no per-device or per-write switch.

The native tar provider owns records, partition/buffering and compression controls, not secret
keys or encryption commands. Read-only encryption diagnostics report available modes, algorithm
and counters; a counter is not key presence. A present encryption protocol with an unnamed
algorithm remains partially observed, rather than unsupported. Malformed optional algorithm
reports retain their diagnostic reason without preventing script-prepared record access. A script-prepared session is not subjected to a second
native key setup/verification/clearing state machine. The saved key needs no observed algorithm,
and read parameters do not depend on one.

The cartridge memory
barcode selects one saved Media and therefore one key; selection never tries candidate keys. The Tape carries no key.
Media deletion removes its saved profile; Job deletion removes its attachments, including old key
files if present. Those
are existing deletion operations, not a new key-retention or recovery workflow. [Backend sequencing](tape-formats.md#backend-sequencing) places the adapter in a Backend's order of steps.

## LTO Formats

[One table](../../internal/lto/formats.go) holds what differs between the LTO formats, by the density code of
the cartridge: name, native capacity and compression ratio, wraps, tracks and partitions, native rate, rewind and
unload time, and the layout of the directory in the cartridge memory. Everything that depends on a generation
takes its values from there: the [built-in read parameters](settings.md#read-parameters), the position maps
below, whether a drive can hold LTFS, `yatm-lto-info`, and the names in the interface, whose
[TypeScript copy](../../frontend/src/entity/lto_formats.ts) `make generate` writes. Values are what the
makers publish; the [research](../research/tape-read-ordering.md#standard-geometry-and-timing-priors) names
the source of each. A new format is one row.

## Position Maps

Position maps contain spatial facts and their source. They exist only for the current read
Session and are never written to the Catalog. A live complete REOWP report takes priority. Read preparation reads cartridge memory once on the owned
descriptor of any drive if REOWP has no complete directory; ordinary device Inspect does not read CM.
READ BUFFER tries buffer `10h`, which HP documents for Ultrium 2 to 6, and then `05h`, which IBM
and HPE Ultrium 7 and later document; HP's `20h` main-buffer segments are never read. The
descriptor bounds the image to 32 KiB and each transfer to 4 KiB. An empty, unsupported or
undecodable buffer moves to the next one. Unsupported, malformed or inconsistent CM leaves the
Session without a position map, so reading keeps LOGICAL order; cancellation, uncertain completion
and medium changes remain preparation errors. No failure triggers LOAD or another motion.
LTFS obtains the same facts before mounting and closes the raw owner before native reads.

The [CM decoder](../../internal/device/tape/cm_directory.go) selects the tape directory layout of
the cartridge's [format](#lto-formats), because interchange makes it a property of the cartridge rather
than of the drive vendor: LTO-1's ECMA-319 half-wrap entries, LTO-2's 28-byte entries,
LTO-3 to 5's 16-byte header and LTO-6 to 9's 48-byte header, each with its wrap count.
A directory is accepted only when its exact length and every checksum fit one layout; the version
nibble is also required where hardware showed it (4 for LTO-5, 5 for LTO-6). EOD pages
`0x104`, `0x10e`, `0x10f` and `0x110` serve partitions 0 to 3. LTO-5 and LTO-6 are
checked against hardware images; the other generations are supported but unverified. Checksums
protect the tables, directory header, each entry and each EOD page. The device's confirmed
partition count selects active EOD pages; unused pages can remain after a FORMAT with fewer
partitions and do not create a partition.
Tar reuses its configured actual count; pre-mount CM fallback otherwise reads the bounded MAM
partition list once. Unknown partition identity withdraws CM. Complete valid runs must each match exactly one completed EOD's
terminal dataset/write pass and separate record/filemark totals. Partition starts come from these
runs, never cartridge identity or nominal capacity. Unexplained extended counts and other formats
withdraw this source. The [research](../research/tape-read-ordering.md#direct-physical-coordinates)
states its empirical scope and remaining limits.

Every wrap endpoint, from REOWP or CM, is exclusive: the first logical object after
that wrap, or actual EOD for the final partial wrap. This is the HPE-documented cumulative count; CM
cumulative counts already equal it. A drive whose completed-wrap value names the last object on the
wrap shifts that boundary by one object, which is accepted as estimation error. The
[endpoint research](../research/tape-read-ordering.md#reowp-endpoint-definition) records the vendor
definitions. Source selection never changes a saved file's logical locator. Accepted derived geometry
has the Session's lifetime; no position map, raw CM image or per-file wrap is persisted. Every read,
including one after APPEND, observes the current directory.

Passive REOWP inspection scopes the A3/1F/45 maintenance CDB family to IBM and HP/HPE Ultrium
devices, using independently documented IBM and HPE response framing. Standard RSOC reports retain
exact service-action and field-mask checks. A complete vendor-specific support-5 report for HP/HPE
Ultrium permits one bounded report-all query on loaded, ready media; rejection never triggers a
second form. Other vendor/product families remain unknown without a vendor query. A successful
query supplies OBSERVED evidence. Typed observations expose the reported
long command form and source, with count only after an interpretable response; these do not prove
full-wrap coverage. Successful querying
alone leaves freshness unknown. The live reported observation preserves gaps, pair identities and
reported endpoints, and becomes unusable after its owner writes, initializes, loses certainty or
closes. Direction, band, full-wrap normalization and empirical costs require separate applicable
evidence.
