# Restore

What the Restore Job kind decides: how selected versions become a frozen manifest, how a Media operation reads them to a destination, and what the Job records. [Library](library.md#restore-publication) owns how a restored File publishes, [Jobs](jobs.md) the lifecycle and read failures every kind shares.

[Restore indexing](../../internal/executor/restore/init.go) accepts file/directory selections following a latest or inclusive recorded-time cutoff policy, plus explicit FileVersion IDs. [Shared selection resolution](../../internal/library/restore_selection.go) serves both inspection and indexing. Explicit versions replace automatic selection for their File, including a File inside a selected directory; several explicit versions remain separate outputs. Roots and overlaps are deduplicated with bounded traversal. It freezes version content, own mode/mtime, File identity and Library-root-relative target path in [selected File rows](../../internal/executor/restore/file.go), then pages signature-matched Positions into bounded physical [Copy rows](../../internal/executor/restore/copy.go). Missing copies are errors, not permission to substitute older versions.

A File with no saved version has nothing to restore: preparation leaves it out and records a warning in the Job log, and inspection counts it as skipped. Only newer archive dates and unknown archive dates are unmatched selection results, separate from a chosen version with no usable copy. Unmatched selections block preparation by default. `skip_unmatched_versions` requires a cutoff and explicit consent; it skips only automatic unmatched selections, never missing-copy errors. An all-skipped selection cannot become an executable Job. Inspection reports unmatched/skipped counts and resolved version/date details only for bounded explicit regular-file roots or explicit versions, not an entire directory manifest. Directory membership and logical output paths use the Library at preparation, not historical directory snapshots.

## Job Database

Tar profile and locator variants occupy the same Media profile and Position storage BLOBs [Library](library.md#archive-inventory) defines. The `files` table freezes one row per selected version: the entry (item, output path, File, content size, last archive time), the `selected` version (version, logical name/parent, reconnect decision, desired path, signature, mode, mtime), the output stage (`output_stage`: pending, ready or finalized, with the Media it was read from in `output_read_media_id`), and the result (the completed, damaged and linked flags SQL counts as the columns `result_completed`, `result_damaged` and `result_linked`, and a `result_detail` holding the written signature and size, the message and the linked File). The `media` table holds the identity and profile of each Media the Job may read, once, keyed by the Library Media ID. `copies` contains only persisted Media-candidate facts: the Media, the status, the derived order key and path, a `placement_detail` with the Library copy, the nullable frozen storage metadata and the stored size, the pending health publication (`health_pending`, kept until its Session finalizes) and a `health_detail` (status and check time). Profile and locator messages are copied when captured and when assembled for use; reopening the bundle uses the same facts. Native and migrated v0.1.x candidates can have absent locators. Execution explicitly assembles a private runtime candidate from one Copy row and the matching File row; it never hydrates execution fields into the persisted Copy type. The latest selected version per logical File is the only reconnect candidate. Once the manifest is frozen, the remaining Media work uses its persisted output paths without selecting newer versions from the Library. [Library](library.md#archive-inventory) owns validation of the locators.

Restore's file and progress replies read the Restore bundle and add no stored field, and its Media reply
counts the bundle's copies and takes each Media's identity from the Library, failing while a Media record is missing: a file reply's
`sha256` and `actual_sha256` are the SHA-256 that a version-1 signature names (empty for any other signature), and the candidate page
orders by Media and copy ID.

The Restore manifest listing follows the shared [paging request](jobs.md#manifest-paging): the Media listing orders by Media ID, and the Files listing by the composite `(media_id, id)`, which carries an index, so one sequence spans every required Media. The Restore result summary — verified, damaged, unlinked and pending items — is counted before indexing's output preparation and before each Media attempt, and every item checkpoint advances it.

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
ambiguous one fail identification, and a medium that is not a pending candidate of the Job fails before mounting. [Media admission](jobs.md#media-admission) resolves that Media record once and checks its identity and profile against the frozen candidate before the read Session opens.
Sequential tar reads use logical Tape file/header order. [Media/I/O](media-io.md) owns physical lifetime; the stored Tape profile decides the record policy ([Tape formats](tape-formats.md#tape-profile)).

Candidate listing reports missing catalog Media explicitly, including its ID; it never silently removes a frozen candidate from the response. Catalog metadata must be restored before that candidate can be used.

A transfer stop cause propagated to an unopened copy candidate is attempt unavailability, as it is for an unopened [Scan](scan.md#read-failures-and-incomplete-results) endpoint: the copy keeps PENDING and no copy-health observation is manufactured.

### Setuid and Setgid

A program saved for one user must not come back as one that runs as another, so a restored file that does not get its original owner gets neither bit, as after `cp -p`. The transfer engine sets them only from a source that records the owner, which a native copy such as a Volume's does and a tar member does not. The version's mode, applied afterwards, never adds either bit: an output keeps one only when it already carries it and the version has it too, which also holds for an adopted output. Each output that lacks a bit of its version is named in the Job log, its recorded original has the mode the file really has, and the version keeps its own. The exception is a service that does not run as root: it cannot give a file another owner, yet the bits of a native copy stay on its output, under the service's user.

### Staged Outputs

Finalizing a Media publishes every output staged from it that has no result yet, whether an earlier
operation staged it or this one, and whether or not the read came to it. The Job was idle in between, so
[each operation](../../internal/executor/restore/output.go) checks what earlier ones staged before it reads:
the outputs of the loaded Media and those of its pending files. An undamaged output whose
fresh `Lstat` still shows a regular file with the recorded size and the version's mode/mtime, apart from a
[setuid or setgid bit](#setuid-and-setgid) it lacks, is trusted without reading it again; any difference,
and every damaged output, needs a full content verification against the recorded signature. An output that does not hold its recorded bytes, or cannot be read, is pending again: the same operation restores a missing or empty one from the loaded Media,
and other content fails that item alone and stays in place. So nothing gets a result whose bytes were not
verified since the Job was last idle. An output that this Job did not stage is adopted only after a content
read.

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

Default Restore candidates are healthy and are still validated during transfer; [one Library rule](../../internal/library/position_health.go) defines candidate health for Restore preparation and selection inspection. `allow_damaged_copies`, frozen in the specification and off by default, additionally permits damaged/previously unreadable copies after normal candidates; known missing copies are not candidates. It never relaxes identity/path checks. Results distinguish verified, damaged, unlinked and pending items; merely producing a file is not verified success.
