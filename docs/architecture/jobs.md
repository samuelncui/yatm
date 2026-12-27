# Jobs and Execution

What the shared Executor decides for every Job kind, independently of which kind is running, and how it observes, matches and tracks the originals of a Location. [Archive](archive.md), [Restore](restore.md), [Scan](scan.md) and [Calibration](calibration.md) own their kinds.

## Shared Lifecycle

[Job registration](../../internal/executor/job_type.go) installs each kind's runner and typed gRPC service together. The Executor coordinates Job-ID locks, cancellation, runner lifetime, and attempt-scoped Media leases; each runner owns its phase/state machine, and Archive and Restore runners build theirs from one shared [state machine and progress holder](../../internal/executor/media_operation.go) covering indexing and their Media operations; each kind supplies only its copy phase, whether indexing may complete the Job (an Archive's does only when it [closes a Media series](archive.md#closing-a-media-series) with nothing left to write), and its durable progress totals. Files that [need no Media](restore.md#files-that-need-no-media) are copied in that phase too, after indexing and after a Media operation. Create builds a complete bundle, then indexes potentially large input asynchronously.

Cached runners retain counters and phase state without retaining idle database or log descriptors.
An admitted attempt keeps one idle SQLite connection and an append log writer available; settlement
closes idle connections and the log file. Read-only queries made between attempts use short-lived
connections. Borrowed connections close when returned, so ending an attempt never swaps a handle
out from under a concurrent reader or reruns runner initialization.

The [public Job contract](../../entity/job.proto) exposes kind, priority, durable status, current phase, catalog revision, timestamps and an optional target name. The name comes from the Job's own parameters and the Library (a Scan's single Location, the Media it identified or else its device, a Calibration's device); Jobs are not searchable by Location or Media. The kind filter runs before snapshot paging; changefeed responses include departures so clients remove rows that no longer match. [Persistence](persistence.md) defines projection publication and recovery.

Each Job kind registers its runner, public service and [facts](../../internal/executor/job_type.go) with the Executor, which asks the registered kind instead of switching on it: whether an operation started from `READY` returns there when it fails (its manifest completes at `READY`: Archive and Restore Media operations), its manifest table, whether its Jobs keep [intermediate results](restore.md#intermediate-results) outside the bundle, which a Restore alone does and only deleting one looks for, whether its bundle always carries a config row, and how it names its target in listings. Archive and Restore select Media; Scan and Calibration always carry config and name a target (a Scan its single Location or Media, a Calibration its device). An unregistered kind has no facts, so a bundle of that kind is reported as invalid and no Job of it is created.

**A state is the one durable lifecycle word a Job reports**, and it is the whole answer for a Job nobody is running:

| State | Meaning | Allowed operations and retained facts |
| --- | --- | --- |
| PREPARING | The manifest is still being built | Background manifest construction or analysis; progress, logs, cancel |
| READY | The manifest is complete and the remaining work waits for the operator to choose Media and start it | Choose Media and run the Media step; inspect results, cancel an active attempt |
| COMPLETED | Every workflow item settled | Read results/logs or delete retained Job metadata |
| FAILED | An admitted Scan read, Calibration or manifest-preparation attempt ended with an error or operator cancellation, including a Media Scan whose early-stopped read was applied; the reason is the Job's error field, and an operator cancellation reads as `Cancelled by the operator` rather than as the internal context error. An attempt that the end of the service cut short settles here at the next start | Read the reason and logs or delete retained Job metadata; create a new Job to perform the work again |

**A phase is a live observation, not a second state.** Only an active attempt reports one; an idle Job reports `JOB_PHASE_UNSPECIFIED` even when its runner remains cached, and a restart never resumes a former phase. A running Job therefore reports its durable state plus a working phase, which is how a surface distinguishes "READY and executing its Media step" from "READY and waiting for the operator".

**There is no Job-level retry or restart for any kind.** A failed or cancelled Scan read, Calibration and manifest preparation are terminal. A new Scan repeats the selected work; retained manifests, counters and published results do not authorize another run of the failed or cancelled Job. The state and its reason are written in one update.

**Recreating work must return to the normal creation flow.** Restore the original selections and
options in the creation form for the operator to review and edit. Opening or prefilling the form
does not submit work. The operator explicitly submits it through the existing inspection,
estimation, validation and confirmation steps, which read current inputs rather than reusing an
old estimate or approval. Only that submission creates a new Job ID, manifest, progress, error
and log. Keep the old Job and its results intact; never reset its state machine or copy its
completed-item checkpoints into the new Job. Archive and Restore Media failure handling remains
local to that operation; it does not recreate or restart the Job.

Failures before attempt admission leave the existing Job state unchanged. Admitted Scan reads, Calibration or Index errors and operator cancellation settle as `FAILED`. Only an admitted Archive or Restore Media operation ending in an error or operator cancellation, including while `QUEUED`, returns the Job to its pre-operation `READY` state. It retains the prepared manifest, failure reason and latest attempt timing. Successful per-file and Media checkpoints remain processed; the operator may load Media again for the remaining work. A retained manifest alone never enables a `FAILED` Job's Media action. A cancellation starts no further file but lets the files of a mounted filesystem that are being copied or hashed end, so the attempt can stay active as long as its largest one takes; content of a tar object stops at once.

Process restart never retries or restarts a Job, revives terminal `FAILED` work, resumes a former live phase, or recreates a queued attempt. An Archive/Restore Job returned to `READY` after a Media error or cancellation still requires an explicit Media operation.

A Job in `PREPARING` that no attempt runs would report for ever that the work goes on. [Startup](../../internal/executor/recovery.go)
therefore settles every such Job as `FAILED`, whatever its kind, with a reason that says the service
ended before the Job did. That is all it does: the checkpoint, the manifest and everything the attempt
already published stay as they are, the duration stays unknown, and nothing runs again. A Job whose
attempt runs in the same process is left alone. A Media operation of an Archive or Restore that was cut
short in the same way leaves its Job in `READY`, which is already its state.

Completion is not a universal assertion that every recovered byte or checked copy is healthy. Job deletion removes its retained execution bundle, not physical copies, versions or original associations.

The durable completion checkpoint can precede the end of an active attempt's cleanup. The attempt
keeps its last working phase until its result, timing, resource release and final catalog publication
settle; admission before its first runner transition reports `QUEUED`. Get, List and typed progress
use that same live phase. An idle snapshot reads its durable result after observing settlement, so
it cannot pair an earlier empty error with a newly idle phase. A completed idle Job reports
`JOB_PHASE_UNSPECIFIED`, and the [CLI waiting command](../operations/cli.md) succeeds without an attached runner.
`FAILED` is an actionable result, and an idle `READY` Job needs its operator.

The Executor records the latest attempt's start and finish in the common Job bundle record. Typed progress replies expose optional `elapsed_ms`: live server-measured duration while executing, then a frozen duration after success, error or cancellation. Waiting between attempts is excluded; a new attempt starts a new measurement. Historical Jobs without timing and attempts interrupted by process loss have unknown duration rather than a value inferred from catalog timestamps. Progress polling does not write timing or catalog revisions.

An admitted attempt waiting for its Media lease in the [device queue](devices.md#device-leases) reports `QUEUED`. A queued attempt remains cancellable and excludes another
start or Job deletion; the CLI continues waiting. Cancelling removes its queued request and does
not publish inventory, and the cancellation settles as the failures above do. An idle Job awaiting
an operator's Media choice reports no live phase, and process restart does not recreate
queued attempts. Attempt settlement publishes the disappearance of its live phase to list readers.

Public typed progress also reports no live phase, denominator, rate or ETA while idle. Archive and
Restore retain their business counters; `total_known` reflects whether the manifest is complete.
Media actions require an idle `READY` Job; counters or manifest completeness do not enable a
`FAILED` Job.

## Job Bundle

Each Job owns `work/jobs/<job_id>/`: `job.json` describes the bundle, `state.db` stores execution state, `job.log` records events, `media.jsonl` records the outcome of each Media operation ([`media.jsonl`](#mediajsonl)). LTFS logs/indexes live below `tapes/<barcode>/`; the existing Media/Job profiles retain their keys, and [a Media Scan's specification retains a key given for a Tape without a record](scan.md#media-scans) until the Job is deleted. Temporary script key files do not become additional durable recovery records. A bundle is the retention and cleanup unit; detailed Job state is never a Library blob.

[Bundle creation](../../internal/executor/db.go) finishes before Create returns. [Job records](../../internal/executor/job.go) keep authoritative durable status and priority in the Job database's single `job` row. The private `jobs` catalog row contains only identity, the Job kind set at creation, navigation timestamps and revision; runtime `Job` snapshots combine that row with the authoritative Job record and the attached runner's live phase. A Job's state and live phase are read from its own record on every hydration, so no catalog column carries either, and a new revision is published when the durable state changes. The catalog stores no Location or Media of a Job. There are no separate tar inventory, locator-map or per-file xattr tables.

### `media.jsonl`

`jobs/<id>/media.jsonl` sits beside `job.log`, is append-only and is removed with the Job. It is a
troubleshooting record, not a source of Job state. Archive writes, Restore reads and Media Scan reads
append exactly one JSON line at the end of every Media operation, on every Media kind, whatever its
outcome:
success, failure, cancellation, panic, zero files, and a failure before any Media record exists,
such as a device that cannot be identified or a destination that fails validation. A Restore with
nothing pending starts no Media operation and writes no line, and a Location Scan writes none. Each
line is written with one `O_APPEND` write, so a crash cannot corrupt earlier lines. A failure to
write it is a logged warning and never fails the Job.

| Field | Meaning |
| --- | --- |
| `time` | End of the operation, RFC 3339 with nanoseconds, UTC |
| `operation` | `archive`, `restore` or `scan` |
| `kind` | `tape`, `volume` or `disc` |
| `device` | The device the operation was asked to use |
| `identity`, `name` | The Media's identity and name: as established by the operation, else as requested; a Restore whose loaded medium matches no pending Media records the identity the medium reported |
| `media_id` | The Library Media ID; omitted while the Media is not registered |
| `mode` | `append` or `format`; writes only, so a Scan has none |
| `file_count`, `bytes` | Files and bytes the operation completed: the parity shards of a [closing Media](archive.md#closing-a-media-series) and their payload, those an Archive published to the Library, including a publication whose Job database update then failed (a failed Library publication records none, even when it committed some batches to the Media its `media_id` names), those a Restore settled, and those a Scan's read processed, a file with its own failure included |
| `skipped` | The entries a Scan's listing skipped; omitted when zero and for Archive and Restore |
| `error` | The error that ended the operation; omitted on success |

## Job Log

`jobs/<id>/job.log` is the append-only log of one Job. It is retained until Job deletion without disk rotation, truncation or a size limit; bounded log reads do not bound retained disk usage. Each kind records its own events in it. Every Tape write ends with a line that holds what the drive [reported](tape.md#write-reports).

`JobService.ListLogLines` is the one Job log read, serving the browser's bidirectional log view and the CLI: no cursor starts at
the tail for older reads or the beginning for newer reads; returned byte cursors name the
next region in either direction. Each request scans at most 1 MiB and returns at most 200
lines, aligned to newlines when possible. A longer line is returned in marked fragments;
an unfinished final line can grow on a later read. Level and case-insensitive text filters
run on the server over each scanned region. A continuation whose line start lies outside
the bounded read is returned as context even when that fragment cannot confirm a filter
match. An empty response may still move its cursor;
the caller continues until the corresponding `has_older` or `has_newer` flag is false.
The Executor owns the bounded scan and level parsing of `jobs/<id>/job.log`; the API handler
validates the request shape and maps the result onto the response.

## GetCreation

Calibration has no `GetCreation`: its specification is only a device and one option, so a new
Calibration is simply created again. Each other kind's `GetCreation` reads the existing Job configuration and priority under the Job deletion
guard, through a read-only bundle connection. With `latest` and no ID it reads the most recently created Job of that kind that is not deleted and returns no request when there is none; the web forms start a new Job's options from it, and `create` never applies it. An Archive that [closes a Media series](archive.md#closing-a-media-series) is passed over there, as it has no options to repeat; read by ID it returns its specification. It returns that kind's typed Create request and an
`unavailable_reason` when original inputs cannot be recovered completely; [Scan](scan.md#getcreation) owns what its own `GetCreation` skips and recovers. Imported Jobs can lack original selection roots. The read does not construct a runner, change state or submit another Job.
Recovered inputs remain subject to the normal creation checks against current sources.

## Media Admission

[Media admission](../../internal/executor/media_admission.go) is the Job's side of the [Session boundary](media-io.md#session-boundary):

- Every identification matches a medium to its record by the medium's own identity: a Disc and a
  Volume by their UUID alone, and a Tape by its barcode, under the one [rule](../../internal/media/identity.go)
  that every Session shares: an empty identity fails with a message that names the expected identity,
  and a different one with a message that names both. Neither names a flow or a kind. Restore and Media
  Scan identify before a Session exists, so `IdentifyDevice` fails an empty identity there with a message
  that names the device. Only a Tape FORMAT accepts a cartridge without a barcode.
- Restore and Scan identify their Media before the read: Restore reads the Library record of its
  frozen ReadMediaTarget once by ID and requires its identity and profile, [apart from what writes add](library.md#archive-inventory), to equal the frozen
  expectation; a Media Scan has no frozen record, so it looks the record up by the identity it
  identified and takes the target's expectation from that record, or describes a medium without one
  through its Backend. Read admission itself never reads the Library: it opens the Session from
  that frozen expectation, with the kind its profile names and the record's current name, which the
  Tape scripts receive. A tar Media must also have a valid tar profile and a decodable key in the
  frozen profile. The read never queries Restore `copies` or requires fake Restore tables for Scan.
- Job admission snapshots Device Settings before asynchronous work or a device wait; subsequent saves affect later reads and the capacity polling cadence of an attempt, not a submitted FORMAT target. Resolved non-secret choices are visible in diagnostics.
- A Tape is identified once per attempt, under its device lease and before its Session opens: the Archive
  Backend (after it has decided a Tape's FORMAT or APPEND eligibility from its record), and the Restore and
  Scan runners, run the `scripts.tape.info` script through one device-layer runner
  ([Tape scripts](../operations/tape-scripts.md)); a read hands the result to the Session. The [device layer](devices.md#identification-and-scripts) owns the script contract and [Media I/O](media-io.md#session-boundary) how a new record takes its profile and capacity from the result.

### Media Targets

Every Media kind is written through one `ArchiveMediaTarget` and read through one `ReadMediaTarget`; `kind` selects the
medium and `device` is a Tape or Disc device, or a Hard disk's `/dev/disk/by-id` path. `mode` is FORMAT or APPEND:

| Kind | Modes | `identity` | Refused fields |
| --- | --- | --- | --- |
| Tape | FORMAT, APPEND | the barcode; required | `read_back`, `script_group` |
| Volume | FORMAT, APPEND | APPEND: optional filesystem UUID the disk must report; FORMAT: empty | `profile`, `read_back` |
| Disc | FORMAT (always a new burn) | empty | `profile`, `script_group`; `read_back` is required |

`ArchiveMediaTarget.series_id` names the open [Media series](archive.md#media-series-writes) a FORMAT joins, for every kind; it is refused for APPEND and by a Job that closes a series. `ArchiveMediaTarget.compression` is required with every field set, for every Media kind; each write chooses its Compression for itself, for FORMAT and APPEND alike, and `ArchiveJobSpec` carries none. The server rejects a missing or incomplete choice before the write starts and fills in nothing; a write that turns it on also freezes the Compression Settings' extension lists, and its Compression is frozen before the Media operation waits for its device. A Disc target without `read_back` is rejected before the Disc device is acquired. `script_group` names the Script group that mounts a Hard disk ([Hard disks](devices.md#hard-disks)). A Media Scan of a Hard disk stores its `ReadMediaTarget` in
`ScanJobSpec.target`. Shape errors are request errors that start no attempt: a refused field or mode, an invalid Tape barcode, format, tar record field or key, a non-Tape profile, an invalid name or label and an incomplete compression choice. Whatever depends on the device or a stored record, such as an APPEND profile equal to the stored one or a disk that differs from the expected identity, fails the attempt and returns the Job for another Media choice.

A read target names the kind and the device and never an expected identity: the Job fills `expected_media_id`, `expected_identity` and `expected_profile` from its own records, and a client sends none. Only a [Scan's](scan.md#media-scans) Tape target may carry `profile`, for a Tape the Library has no record of; Restore and every other kind refuse it.

## Execution Settings

The [`jobs` Settings group](settings.md#execution-settings) supplies one complete set of pipeline limits. Each new attempt reads the current group and keeps its own effective limits. `read_batch` is the manifest page, and `read_buffer_max`, `write_buffer_max`, `write_batch_size` and `flush_interval_ms` are the transfer engine's read buffer, result queue, result batch and result flush interval, so the engine owns the queue and the delivery cadence while the runner owns persistence.

## Result Writer

The shared [result writer](../../internal/executor/result_writer.go) persists the results of the transfer engine's content work for Archive, Restore and Scan. A results callback only starts a write: it performs no I/O and never waits for a database write, so the one place it waits is a busy writer. The engine owns the result queue and the batch; the writer persists each batch the engine hands over, up to `write_batch_size` items, outside the feed through at most eight concurrent write goroutines, and records the first write error once. That error is the writer's terminal error: it stops the feed exactly like a caller cancellation and fails the phase, and the drain before the phase returns persists everything the callback accepted. Each kind's document says what it does with an outcome no durable row can express.

## Read Failures

A file's own read failure is that file's. Two conditions stop an attempt's reads instead, in Scan, Restore and Archive alike (an Archive's own original reads and the read-back of its Disc).

A lost device stops the attempt once the item that showed it is recorded: a read or target failure of `ENODEV` or `ENXIO`, an unavailable read session, an uncertain Tape command, lost Tape ownership or a busy drive. The remaining items stay pending, or unread for a Scan, instead of each failing against the lost device.

EIO cannot tell a bad sector from a lost device, so a read also stops once ten files in a row fail with an I/O error, EIO or a Tape medium error, with no successful read between them (the [read failure limit](../../internal/media/read_failures.go)). Files count in the order they are handed to the transfer engine, whatever order their results arrive in. A successful read resets the run; a failure that is not an I/O error, EIO or a Tape medium error neither counts toward the run nor resets it. The file that reaches the limit keeps its own failure. The stop is handled like a lost device. The limit is fixed and applies to original files and to every Media kind, in Scan, Restore and Archive. Each kind's document states its own counting and reset events, and how the stopped attempt ends: [Archive](archive.md), [Restore](restore.md#restore-outcomes) and [Scan](scan.md#read-failures-and-incomplete-results).

## Read Order Log

Restore and a Media Scan consume an optional read plan through [one executor helper](../../internal/executor/read_order.go) under the [read-order contract](read-planning.md#software-read-ordering). The attempt's read-order log records `planning_ns`, the effective order's reason (`read_order`) and, when the LOGICAL route could be priced, the estimated LOGICAL and selected route costs (`estimated_logical_ms`, `estimated_planned_ms`). When every read of such an attempt settles without error, a second log line repeats both estimates with `realized_ms`, the time from the end of planning until the last read settled, so a run can be compared with its prediction; the estimates also include the terminal action, which follows later.

## Original Matching

[Matching](../../internal/executor/observation/matching.go) runs ordered rounds over the current complete selection: path → available signature → native identity. Scan, live Archive preparation and explicit Add to Library share [one entry point](../../internal/executor/identity_match.go) and its candidate rule; one observation-store contract covers durable Scan entries, disposable Archive observations and an in-memory store for an explicit admission. Each caller supplies its own scoped observations; consumer tests verify that assignments cannot cross the admitted Location. Candidates come only from the unassigned observations' evidence: the originals at their paths, this Location's originals with their signatures, and Files whose native evidence names them. A File whose original belongs to another Location is never a candidate, and one whose original is still present at an unobserved path keeps it; an observed or positively absent path releases it. Old File IDs and new paths are ordered; later rounds never override earlier matches. Matching does not hash. [Admission](../../internal/executor/location_admission.go) finishes its rounds within the observed batch before unmatched entries are placed as the [Library](library.md#location-state) decides. Existing paths win; later evidence cannot steal a still-present or unavailable original. Admission and selection share one optional signature-cache applicability rule: cached size/mtime must match their already-observed facts; cache errors supply no evidence and trigger no content read.

Before reading content, an unmatched Scan observation whose native identity names an original with the same size, mode and mtime reuses that original's recorded hash and signature unless the policy is FORCE_READ, so a rename or move is not read again; the signature round then assigns the identity. Cross-Location reassociation requires a removed old binding and native evidence of the same filesystem. Unavailable Locations and unobserved ranges cannot lose bindings to another analysis. Native tracking keys are derived from existing stat observations and published with originals; matching never reads or writes tracking xattrs. Matching is organization continuity, not proof of move versus copy-and-delete.

## Location Observation and Tracking

[LocationDirectoryReader](../../internal/executor/location_directory.go) owns one open directory and sequential bounded reads for List, Search, Measure, selection, Scan and file operations. Administrator access remains mandatory; each caller explicitly decides whether to apply user Ignore. [Live access](../../internal/executor/location_live.go) owns administrator/path validation.

A Location listing prepares directory authorization and checks administrator rules for every leaf. Native identity is derived from the same stat observation; tracking never opens a file or reads an xattr. A listing admits no File and creates no Job. Missing native evidence leaves identity unconfirmed rather than inventing continuity. Mixed pages of associated and unlinked Files retain each row's observation while the associated rows are checked with at most eight workers. A request reuses source and parent checks and batches association lookups. Missing parents mark only their affected rows missing; other observation failures make those rows unavailable. Request cancellation still stops the operation.

[Original observation](../../internal/executor/files_observation.go) supplements visible entries with present, missing, unlinked, unavailable or unchecked status. It checks paths and facts, not hashes. Unknown or changed originals lose current-coverage validity; history remains independently queryable. Tracking evidence decides whether the content currently on disk is the recorded one; operations that act on bytes confirm identity themselves. [User interface](ui.md) owns how a listing words the result.

A native key's scope is the stable identity of the filesystem holding the object and its value is the inode number, birth time and inode generation, 8 bytes each, so a remount, a container bind mount or another host attaching the same filesystem keeps the key valid. Linux reads the superblock UUID through `FS_IOC_GETFSUUID` (kernel 6.9 or later) and otherwise uses ZFS's dataset-derived fsid; Darwin uses the volume UUID. A filesystem without a stable identity, including one whose statfs fsid only encodes the device number, yields no native key. [The tracker](../../internal/executor/tracking.go) resolves each filesystem once per operation, and the identity-bearing stat is the observation's only stat: Linux uses statx and records the birth time when the filesystem reports it, Darwin records its birth time and generation. Native keys are comparable only within one scope: a different value proves replacement, while a different scope proves neither continuity nor replacement, so metadata rules decide content reuse and native matching never crosses filesystems. Available signature or native evidence can preserve continuity under the matching order above. Matching does not prove that a move or copy occurred or guarantee against inode reuse where no birth time is recorded. [Library](library.md#location-state) owns the tracking rows and when a File keeps its keys.

[Mount identity](../../internal/executor/mount_linux.go), which file operations and measurement share, is checked on macOS and Linux; Linux requires `statx` mount IDs to detect a same-device bind mount at a selected entry, and its mount table lists bind mounts below one.

Archive selection inspection ([the inspection](../../internal/executor/location_inspection.go)) combines Library queries with bounded live traversal, without admission or hashing. It counts only Files with an original association and reports unlinked Files separately as missing originals; directories need no association of their own.

## Progress and Estimates

Progress is stage-local rather than a false whole-Job percentage. One decision in the shared [stage helper](../../internal/executor/stage_progress.go) answers what a phase may display: phases `PROCESSING_CONTENT`, `GENERATING_PREVIEWS`, `COPYING_TO_MEDIA` and `COPYING_FROM_MEDIA` may show a percentage and an estimate, so may the parity phases of a [Media series write](archive.md#media-series-writes), `WAITING_FOR_PARITY`, `COMPUTING_PARITY` and `WRITING_PARITY`, which always count their own bytes beside the manifest's counters, `COMPLETED` may show a percentage, `INDEXING` may show both only for a listing that [reads the content of a recorded Media](scan.md#progress), and every other phase reports counters alone. Content acquisition opens its window once per attempt from the durable manifest — the active scope's denominator and its already completed work — and transfer progress events advance it from there; Preview uses its attempt's own completions over the manifest's denominator because a successful Preview is never stored per entry, and validation, waiting and publication name their phase without inventing a denominator. Completion reports the non-removed manifest total.

All typed Job progress replies include the shared `StageProgress` contract: a window identity, phase, work unit, processed amount, optional total/rate, and explicit ETA state. `total` is present only where the phase's rule allows a ratio, so a phase with no denominator cannot become a false percentage even when the Job's business total is known; those phases report the manifest's cumulative counters in `Progress.total_*` and never re-query them per request. Each kind's document says when it counts them: [Scan](scan.md#progress) and [Restore](restore.md#job-database). The runner locks phase and range observation while assembling the snapshot; the reply keeps that phase, and the attempt supplies one only while the runner reports none, before its first transition and during settlement; clients use that snapshot's phase rather than combining it with independently refreshed catalog state. Scan read and Preview windows refer to the active source scope, while existing business counters retain their own cumulative meaning. Attempt, phase and source changes discard old samples. Zero-byte copy workloads use item counts instead of a false byte percentage, and a zero-byte content scope does the same.

The bounded [stage helper](../../internal/executor/stage_progress.go) uses wall-clock throughput, minimum five-second sampling windows and EWMA smoothing (0.25). Three productive windows are required; Preview also requires three actual decoder-start/completion observations. Samples come from work rather than from polling: Scan read, Archive write and Restore read sample the one-second transfer progress event that already advances their counters, and Preview samples decoder completions, while a progress request only reads the recorded window without recording a sample. Cache hits and joined content-addressed work never become generation samples. Preview measures decoder items: its work unit is never the bytes of the content whose previews settled. When its phase starts, after every content fact is known, Preview streams ordered content groups and reads existing manifests to classify its remaining unique generation workload without hashing or invoking a decoder; content the attempt already generated while overlapping earlier stages counts as completed work, not as remaining work; only one group is retained, and SQL does not grow per row. Runtime disabling makes its workload unknown. Estimates exclude later stages and remain `ESTIMATING` until their own denominator and samples are meaningful. A gap longer than the greater of 30 seconds or three observed average completion intervals invalidates the rate; three productive windows restore it, and because the work path observes that gap, a stalled stage is still detected while no card is visible. A merely slower-than-average file no longer repeatedly removes the ETA. Waiting, validation, publication and finalization expose `NOT_APPLICABLE`, never a fabricated remaining time.

## Manifest Paging

Every Job manifest listing shares one page request: a bounded `limit`, an order key cursor, an `order` direction, an `offset`, and an optional total. The listing defines one order key and applies the same clauses in every case; a cursor restricts the sequence to rows beyond that key in the requested direction, an offset addresses a position in the filtered sequence, and the two combine without a separate jump mode. A page reads one sentinel row to report `has_more`, and continuous paging uses the cursor so a page never re-walks the rows it skips; `offset` is only how a client anchors a jump to a position it has not loaded. `include_total` additionally reports the filtered result-set size, which is the height a client needs to present the manifest as one list; a request without it issues no count. Each kind states its order key: [Archive](archive.md), [Restore](restore.md#job-database) and [Scan](scan.md#progress).
