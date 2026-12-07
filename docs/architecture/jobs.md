# Jobs and Execution

Job lifecycle and attempt semantics.

## Shared Lifecycle

[Job registration](../../internal/executor/job_type.go) installs each kind's runner and typed gRPC service together. The Executor coordinates Job-ID locks, cancellation, runner lifetime, and attempt-scoped Media leases; each runner owns its phase/state machine, and Archive and Restore runners build theirs from one shared [state machine and progress holder](../../internal/executor/media_operation.go) covering indexing and their Media operations; each kind supplies only its copy phase, whether indexing may complete the Job, and its durable progress totals. Create builds a complete bundle, then indexes potentially large input asynchronously.

Cached runners retain counters and phase state without retaining idle database or log descriptors.
An admitted attempt keeps one idle SQLite connection and an append log writer available; settlement
closes idle connections and the log file. Read-only queries made between attempts use short-lived
connections. Borrowed connections close when returned, so ending an attempt never swaps a handle
out from under a concurrent reader or reruns runner initialization.

The [public Job contract](../../entity/job.proto) exposes kind, priority, durable status, current phase, catalog revision, timestamps and an optional target name. The name comes from the Job's own parameters and the Library (a Scan's single Location, the Media it identified or else its device, a Calibration's device); Jobs are not searchable by Location or Media. The kind filter runs before snapshot paging; changefeed responses include departures so clients remove rows that no longer match. [Persistence](persistence.md) defines projection publication and recovery.

Each Job kind registers its runner, public service and [facts](../../internal/executor/job_type.go) with the Executor, which asks the registered kind instead of switching on it: whether an operation started from `READY` returns there when it fails (its manifest completes at `READY`: Archive and Restore Media operations), its manifest table, whether its bundle always carries a config row, and how it names its target in listings. Archive and Restore select Media; Scan and Calibration always carry config and name a target (a Scan its single Location or Media, a Calibration its device). An unregistered kind has no facts, so a bundle of that kind is reported as invalid and no Job of it is created.

**A state is the one durable lifecycle word a Job reports**, and it is the whole answer for a Job nobody is running:

| State | Meaning | Allowed operations and retained facts |
| --- | --- | --- |
| PREPARING | The manifest is still being built | Background manifest construction or analysis; progress, logs, cancel |
| READY | The manifest is complete and the remaining work waits for the operator to choose Media and start it | Choose Media and run the Media step; inspect results, cancel an active attempt |
| COMPLETED | Every workflow item settled | Read results/logs or delete retained Job metadata |
| FAILED | An admitted Scan read, Calibration or manifest-preparation attempt ended with an error or operator cancellation, including a Media Scan whose early-stopped read was applied; the reason is the Job's error field, and an operator cancellation reads as `Cancelled by the operator` rather than as the internal context error | Read the reason and logs or delete retained Job metadata; create a new Job to perform the work again |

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

Failures before attempt admission leave the existing Job state unchanged. Admitted Scan reads, Calibration or Index errors and operator cancellation settle as `FAILED`. Only an admitted Archive or Restore Media operation ending in an error or operator cancellation, including while `QUEUED`, returns the Job to its pre-operation `READY` state. It retains the prepared manifest, failure reason and latest attempt timing. Successful per-file and Media checkpoints remain processed; the operator may load Media again for the remaining work. A retained manifest alone never enables a `FAILED` Job's Media action.

Process restart never retries or restarts a Job, revives terminal `FAILED` work, resumes a former live phase, or recreates a queued attempt. An Archive/Restore Job returned to `READY` after a Media error or cancellation still requires an explicit Media operation.

Completion is not a universal assertion that every recovered byte or checked copy is healthy. Job deletion removes its retained execution bundle, not physical copies, versions or original associations.

The durable completion checkpoint can precede the end of an active attempt's cleanup. The attempt
keeps its last working phase until its result, timing, resource release and final catalog publication
settle; admission before its first runner transition reports `QUEUED`. Get, List and typed progress
use that same live phase. An idle snapshot reads its durable result after observing settlement, so
it cannot pair an earlier empty error with a newly idle phase. A completed idle Job reports
`JOB_PHASE_UNSPECIFIED`, and the [CLI waiting command](../operations/cli.md) succeeds without an attached runner.
`FAILED` is an actionable result, and an idle `READY` Job needs its operator.

The Executor records the latest attempt's start and finish in the common Job bundle record. Typed progress replies expose optional `elapsed_ms`: live server-measured duration while executing, then a frozen duration after success, error or cancellation. Waiting between attempts is excluded; a new attempt starts a new measurement. Historical Jobs without timing and attempts interrupted by process loss have unknown duration rather than a value inferred from catalog timestamps. Progress polling does not write timing or catalog revisions.

An admitted attempt waiting for its Media lease reports `QUEUED`. Each Tape drive and Volume UUID
has its own FIFO queue in resource-arrival order, without preemption or Job-priority scheduling.
Different resources run independently. A queued attempt remains cancellable and excludes another
start or Job deletion; the CLI continues waiting. Cancelling removes its queued request and does
not publish inventory. An Archive/Restore cancellation returns to pre-Media `READY` with its
reason and prepared manifest; a Scan read or Calibration cancellation is terminal `FAILED`. An idle Job awaiting
an operator's Media choice reports no live phase, and process restart does not recreate
queued attempts. Attempt settlement publishes the disappearance of its live phase to list readers.

Public typed progress also reports no live phase, denominator, rate or ETA while idle. Archive and
Restore retain their business counters; `total_known` reflects whether the manifest is complete.
Media actions require an idle `READY` Job; counters or manifest completeness do not enable a
`FAILED` Job.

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
| `file_count`, `bytes` | Files and bytes the operation completed: those an Archive published to the Library, including a publication whose Job database update then failed (a failed Library publication records none, even when it committed some batches to the Media its `media_id` names), those a Restore settled, and those a Scan's read processed, a file with its own failure included |
| `skipped` | The entries a Scan's listing skipped; omitted when zero and for Archive and Restore |
| `error` | The error that ended the operation; omitted on success |

## Execution Settings

The typed `jobs` Settings group supplies one complete set of pipeline limits. Defaults are
`read_batch=256`, `read_buffer_max=4096`, `write_buffer_max=4096`,
`write_batch_size=256` and `flush_interval_ms=1000`. Read batch and write batch must be at
least 1; each buffer is limited to 1–1,000,000 items; the write batch cannot exceed the
write buffer; and the flush interval must be at least 100 milliseconds. The Settings UI labels
these in their actual units: manifest batch, queued reads, queued results, results per update and
update interval in milliseconds. Queue counts are item counts, not byte or memory limits. A malformed saved
group is an error rather than permission to substitute defaults. Each new attempt reads
the current group and keeps its own effective limits.

## Archive

