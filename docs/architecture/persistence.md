# Persistence and Recovery

Durable stores and recovery.

## Fact Sources

| Store | Runtime tables | Authoritative data |
| --- | --- | --- |
| Executor catalog | `jobs` | Job identity, kind, timestamps and revisions |
| Library catalog | `catalog_metadata`, `files`, `file_tags`, `file_versions`, `file_version_archives`, `media`, `positions`, `locations`, `file_locations`, `file_tracking_keys` | Format identity, organization, saved content/dates, copy health, originals and tracking |
| Settings store | `settings` | Independently stored Library, Preview, Job, Device and Compression settings groups, one `key`/`value` row each |
| Archive Job database | `job`, `config`, `items` | Specification, frozen inputs, copy results and submission checkpoints |
| Restore Job database | `job`, `config`, `files`, `media`, `copies` | One selected version/output per File row; the Media the Job may read; separate Media candidates with frozen placements |
| Scan Job database | `job`, `config`, `entries` | Specification, the medium a Media Scan identified, and one `entries` manifest in four column groups: the entry, what the read observed, the comparison with the Library, and publication/Preview |

These are three ownership categories. Executor, Library and Settings use the configured Catalog connections; Job bundles have separate SQLite databases. Each table row is declared in its owning module and new databases use those GORM row definitions, not independently maintained SQL schemas or a shared models layer. Runtime snapshots and query projections are assembled explicitly and are never schema inputs.

## Catalog Connections

Plain SQLite filenames retain their working-directory-relative or absolute path meaning, including POSIX `//` prefixes, when converted to a URI. URI escaping preserves spaces, `#` and literal `%` in filenames; explicit `file:` URIs retain their caller-supplied options.

The SQLite Catalog always uses WAL, selected after format admission, with one writer and a separate pool of at most four read-only connections, each with a 64 MiB page cache because bulk publication rewrites random index pages that the 2 MiB default kept reading back; a Catalog left in another journal mode is switched to WAL. The Catalog must reside on a local filesystem. Both drivers apply `synchronous=FULL` and a five-second busy timeout to every new connection; SQLite owns automatic checkpointing. Contradictory DSN journal/synchronous options, read-only service DSNs and in-memory SQLite Catalogs are rejected.

Read paths use the reader pool. Transactions bind every read and write to the transaction's own connection; they never borrow a second connection from the single-writer pool. Export reads one consistent transaction snapshot. WAL permits readers alongside a writer, not multiple simultaneous writers. Job bundle databases use WAL with `synchronous=FULL`, so each per-file commit costs one fsync and progress reads proceed beside the Job writer; their `-wal`/`-shm` sidecars belong to `state.db`. Commits stay per file: Jobs do not buffer results into larger transactions. Request-local and retained Identical databases keep their independent connection and lifetime policies. Read-only migration inspection does not change journal mode.

SQLite sidecars belong to the database. Backups must use the supported metadata export or a complete stopped-service installation backup; copying only a live main database file can omit committed WAL data. Startup format checks precede journal changes and schema initialization. Failed construction closes every pool already acquired, and shutdown releases readers before the writer.

Ordinary SQLite handles used by Jobs, temporary work and retained Identical results also default to a five-second busy wait on every connection, including replacements. Independent handles to the same file wait for short write transactions to finish instead of immediately failing concurrent progress reads or status writes. [Temporary work databases](../../internal/resource/temporary.go), such as File-operation manifests and Identical staging, are disposable and never reopened after a crash, so they open with `synchronous=OFF` and a truncating rollback journal and a commit costs no fsync; the read-order index sets its own journal while it sorts.

Archive selection preparation uses a disposable SQLite workset under `work/temporary/`, removed when preparation returns. Its `candidate_ids` table retains only File IDs for matching; current original facts are read from the Library, not copied into another persistent table. Scan selection ranges are derived from its specification and attempt state; matching evidence is embedded in `entries`. Neither workflow retains separate observation/original/scope tables.

Request-bound file operations use a temporary SQLite manifest of selected roots and planned primitives (`roots`, `steps`) for bounded traversal and outcomes. Each root's plan is written in one manifest transaction; the manifest is private to its request, so this is not a Catalog transaction. It is protected from Location access and removed when the request ends; it is neither a retained Job bundle nor another persistent database category.

