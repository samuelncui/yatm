# Archive

What the Archive Job kind decides: how a selection becomes an item manifest, how one Media operation copies and publishes it, and the optional target Media count. [Jobs](jobs.md) owns the lifecycle, Media admission and result writer every kind shares.

[Archive indexing](../../internal/executor/archive/init.go) expands registered Library/Location `selections` and records each selected File and target in a durable [item manifest](../../internal/executor/archive/item.go). `target_path` is immutable input identity and unique for deduplication. `media_path` is empty while pending; only the transfer engine's actual successful relative target populates it, with a compressed LTFS, Volume or Disc copy's [suffix](media-io.md#compressed-streams). Indexes on `(status, target_path)` and `(status, media_path)` serve copying and finalization respectively. A Job that [closes a Media series](#closing-a-media-series) has parity shards as items instead. Staging is on each item row, with no separate staging table. The v0.1.x migrator writes historical items directly into their frozen manifest. The Archive manifest listing orders by the frozen logical target path under the shared [paging request](jobs.md#manifest-paging).

[Selected input](../../internal/executor/location_selections.go) combines Library visibility with live Location roots and observed file facts. Location files need neither a File ID nor prior Analyze; the shared admission path creates or updates their associations. Bounded expansion applies Ignore, including an explicitly named path, and deduplicates overlapping selections during preparation; administrator authorization is never bypassed. Library selections use recorded associations and are independent of Location Ignore. Indexing records the File identity, its current content facts, and the Library-root-relative target path, including when selected through Location browsing. A selected directory may include Files without an original association; these are omitted from the prepared manifest. Preparation fails if no eligible regular Files remain. Later logical edits do not change a prepared target. [Content capture](../../internal/executor/content.go) reads original associations and validates Locations in bounded batches, observes each eligible original once without reading its content. Content facts that are not already recorded stay unknown until the copy reads the file; preparation never reads an original only to hash it. The existing Archive manifest rejects conflicting targets and removes repeated selections before capture, including overlaps across batches; completed batches are recorded before proceeding. Capture preserves selection order and shares the admission path used by individual original reads. Copying resolves the selected File's current original once; the actual transfer result owns the archived bytes and publication facts. Failure to observe an associated original is an error, not an automatic Restore request. [Selection inspection](jobs.md#location-observation-and-tracking) is a review, not the executable manifest.

[Live preparation](../../internal/executor/selection_stage.go) uses a disposable selection database for bounded observations, directory references and matching evidence. The matcher completes path, signature and native-identity rounds in order. The selection then publishes in the same bounded Library batches as a [Location Scan](scan.md); a failed preparation keeps the committed batches, and a new Archive's matching continues from them. Its observed File IDs and content facts enter the Archive `items` manifest; the temporary database is closed and removed after preparation. Preparation does not repeat filesystem observations to prove that the selected source stayed unchanged.

An optional companion [Scan with Preview](scan.md#preview) enabled starts only after the Archive Job completes, from the item paths and the content facts its copies read; submission records those facts on each item because the copy result itself is dropped. The companion's own signature policy is KNOWN_ONLY with REPORT_ONLY results, or FORCE_READ when `force_rehash` was requested; it follows the Archive's `WriteSignatureCache` choice. While items remain pending for another Media, the companion waits. It never independently re-admits the same live roots. Progress exposes its Job ID or separate creation error; Preview failure does not undo the completed Archive, nor does a companion failure undo Archive preparation or copying; there is no cross-Job transaction or compensation. That companion is a Job of its own: its preparation is not retried in place, and a new Scan repeats the complete selection.

One [Media operation](../../internal/executor/archive/media.go) proceeds in this order:

1. Acquire the target's exclusive attempt lease, resolve its Media record once and decide FORMAT/APPEND eligibility under [Media admission](media-io.md#session-boundary), then create the typed Write Session from the resolved target and registered Media.
2. Submit PENDING items to the transfer engine in target order, one bounded manifest page per submission.
   Each item uses the current original Location's read mode; Archive does not regroup files by Location because that would change Media order and the prefix that fits on a full target.
3. Persist each successful transfer result as STAGED immediately, including the actual Media path, hash, size, stored size, mode, times and any target-provided provisional storage position. The Archive records the bytes the engine transferred instead of running a second source-stability policy.
4. Call Write Finalize exactly once after the transfer run returns, passing the error that stopped the stream, plus a no-space outcome of a file, and using a cleanup context without the original deadline. A file's own failure joins the copy cause only after Finalize, so it never interrupts the stream, and the attempt then reports the first failed file as its reason. Combine any newly returned write stop with the copy cause; keep physical-finalization errors independently observable.
5. Reconcile staged positions against the completed Media result in the existing path-update pass. On normal completion, a capacity/EW stop, cancellation or an independent failure, tar excludes members whose last byte lies beyond its accepted records; LTFS retains its captured Index reconciliation. Publish only backend-verified STAGED items with `CommitMedia`. `CommitMedia` commits in batches; create or reuse each selected File's version from the actual transferred facts in the same batch transaction as its Position (the [recovery boundary](persistence.md#recovery-boundary) owns what a failure keeps and how the next Media attempt copies again); when those facts match the earlier observation, preserve its opaque signature. Raw inputs already have per-Job File associations; no later signature-based File merge or binding occurs.
6. Mark published items SUBMITTED with their Media ID; complete the Job when nothing remains pending. Return copy/finalization/publication errors after retaining eligible successes.

The [result stream](../../internal/executor/archive/stream.go) validates completed copy facts and hands them to the shared [result writer](jobs.md#result-writer), under its terminal-error rule; a result no durable row can express, such as a target that refused its file, is instead a per-item outcome the attempt reports while it keeps the item PENDING. STAGED is a candidate result, not durable archive success. Initialization resets leftover unsubmitted STAGED items to PENDING; resetting also clears Media path and result. Only submitted files count toward durable progress, historical speed, ETA, and [`media.jsonl`](jobs.md#mediajsonl); verified zero-byte files count too.

The Archive runner normalizes transfer and operating-system no-space errors before Finalize; the normalization retains the original error chain, including joined write, close
and temporary-output cleanup failures. The failed item stays PENDING without a staged copy result.

A failed original fails only its own file, which stays PENDING, and writing continues; the transfer engine tags a
source failure with `transfer.ErrSourceRead` even where it reports it as the target's error. An original
that is missing, no longer associated or not permitted when its turn comes fails its file before the engine
sees it and takes its place in the same read order. An unavailable Location stops the attempt, because every
original in it would fail, and so does a lost device. A successful
original read resets the [read failure](jobs.md#read-failures) run. Ten
originals in a row failing with an I/O error stop the attempt through the
read failure limit. A failed Media write instead ends writing to that Media: an I/O error,
a read-only target or any other target failure stops the attempt once its item is recorded, and
the Job returns to READY with the reason while the confirmed files are published as for any stop.
A target that refuses only the file's own name (an existing or aliasing name, or a name too long
or not representable on the target) or cannot hold its [metadata](media-io.md#transfer-and-integrity) fails only
that file, and no space follows the capacity rule below.

The first file that does not fit ends writing to that Media and is not read. Later items, including
smaller ones that would fit in the remaining space, are not attempted and stay PENDING for another
explicit Media choice. This is deliberate: files of one directory usually belong together, and filling
leftover space with later files would spread such a group over more Tapes than necessary for a Restore.

An error or operator cancellation [returns the Job to READY](jobs.md#shared-lifecycle); another explicit load-Media operation processes the remaining items.

A FORMAT that publishes no file registers no Media, Job property or report, except a [Media series member](#media-series-writes); the stop reason and remaining work stay in `READY`.

[Media finalization](media-io.md) defines which candidates survive normal completion, cancellation, target-full conditions, or validation failure; a sequential [tar Tape](tape-formats.md#sequential-tar-tape) and a [Disc burn](media-io.md#disc) add their own rules. Archive creates no directory of its own on Media; each file takes its target path, numbered by the [naming function](contracts.md#numbered-names) when the Media already holds the name.

On a Volume, when the Media refuses a file while [compressed-copy reservations](media-io.md#volume) are still open, the [stream](../../internal/executor/archive/stream.go) hands over the files admitted so far without stopping, waits until those copies have settled (a copy that ends without its encoder closing returns its whole reservation when its result arrives), and offers the refused file again; it stops the Media only when no reservation is open.

With a Disc's read-back, [the read-back loop](../../internal/executor/archive/read_back.go) reads each staged file through its `Source`, with the storage facts its transfer reported, in Media path order, as a hash-only transfer run that reads every file in full, and keeps a file only when its size and SHA-256 equal the transferred ones, returning the rest to pending. A compressed copy is decoded for that comparison and its stored bytes must also have the stored signature recorded at the copy. Failures follow the [read failure rules](jobs.md#read-failures): a failure that shows the device is gone, or ten I/O failures in a row, stops the read-back, and the files it did not read, which are still staged, return to pending, including the files of a page the engine rejected. After an engine hard stop, which can lose the results of files already read, every staged file returns to pending. A file whose path the Session cannot resolve (a Disc Source inspects every path component) follows the same rules in read order; either way, that file alone returns to pending. A copy whose stored bytes do not decode is unconfirmed like any other mismatch and, as in Restore and Scan, does not count toward or reset that run; a file whose content was read but differs resets it. Kept files are published with a Healthy check at the time the read-back ended.

## Media Series Writes

A FORMAT target may name an open [Media series](media-series.md#writing-members), whose next member the
new Media becomes; an APPEND to a member continues it and names none. Both take the same steps as any
other write, with [one addition](../../internal/executor/archive/member.go) that holds the series,
writes the parity area and keeps the local data shards equal to the Media. [Media
series](media-series.md) owns the layout, the parity computation and the failure rules.

A new member proceeds in this order:

1. Hold the series until the attempt ends. A second Job is refused at once and told which one writes.
2. Refuse what needs no device to refuse: a closed series or one whose
   [closing](media-series.md#closing-a-series) lets it take no more data, a scratch directory that is not
   configured or missing, and a first file that no member takes. With a target Media count the first file is
   the first one that has not reached it.
3. Seal the previous member and wait for the parity group that completes, in the phase
   `WAITING_FOR_PARITY`, without a device.
4. Check the space of the data-shard directory, then open the Write Session with the facts of the Media
   header and the parity shards. Their file lists stream from the Library's Positions in pages of 1,000.
   `WRITING_PARITY` counts the payload bytes of the parity area.
5. Record the member with its parity shards in one transaction once they are safe on the Media, which is
   in Finalize for LTFS and Disc. A cancellation does not stop this step. The local copies of the parity
   shards go afterwards.
6. Copy the files one at a time and Finalize as usual.

An APPEND holds the series and opens the local data shards once the Backend has identified the Media,
before the Media changes. It refuses a member that is sealed, lost or a closing Media, with the reason.

After Finalize and a Disc's read-back, the Job settles the member before it publishes anything:

- With a file to publish, it cuts the local data shards to the length the Media kept, syncs them and
  records the data object, sealed in the same write when the Media or the data area has no space left.
  The files are published after that.
- Without one, it records no data object and cuts the local data shards back to their recorded length. A
  full Media or data area still seals the member. A new member stays registered.
- When the local data shards cannot be written or recorded, nothing is published and every file returns
  to pending.

Each new member is compared with the others, and the Job log warns about another Media kind, about an
unencrypted Media beside encrypted Tapes and about a capacity unlike the one the shard size assumes.

Progress names the [default series](media-series.md#writing-members) of the next new Media while the Job
waits for one. A service restart takes the newest Media that holds an item as the last one written.

### Closing a Media Series

An Archive specification with `close_series_id` [closes a series](media-series.md#closing-a-series)
instead of archiving files. It takes no selection, target Media count or Preview, and creating it is
refused for a closed series, for one without a data member and while another such Job is neither
completed nor failed.

[Its items](../../internal/executor/archive/closing.go) are the parity shards that no Media holds, each
with its group, index, closing Media and payload size, ordered by closing Media and group, without a
file. Until closing begins they describe the series as it was: each write derives them again from the
Library, so a data member written in between changes them, and another Job, created after the first one
was deleted, has only what is still missing.

Each Media operation takes a FORMAT target of any kind that names no series, and writes the lowest
closing Media that is missing. It seals the last data member, computes what is not computed yet in the
phase `COMPUTING_PARITY` without a device, writes the Media header and that closing Media's parity
shards, and registers the Media as a sealed member. Its items are submitted once the Library holds them,
also when the operation then fails. The operation after which nothing is missing closes the series and
completes the Job. An operation or an indexing that finds nothing left to write does the same without a
Media.

## Target Media Count

`ArchiveJobSpec.target_media_count` is optional and frozen with the Job; Recreate returns it. Absent keeps every rule above unchanged, including copying duplicate content twice. Present must be at least 1; zero is invalid input. The count of a content is the Library's [Media count](library.md#archive-inventory). Only content matched by a known, confirmed signature is ever skipped: the signature content capture already returns for the observed original, never one read for the purpose. Content unknown before its copy is copied normally.

After content capture, [preparation](../../internal/executor/archive/library.go) leaves an item whose content already has at least N Media out of the manifest and counts it as skipped because the target Media count was reached; repeated selections of a left-out target stay deduplicated. If no item remains, preparation fails with a reason saying every selected file already reaches the target. Selection inspection with a target reports the same count from recorded facts without admission; a live Location entry counts only while its observed size and modification time match its recorded original.

During a Media operation, [the copy source](../../internal/executor/archive/stream.go) reads the page's Media counts once and, before an item with a known signature is handed to the transfer engine, leaves it out when the chosen Media already holds that content (a Catalog Position or a known-content copy this attempt handed over) or when its count already reaches N. Copies this Job published on earlier Media are Catalog Positions and count. Left-out items consume no Media space and do not end the target prefix. After publication, [settlement](../../internal/executor/archive/media.go) re-evaluates them against the Catalog, which now includes this attempt's copies: an item whose content the chosen Media holds is skipped as already on this Media, one whose count reaches N as target reached, and any other item, for example one whose matching copy was not published, stays PENDING. A settled item is satisfied: it leaves the manifest and manifest totals, is never retried on another Media, and the Job completes when nothing remains pending. Its File's version already follows the existing copy through [covered-original reconciliation](library.md#archive-inventory), because its original carries the same signature. One Job can therefore raise a content's count by more than one, for example when duplicate items land on two Media.

An APPEND whose pending content is already all on the chosen Media still opens that Media, so the Media must be available, and its Session writes nothing to it, as [Media finalization](media-io.md#session-boundary) states for every write Session that received no file.

The Job's `config` row accumulates both skip counts, which Archive progress reports only for a Job with a target. The Job log records them at the end of preparation and at the end of each published Media attempt.