[Archive indexing](../../internal/executor/archive/init.go) expands registered Library/Location `selections` and records each selected File and target in a durable [item manifest](../../internal/executor/archive/item.go). `target_path` is immutable input identity and unique for deduplication. `media_path` is empty while pending; only ACP's actual successful relative target populates it, with a compressed LTFS, Volume or Disc copy's [suffix](media-io.md#compressed-streams). Indexes on `(status, target_path)` and `(status, media_path)` serve copying and finalization respectively. Staging is on each item row, with no separate staging table. The v0.1.x migrator writes historical items directly into their frozen manifest.

[Selected input](../../internal/executor/location_selections.go) combines Library visibility with live Location roots and observed file facts. Location files need neither a File ID nor prior Analyze; the shared admission path creates or updates their associations. Bounded expansion applies Ignore, including an explicitly named path, and deduplicates overlapping selections during preparation; administrator authorization is never bypassed. Library selections use recorded associations and are independent of Location Ignore. Indexing records the File identity, its current content facts, and the Library-root-relative target path, including when selected through Location browsing. A selected directory may include Files without an original association; these are counted as missing originals during inspection and omitted from the prepared manifest. Preparation fails if no eligible regular Files remain. Later logical edits do not change a prepared target. [Content capture](../../internal/executor/content.go) reads original associations and validates Locations in bounded batches, observes each eligible original once without reading its content. Content facts that are not already recorded stay unknown until the copy reads the file; preparation never reads an original only to hash it. The existing Archive manifest rejects conflicting targets and removes repeated selections before capture, including overlaps across batches; completed batches are recorded before proceeding. Capture preserves selection order and shares the admission path used by individual original reads. Copying resolves the selected File's current original once; ACP's actual transfer result owns the archived bytes and publication facts. Failure to observe an associated original is an error, not an automatic Restore request. [Selection inspection](library.md#visibility-and-selection) reads bounded metadata without admission or hashing; it is a review, not the executable manifest.

[Live preparation](../../internal/executor/selection_stage.go) uses a disposable selection database for bounded observations, directory references and matching evidence. The matcher completes path, signature and native-identity rounds in order. The selection then publishes in the same bounded Library batches as a [Location Scan](#scan); a failed preparation keeps the committed batches, and a new Archive's matching continues from them. Its observed File IDs and content facts enter the Archive `items` manifest; the temporary database is closed and removed after preparation. Preparation does not repeat filesystem observations to prove that the selected source stayed unchanged.

An optional companion Scan with Preview enabled starts only after the Archive Job completes, from the item paths and the content facts its copies read; submission records those facts on each item because the copy result itself is dropped. While items remain pending for another Media, the companion waits. It never independently re-admits the same live roots. Progress exposes its Job ID or separate creation error; Preview failure does not undo the completed Archive. That companion is a Job of its own: its preparation is not retried in place, and a new Scan repeats the complete selection.

One [Media operation](../../internal/executor/archive/media.go) proceeds in this order:

1. Acquire the target's exclusive attempt lease, resolve its Media record once and decide FORMAT/APPEND eligibility under [Media admission](media-io.md#session-boundary), then create the typed Write Session from the resolved target and registered Media.
2. Submit PENDING items to ACP in target order, one bounded manifest page per submission.
   Each item uses the current original Location's read mode; Archive does not regroup files by Location because that would change Media order and the prefix that fits on a full target.
3. Persist each successful ACP result as STAGED immediately, including the actual Media path, hash, size, stored size, mode, times and any target-provided provisional storage position. The Archive records the bytes ACP transferred instead of running a second source-stability policy.
4. Call Write Finalize exactly once after ACP returns, passing the error that stopped the stream, plus a no-space outcome of a file, and using a cleanup context without the original deadline. A file's own failure joins the copy cause only after Finalize, so it never interrupts the stream. Combine any newly returned write stop with the copy cause; keep physical-finalization errors independently observable.
5. Reconcile staged positions against the completed Media result in the existing path-update pass. On normal completion, a capacity/EW stop, cancellation or an independent failure, tar excludes members whose last byte lies beyond its accepted records; LTFS retains its captured Index reconciliation. Publish only backend-verified STAGED items with `CommitMedia`. `CommitMedia` commits in batches; create or reuse each selected File's version from the actual transferred facts in the same batch transaction as its Position (a failure keeps the committed batches, and the next Media attempt resets every STAGED item, including those already published, and copies them again; see the [recovery boundary](persistence.md#recovery-boundary)); when those facts match the earlier observation, preserve its opaque signature. Raw inputs already have per-Job File associations; no later signature-based File merge or binding occurs.
6. Mark published items SUBMITTED with their Media ID; complete the Job when nothing remains pending. Return copy/finalization/publication errors after retaining eligible successes.

The [result stream](../../internal/executor/archive/stream.go) validates completed copy facts and hands them to the shared [result writer](../../internal/executor/result_writer.go): the results callback only starts a write of the outcomes a durable row can express, which ACP hands over in batches of up to `write_batch_size` items, and the writer stages them outside the feed. A staging failure is the writer's terminal error and fails the phase; a result no durable row can express, such as a target that refused its file, is a per-item outcome the attempt reports while it keeps the item PENDING. STAGED is a candidate result, not durable archive success. Initialization resets leftover unsubmitted STAGED items to PENDING; resetting also clears Media path and result. Only submitted files count toward durable progress, historical speed, ETA, and [`media.jsonl`](#mediajsonl); verified zero-byte files count too.

ACP target no-space normalization retains the original error chain, including joined write, close
and temporary-output cleanup failures. The failed item stays PENDING without a staged copy result.

A failed original fails only its own file, which stays PENDING, and writing continues; ACP tags a
source failure with `acp.ErrSourceRead` even where it reports it as the target's error. Ten
originals in a row failing with an I/O error stop the attempt through the
[read failure limit](#scan). A failed Media write instead ends writing to that Media: an I/O error,
a read-only target or any other target failure stops the attempt once its item is recorded, and
the Job returns to READY with the reason while the confirmed files are published as for any stop.
A target that refuses only the file's own name (an existing or aliasing name, or a name too long
or not representable on the target) fails only that file, and no space follows the capacity rule
below.

The first file that does not fit ends writing to that Media. Later items, including smaller ones
that would fit in the remaining space, are not attempted and stay PENDING for another explicit Media
choice. This is deliberate: files of one directory usually belong together, and filling leftover
space with later files would spread such a group over more Tapes than necessary for a Restore.

An Archive Media operation ending in an error or operator cancellation settles the runner and returns the Job to its pre-Media `READY` state with its reason and timing. The prepared manifest and successfully submitted items remain; another explicit load-Media operation processes the remaining items.

Tar keeps each provisional locator in the existing item result, with no separate member report.
A successful member Finish alone cannot authorize publication while bytes remain buffered. On normal
completion, a capacity/EW stop, cancellation or an independent failure, the accepted-member cutoff and
mandatory physical gates determine which staged rows survive: a cancelled or failed tar attempt
publishes its members confirmed written, the interrupted and still-buffered members stay pending, and
the Job returns to READY with the reason, as LTFS does with the files in its final Index. A device
failure the drive cannot confirm publishes nothing.
A source-open failure can leave a gap before later complete files, and so can an original that
fails after its member started: tar pads that member to its declared size and voids it with a marker
member ([Tape](tape.md)), the item stays pending, and the stream continues. Finalize still ends the
archive normally, and the attempt then reports the first failed file as its reason, as Volume does.
Incomplete members remain pending. A tar or LTFS FORMAT that publishes no file registers no Media, Job property or report;
the stop reason and remaining work stay in READY. A [Disc burn](media-io.md#disc) copies only compressed copies to a temporary directory (a copy stored as is is
hashed from its original, and the burn reads it again) and confirms nothing
before the burn and its facts check succeed: a stop other than a full disc, a failed burn or
different facts return every staged file to pending and register no Disc. With read-back, the Media
operation then reads each staged file back before publication and returns any file whose size or
SHA-256 differs, or that cannot be read, to pending with the reason; a compressed copy is decoded
for that comparison and must also have its recorded stored signature; it counts failures with the
same read failure rules as every read, so a lost device or ten I/O failures in a row stop it with the
unread files pending, and a copy that does not decode is unconfirmed without counting toward or resetting that run.
The Job log records each tar Tape file completion with whether the end-of-archive blocks were
written (`end_of_archive`) and the closing filemark result; a stopped stream writes no end-of-archive
blocks, and readers end the archive at the filemark.
An EW first observed during the final buffered WRITE remains a no-space result. Unaccepted staged
members return to pending under that known stop; missing evidence on normal completion remains an error.
It advances no content progress. Failed physical completion or cleanup publishes no usable result.

[Media finalization](media-io.md) defines which candidates survive normal completion, cancellation, target-full conditions, or validation failure. Archive creates no directory of its own on Media; each file takes its target path, numbered by the [naming function](../../entity/name.go) when the Media already holds the name.

### Target Media Count

`ArchiveJobSpec.target_media_count` is optional and frozen with the Job; Recreate returns it. Absent keeps every rule above unchanged, including copying duplicate content twice. Present must be at least 1; zero is invalid input. The count of a content is the Library's [Media count](library.md#archive-inventory). Only content matched by a known, confirmed signature is ever skipped: the signature content capture already returns for the observed original, never one read for the purpose. Content unknown before its copy is copied normally.

After content capture, [preparation](../../internal/executor/archive/library.go) leaves an item whose content already has at least N Media out of the manifest and counts it as skipped because the target Media count was reached; repeated selections of a left-out target stay deduplicated. If no item remains, preparation fails with a reason saying every selected file already reaches the target. Selection inspection with a target reports the same count from recorded facts without admission; a live Location entry counts only while its observed size and modification time match its recorded original.

During a Media operation, [the copy source](../../internal/executor/archive/stream.go) reads the page's Media counts once and, before an item with a known signature is handed to ACP, leaves it out when the chosen Media already holds that content (a Catalog Position or a known-content copy this attempt handed over) or when its count already reaches N. Copies this Job published on earlier Media are Catalog Positions and count. Left-out items consume no Media space and do not end the target prefix. After publication, [settlement](../../internal/executor/archive/media.go) re-evaluates them against the Catalog, which now includes this attempt's copies: an item whose content the chosen Media holds is skipped as already on this Media, one whose count reaches N as target reached, and any other item, for example one whose matching copy was not published, stays PENDING. A settled item is satisfied: it leaves the manifest and manifest totals, is never retried on another Media, and the Job completes when nothing remains pending. Its File's version already follows the existing copy through [covered-original reconciliation](library.md#archive-inventory), because its original carries the same signature. One Job can therefore raise a content's count by more than one, for example when duplicate items land on two Media.

An APPEND whose pending content is already all on the chosen Media still opens that Media, so the Media must be available, and its Session writes nothing to it: a write Session that received no file writes nothing at finalization on every Media kind, with no tar archive end, padding or filemark.

The Job's `config` row accumulates both skip counts, which Archive progress reports only for a Job with a target. The Job log records them at the end of preparation and at the end of each published Media attempt.

## Restore

[Restore indexing](../../internal/executor/restore/init.go) accepts file/directory selections following a latest or inclusive recorded-time cutoff policy, plus explicit FileVersion IDs. [Shared selection resolution](../../internal/library/restore_selection.go) serves both inspection and indexing. Explicit versions replace automatic selection for their File, including a File inside a selected directory; several explicit versions remain separate outputs. Roots and overlaps are deduplicated with bounded traversal. It freezes version content, own mode/mtime, File identity and Library-root-relative target path in [selected File rows](../../internal/executor/restore/file.go), then pages signature-matched Positions into bounded physical [Copy rows](../../internal/executor/restore/copy.go). Missing copies are errors, not permission to substitute older versions.

A File with no saved version has nothing to restore: preparation leaves it out and records a warning in the Job log, and inspection counts it as skipped. Only newer archive dates and unknown archive dates are unmatched selection results, separate from a chosen version with no usable copy. Unmatched selections block preparation by default. `skip_unmatched_versions` requires a cutoff and explicit consent; it skips only automatic unmatched selections, never missing-copy errors. An all-skipped selection cannot become an executable Job. Inspection reports unmatched/skipped counts and resolved version/date details only for bounded explicit regular-file roots or explicit versions, not an entire directory manifest. Directory membership and logical output paths use the Library at preparation, not historical directory snapshots.

The `files` table freezes one row per selected version: the entry (item, output path, File, content size, last archive time), the `selected` version (version, logical name/parent, reconnect decision, desired path, signature, mode, mtime), the output stage with the Media it was read from, and the result (the completed, damaged and linked flags SQL counts, and a `result_detail` holding the written signature and size, the message and the linked File). The `media` table holds the identity and profile of each Media the Job may read, once. `copies` contains only persisted Media-candidate facts: the Media, the status, the derived order key and path, a `placement_detail` with the Library copy, the nullable frozen storage metadata and the stored size, and the pending health publication. Profile and locator messages are copied when captured and when assembled for use; reopening the bundle uses the same facts. Native and migrated v0.1.x candidates can have absent locators. Execution explicitly assembles a private runtime candidate from one Copy row and the matching File row; it never hydrates execution fields into the persisted Copy type. The latest selected version per logical File is the only reconnect candidate. Once the manifest is frozen, the remaining Media work uses its persisted output paths without selecting newer versions from the Library.

A Restore names only the device, whatever the kind of its Media: the identity the loaded medium reports while the device is held (a Tape's barcode, a Disc's or Volume's filesystem UUID) alone must select one pending candidate of the target's kind. An empty, unknown or ambiguous identity fails identification, and a medium that is not a pending candidate of the Job fails before mounting. Item semantics are unchanged.

A Restore Media operation ending in an error or operator cancellation returns the Job to its pre-Media `READY` state with its reason and timing. It preserves the prepared manifest and successful per-file/Media checkpoints; another explicit load-Media operation processes the remaining work without restarting the Job.

[Destination admission](../../internal/executor/restore_destination.go) freezes a registered Location's root, Executor and relative directory; preference is not permission and no full Scan is required. Each real attempt rechecks authorization and rejects a destination whose registration no longer matches; it does not exclude other Location operations. [Output paths](../../internal/executor/restore/output.go) start as logical paths assigned at preparation: a name another selected version or a Library original already owns receives the next [numbered name](../../entity/name.go) (`name.1.ext`, then `name.2.ext`). Preparation does not probe the destination; it adopts unowned equal content at the assigned path only after a real ACP read, and Media attempts settle such content before reading. Migrated legacy Jobs retain their explicitly configured legacy root without guessed original association.

An output that is not adopted is created immediately before ACP receives its item: missing directories are created and existing ones reused, then the output name is created exclusively. The filesystem reports any existing entry, including a case- or Unicode-equivalent name or a directory at the file name, and the next conflict name is tried; equivalently named directories are reused, so their outputs merge. No SQL collation guesses those rules. A file where an output directory belongs is never replaced; it fails that item while other items continue. The created path and its read source are recorded together; from then on the path belongs to the item and is never chosen again, and anything but this Job's empty or verified output there fails the item rather than choosing a new name. ACP replaces only that empty output with complete transferred bytes; a failed transfer removes it.

The [Restore runner](../../internal/executor/restore/media.go) opens a typed Read Session and owns the ACP items of its candidates. The [results callback](../../internal/executor/restore/buffer.go) only starts a write of each batch ACP hands over, and the shared [result writer](../../internal/executor/result_writer.go) completes and stages those batches of up to `write_batch_size` items outside the feed; a failed persistence is the writer's terminal error and stops the run exactly like a caller cancellation, while the drain still persists every accepted item. After draining, the attempt preserves both transfer and persistence failures; an earlier item failure cannot hide a later checkpoint error. One target that wrote nothing is an item outcome, not a pipeline failure: its copy keeps its PENDING status and the attempt reports that error while the other candidates of the Media are still persisted and published.

Sequential-read Media uses backend storage order as its baseline. An eligible provider plans the
complete chosen-Media read selection once under the [read-order contract](read-planning.md#software-read-ordering).
Verified local outputs are settled before planning; they never contribute phantom Tape movement.
The derived execution index is disposable and leaves frozen physical locators unchanged. Bounded
Copy/File joins consume its ranks, independently of ACP handoff size and result batches. No page
waits for source closure to choose its next order. LOGICAL keeps the existing manifest keyset stream, indexed by storage order, then path. Only
Tape copies have a storage order, so random-read Media uses ordinary path order.

An empty file is read through its Media like any other file, so ACP applies its archived mode, mtime and extended attributes, which only the Media stores, and the read records the copy's health. A native LTFS or Volume copy whose placement names a compression algorithm is read through ACP's [decoder](media-io.md#compressed-streams), so the hash and size describe its uncompressed content. [Copy completion](../../internal/executor/restore/stream.go) compares the signature of ACP's real hash and size with the selected signature, restores the version's own mode/mtime, and records the read as the copy's health: an equal signature is healthy and any other damaged, kept as pending until the Session finalizes and published to the Library copy then, without replacing the copy's recorded content. It then records the output as ready. The output retains its read source and stage, but Library association and item/alternative completion wait for successful Session Finalize. A later attempt on the same Media trusts a ready, undamaged output whose fresh `Lstat` still shows a regular file with the recorded size and the version's mode/mtime, without reading its content again; any difference, and every damaged output, falls back to a full content verification that rejects changed bytes. Outputs this Job did not stage keep the content-read adoption rule. Failed physical finalization retains complete bytes without claiming success; a later attempt cannot adopt its own unfinalized output as an unrelated preexisting file. Completion is per item/version, not every version of its File. Metadata restoration may invalidate disposable ACP caches; completed targets are not reread to rebuild caches. Restore does not share Archive's STAGED/submit state machine.
Finalize receives the read/stop cause; native tar unloads in every case, as the
[sequential tar Tape](tape.md#sequential-tar-tape) release rule states. The original read error and physical-release error remain
independently visible.

Read preparation selects exclusively from pending frozen candidates. A read names only its device:
under the attempt lease the loaded medium reports its identity (a Tape's barcode from the configured
`scripts.tape.info` adapter, for LTFS and tar alike, and a Disc's or Volume's filesystem UUID), and that identity
alone must select one pending candidate of the target's kind; an empty identity, an unknown one and an
ambiguous one fail identification. Expected identity/profile always come from
the Job, which resolves that Media record once, requires its identity and profile to equal the
frozen candidate's and passes the read Session only the frozen expectation and the record's name.
Sequential tar reads use logical Tape file/header order. [Media/I/O](media-io.md) owns physical lifetime; [interface contracts](contracts.md#tape-options-and-selection) owns defaults.

Candidate listing reports missing catalog Media explicitly, including its ID; it never silently removes a frozen candidate from the response. Catalog metadata must be restored before that candidate can be used.

### Restore Outcomes

Indexing designates the latest selected version per File by last archive time, then ID, with unknown times last. This candidate is frozen independently of Media order; failure or Ignore does not promote an older version. [Library publication](../../internal/library/restore_result.go) applies these rules only after complete content, version metadata and Media identity verification:

| Situation | Result | Retention and next Media operation |
| --- | --- | --- |
| Candidate; original File has no FileLocation | Reconnect that File | Preserve its organization, tags and Note |
| Any existing binding, or another selected version | New independent File | Frozen logical parent and the next numbered name; only this saved version and evidenced archive dates, no copied tags/Note |
| Output matches Location Ignore | Restored, unlinked | Preserve bytes; disclose before copying; do not bypass Ignore |
| Library association or Job checkpoint fails | Content retained; error reported | Inspect the current output and association before another attempt; no receipt-based repair |
| Complete read mismatches expected bytes with salvage enabled | Recovered with damage | Retain actual bytes/facts, no expected-version or original association |
| Interrupted read | Failed attempt | ACP cleans partial target; no bad-block skip/fill or prefix salvage |

Library publication changes File, FileLocation and tracking in one metadata transaction, then the Job records its state. No permanent Restore receipt is written. If the Job checkpoint fails after Library publication, the error is reported; a subsequent attempt must not infer that an occupied path is its own successful output. A recovered FileLocation records the observation it made without claiming a Location-wide observation. Missing logical parents and occupied paths are association conflicts; an existing recorded original is never stolen.

Restore records individual read/target failures, including failure to read an existing output during
a Media attempt, and continues independent files. Destination authorization, unsafe paths and
cancellation still stop the attempt. So does a read or target failure showing that a device is gone
(`ENODEV`, `ENXIO`, an unavailable read session, an uncertain Tape command, lost Tape ownership or a
busy drive): the attempt stops once that item is recorded, and the remaining copies stay pending
instead of each failing against the lost device. Ten copies in a row failing with an I/O read error
stop the attempt the same way, through the [read failure limit](#scan); a destination failure
neither counts nor resets that run. A copy whose source cannot be resolved (a Volume or Disc Source
inspects every path component; an LTFS Tape looks up the start of a copy without recorded extents)
fails on its own and follows the same rules in read order: a failure showing a lost device stops the
attempt once that copy is recorded, an I/O error counts toward the limit, and any other failure is
the copy's own and neither counts nor resets the run. The start lookups of an LTFS Tape run in manifest path order ahead of every read: a failed lookup counts as above and a successful one resets the run, since the device answered. A Source resolution that succeeds is followed by that copy's read, which resets the run. A stopped attempt reads nothing more, on any Media. A compressed copy whose stored bytes cannot be decoded, with or without `allow_damaged_copies`, is a failed read of that copy like any other: the copy is marked unreadable, as a Scan marks it, it leaves no output, stays pending and another copy is tried; its stored bytes are never saved as is. A decode failure is not an I/O error, so it neither counts toward nor resets the run of failed reads above. Persistence failure stops the feed because outcomes can no
longer be recorded reliably. Draining retains every
accepted result; an attempt with an item failure still reports failure after draining. Reusing an
already verified staged output preserves its damaged flag. A Media session installs finalization
immediately after acquisition, including failures while constructing the pipeline.

Default Restore candidates are healthy and are still validated during transfer; [one Library rule](../../internal/library/position_health.go) defines candidate health for Restore preparation and selection inspection. `allow_damaged_copies`, frozen in the specification and off by default, additionally permits damaged/previously unreadable copies after normal candidates; known missing copies are not candidates. It never relaxes identity/path checks. Results distinguish verified, damaged, unlinked and pending items; merely producing a file is not verified success.

## Scan

[ScanJobService](../../entity/job_scan.proto) owns one SCAN kind, [runner](../../internal/executor/scan/runner.go), manifest and [pipeline](../../internal/executor/scan/pipeline.go) for Location/Library `selections` or one device: a Tape drive, a Disc drive or a Volume's Hard disk, whose whole medium it reads ([Media Scans](#media-scans)). One `LocationSelection` with an empty path selects an entire Location; selected paths and overlapping roots use the same bounded expansion. Only selections all naming one Location give the Job a single Location target. Content acquisition, Preview, validation and publication are stages, not delegated Jobs. The pipeline decides once per scope whether it reads a Location, an Archive's companion originals or a Media, and each of these flows arranges the same steps: enumerate, read content, compare, Preview, then publish or finalize. Source adapters supply access, enumeration, order, leases and identity checks. Ordinary browsing and Refresh remain request-bound reads.

**Reading a source is one core that neither reads the Library nor classifies what it observes.** It enumerates a Media read Session or a Location range, or reads the paths and storage positions the Job chose, under the Job's hash and order policy, and records for each file its path, metadata, storage, SHA-256 and own finding, and how the whole read ended; the per-file and stop rules below belong to the Media. Scan arranges its own steps around it: identifying the source and choosing what to read before it, and comparing the complete observation with what it knew and publishing or keeping the result after it. Before its read a Media Scan consults the Library only for the record its medium's identity selects, so which files it reads depends only on the medium and its [signature cache](media-io.md): Media without one are read completely, and on a Volume a valid cached signature is reused unless the user asks to read everything; a compressed copy's plain cache entry describes its stored bytes, so only the decoding read reuses its decoded hash. After the read, however it ended, one bounded pass compares: a Media Scan relates the complete observation to its Library record, an Archive's companion Scan decides whether its read still returned the archived content, and content equal to the earlier observation keeps its existing signature. Neither enumeration nor the read classifies an entry, so classification counts appear when the comparison runs. A Location range looks up each original when it observes it, to relate the observation to it and to reuse the recorded content of an original whose metadata and native identity are unchanged; the same comparison then reports each original by the content its read returned or reused: unchanged only when its signature, mode and mtime all equal the original's. A forced read of unchanged content and a native replacement with equal content and metadata therefore report unchanged, and an original recorded without content reports changed once its content is known; an original whose content was neither read nor reused, as under KNOWN_ONLY without a valid cache entry, keeps the change its metadata showed.

1. Freeze source bindings into the Job bundle. Location selections keep the registered root and bounded selected scopes; a Media Scan keeps its device and, once it identifies the medium, what it identified.
2. Enumerate real entries in ordered, bounded pages into the existing `entries` manifest. Logical selections expand once across all Locations and skip Files without an original association, as Archive does; physical and logical overlaps share the `(location_id, path)` key. All selected sources finish preparation before content processing or Library publication begins. Location selections prune Ignore, including an explicitly named path; administrator authorization is never bypassed. Media inventory requires fresh physical enumeration, listing the mounted LTFS filesystem ([LTFS reads](tape.md#ltfs-reads)) or complete tar members as appropriate; old Positions cannot stand in for it. Enumeration reports discovered files and bytes but keeps the total explicitly unknown until its manifest is frozen.
3. Acquire content facts under the signature policy below, compare the complete observation, and optionally generate Preview assets in this same pipeline. Preview reaches a row once this attempt has saved the content facts of that row and of every lower manifest row the read covers, so it overlaps reading; a sequential or planned read order releases rows only when the read ends. Preview never reaches the rows the comparison adds, such as the unread entries of an incomplete listing, so its skipped count does not depend on timing. The phase names reading while it runs and `GENERATING_PREVIEWS` once Preview is the only remaining work. A Preview error fails the scope only after reading finishes. A failed read stops Preview before the comparison; cancellation stops Preview before the scope returns.
4. Finalize the physical Media session where applicable, forwarding the read/stop cause. A Tape Scan then loads the extents of the Index LTFS captured at unmount into its result ([LTFS reads](tape.md#ltfs-reads)) before it applies it. Location publication uses the observations already produced by enumeration and content reads; it does not run a second filesystem pass to prove that the source stayed unchanged.
5. Publish a Location Scan's result policy in metadata-only Library batches of at most 1,000 observations, each its own transaction, and record each committed batch's Files and signatures in the Job independently; a Media Scan instead applies its result to the Media's copies ([Media Scans](#media-scans)). Keep detailed results in the paged `entries` table; range descriptions come from the specification and current attempt.

A failed or cancelled Scan read is terminal at every stage; a Media Scan applies what it read before it fails ([below](#media-scans)).
It keeps its observed manifest, processed counters and already published results for inspection;
they never enable another run of that Job. The operator creates a new Scan. A failed Scan does
not assert a frozen total without durable evidence that enumeration finished. Preparation failure
publishes no Library observations. Once content processing begins, failure retains earlier completed
Location publications and the committed batches of the Location it stopped in. Publication moves a
matched File's original in the statement that records its new path and never detaches a File the
manifest keeps, so every File keeps an original at its old or its new path, and the new Scan's
matching continues from what was committed.

### Media Scans

A Media Scan names its device at creation: `ScanJobSpec.target` is the `ReadMediaTarget` Restore reads
with, of kind TAPE, DISC or VOLUME. Creation checks only configuration (a Tape or Disc drive must be a
configured device of its kind; a Hard disk and its Script group are checked when the Scan reads it), and a Media Scan
takes no result policy. The [Media capabilities](media-io.md) of the device's kind decide the rest:
Media without a signature cache, Tapes and Discs, are read completely and take no signature
policy; a Volume takes FORCE_READ, FILL_MISSING (the default) or KNOWN_ONLY, under which a file
without a valid cache entry is not read and is compared by size and mtime alone; and a Tape,
which reads sequentially, cannot generate Previews.

Its Index holds the device, reporting `QUEUED` while it waits, and then identifies the medium the
device holds, which may not be the one the user saw when creating the Scan: a Tape by the barcode
the configured `scripts.tape.info` adapter reports, a Disc by the filesystem UUID the configured `scripts.disc.info` script reports, and a Volume
by the filesystem UUID the configured `scripts.volume.info` script reports for its Hard disk. The identity alone selects the Library record, the only record the Scan reads
before its read. A medium that reports no identity, such as a Disc without a filesystem UUID, cannot be identified; a disc whose label, or a
Volume whose reported profile, differs from the record of its UUID is still that record's medium,
which keeps its recorded profile. The Scan also records the capacity of the medium it read in the identified Media: a Volume's is the size of its mounted filesystem, a Tape's and a Disc's what identification reported; the record applying the Scan creates takes it. A Tape without a record is read with the values the user gives
with its drive (`ReadMediaTarget.profile`, a Tape profile with its format, tar record options and key, from the Tape's profile
in a retained Library export): a format, a tar Tape's record mode and size and key, and optionally
an LTFS Tape's key. Create checks only the values given; the Scan fails after identifying the Tape
and before reading its filesystem when one it needs is missing, and a Tape that has a record ignores
them and logs that it did. A tar Tape's record policy is read as given: one the Tape was not written with fails when its
records are read. The key stays in the Job bundle: the Scan's creation request never returns it, and no log or response carries it. The
Scan writes what it identified (`config.media`: the record ID, zero without a record, the identity
and the profile) before it opens the read Session from it and reads every file the medium lists.
After the read it matches each recorded Position with the entry of its path, adds a vanished entry
for each recorded copy the read did not find, and classifies every entry by its content; mode and
mtime alone never make a change:

| Class | `change` | `finding` |
| --- | --- | --- |
| No record at the path | ADDED | — |
| Signature equal to the record | UNCHANGED | MATCH when read, NOT_CHECKED from a cache entry |
| Other content behind an equal size and mtime: likely damage | CHANGED | MISMATCH |
| Other content with another size or mtime | CHANGED | NOT_CHECKED |
| A compressed copy read as is, because its marker is missing, as on any Disc: stored bytes equal to the recorded stored signature (the entry then takes the record's content, unchanged), other stored bytes behind an equal stored size and mtime, or another size or mtime | UNCHANGED MATCH, CHANGED MISMATCH, or CHANGED NOT_CHECKED | as in the rows above, compared with the stored signature; a copy recorded without one counts as changed. A copy that was not read, as under KNOWN_ONLY, with the recorded stored size and mtime is UNCHANGED UNVERIFIABLE and keeps its record. A moved copy is paired by the stored signature too |
| Without both signatures, as under KNOWN_ONLY without a cache entry or for a record without content: an equal size and mtime count as unchanged | UNCHANGED or CHANGED | UNVERIFIABLE |
| The file's own read failed | UNSPECIFIED | UNREADABLE or MISSING |
| Gone from the medium | REMOVED | — |
| A vanished copy whose recorded signature an added entry has | MOVED | MATCH when read |

Moves pair vanished copies in path order with the first added entry of their signature in path
order, so each copy moves at most once and the rest stay added or vanished. Preview and a Volume's
signature cache are written during the read.

When the read ends and Session Finalize confirms the medium, the same attempt, still holding the
device, [applies](../../internal/executor/scan/apply.go) the result to the Media's copies; it never
creates Library Files. There is no apply step and no `READY` state. For a recorded medium it first
checks each entry against the Library, replaying the transaction's two passes (changes to recorded
copies, then additions) in order: the copy it concerns exists, its observed facts are valid, and a
moved or added path is not held by another copy once the earlier moves and removals have taken
effect. An entry that fails is set aside; each is listed in the Job log with its path and reason,
and the final log line counts them. The rest apply in one Library transaction, on a context the
operator's cancellation does not interrupt. A medium without a record is created with every
readable file as a healthy copy, unless a read that stopped early found no new file; its publication commits in batches, and a failure keeps the
committed batches, so a later Scan of the same medium compares with the copies the new record
holds. The record is named after the medium's identification script's suggested name
(`ScanMedia.name`, which the Job shows as its target name), else its kind's default (a Tape's
barcode; a Disc's or Volume's identity); a Tape's record keeps the key it was read with. For a
recorded medium its capabilities decide what applying does:

| Class | Media that cannot change in place: Tape, Disc | Media that can: Volume |
| --- | --- | --- |
| Added | A new healthy copy | A new healthy copy |
| Unchanged | Records the observed mode and mtime, healthy when read; a copy recorded without content records what the read found | The same |
| Changed: likely damage | Damaged, keeping its record | Damaged, keeping its record |
| Changed: another size or mtime | Damaged, keeping its record | A pending difference that keeps its record and placement, with what the read found in its health detail |
| Unreadable | Unreadable, keeping its record | The same |
| Gone | Missing, keeping its record | A pending difference that keeps its record |
| Moved | Takes its new path and placement, healthy when read | The same |
| Unread, after an incomplete read | Kept as it was | The same |

A copy whose content came from a cache entry, or that the read could not compare, keeps its
health, except that a pending difference found unchanged or moved is cleared. A changed copy whose
observation the Library refuses, such as one that is no longer a regular file, has no content to
take and is marked damaged instead of pending. A copy marked damaged, missing or unreadable, and a pending difference, keeps its whole
record, placement included; an unchanged copy takes the placement the read observed, except that
an LTFS Scan without a captured Index observes no extents, so the copy keeps the extents its record
holds. A recorded signature is never replaced by bytes a read found until the user takes a pending
difference's current content.

A pending difference waits on its copy: `POSITION_HEALTH_PENDING_CHANGED` with a
`PositionObservation` of the read's signature, size, mode, mtime, stored size and storage in its
health detail, or `POSITION_HEALTH_PENDING_VANISHED`. It is neither a Restore candidate nor counted
toward a [Target Media count](#target-media-count). A later Scan classifies every Volume copy by
what it finds, whatever its health: a copy found unchanged or moved clears a pending difference, read or answered from a signature cache entry, a still-changed one
refreshes what was found, and a copy resolved as damaged or missing that is still changed in size or
modification time, or still gone, becomes a pending difference again, which is how a user takes an
edit an earlier Scan marked damaged.
`MediaService.ListPositions` with `health` lists a Media's copies by health in path order, and
`MediaService.ResolveDifferences` resolves a Media's pending differences with one choice per kind:
`changed` takes the current content as a healthy copy or marks the copies damaged, and `vanished`
removes their records or marks them missing. An unspecified choice leaves that kind pending, and a
request needs at least one. A Media without pending copies of the chosen kinds changes nothing;
marking copies damaged or missing changes only their health, while taking current content or
removing records also rebuilds the Media's directory index, version coverage and written bytes. The
resolution applies in one Library transaction through the same
Scan application and keeps the check time and Job of the read that found each difference.

Original enrichment and publication query only manifest paths in bounded batches. Explicit physical
ranges establish absence; logical selections and an empty manifest never imply whole-Location
coverage. Matching claims existing exact paths before relocation rules. It retains only selected
old File IDs and eligible detached IDs, then reads their current facts in global File ID order for
the shared path, signature and native-identity rounds. These scalar IDs scale with the matching
scope; paths, content and tracking rows stay in their existing paged stores.

| Signature policy | Content reads |
| --- | --- |
| KNOWN_ONLY | Reuse applicable observations or ACP's cache-only read; cache misses remain unsigned, with no hash fallback |
| FILL_MISSING | Reuse first, then hash unknown or changed ordinary files through ACP |
| FORCE_READ | Read every selected ordinary file; cached facts cannot substitute |

The Job's frozen optional `write_signature_cache` selects whether a content read also refreshes ACP's signature cache; unset refreshes. False selects the non-refreshing form of the same policy, so FILL_MISSING Volume reads still reuse cache entries. Media without a signature cache, Tapes and Discs, are read completely and given no cache entry. Archive freezes the same choice in its `ArchiveJobSpec`, copies with or without refresh accordingly and passes it to its companion Scan; Restore always reads, hashes and refreshes, and freezes two optional choices in its `RestoreJobSpec`: `write_source_signature_cache` for the Media files it reads and `write_target_signature_cache` for restored files. Unset writes; each false turns off ACP's refresh on that device alone. The source side refreshes only on Media with a signature cache, Volumes, so a Restore never changes an LTFS Tape, whose Index the metadata write would rewrite, or a Disc.

Valid cached SHA-256/size facts do not replace opaque YATM signatures. Matching prior content retains its existing signature. Reuse requires applicable metadata and binding/native evidence; metadata-preserving changes require FORCE_READ. Cache read failures never silently turn KNOWN_ONLY into hashing. A Scan records what its reads return under the supported single-operator content-stability model; it does not implement snapshot or drift-detection semantics.

Indexing resolves and stores each selected native source path once; the content phase reads that stored path without re-resolving it or comparing before/after metadata. A Media content endpoint has no native path or filesystem signature cache: its transient reference binds the recorded Media path and storage facts when the page is submitted. Sequential Media still cannot supply native Preview inputs. The phase submits caller-owned items to ACP one `read_batch`-sized manifest page at a time, and its results callback only starts a write: it performs no I/O and never waits for a database write, so the one place it waits is a busy writer. ACP owns the result queue and the batch, and the shared [result writer](../../internal/executor/result_writer.go) persists each batch the engine hands over through at most eight concurrent write goroutines and records the first write error once; that error stops the feed and fails the phase, and the drain before the phase returns persists everything the callback accepted. Original files and every Media kind persist per-file findings and continue under every result policy; a lost device, a tar member its Session cannot read past, or the I/O failure limit below stops the scope. `read_batch` is the manifest page, and `read_buffer_max`, `write_buffer_max`, `write_batch_size` and `flush_interval_ms` are ACP's read buffer, result queue, result batch and result flush interval, so the engine owns the queue and the delivery cadence while the runner owns persistence.

| Result policy | Publication boundary |
| --- | --- |
| REPORT_ONLY | Retain results without admitting Files or replacing inventory; requested derivative assets may be generated |
| PUBLISH_ORIGINALS | Publish the observations produced for each selected Location range; a failure other than one file's read stops later Locations |

A Media Scan has no result policy; it applies its result. Applying stores the
[stored size](library.md#archive-inventory) the read observed for every copy it adds, moves or keeps
with unchanged content, or none for a copy stored as is, and permits unsigned content. A genuinely
empty observed range can remove original references, or, through a resolved pending difference,
inventory Positions, never File organization or saved history. Location publication covers the manifest observations directly; it does not omit entries
because a later `stat` differs.

An original file that cannot be read, because it is missing, denied or returns an I/O error from
its content or its signature cache, records a `MISSING` or `UNREADABLE` finding with the error and
the Job log line, and the Scan continues. Original files have no device whose failure would
describe other files, so every such failure is the file's own. Publication skips that file and
keeps its existing original, including the old path of a File whose tracking evidence relates it
to the unreadable path; the Job completes with the count in its progress, and a later Scan
observes the file again. A directory that cannot be listed still fails preparation, because its
absent entries cannot be told from removed ones. Any other failure, such as a result write error
or cancellation, stops later Locations, while earlier published Locations and the committed
publication batches of the current one remain; the failed Scan is terminal, and a new Scan covers
the full selection again, including the Locations that already published.

On every Media kind (Volume and Tape, tar and LTFS alike) a file's read failure is that file's
own, except a tar member failure that ends its Session (below): EIO, a Tape medium error, a missing file, a permission error, a short read or an unreadable
signature cache, a modification time the Scan cannot represent, including a failing `stat` while the
source is resolved or an error of the signature entry read while the Media is listed, records a `MISSING` or
`UNREADABLE` finding with the error and the Job log line, and the Scan continues. Applying records
that finding as the health of a recorded copy, which keeps its prior facts, and adds no copy for a
new path; an Archive's companion Scan reports a failed read as changed: the read returned no content
equal to what the Job knew. `ENODEV`, `ENXIO`, an unavailable read session, an uncertain Tape command,
lost Tape ownership and a busy drive remain device errors that stop the read: a Media Scan applies
what it read as an incomplete result (below), and an original-file Scan
stops the scope. A content endpoint (tar) member whose read fails in a way that is not settled for
its member also stops a Media Scan's read, because its Session cannot serve a later member: the
member keeps its own `UNREADABLE` finding, the members the read never started stay unread, and
the Scan applies what it read as an incomplete result like any other device stop, whether or not a
later member was queued. A Media listing follows the same rule: an I/O error on one directory it opens or
lists, or on a child it cannot stat, with the device still present, is that entry's own failure.
The listing logs the path and the error, skips the directory with everything below it or the child,
and goes on, and the files it did list are read as usual. An I/O error that stops the listing otherwise, a tar inventory read error
included, is handled like a device error; a directory that cannot be listed for any other reason
fails the read and leaves the Library as it was. A tar read Session continues after a member's medium error by locating the next member,
and stops when it cannot; the [Tape](tape.md) rule owns that, and ACP keeps the stream because the
Session marks such a failure as settled.

EIO cannot tell a bad sector from a lost device, so a read also stops once ten files in a row fail
with an I/O error, EIO or a Tape medium error, with no successful read between them (the
[read failure limit](../../internal/executor/read_failures.go)). Files count in the order they are handed to ACP, whatever
order their results arrive in; a Media listing counts its entries in listing order in one run of its own,
a file listed without an error resetting it; a missing file or a permission error neither counts nor resets the
run, and a file whose content was read resets it even when the content does not match. The file that reaches the limit keeps its finding; files ACP had
accepted but not started receive the limit as their result and stay unchecked, original files
included. The stop is handled like a lost device: a Media Scan keeps its incomplete result, and an
original-file Scan stops later Locations. The limit
is fixed and applies to original files and to every Media kind, in Scan, Restore and Archive.

Because a vanished device would make every remaining file fail like damage, Session Finalize confirms
the Media is still present before its result counts: a [Volume](media-io.md#volume), a Disc
and LTFS require their unmount scripts to succeed, and
a raw tar read observes a lost drive as a failed Tape command. A failed check fails
Finalize, which withholds the result, including the per-file findings of that read, and fails the
Job. The I/O failure limit stops a read early but leaves this check to Finalize.

A Media Scan whose read a device error, an unsettled endpoint member failure, the read failure limit,
an operator cancellation or server shutdown stopped still compares what it read, as a complete read
would, and finalizes its Session with the stop cause. When Finalize confirms the medium, the Scan
applies that incomplete result, records its checkpoint as `COMPLETED` and then fails with the stop
cause as its error, so the Job is `FAILED` while what it read is recorded. The files and recorded copies the read did not reach are unread: they have no change
and no finding. When the listing itself stopped, or skipped an entry, a recorded copy it did not list is unread, not
gone, and a file it listed but did not read is unread too. A listing skips an entry it cannot read
because of an I/O error and continues; it stops on a device error, on an error that is not an I/O
error, or after the read failure limit. A listing that skipped an entry still reads the files it
listed and finalizes normally; a listing that stopped skips the content read. Each skipped entry,
including the one at which the listing stopped, is an unread entry of the result at its path, with the
error as its detail, whether or not the medium has a record, so the result is incomplete when the
listing skipped or stopped at any entry or a recorded copy was left unread. A listing that stops without a skipped entry of its own, at a file that already has its row or inside the Backend's walker, adds an unread entry at the listing root `.` with the stop's error as its detail. The skipped entries have
no record, so `unread_count` can be 0 while the result is incomplete. `GetScanJobProgressResponse` reports
`incomplete` and `unread_count`, the recorded copies among the unread entries, once the Scan has applied its result. The copies the read
did not reach keep their records and health. An unread file the medium's record does not hold is
never added, also when applying creates the record. A Preview failure, or a stop while Preview
finishes, comes after a complete comparison, so the result is applied the same way before it fails
the Scan. A failed Finalize, a directory that cannot be listed for a reason other than an I/O error,
a failed comparison and every other error fail the Scan without applying anything.

Tar inventory can omit the incomplete last member of a filemark-terminated capacity/EW archive
while retaining complete later Tape files. This framing support is not an interrupted-write recovery workflow. A
complete inventory can therefore report its old Position vanished. Session finalization failure
and a read failure other than a stop that keeps the incomplete result apply nothing, preserving the
Library. Unread files receive no
invented finding; raw command uncertainty or lost access ownership stops the read without changing
per-file findings. Whole-Media unavailability is not per-file corruption. Library and Job commits remain separate, with errors
reported directly.

Content endpoints retain whether their Open was actually entered, independently of read ordering.
An ACP stop cause propagated to an unopened endpoint is attempt unavailability, not that member's
missing/unreadable finding. Its check timestamp and pending content work remain unchanged.
Restore uses the same rule for unopened copy candidates, preserving PENDING without manufacturing
copy-health observations.

Optional ordering in a Media Scan plans its complete content read once, using the same disposable
[execution index](read-planning.md#software-read-ordering) as Restore. Submission pages only deliver
the fixed ranks; they neither replan nor wait for per-page source acknowledgements. The inventory
walk before it keeps sequential discovery, and absent providers retain the ordinary keyset stream.
Cancellation and an ACP stop end submission through Submit; the existing Close/Wait path
drains accepted work before Session finalization.

Scan uses the same append-only `jobs/<id>/job.log` and public log reader as Archive and Restore. Logs are retained until Job deletion without disk rotation or a size limit; bounded log reads do not bound retained disk usage. Logs record phase and source-range boundaries, read outcomes, Preview starts/results and summary counts with duration; high-frequency progress events remain counters rather than log lines. Per-file completion does not imply that the source range has been published.

The Location walker reads at most 256 directory entries per call and rejects traversal beyond 256 directory levels; its recursive implementation can therefore retain at most one open directory handle per allowed level. Manifest traversal, matching and publication use 256-row ordered pages. Public Scan result queries return at most 1,000 rows per request. These are structural bounds, not a fixed RSS guarantee: the per-Job SQLite manifest and its journal still scale with the number of observed entries, while callers must replace result windows rather than retain the whole manifest.

Media Scan findings distinguish match, likely damage, missing, unreadable and content not compared.
A per-file issue permits continued reading (EIO included, on every Media kind); a device error or a
cancellation stops the read with an incomplete result that is applied before the Job fails. Session
finalization failure withholds the result. A recorded signature is never replaced by damaged bytes
unless the user takes a pending difference's current content. A Media Scan reads its device as soon
as it holds it and releases it after applying its result.
Sequential sources do not support Preview or implicit Restore/staging.

Location analysis is the original-publication configuration of Scan, and integrity checking is a
Media Scan that reads every file; [copy health](library.md#copy-health) remains independent of
inventory and accessibility. Neither is a separate runner or Job kind.

Preview is optional and off by default. Its policy selects missing-only generation or forced regeneration of all identified content. KNOWN_ONLY without a usable identity skips generation and counts it. Generator failures are per-item findings, not a rollback of otherwise valid scanning. Asset addressing and validity belong to [Preview storage](preview.md).

## Calibration

[CalibrationJobService](../../entity/job_calibration.proto) owns the CALIBRATION kind and its
[runner](../../internal/executor/calibration/runner.go). The specification names the device and
whether to write test data first (`write_test_data`). Create validates it, builds the
bundle (the frozen specification, the fitted parameters, with the measured moves appended to `moves.jsonl` in the Job directory) and runs the
Job's only attempt at once, like a Volume Scan: `PREPARING` to `COMPLETED`, or `FAILED` with its
reason. There is no `READY` state, Media step, GetCreation or retry. The Job's target name is the
device.

1. `PREPARING_MEDIA`: take the drive's attempt lease through the Executor (`QUEUED` while waiting)
   and open the native SG path tar uses, loading the cartridge first as tar work does; LTFS is never
   mounted and no Tape script runs.
   - Without `write_test_data`, consult neither the Library nor the cartridge's contents. For
     another partition than zero the Job first locates its beginning, where the sequence starts.
   - With `write_test_data`, identify the cartridge through the configured `scripts.tape.info` script before
     the drive is opened, and refuse a cartridge whose identity is registered Media (FORMAT's check)
     or that cannot be identified; examine nothing else. FORMAT's preparation and initialization establish a
     single partition at the beginning of tape, then zero records with drive compression off and
     the default tar record policy overwrite it. After each 4 GiB the stream is synchronized, the
     descriptor is reopened and the drive's wrap report is read; writing continues at the reported
     end of data until it shows wraps 0 and 1 complete. No Media is created, no barcode is
     written, and nothing erases or reformats the cartridge afterwards.

   The position source is the wrap endpoint map read planning uses; the recorded density must be
   reported and have built-in geometry. The Job works in the partition holding the most wraps
   (partition zero of a tar cartridge, the data partition of an LTFS one), whose wraps must be
   contiguous and begin on a forward wrap; its first two wraps must be complete, or the Job fails
   stating the bytes two wraps need on this cartridge.
2. `CALIBRATING`: run the fixed [sequence](../../internal/executor/calibration/sequence.go). Each
   target wrap and span fraction becomes a logical object by linear interpolation inside that
   wrap's endpoint interval (wrap 0 forward, wrap 1 reverse); one LOCATE is timed on a monotonic
   clock and READ POSITION must then equal the target. A move under 0.3 seconds did not move the
   tape, which the sequence never expects, and fails the Job. Each move except the first, which
   leaves the load point, is persisted as it completes; cancellation is honoured between moves.
3. Fit the terms; moves that do not fit the model fail the Job. The streaming distance and read
   rate are measured in spans and converted to bytes with the recorded density's nominal native
   capacity per wrap from the [built-in density table](../../internal/settings/device_builtin.go).
   Every failure message says what the operator can do next.
4. Unload through the tar finish path and time the unload. A failure or cancellation after the
   load also unloads, untimed, as failed tar work does; a registered cartridge refused for test
   data stays loaded.
5. Replace the Device settings set with the same density code for this device, or add one, through
   the settings group's validated save, then complete the Job. The Job log records each move, the
   fitted terms and the largest residual.

[Read planning](read-planning.md#calibrated-parameters) owns how the stored fields are derived.
Deleting the Job removes only its bundle; stored parameters stay.

## Original Matching

[Matching](../../internal/executor/observation/matching.go) runs ordered rounds over the current complete selection: path → available signature → native identity. Scan, live Archive preparation and explicit Add to Library share [one entry point](../../internal/executor/identity_match.go) and its candidate rule; one observation-store contract covers durable Scan entries, disposable Archive observations and an in-memory store for an explicit admission. Each caller supplies its own scoped observations; consumer tests verify that assignments cannot cross the admitted Location. Candidates come only from the unassigned observations' evidence: the originals at their paths, this Location's originals with their signatures, and Files whose native evidence names them. A File whose original belongs to another Location is never a candidate, and one whose original is still present at an unobserved path keeps it; an observed or positively absent path releases it. Old File IDs and new paths are ordered; later rounds never override earlier matches. Matching does not hash. Unmatched entries become Files or join an unbound File at their Library path ([Library](library.md#registered-originals)); occupied paths preserve their File without retaining invalid content facts.

Before reading content, an unmatched Scan observation whose native identity names an original with the same size, mode and mtime reuses that original's recorded hash and signature unless the policy is FORCE_READ, so a rename or move is not read again; the signature round then assigns the identity. Cross-Location reassociation requires a removed old binding and native evidence of the same filesystem. Unavailable Locations and unobserved ranges cannot lose bindings to another analysis. Native tracking keys are derived from existing stat observations and published with originals; matching never reads or writes tracking xattrs. Matching is organization continuity, not proof of move versus copy-and-delete.

## Progress and Estimates

Progress is stage-local rather than a false whole-Job percentage. One decision in the shared [stage helper](../../internal/executor/stage_progress.go) answers what a phase may display: phases `PROCESSING_CONTENT`, `GENERATING_PREVIEWS`, `COPYING_TO_MEDIA` and `COPYING_FROM_MEDIA` may show a percentage and an estimate, `COMPLETED` may show a percentage, and every other phase reports counters alone. Content acquisition opens its window once per attempt from the durable manifest — the active scope's denominator and its already completed work — and ACP work events advance it from there; Preview uses its attempt's own completions over the manifest's denominator because a successful Preview is never stored per entry, and validation, waiting and publication name their phase without inventing a denominator. A new Location Scan Job builds fresh observations and progress; it does not resume a failed or cancelled Scan. Completion reports the non-removed manifest total.

All typed Job progress replies include the shared `StageProgress` contract: a window identity, phase, work unit, processed amount, optional total/rate, and explicit ETA state. `total` is present only where the phase's rule allows a ratio, so a phase with no denominator cannot become a false percentage even when the Job's business total is known; those phases report the manifest's cumulative counters in `Progress.total_*` and never re-query them per request. A Scan counts its manifest once when a phase that reports these counters starts, and its own work path advances them as discovery and comparison write rows; a reopened idle runner counts its unchanging manifest once. Scan result counters — entries per change and finding, non-removed bytes and failed Previews — follow the same rule: an attempt counts them before its first write and every manifest write it makes advances them. The Restore result summary — verified, damaged, unlinked and pending items — is counted before indexing's output preparation and before each Media attempt, and every item checkpoint advances it. The runner locks phase and range observation while assembling the snapshot; the reply keeps that phase, and the attempt supplies one only while the runner reports none, before its first transition and during settlement; clients use that snapshot's phase rather than combining it with independently refreshed catalog state. Scan read and Preview windows refer to the active source scope, while existing business counters retain their own cumulative meaning. Attempt, phase and source changes discard old samples. Zero-byte copy workloads use item counts instead of a false byte percentage, and a zero-byte content scope does the same.

The bounded [stage helper](../../internal/executor/stage_progress.go) uses wall-clock throughput, minimum five-second sampling windows and EWMA smoothing (0.25). Three productive windows are required; Preview also requires three actual decoder-start/completion observations. Samples come from work rather than from polling: Scan read, Archive write and Restore read sample the one-second ACP progress event that already advances their counters, and Preview samples decoder completions, while a progress request only reads the recorded window without recording a sample. Cache hits and joined content-addressed work never become generation samples. Preview measures decoder items: its work unit is never the bytes of the content whose previews settled. When its phase starts, after every content fact is known, Preview streams ordered content groups and reads existing manifests to classify its remaining unique generation workload without hashing or invoking a decoder; content the attempt already generated while overlapping earlier stages counts as completed work, not as remaining work; only one group is retained, and SQL does not grow per row. Runtime disabling makes its workload unknown. Estimates exclude later stages and remain `ESTIMATING` until their own denominator and samples are meaningful. A gap longer than the greater of 30 seconds or three observed average completion intervals invalidates the rate; three productive windows restore it, and because the work path observes that gap, a stalled stage is still detected while no card is visible. A merely slower-than-average file no longer repeatedly removes the ETA. Waiting, validation, publication and finalization expose `NOT_APPLICABLE`, never a fabricated remaining time.

## Manifest Paging

Every Job manifest listing shares one page request: a bounded `limit`, an order key cursor, an `order` direction, an `offset`, and an optional total. The listing defines one order key and applies the same clauses in every case; a cursor restricts the sequence to rows beyond that key in the requested direction, an offset addresses a position in the filtered sequence, and the two combine without a separate jump mode. A page reads one sentinel row to report `has_more`, and continuous paging uses the cursor so a page never re-walks the rows it skips; `offset` is only how a client anchors a jump to a position it has not loaded. `include_total` additionally reports the filtered result-set size, which is the height a client needs to present the manifest as one list; a request without it issues no count. Scan orders by entry ID, Archive by the frozen logical target path, and Restore Media by Media ID; Restore Files orders by the composite `(media_id, id)` and carries an index for it, so one sequence spans every required Media.

## Location File Operations

Ordinary mutations use the shared [organization engine](library.md#shared-organization-interface), not Jobs. Library edits, browsing, annotation and manual original relocation also remain request-bound. Initial whole-Location collection uses Scan with KNOWN_ONLY and PUBLISH_ORIGINALS.