[Temporary database ownership](../../internal/resource/temporary.go) closes the database before removing its uniquely allocated directory, including failed construction. Disposable runtime worksets, execution indexes, request results, script output and transient key files share `work/temporary/`. Each allocation has a UTC creation-time prefix and a unique suffix. Normal completion deletes it immediately; startup and hourly cleanup scan bounded directory batches and delete abandoned allocations older than seven days, and every unheld transient key directory regardless of age. Process-local ownership protects live operations without leases or heartbeat files. Failed deletion retains the path for retry and produces a warning; it does not prevent other leftovers from being removed. Each caller still owns its schema and semantics.
The HTTP service and Demo preparation configure Library's Work directory before admitting operations.

Durable Job bundles, recovery material and retained verification evidence are outside this expiry rule.
Same-filesystem atomic staging retains its publishing owner's lifetime. LTFS mount points are removed
only after unmount; expiry never recursively follows them or external Restore output paths.

## MySQL Catalog

MySQL 8.0.17 or later is supported: it adds the `utf8mb4_0900_bin` collation to the functional
index key parts and recursive common table expressions of 8.0.13. The database's default collation
must be `utf8mb4_0900_bin`, so Catalog tables compare names and paths by code point without
padding, as SQLite compares bytes; `utf8mb4_bin` would treat names differing only by trailing
spaces as equal. Startup refuses any other collation before format admission. Each session uses
`utf8mb4_0900_bin` literals,
`READ COMMITTED` isolation, affected-row counts of matched rows as in SQLite, and parsed
`DATETIME` values, which only the v0.1.x import reads.
Reads and writes share one pool of at most 16 connections, recycled after five minutes, so writes
run concurrently. Protobuf values and other values that can exceed 64 KiB (Settings values, Media
profiles, Position storage metadata, file and health details and Location configuration) are `mediumblob`/`mediumtext`;
SQLite keeps `blob`/`text`.

