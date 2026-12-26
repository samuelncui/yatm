# Scan

What the Scan Job kind decides: how it enumerates, reads, compares and publishes the observations of a Location range, an Archive's companion originals or a whole Media. [Jobs](jobs.md) owns the lifecycle, result writer and read failures every kind shares; [Library](library.md) owns the health model and the originals a Scan publishes.

[ScanJobService](../../entity/job_scan.proto) owns one SCAN kind, [runner](../../internal/executor/scan/runner.go), manifest and [pipeline](../../internal/executor/scan/pipeline.go) for Location/Library `selections` or one device: a Tape drive, a Disc drive or a Volume's Hard disk, whose whole medium it reads ([Media Scans](#media-scans)). One `LocationSelection` with an empty path selects an entire Location; selected paths and overlapping roots use the same bounded expansion. Only selections all naming one Location give the Job a single Location target, including partial ranges; mixed Library/Location or multiple-Location selections have no single primary target. Content acquisition, Preview, validation and publication are stages, not delegated Jobs. The pipeline decides once per scope whether it reads a Location, an Archive's companion originals or a Media, and each of these flows arranges the same steps: enumerate, read content, compare, Preview, then publish or finalize. Source adapters supply access, enumeration, order, leases and identity checks. Ordinary browsing and Refresh remain request-bound reads.

