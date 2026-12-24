# Restore

What the Restore Job kind decides: how selected versions become a frozen manifest, how a Media operation reads them to a destination, and what the Job records. [Library](library.md#restore-publication) owns how a restored File publishes, [Jobs](jobs.md) the lifecycle and read failures every kind shares.

[Restore indexing](../../internal/executor/restore/init.go) accepts file/directory selections following a latest or inclusive recorded-time cutoff policy, plus explicit FileVersion IDs. [Shared selection resolution](../../internal/library/restore_selection.go) serves both inspection and indexing. Explicit versions replace automatic selection for their File, including a File inside a selected directory; several explicit versions remain separate outputs. Roots and overlaps are deduplicated with bounded traversal. It freezes version content, own mode/mtime, File identity and Library-root-relative target path in [selected File rows](../../internal/executor/restore/file.go), then pages signature-matched Positions into bounded physical [Copy rows](../../internal/executor/restore/copy.go). A version without a usable copy comes [from its Media series](#series-fallback) when that is possible. Missing copies are errors, not permission to substitute older versions.

A File with no saved version has nothing to restore: preparation leaves it out and records a warning in the Job log, and inspection counts it as skipped. Only newer archive dates and unknown archive dates are unmatched selection results, separate from a chosen version with no usable copy. Unmatched selections block preparation by default. `skip_unmatched_versions` requires a cutoff and explicit consent; it skips only automatic unmatched selections, never missing-copy errors. An all-skipped selection cannot become an executable Job. Inspection reports unmatched/skipped counts and resolved version/date details only for bounded explicit regular-file roots or explicit versions, not an entire directory manifest. Directory membership and logical output paths use the Library at preparation, not historical directory snapshots.

## Job Database

Tar profile and locator variants occupy the same Media profile and Position storage BLOBs [Library](library.md#archive-inventory) defines. The `files` table freezes one row per selected version: the entry (item, output path, File, content size, last archive time), the `selected` version (version, logical name/parent, reconnect decision, desired path, signature, mode, mtime), the output stage (`output_stage`: pending, ready or finalized, with the Media it was read from in `output_read_media_id`), the `rebuild` of a file without a usable copy ([series fallback](#series-fallback)), and the result (the completed, damaged, linked and failed flags SQL counts as the columns `result_completed`, `result_damaged`, `result_linked` and `result_failed`, and a `result_detail` holding the written signature and size, the message and the linked File). The `media` table holds the identity and profile of each Media the Job may read, once, keyed by the Library Media ID. `copies` contains only persisted Media-candidate facts: the Media, the status, the derived order key and path, a `placement_detail` with the Library copy, the nullable frozen storage metadata and the stored size, the pending health publication (`health_pending`, kept until its Session finalizes), a `health_detail` (status and check time) and `failed`, which marks a copy known not to be usable: its last read in this Job failed, its Media was marked lost since, or it was selected although its recorded health is bad. A row marked `rebuild` stands for what one Media adds to the file's rebuild instead of a copy, `held` once it is added; its Media ID is 0 when the rebuild needs no Media. All rows of an item share one status. Profile and locator messages are copied when captured and when assembled for use; reopening the bundle uses the same facts. Native and migrated v0.1.x candidates can have absent locators. Execution explicitly assembles a private runtime candidate from one Copy row and the matching File row; it never hydrates execution fields into the persisted Copy type. The latest selected version per logical File is the only reconnect candidate. Once the manifest is frozen, the remaining Media work uses its persisted output paths without selecting newer versions from the Library. [Library](library.md#archive-inventory) owns validation of the locators.

Restore's file and progress replies read the Restore bundle and add no stored field, and its Media reply
counts the bundle's copies and takes each Media's identity from the Library, failing while a Media record is missing: a file reply's
`sha256` and `actual_sha256` are the SHA-256 that a version-1 signature names (empty for any other signature), and the candidate page
orders by Media and copy ID. A Media reply leaves out the candidates without a Media, counts a Media as pending
while something is left to read from it, and gives the files it only helps to rebuild; a file reply says
whether the content comes from a copy, the scratch directory or a series.

The Restore manifest listing follows the shared [paging request](jobs.md#manifest-paging): the Media listing orders by Media ID, and the Files listing by the composite `(media_id, id)`, which carries an index, so one sequence spans every required Media. The Restore result summary — verified, damaged, unlinked, failed and pending items — is counted before indexing's output preparation and before each Media attempt, and every item checkpoint advances it.

## Destination and Output

[Destination admission](../../internal/executor/restore_destination.go) freezes a registered Location's root, Executor and relative directory; preference is not permission and no full Scan is required. Each real attempt rechecks authorization and rejects a destination whose registration no longer matches; it does not exclude other Location operations. [Output paths](../../internal/executor/restore/output.go) start as logical paths assigned at preparation: a name another selected version or a Library original already owns receives the next [numbered name](contracts.md#numbered-names). Preparation does not probe the destination; it adopts unowned equal content at the assigned path only after a real content read, and Media attempts settle such content before reading. Migrated legacy Jobs retain their explicitly configured legacy root without guessed original association.

An output that is not adopted is created immediately before the transfer engine receives its item: missing directories are created and existing ones reused, then the output name is created exclusively. The filesystem reports any existing entry, including a case- or Unicode-equivalent name or a directory at the file name, and the next conflict name is tried; equivalently named directories are reused, so their outputs merge. No SQL collation guesses those rules. A file where an output directory belongs is never replaced; it fails that item while other items continue. The created path and its read source are recorded together; from then on the path belongs to the item and is never chosen again, and anything but this Job's empty or verified output there fails the item rather than choosing a new name. The transfer engine replaces only that empty output with complete transferred bytes; a failed transfer removes it.

## Media Operation

The [Restore runner](../../internal/executor/restore/media.go) opens a typed Read Session and owns the transfer items of its candidates. The [results callback](../../internal/executor/restore/buffer.go) hands each batch to the shared [result writer](jobs.md#result-writer), under its terminal-error rule. After draining, the attempt preserves both transfer and persistence failures; an earlier item failure cannot hide a later checkpoint error. One target that wrote nothing is an item outcome, not a pipeline failure: its copy keeps its PENDING status and the attempt reports that error while the other candidates of the Media are still persisted and published.

Sequential-read Media uses backend storage order as its baseline. An eligible provider plans the
complete chosen-Media read selection once under the [read-order contract](read-planning.md#software-read-ordering), and logs its plan in the [read-order log](jobs.md#read-order-log).
Verified local outputs are settled before planning; they never contribute phantom Tape movement.
The derived execution index is disposable and leaves frozen physical locators unchanged. Bounded
Copy/File joins consume its ranks, independently of transfer handoff size and result batches. No page
waits for source closure to choose its next order. LOGICAL keeps the existing manifest keyset stream, indexed by storage order, then path. Only
Tape copies have a storage order, so random-read Media uses ordinary path order.

An empty file is read through its Media like any other file, so the transfer engine applies its archived mode, mtime and extended attributes, which only the Media stores, and the read records the copy's health. A native LTFS or Volume copy whose placement names a compression algorithm is read through the transfer engine's [decoder](media-io.md#compressed-streams), so the hash and size describe its uncompressed content. [Copy completion](../../internal/executor/restore/stream.go) compares the signature of the engine's real hash and size with the selected signature, restores the version's own mode/mtime ([except setuid and setgid](#setuid-and-setgid)), and records the read as the copy's health: an equal signature is healthy and any other damaged, kept as pending until the Session finalizes and published to the Library copy then, without replacing the copy's recorded content. It then records the output as ready. The output retains its read source and stage, but Library association and item/alternative completion wait for successful Session Finalize. The [next operation checks it](#staged-outputs) before it reads. Failed physical finalization retains complete bytes without claiming success; a later attempt cannot adopt its own unfinalized output as an unrelated preexisting file. Completion is per item/version, not every version of its File. Metadata restoration may invalidate disposable signature caches; completed targets are not reread to rebuild caches. Restore does not share Archive's STAGED/submit state machine.
Finalize receives the read/stop cause; native tar unloads in every case, as the
[Backend sequencing](tape-formats.md#backend-sequencing) release rule states. The original read error and physical-release error remain
independently visible.

Read preparation selects exclusively from pending frozen candidates. A read names only its device:
under the attempt lease the loaded medium reports its identity (a Tape's barcode from the configured
`scripts.tape.info` adapter, for LTFS and tar alike, and a Disc's or Volume's filesystem UUID), and that identity
alone must select one pending candidate of the target's kind; an empty identity, an unknown one and an
ambiguous one fail identification, and a medium that is not a pending candidate of the Job fails before mounting. [Media admission](jobs.md#media-admission) resolves that Media record once and checks its identity and its profile, apart from the series facts that later writes to a member change, against the frozen candidate before the read Session opens.
Sequential tar reads use logical Tape file/header order. [Media/I/O](media-io.md) owns physical lifetime; the stored Tape profile decides the record policy ([Tape formats](tape-formats.md#tape-profile)).

Candidate listing reports missing catalog Media explicitly, including its ID; it never silently removes a frozen candidate from the response. Catalog metadata must be restored before that candidate can be used.

A transfer stop cause propagated to an unopened copy candidate is attempt unavailability, as it is for an unopened [Scan](scan.md#read-failures-and-incomplete-results) endpoint: the copy keeps PENDING and no copy-health observation is manufactured.

### Setuid and Setgid

A program saved for one user must not come back as one that runs as another, so a restored file that does not get its original owner gets neither bit, as after `cp -p`. The transfer engine sets them only from a source that records the owner, which a native copy such as a Volume's does and a tar member or a rebuilt file does not. The version's mode, applied afterwards, never adds either bit: an output keeps one only when it already carries it and the version has it too, which also holds for an adopted output. Each output that lacks a bit of its version is named in the Job log, its recorded original has the mode the file really has, and the version keeps its own. The exception is a service that does not run as root: it cannot give a file another owner, yet the bits of a native copy stay on its output, under the service's user.

### Staged Outputs

Finalizing a Media publishes every output staged from it that has no result yet, whether an earlier
operation staged it or this one, and whether or not the read came to it. The Job was idle in between, so
[each operation](../../internal/executor/restore/output.go), one without Media included, checks what earlier
ones staged before it reads: the outputs of the loaded Media, those of its pending files and those made
without a Media. An undamaged output whose fresh `Lstat` still shows a regular file with the recorded size and
the version's mode/mtime, apart from a [setuid or setgid bit](#setuid-and-setgid) it lacks, is trusted
without reading it again; any difference, and every damaged output, needs a full content verification against
the recorded signature. An output that does not hold its recorded bytes, or cannot be read, is pending again: the same operation restores a missing or empty one from the loaded Media,
and other content fails that item alone and stays in place. So nothing gets a result that was not checked
since the Job was last idle. An output that this Job did not stage is adopted only after a content
read.

A file whose output is staged needs no other source, so planning leaves it alone, and another Media that holds
the file does not restore it: that fails for this file alone, naming the Media to load. When that Media has
been marked [lost](#planning) or deleted, nobody can load it to finalize it, so the next operation publishes
what it left staged, after the same check.

## Restore Outcomes

Indexing designates the latest selected version per File by last archive time, then ID, with unknown times last. This candidate is frozen independently of Media order; failure or Ignore does not promote an older version. [Library publication](library.md#restore-publication) owns what each outcome does to the File.

Once the Media is finalized, [outputs get their results](../../internal/executor/restore/publication.go) in pages of 64, each one commit of the Library and then one of the Job, because every Library commit waits for the disk. An output that cannot be published fails alone: it is gone, or the Library refuses it, because its path or a parent of it already is another File's original or the logical directory of its File no longer exists. The reason is recorded on that item, which keeps its staged output for the next Media operation to publish, the others get their results, and the attempt reports the failure at its end, with the number of such files and the first of them. During preparation such an item stays pending in the same way. An unavailable destination or Library ends the attempt instead. No permanent Restore receipt is written. If the Job checkpoint fails after Library publication, the error is reported, and the outputs of that page stay pending; a subsequent attempt must not infer that an occupied path is its own successful output. An interrupted read is a failed attempt: the transfer engine cleans the partial target, which [Destination and Output](#destination-and-output) owns; there is no bad-block skip/fill or prefix salvage.

Restore records individual read/target failures, including failure to read an existing output during
a Media attempt, and continues independent files. Destination authorization, unsafe paths and
cancellation still stop the attempt. So does a [lost device or the read failure limit](jobs.md#read-failures). A destination failure neither counts nor resets that run. A copy whose source cannot be resolved (a Volume or Disc Source
inspects every path component; an LTFS Tape looks up the start of a copy without recorded extents)
fails on its own and follows the same counting rule in read order: a failure showing a lost device stops the
attempt once that copy is recorded, and an I/O error counts toward the limit. The start lookups of an LTFS Tape run in manifest path order ahead of every read: a failed lookup counts as above and a successful one resets the run, since the device answered. A Source resolution that succeeds is followed by that copy's read, which resets the run. A stopped attempt reads nothing more, on any Media. A compressed copy whose stored bytes cannot be decoded, with or without `allow_damaged_copies`, is a failed read of that copy like any other: the copy is marked unreadable, as a Scan marks it, it leaves no output, stays pending and another copy is tried; its stored bytes are never saved as is. A decode failure is not an I/O error ([read failures](jobs.md#read-failures)). Persistence failure stops the feed because outcomes can no
longer be recorded reliably. Draining retains every
accepted result; an attempt with an item failure still reports failure after draining. Reusing an
already verified staged output preserves its damaged flag. A Media session installs finalization
immediately after acquisition, including failures while constructing the pipeline.

Default Restore candidates are healthy and are still validated during transfer; [one Library rule](../../internal/library/position_health.go) defines candidate health for Restore preparation and selection inspection. `allow_damaged_copies`, frozen in the specification and off by default, additionally permits damaged/previously unreadable copies after normal candidates and after a [rebuild](#series-fallback); known missing copies are not candidates. It never relaxes identity/path checks. Results distinguish verified, damaged, unlinked, failed and pending items; merely producing a file is not verified success.

## Series Fallback

A version without a copy that Restore accepts is made from the [Media series](media-series.md#restore) of
one of its copies, whatever is wrong with the copy or its Media. There is no choice to make:
[planning](../../internal/executor/restore/rebuild_plan.go) decides it, and the user loads the Media the
manifest lists.

What a rebuild makes is the copy's stored bytes, its frames, not the file. Their range in the data area
is cut at shard boundaries into pieces, each in one data shard of one parity group. The recorded
[equations](media-series.md#layout) say which sums of the group's other shards give a piece, and the first
solution in the order of preference is taken: shards in the scratch directories, then those on Media the
Job loads anyway, then others. The raw copy of the piece's own shard in the data-shard scratch directory
is such a source too, the best one, so a file whose raw copy is still there needs no Media and no arithmetic.
A shard that holds nothing in the range counts as zeros. These are never used:

- a parity shard whose recorded health is not healthy, and anything on a lost Media;
- a range of a data area in which a copy is recorded as anything but healthy, because the raw bytes
  carry no checksum of their own; bytes that belong to no file, a voided one included, are used as
  they are;
- what this Job failed to read. Where the failure does not decide the health, as an I/O error does not,
  the range is used again when nothing else gives the file.

### Planning

One function plans at the end of indexing and at the end of every Media operation, a failed one included,
for all unfinished files without a usable copy; an operation that was cancelled or could not record its
results leaves that to the next one. It chooses the Media of those files together: from every Media that
can take part it drops one after another, first those that serve the fewest parity groups, as long as
every piece keeps a solution. A whole lost member then takes 2k − m loads and one file k.

A copy on a member that was marked lost after the Job chose it is not usable any more, unless its
[output is already staged](#staged-outputs). It leaves the manifest, and the file comes from another copy,
the scratch directories or a rebuild. A lost member that has a healthy copy was read since it was marked, so
its copies stay.

The rebuild goes into the file's row and its Media into the manifest, where they replace the copies whose
recorded health is bad. A copy whose read failed with an I/O error stays pending beside the rebuild, and
whichever comes first restores the file. The frozen manifest so gains candidates without selecting
another version.

A planned rebuild stays as it is while its sources last. A shard that an Archive moved from a scratch
directory to its Media meanwhile is the same term of the same sum, so only its place changes. A
rebuild whose sources are gone, or whose intermediate result holds bytes of a copy or parity shard
recorded as bad since, starts again from another solution. Deleting the series leaves none, except for a
file whose intermediate result already holds every source.

Without a solution, copies known to be damaged or unreadable become candidates if `allow_damaged_copies`
permits them. A damaged output is therefore refused while the file can still be rebuilt. A version with
nothing left fails the preparation of the Job, as a version without a copy does; in a Job already prepared
the file ends as failed with the reason, and the Job completes once every other file has ended.

### Intermediate Results

A Media operation reads the copies and the rebuild sources of its Media in one pass in storage order,
through the same transfer stream; a planned [read order](read-planning.md#software-read-ordering) does not
price rebuild sources, so a pass with any keeps LOGICAL. What the Media adds to a file, its source times
its factor, is summed with the file's intermediate result into a new file in `restore-<job>` within the
parity-shard scratch directory, as large as the copy's stored bytes. A parity shard is read by whole
verified frames, each once for all the files in it.

[Recording it](../../internal/executor/restore/rebuild.go) never adds a source twice: the new file is
synced, then the Job database names it together with the sources it holds, and only then the one it
replaces is deleted. After a crash the recorded one is whole, and files without a record are removed; a
rebuild whose recorded one is gone, as a power loss can leave it, starts again. The operation checks the
free space before the Media is opened and refuses with the bytes needed and free: the size of every file
that has no intermediate result yet, and for the replaced ones the largest plus at most 1 GiB, since they
go as the operation proceeds. Intermediate results go when their file is restored or ends as failed, and
with the Job.

### Files That Need No Media

At the end of indexing and of every Media operation, the files whose remaining sources all lie in the scratch
directories are read out of the sum of those and their intermediate result, as a copy is read from a
member: the frames verify, and the content must equal the version's signature, or the rebuild
of that file has failed. The output is staged, published and checkpointed like any other, with the
scratch directories in place of its Media, and is a verified restore; the bad copy keeps its recorded health.
A Job with nothing left then completes. A shard there that cannot be read is left out and planned
around at once. A file that fails for another reason, such as a full destination, stays pending without a
Media to load, and a `RestoreMedia` request with `without_media` tries it again.

A source on Media that cannot be read ends that file's part of the operation only, under the rules of
[Restore Outcomes](#restore-outcomes) for lost devices and consecutive I/O errors. Once the Session has
finalized, a failure that decides it is recorded as the health of the parity shard, or of the copies in the
part of the data area that could not be read, and the file is planned again.