Catalog write transactions use [one entry](../../internal/resource/transaction.go) that repeats
the whole transaction after a MySQL deadlock (1213) or lock wait timeout (1205), at most three
more times; a nested transaction never repeats alone. Each body derives its results from its own
reads. A Library import, which consumes its input stream, runs once and reports such an error;
file-tree organization repeats only one primitive's short transaction and records its outcome in
the temporary manifest after the commit. Check-then-insert paths
rely on unique constraints rather than locking reads: a directory creation that loses to a
concurrent one adopts the committed directory, while Trash containers fail the
losing request with the constraint error. Settings saves are single upserts, and Job state and
revision changes stay serialized by the Executor's in-process revision lock. `ON DUPLICATE KEY
UPDATE` ignores a conflict target, so Catalog upserts either target only the primary key or
ignore every duplicate, as SQLite does.

The automatic installer and `yatm-migrate` install, upgrade and validate backups of SQLite
Catalogs only. Back up a MySQL Catalog with `mysqldump` while the service is stopped, together
with the Job bundles, or keep the Library alone with a metadata export, which excludes Settings
and Jobs.

## Paths

Relative paths hold at most 4096 bytes and each name at most 255 bytes, the common `PATH_MAX`
and `NAME_MAX`; Location roots also hold at most 4096 bytes. The [shared path
validators](../../entity/job.go) reject a longer path with an error naming it at every entry:
Location registration, Scan, Archive, Restore, Position import, file operations and the v0.1.x
import. A Scan entry with a longer path fails the Scan as an invalid name does.

`file_locations(location_id, path)`, `positions(media_id, path)` and
`locations(executor_id, root_path)` are unique over the complete path. SQLite uses unique indexes
over the full value. A MySQL index key holds at most 3072 bytes, so MySQL uses a same-named unique
functional index over `SHA2(path, 256)` and a `<name>_prefix` index over the first 750 characters
(600 for roots) for ordering, paging and equality lookups; `idx_positions_media_parent` keeps
380-character prefixes. The [path indexes](../../internal/library/path_index.go) are created
after AutoMigrate and an existing index of the same name is kept, so existing Catalogs are not
rebuilt. Prefix matches use byte ranges (`path >= 'dir/' AND path < 'dir0'`), never `LIKE` or
`substr`, whose case and length semantics differ between dialects.

## Derived Tape Data

Tape [position maps](read-planning.md#position-maps) are not stored; each read Session derives its
own from current drive observations. An existing Catalog may still contain the nullable
`media.tape_position_map` column; it is neither mapped, read nor written, and new Catalogs do not
create it.

Device settings are user-owned; each save replaces the whole group. A device's read parameters for
the loaded cartridge's density take precedence over built-in ones; admitted settings and parameters
remain frozen through the current operation. The Device group itself strips the built-in read
parameters before a save and attaches them to every value it returns. Saves and Calibration's
replacement of one device's set for a density are serialized under the group's lock, but a
whole-group save based on an earlier read still replaces parameters written after that read.

## Timestamps

Persisted instants use signed 64-bit Unix nanoseconds in explicitly named `_ns` columns and
fields. This includes the Catalog, Settings, Job manifests and attempt records, metadata backups,
Job bundle metadata. SQLite stores integers; JSON and JSONL store decimal
strings, so a browser never rounds an instant through a floating-point number. Optional unknown
dates remain absent; existing nonoptional unknown/unset sentinels remain zero. Epoch zero remains
a valid value where presence is represented separately, such as an optional Restore cutoff.

Sources with second or millisecond precision fill the remaining digits with zero. Nanoseconds
retain available precision but do not guarantee uniqueness or preserve a source timezone. The
supported signed range is approximately 1677–2262. [Checked conversion](../../entity/time.go)
rejects instants outside that range before persistence instead of allowing `UnixNano` to wrap.
Runtime filesystem and Media descriptors may keep `time.Time`; their persistence boundaries own
the conversion. The supported v0.1.x reader still accepts its original date encoding.

Elapsed durations, timeouts and video offsets retain their documented units. Runtime elapsed-time
measurement uses Go's monotonic clock where available; persisted attempt start/finish instants
do not change the millisecond unit of the public elapsed duration.

## Published Data Formats

The current v1 implementation uses revision 1 for the Catalog and Job bundle. The Library JSONL
contract uses version 1. The [pre-stable compatibility policy](../README.md#pre-stable-compatibility)
governs changes between unpublished or pre-stable v1 builds; the same marker does not promise a
compatible layout. Software release numbers and data-format revisions are
independent.

| Artifact | Identity | Current revision |
| --- | --- | --- |
| Shared Library/Executor Catalog | `catalog_metadata` singleton, `format = yatm-catalog` | `revision = 1` |
| Job bundle | `job.json`, `format = yatm-job-bundle` | `format_version = 1` |
| Library metadata backup | JSONL header, `format = yatm-library-backup` | `version = 1` |

[Format checks](../../internal/dataformat/catalog.go) validate identity and revision
before schema changes. Incompatible pre-stable revisions are rejected without rewriting or deleting their data. Fresh initialization requires an empty database; the lack
of a `jobs` table alone does not make a database empty. The supported offline legacy
migration establishes the same Catalog and bundle identities and revision 1 as fresh creation.
Job bundles share one format definition across runners and the migrator.

Only the v0.1.x migration path is supported and writes the current layout; an Alpha Catalog or bundle with the current marker and
revision is used as it stands, without layout checks or conversion, and a deployed one is converted by hand. Bundle and backup
readers require their current timestamp shape. Migrated v0.1.x Restore candidates carry
no placement detail, so their locators are absent.

Unmarked nonempty catalogs, prototype JSONL headers, unmarked pre-stable bundles and
unknown format revisions are rejected with their data retained. Prototype
identifiers do not reserve revisions in the supported families. Disposable
development fixtures require an explicit reset.

Legacy whole-object JSON remains a separate supported import. Its compressed protobuf
header, encryption-key prefix and opaque signature bytes retain their original
encoding. LTFS/tar profiles identify physical storage contracts,
not Catalog revisions or backup versions. Existing wire names such as the compressed
protobuf header, key/signature headers and `ltfs_v1` identify actual encodings;
they are independent of the `v0.1.x` and v1 software release names.

## Job Bundle

Each Job owns `work/jobs/<job_id>/`: `job.json` describes the bundle, `state.db` stores execution state, `job.log` records events, `media.jsonl` records the outcome of each Media operation ([`media.jsonl`](jobs.md#mediajsonl)). LTFS logs/indexes live below `tapes/<barcode>/`; the existing Media/Job profiles retain their keys, and a Media Scan's specification retains a key given for a Tape without a record until the Job is deleted, without returning it. Temporary script key files do not become additional durable recovery records. The complete append-only log remains with its Job until deletion; it is not rotated or truncated. A bundle is the retention and cleanup unit; detailed Job state is never a Library blob.

[Bundle creation](../../internal/executor/db.go) finishes before Create returns. [Job records](../../internal/executor/job.go) keep authoritative durable status and priority in the Job database's single `job` row. The private `jobs` catalog row contains only identity, the Job kind set at creation, navigation timestamps and revision; runtime `Job` snapshots combine that row with the authoritative Job record and the attached runner's live phase. A Job's state and live phase are read from its own record on every hydration, so no catalog column carries either, and a new revision is published when the durable state changes. A Job's list name derives from its own parameters and the Library when it is read; the catalog stores no Location or Media of a Job, and Jobs are filtered by kind only. A Calibration's measured moves are appended to `moves.jsonl` in its Job directory as protojson lines, and a last line cut short by a crash is skipped when read.

Tar profile and locator variants occupy the existing Media profile and Position storage BLOBs;
A Restore copy freezes its placement: the derived order key and the path that page its reads in physical order are columns, and the
Library copy it came from, its nullable storage metadata and its stored size are one `placement_detail` Protobuf value. The
Media identity and profile live once per Media in the bundle `media` table, whose ID is the Library Media ID. A Restore file keeps its
entry (item, path, File, content size, last archive time) and the flags SQL counts (`result_completed`, `result_damaged`,
`result_linked`) as columns; the selected version (`selected`), the output stage (`output_stage`: pending, ready, finalized, with
`output_read_media_id`) and the result (`result_detail`: written signature and size, message, linked File) are not scattered into
more columns. A read copy keeps `health_pending` until its Session finalizes and `health_detail` (status and check time).
A Scan entry is its Location and path plus three column groups with separate writers, because Preview can run during the comparison.
The observed group (`observed_*`) holds what enumeration and the read found, and the comparison rewrites it only for a compressed copy
read as is, so that the entry describes the recorded copy (Preview never writes it): the signature of the uncompressed content, the content
size summed for progress, the stored size when a copy is compressed, the unread flag, the read-order key derived from the placement,
native evidence (`observed_native_*`) and an `observed_detail` Protobuf value (mode, mtime, the path the read opened, the Media
placement, the read time and a per-file failure). The matched group (`matched_*`) holds the Library File, the change, the finding
and a `matched_detail` value (the compared Media copy and what the Library recorded before publication). The remaining columns are
`published` and `preview_error`. A content hash is derived from the signature; it has no column. A Media Scan keeps the medium it identified in `config`. There are no separate tar
inventory, locator-map or per-file xattr tables. [Library](library.md#archive-inventory) owns validation
and [Jobs](jobs.md#restore) owns frozen candidate use.

## Mutation and Pagination Rules

- Application reads and writes use GORM so hooks, nullable signature handling, and timestamp semantics remain active. Job catalog timestamps and soft deletion follow the shared nanosecond storage contract.
- Library catalog updates use operation-local GORM model values because update callbacks and save hooks can mutate the model passed to a write.
- Current Job mutations use the Executor's `withNextJobRevision` allocator and explicit GORM writes/transactions, not Job-model revision hooks. Every mutated row gets a distinct revision; polling orders by `(revision, id)` but exposes a revision-only cursor because those revisions are unique. Initial/older pages use the snapshot revision and Job ID; tombstones remain visible to change polling. High-frequency progress is not a catalog fact.
- Explicit transactions are avoided by default: an existing operation boundary or a single statement carries ordinary writes. A transaction is introduced only for a concrete consistency requirement that nothing else satisfies; the invariant that requires it is documented, its scope stays minimal, and it never substitutes for operation admission, validation or recovery. Catalog transactions never span physical I/O or long-running work. The supported operating model has one service process and one operator, so a transaction is not a guard against concurrent writers, and code does not re-read or re-check a fact it has just written or validated. Bulk work commits in bounded batches, each leaving a valid state on its own, so a crash or cancellation keeps the finished batches and a repeat continues from them; atomicity across a whole bulk operation is not a requirement unless the owning document states the invariant that needs it.
- Separately queried or indexed values are columns. Location's unindexed Ignore and mmap settings share one Protobuf `config` column; its separately queried Restore preference remains a column. Typed protobuf blobs hold cohesive specification/results or backend metadata; Scanner/Valuer implementations handle their encoding.
- Location revisions advance through GORM save hooks for configuration and successful publication changes. A live Search cursor binds the Location, path, query and lexical continuation, not a directory snapshot. Request references name the Location and relative path; an operation resolves the current object once for the action it is performing.
- Global configuration uses `settings(key, value)`. The independent typed groups in the [Settings module](../../internal/settings/settings.go) bind `general`, `library`, `preview`, `jobs`, `devices` and `compression` to protobuf JSON values, defaults and validation. The DEVICE group occupies one `devices` row; its configured-device entries are preferences, not hardware authorization or persisted capability reports. The process composition root migrates the `settings` table after the Library, and Library migration does not create it. Reads never insert defaults, and each save replaces one complete group. A malformed stored group is reported instead of becoming defaults. Fields unknown to the running build are ignored on read and omitted by the next save, so Settings stay readable across builds. Visibility of Files without saved versions (Library group) and Trash-removal confirmation (General group) default on and remain independent; preference changes never collect files. Queries resolve visibility before filtering/paging, and jobs freeze the resolved scope. Library metadata backups do not contain Settings.
- Large manifests and Positions use ordered, indexed pages or streams. `parent_path` indexes direct physical children. Query aggregates from authoritative rows instead of adding duplicate counters when the query is bounded and indexed.
- Restore's optional complete read plan is a disposable execution index under `work/temporary/`, not part of the Job bundle or Library. It maps computed ranks to existing Copy IDs, retains physical locators unchanged and is rebuilt for a new explicit attempt. The [read-order owner](read-planning.md#software-read-ordering) defines its bounded planning and cleanup; no retained schema migration or automatic resume is involved.
- File, Tag, duplicate-group and duplicate-member cursors have distinct centrally declared operation kinds as well as query bindings. A cursor from another operation cannot be reused as a directory continuation.
- Keep Library transactions metadata-only and limited to their publication work; perform source reads, ACP, mount operations, and validation before opening them.

Maintenance constraints require new catalog-visible mutation paths to maintain revisions through the path that owns them: GORM save hooks for Library rows and the Executor's revision allocator for Job rows.

## Recovery Boundary

The [Job lifecycle](jobs.md#shared-lifecycle) owns durable states, live phases and which failures return to `READY`. Normal shutdown lets an active operation finish or clean up; process restart does not resume an interrupted live phase.

Library and Job commits are separate. A successful Library commit remains authoritative even if the following Job checkpoint fails; there is no distributed transaction, mid-operation attempt journal, or extra SIGKILL/power-loss recovery protocol. Archive initialization resets leftover STAGED rows. Unexpected Volume files can be examined through explicit Scan.

[Media publication](../../internal/library/media_commit.go), which ends an Archive and applies a Media Scan of a medium without a record, reads and validates its ordered files outside the Catalog and commits them in batches of 200,000. The first batch creates a new Media record. Each batch commits its files' Positions with the versions and save times an Archive selected, the directory summaries above them, the Media's written bytes and capacity, and the versions of the originals whose content its copies hold, so every committed batch is a valid Library: each Position is a verified copy, and the totals and summaries count exactly the committed files. A failure or crash keeps the committed batches. Repeating the same publication skips the leading files whose path the Media already holds with the same signature and size, and ends with the Catalog one uninterrupted publication produces; a held path with other content fails it. A new Media whose identity and profile are already registered continues only when it holds the publication's first copy; otherwise the identity is taken. A new Scan of a medium whose publication failed compares with the copies the committed batches recorded. An Archive does not repeat a publication: its next Media attempt resets the STAGED rows and copies those files again, so the copies the committed batches published stay as valid additional copies. A Tape or Volume record the first batch created is written again only by APPEND, and a Disc is never written again.

Media deletion removes each Media's file Positions and then its directory Positions in path pages of 1,000, each its own write, and then the Media row; an interruption leaves that Media with the rest of its Positions, every remaining file under its directories, and deleting it again continues. Its dry run counts on the reader pool. Unregistering a Location likewise removes its originals with their tracking keys in batches of 1,000, each one write, and then the Location row, and [Trim](library.md#trim) deletes each batch of 1,000 as one write.

Restore publishes Library associations before its Job checkpoint. If that checkpoint fails, the Library commit remains authoritative and the error is returned; there is no permanent receipt, inferred replay or automatic completion repair. A Media Scan applies the copy health its read observed, compared with the recorded Positions after the read, once Session Finalize confirms the medium. Detailed per-item results remain in each Job bundle.

File operations update their original associations and return the request outcome without a persistent result table or automatic metadata retry. Their temporary manifest is removed at request end. [Physical-operation outcomes](library.md#physical-file-operations) define partial failure and explicit follow-up; no filesystem rollback is attempted.

[Recovery](../../internal/executor/recovery.go) removes only literally empty incomplete Job directories. A missing bundle preserves its catalog entry and reports an error. Missing metadata/state files, invalid manifests/configuration, symlinks and nonempty orphan bundles are reported and preserved for inspection, not recursively deleted as unfinished creations. [Catalog updates](../../internal/executor/job.go) and [kind-specific runners](jobs.md) define the implemented checkpoints. [Offline migration](../operations/migration.md) owns temporary staging/backup tables; those tables are not part of the runtime schema.