**Reading a source is one core that neither reads the Library nor classifies what it observes.** It enumerates a Media read Session or a Location range, or reads the paths and storage positions the Job chose, under the Job's hash and order policy, and records for each file its path, metadata, storage, SHA-256 and own finding, and how the whole read ended; the per-file and stop rules below belong to the Media. Scan arranges its own steps around it: identifying the source and choosing what to read before it, and comparing the complete observation with what it knew and publishing or keeping the result after it. Before its read a Media Scan consults the Library only for the record its medium's identity selects, with a [series member](#series-members)'s series and parity shards, so which files it reads depends only on the medium and its [signature cache](media-io.md): Media without one are read completely, and on a Volume a valid cached signature is reused unless the user asks to read everything; a compressed copy's plain cache entry describes its stored bytes, so only the decoding read reuses its decoded hash. After the read, however it ended, one bounded pass compares: a Media Scan relates the complete observation to its Library record, an Archive's companion Scan decides whether its read still returned the archived content, and content equal to the earlier observation keeps its existing signature. Neither enumeration nor the read classifies an entry, so classification counts appear when the comparison runs. A Location range looks up each original when it observes it, to relate the observation to it and to reuse the recorded content of an original whose metadata and native identity are unchanged; the same comparison then reports each original by the content its read returned or reused: unchanged only when its signature, mode and mtime all equal the original's. A forced read of unchanged content and a native replacement with equal content and metadata therefore report unchanged, and an original recorded without content reports changed once its content is known; an original whose content was neither read nor reused, as under KNOWN_ONLY without a valid cache entry, keeps the change its metadata showed.

1. Freeze source bindings into the Job bundle. Location selections keep the registered root and bounded selected scopes; a Media Scan keeps its device and, once it identifies the medium, what it identified.
2. Enumerate real entries in ordered, bounded pages into the existing `entries` manifest. Logical selections expand once across all Locations and skip Files without an original association, as Archive does; physical and logical overlaps share the `(location_id, path)` key. All selected sources finish preparation before content processing or Library publication begins. Location selections prune Ignore, including an explicitly named path; administrator authorization is never bypassed. Media inventory requires fresh physical enumeration, listing the mounted LTFS filesystem ([LTFS reads](tape-formats.md#ltfs-reads)) or complete tar members as appropriate; old Positions cannot stand in for it. A listing of packed files, tar members on a Tape or in a series member's data objects, passes over their content and is the read of it ([one read](#one-read-of-packed-media)). Enumeration reports discovered files and bytes but keeps the total explicitly unknown until its manifest is frozen.
3. Acquire content facts under the signature policy below, compare the complete observation, and optionally generate Preview assets in this same pipeline. Preview reaches a row once this attempt has saved the content facts of that row and of every lower manifest row the read covers, so it overlaps reading; a sequential or planned read order releases rows only when the read ends. Preview never reaches the rows the comparison adds, such as the unread entries of an incomplete listing, so its skipped count does not depend on timing. The phase names reading while it runs and `GENERATING_PREVIEWS` once Preview is the only remaining work. A Preview error fails the scope only after reading finishes. A failed read stops Preview before the comparison; cancellation stops Preview before the scope returns.
4. Finalize the physical Media session where applicable, forwarding the read/stop cause. A Tape Scan then loads the extents of the Index LTFS captured at unmount into its result ([LTFS reads](tape-formats.md#ltfs-reads)) before it applies it. Location publication uses the observations already produced by enumeration and content reads; it does not run a second filesystem pass to prove that the source stayed unchanged.
5. Publish a Location Scan's result policy in metadata-only Library batches of at most 1,000 observations, each its own transaction, and record each committed batch's Files and signatures in the Job independently; a Media Scan instead applies its result to the Media's copies ([Media Scans](#media-scans)). Keep detailed results in the paged `entries` table; range descriptions come from the specification and current attempt.

A failed or cancelled Scan read is terminal at every stage; a Media Scan applies what it read before it fails ([below](#media-scans)).
It keeps its observed manifest, processed counters and already published results for inspection;
they never enable another run of that Job. The operator creates a new Scan. A failed Scan does
not assert a frozen total without durable evidence that enumeration finished. Preparation failure
publishes no Library observations. Once content processing begins, failure retains earlier completed
Location publications and the committed batches of the Location it stopped in. [Library](library.md#visibility-and-selection) owns how publication moves a matched File's original; the new Scan's matching continues from what was committed.

Location analysis is the original-publication configuration of Scan, and integrity checking is a
Media Scan that reads every file; [copy health](library.md#copy-health) remains independent of
inventory and accessibility. Neither is a separate runner or Job kind.

[The Job log](jobs.md#job-log) records phase and source-range boundaries, read outcomes, Preview starts/results and summary counts with duration; high-frequency progress events remain counters rather than log lines. Per-file completion does not imply that the source range has been published.

## GetCreation

Scan's `GetCreation` with `latest` skips up to 16 companion Scans an Archive created, so it reads the most recent Scan a user started directly. Imported Jobs and indexed companion Scans can lack original selection roots; their processed manifests are not substituted for those selections.

## Job Database

A Scan entry is its Location and path plus three column groups with separate writers, because Preview can run during the comparison.
The observed group (`observed_*`) holds what enumeration and the read found, and the comparison rewrites it only for a compressed copy
read as is, so that the entry describes the recorded copy (Preview never writes it): the signature of the uncompressed content, the content
size summed for progress, the [stored size](library.md#archive-inventory) when the copy has one, the unread flag, the read-order key derived from the placement,
native evidence (`observed_native_*`) and an `observed_detail` Protobuf value (mode, mtime, the path the read opened, the Media
placement, the read time and a per-file failure). The matched group (`matched_*`) holds the Library File, the change, the finding
and a `matched_detail` value (the compared Media copy and what the Library recorded before publication). The remaining columns are
`published` and `preview_error`. A content hash is derived from the signature; it has no column.

## Progress

A new Location Scan Job builds fresh observations and progress; it does not resume a failed or cancelled Scan. A Scan counts its manifest once when a phase that reports the manifest's cumulative `Progress.total_*` counters starts, and its own work path advances them as discovery and comparison write rows; a reopened idle runner counts its unchanging manifest once. Scan result counters — entries per change and finding, non-removed bytes and failed Previews — follow the same rule: an attempt counts them before its first write and every manifest write it makes advances them. Its manifest listing orders by entry ID under the shared [paging request](jobs.md#manifest-paging). [Jobs](jobs.md#progress-and-estimates) owns the stage-progress contract.

The listing of a tar Tape or a Media series member reads the files' content, so all of that work falls in `INDEXING`. Its total is the count and size of the file copies the Library records on the Media, except the missing ones, read once when the listing starts; its progress is the content bytes read, which count before the file they belong to is listed. It is an expectation, not a limit: a Media that holds more stays at the total. A Media without recorded copies, and a listing that reads no content, has no total and reports what it found.

## Media Scans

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
by the filesystem UUID the configured `scripts.volume.info` script reports for its Hard disk. The identity alone selects the Library record, the only Media record the Scan reads
before its read. A medium that reports no identity, such as a Disc without a filesystem UUID, cannot be identified; a disc whose label, or a
Volume whose reported profile, differs from the record of its UUID is still that record's medium,
which keeps its recorded profile, and a Tape is read through fresh inventory of its recorded format. The Scan also records the capacity of the medium it read in the identified Media: a Volume's is the size of its mounted filesystem, a Tape's and a Disc's what identification reported; the record applying the Scan creates takes it. A Tape without a record is read with the values the user gives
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
holds. Applying stores the created record's ID in the Scan's configuration (`config.media`), also when a later batch fails, so a failed Scan still names the record it created. The record is named after the medium's identification script's suggested name
(`ScanMedia.name`, which the Job shows as its target name), else its kind's default (a Tape's
barcode; a Disc's or Volume's identity); a Tape's record keeps the key it was read with. For a
recorded medium its capabilities decide what applying does:

| Class | Media that cannot change in place: Tape, Disc | Media that can: Volume |
| --- | --- | --- |
| Added | A new healthy copy | A new healthy copy |
| Unchanged | Records the observed mode and mtime, healthy when read; a copy recorded without content records what the read found, healthy | The same |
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

Applying records each change and the health of each checked copy. It creates the directories above an
added or moved copy, removes those that a moved or removed one leaves empty, and derives the covered
versions and written bytes again only when a copy is added, removed, moved or replaced or its stored
size changes, so a Scan that finds the Media as recorded writes only the health, attributes and
placement of its copies.

On a Volume a changed or gone copy becomes a [pending difference](library.md#copy-health) that keeps its record until the user resolves it. A later Scan classifies every Volume copy by what it finds, whatever its health: a copy found unchanged or moved clears a pending difference, read or answered from a signature cache entry, a still-changed one
refreshes what was found, and a copy resolved as damaged or missing that is still changed in size or
modification time, or still gone, becomes a pending difference again, which is how a user takes an
edit an earlier Scan marked damaged.

A Media Scan reads its device as soon as it holds it and releases it after applying its result. Optional ordering in a Media Scan plans its complete content read once, using the same disposable
[execution index](read-planning.md#software-read-ordering) as Restore, and logs its plan in the [read-order log](jobs.md#read-order-log); the plan covers what the listing left unread. Submission pages only deliver
the fixed ranks; they neither replan nor wait for per-page source acknowledgements. The inventory
walk before it keeps sequential discovery, and absent providers retain the ordinary keyset stream.
Cancellation and a transfer stop end submission through Submit; the existing Close/Wait path
drains accepted work before Session finalization.

The Location walker reads at most 256 directory entries per call and rejects traversal beyond 256 directory levels; its recursive implementation can therefore retain at most one open directory handle per allowed level. Manifest traversal, matching and publication use 256-row ordered pages. Public Scan result queries return at most 1,000 rows per request. These are structural bounds, not a fixed RSS guarantee: the per-Job SQLite manifest and its journal still scale with the number of observed entries, while callers must replace result windows rather than retain the whole manifest.

### One Read of Packed Media

A Media Scan that reads content reads every byte of packed files once. While it lists them it decodes and
verifies every frame and the padding of each member and hashes its content beside the read. A listed
member whose content was read so is recorded as read, with its check time, and the content stage takes
only what is left. A member the listing cannot settle with certainty, because one of its frames fails to
decode or verify or its padding is not zero, stays unread, and the content stage reads it by its locator,
so it ends with the finding that read makes; the listing goes on past it. Under KNOWN_ONLY the listing
decodes only the frames that hold each member's header and trailer and passes over the others, seeking in
a data object on a mounted filesystem.

### Series Members

A Media Scan of a recorded [Media series](media-series.md#media-scan) member also
[checks](../../internal/executor/scan/series.go) what the member holds besides its files. It records
findings and repairs nothing:

- The Media header, before the listing: it is there, readable, and states the Library's series ID, series
  number, k, m, shard size, code, Media kind and identity. The finding is in the Job's result and log
  only.
- Each parity shard the Library records on the Media: its shard header is complete and states the recorded
  series, group, index, data shards, payload length and SHA-256, the payload has that SHA-256, and the file
  list is readable. The parity area is read before the listing, one read of each shard in Media order, so
  the Media is read front to back: header, parity area, files. A read that stops there lists nothing.
  Applying the result then records each checked shard's health with the check time and
  the Job: healthy; missing when its object is gone; damaged when it does not decode or states or holds
  anything else; unreadable after any other failure to read it.

Applying the result of a member that was marked lost when the read began also takes that mark back, provided
its Media header is the recorded one. Each copy and parity shard the read checked has its new health by then;
one it did not check stays missing. A member marked lost while it was read stays lost, with everything on it
[missing](library.md#media-series-records).

One shard's failure is its own, and I/O errors count toward the [read failure limit](jobs.md#read-failures)
in a run of their own. A lost device, an unavailable Session or a cancellation ends the read as it does for
files: the shard being read and the ones behind it keep their health and are reported unread. KNOWN_ONLY
reads neither the parity area nor content, so on a member Volume it compares the copies by size and modification
time and leaves the parity shards unread, without making the result incomplete.

A member's copies lie in data objects and are never [pending](library.md#copies-on-series-members). They have
no native path, so Preview skips them.

A Media that holds its own Media header without a record, or with one outside a series, is listed by the
files of its data objects alone. The Scan checks neither its Media header nor its parity shards and says in
the log and the result that the Library does not record this series data. The record it creates is an
ordinary one outside any series, whose copies carry their places in the data objects; recovering the series
is [later work](media-series.md#later-work). On any other Media the Scan passes over
[`.yatm/`](media-series.md#member-layout).

`GetScanJobProgressResponse.series` reports the check while it runs and afterwards, and is absent for any
other Media: `unrecorded` for such series data, the finding of the Media header with what is wrong, the
number of healthy, damaged, missing, unreadable and unread parity shards, and in
`unhealthy_parity_shards` the group, index, finding and reason of each damaged, missing or unreadable one, at
most k + m − 1. Parity shards a stopped read left unread make the result `incomplete`. The parity area is
read while the Job reports indexing; it counts in no file or byte counter, and the shard numbers show how
far it got.

## Reads and Publication

Original enrichment and publication query only manifest paths in bounded batches. Explicit physical
ranges establish absence; logical selections and an empty manifest never imply whole-Location
coverage. Matching claims existing exact paths before relocation rules. It retains only selected
old File IDs and eligible detached IDs, then reads their current facts in global File ID order for
the shared path, signature and native-identity rounds. These scalar IDs scale with the matching
scope; paths, content and tracking rows stay in their existing paged stores. Matching evidence is embedded in `entries`; a Scan keeps no separate observation or scope tables.

Failed or unobserved ranges never imply disappearance. Content changes preserve organization and invalidate stale content facts; versions follow the [archive-evidence rule](library.md#archive-inventory).

| Signature policy | Content reads |
| --- | --- |
| KNOWN_ONLY | Reuse applicable observations or the transfer engine's cache-only read; cache misses remain unsigned, with no hash fallback |
| FILL_MISSING | Reuse first, then hash unknown or changed ordinary files through the transfer engine |
| FORCE_READ | Read every selected ordinary file; cached facts cannot substitute |

The Job's frozen optional `write_signature_cache` selects whether a content read also refreshes the signature cache; unset refreshes. False selects the non-refreshing form of the same policy, so FILL_MISSING Volume reads still reuse cache entries. Media without a signature cache, Tapes and Discs, are read completely and given no cache entry. Archive freezes the same choice in its `ArchiveJobSpec`, copies with or without refresh accordingly and passes it to its companion Scan; Restore always reads, hashes and refreshes, and freezes two optional choices in its `RestoreJobSpec`: `write_source_signature_cache` for the Media files it reads and `write_target_signature_cache` for restored files. Unset writes; each false turns off the engine's refresh on that device alone. The source side refreshes only on Media with a signature cache, Volumes, so a Restore never changes an LTFS Tape, whose Index the metadata write would rewrite, or a Disc.

Valid cached SHA-256/size facts do not replace opaque YATM signatures. Matching prior content retains its existing signature. Reuse requires applicable metadata and binding/native evidence; metadata-preserving changes require FORCE_READ. Cache read failures never silently turn KNOWN_ONLY into hashing. A Scan records what its reads return under the supported single-operator content-stability model; it does not implement snapshot or drift-detection semantics.

Indexing resolves and stores each selected native source path once; the content phase reads that stored path without re-resolving it or comparing before/after metadata. A Media content endpoint has no native path or filesystem signature cache: its transient reference binds the recorded Media path and storage facts when the page is submitted. Sequential Media still cannot supply native Preview inputs. The phase submits caller-owned items to the transfer engine one `read_batch`-sized manifest page at a time and persists their results through the shared [result writer](jobs.md#result-writer). Original files and every Media kind persist per-file findings and continue under every result policy; a lost device, a tar member its Session cannot read past, or the [read failure limit](jobs.md#read-failures) stops the scope.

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

## Read Failures and Incomplete Results

An original file that cannot be read, because it is missing, denied or returns an I/O error from
its content or its signature cache, records a `MISSING` or `UNREADABLE` finding with the error and
the Job log line, and the Scan continues. Original files have no device whose failure would
describe other files, so every such failure is the file's own. The same
holds for a File selected through the Library whose original preparation finds missing, not an ordinary
file or out of reach: its entry has the finding, no change and the recorded original, and nothing else was
observed. Publication skips that file and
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
equal to what the Job knew. A device that is gone, as [Read Failures](jobs.md#read-failures) defines it, stops the read: a Media Scan applies
what it read as an incomplete result (below), and an original-file Scan
stops the scope. A content endpoint (tar) member whose read fails in a way that is not settled for its member ([Tape](tape-formats.md#tar-reads-and-inventory)) also stops a Media Scan's read, because its Session cannot serve a later member: the
member keeps its own `UNREADABLE` finding, the members the read never started stay unread, and
the Scan applies what it read as an incomplete result like any other device stop, whether or not a
later member was queued. A Media listing follows the same rule: an I/O error on one directory it opens or
lists, or on a child it cannot stat, with the device still present, is that entry's own failure.
The listing logs the path and the error, skips the directory with everything below it or the child,
and goes on, and the files it did list are read as usual. An I/O error that stops the listing otherwise, a tar inventory read error
included, is handled like a device error; a directory that cannot be listed for any other reason
fails the read and leaves the Library as it was.

The [read failure limit](jobs.md#read-failures) applies to a Scan as follows: a Media listing counts its entries in listing order in one run of its own, a file listed without an error resetting it, and a file whose content was read resets it even when the content does not match. Files the transfer engine had accepted but not started receive the limit as their result and stay unchecked, original files included. A Media Scan keeps its incomplete result, and an original-file Scan stops later Locations.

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
listed and finalizes normally; a listing that stopped skips the content read, and keeps what it read itself
([one read](#one-read-of-packed-media)). Each skipped entry,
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

A complete tar inventory that omits the incomplete last member ([Tape](tape-formats.md#tar-reads-and-inventory)) reports that member's old Position vanished, not unread. Session finalization failure
and a read failure other than a stop that keeps the incomplete result apply nothing, preserving the
Library. Unread files receive no
invented finding; raw command uncertainty or lost access ownership stops the read without changing
per-file findings. Whole-Media unavailability is not per-file corruption. Library and Job commits remain separate, with errors
reported directly.

Content endpoints retain whether their Open was actually entered, independently of read ordering.
A transfer stop cause propagated to an unopened endpoint is attempt unavailability, not that member's
missing/unreadable finding. Its check timestamp and pending content work remain unchanged.

## Preview

Preview is an optional stage of the unified Scan pipeline, not a separate runner or Job kind. It accepts random-readable Location/Library selections and supported mounted Media from the Scan manifest under the same signature policy. Sequential Tape sources reject Preview rather than staging or implicitly restoring content. Report-only scans do not admit Files merely to generate derivatives.

Generation is off by default. The shared Preview policy selects none, missing-only or regenerate-all. KNOWN_ONLY without a usable content identity skips and counts the entry, without hashing. FILL_MISSING and FORCE_READ acquire required facts through the transfer engine. Generators may read source bytes but cannot upgrade the hash policy. Generator failures are per-item findings, not a rollback of valid observation publication. Asset addressing and validity belong to [Preview storage](preview.md).

Scan keeps at most 16 files in flight with a rolling bound over its manifest pages, so one slow file holds only its own slot while the manager's limits in [Preview storage](preview.md#resource-limits) decide how many decode. One attempt generates a content once and then serves every File holding those bytes from the same bundle, in every policy; missing-only asks the store first, so already published content costs no decoder call. A Job reports its Preview counts from the attempt that produced them, the way it reports its speed. Archive's companion Scan uses the same policy ([Archive](archive.md)).
