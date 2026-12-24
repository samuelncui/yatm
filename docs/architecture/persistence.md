# Persistence and Recovery

Durable stores and recovery.

## Fact Sources

| Store | Runtime tables | Authoritative data |
| --- | --- | --- |
| Executor catalog | `jobs` | Job identity, kind, timestamps and revisions |
| Library catalog | `catalog_metadata`, `files`, `file_tags`, `file_versions`, `file_version_archives`, `media`, `media_series`, `parity_shards`, `positions`, `locations`, `file_locations`, `file_tracking_keys` | Format identity, organization, saved content/dates, Media series and their parity shards, copy health, originals and tracking |
| Settings store | `settings` | Independently stored Library, Preview, Job, Device and Compression settings groups, one `key`/`value` row each |
| Archive Job database | `job`, `config`, `items` | Specification, frozen inputs, copy results and submission checkpoints |
| Restore Job database | `job`, `config`, `files`, `media`, `copies` | One selected version/output per File row, with the sources of its [rebuild](restore.md#series-fallback) and those its intermediate result holds; the Media the Job may read; separate Media candidates with frozen placements |
| Scan Job database | `job`, `config`, `entries` | Specification, the medium a Media Scan identified, and the `entries` manifest ([Scan](scan.md#job-database)) |

These are three ownership categories. Executor, Library and Settings use the configured Catalog connections; Job bundles have separate SQLite databases ([Job bundle](jobs.md#job-bundle)). Each table row is declared in its owning module and new databases use those GORM row definitions, not independently maintained SQL schemas or a shared models layer. Runtime snapshots and query projections are assembled explicitly and are never schema inputs.

## Catalog Connections

Plain SQLite filenames retain their working-directory-relative or absolute path meaning, including POSIX `//` prefixes, when converted to a URI. URI escaping preserves spaces, `#` and literal `%` in filenames; explicit `file:` URIs retain their caller-supplied options.

The SQLite Catalog always uses WAL, selected after format admission, with one writer and a separate pool of at most four read-only connections, each with a 64 MiB page cache because bulk publication rewrites random index pages that the 2 MiB default kept reading back; a Catalog left in another journal mode is switched to WAL. The Catalog must reside on a local filesystem. Both drivers apply `synchronous=FULL` and a five-second busy timeout to every new connection; SQLite owns automatic checkpointing. Contradictory DSN journal/synchronous options, read-only service DSNs and in-memory SQLite Catalogs are rejected.

Read paths use the reader pool. Transactions bind every read and write to the transaction's own connection; they never borrow a second connection from the single-writer pool. Export reads one consistent transaction snapshot. WAL permits readers alongside a writer, not multiple simultaneous writers. Job bundle databases use WAL with `synchronous=NORMAL`, so progress reads proceed beside the Job writer and no per-file commit waits for the disk: SQLite flushes them at its checkpoints. A crash of the service loses no commit; a power loss can take back the last ones but leaves the database consistent, and the Library, whose commits are flushed, keeps what it recorded. Their `-wal`/`-shm` sidecars belong to `state.db`. A Job commits its results in bounded batches, each as soon as it is complete. Request-local and retained Identical databases keep their independent connection and lifetime policies. Read-only migration inspection does not change journal mode.

SQLite sidecars belong to the database. Backups must use the supported metadata export or a complete stopped-service installation backup; copying only a live main database file can omit committed WAL data. Startup format checks precede journal changes and schema initialization. Failed construction closes every pool already acquired, and shutdown releases readers before the writer.

Ordinary SQLite handles used by Jobs, temporary work and retained Identical results also default to a five-second busy wait on every connection, including replacements. Independent handles to the same file wait for short write transactions to finish instead of immediately failing concurrent progress reads or status writes. [Temporary work databases](../../internal/resource/temporary.go), such as File-operation manifests, Archive selection observations and Identical staging, are disposable and never reopened after a crash, so they open with `synchronous=OFF` and a truncating rollback journal and a commit costs no fsync; the read-order index sets its own journal while it sorts.

[Temporary database ownership](../../internal/resource/temporary.go) closes the database before removing its uniquely allocated directory, including failed construction. Disposable runtime worksets, execution indexes, request results, script output and transient key files share `work/temporary/`. Each allocation has a UTC creation-time prefix and a unique suffix. Normal completion deletes it immediately; startup and hourly cleanup scan bounded directory batches and delete abandoned allocations older than seven days, and every unheld transient key directory regardless of age. Process-local ownership protects live operations without leases or heartbeat files. Failed deletion retains the path for retry and produces a warning; it does not prevent other leftovers from being removed. Older directories in shared system temporary storage are never swept automatically. Each caller still owns its schema and semantics.
The HTTP service and Demo preparation configure Library's Work directory before admitting operations.

Durable Job bundles, recovery material and retained verification evidence are outside this expiry rule.
Same-filesystem atomic staging retains its publishing owner's lifetime. LTFS mount points are removed
only after unmount; expiry never recursively follows them or external Restore output paths.

## PostgreSQL Catalog

PostgreSQL 15 or later is supported. The database's encoding must be `UTF8`, and its default collation and
character type `C` of the `libc` provider, so Catalog tables compare names and paths byte by byte and a
search ignores the case of A to Z alone, as on SQLite; `CREATE DATABASE <name> TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER libc
LC_COLLATE 'C' LC_CTYPE 'C'` creates one. Startup refuses any other database or an older server before
format admission. The DSN is an ordinary PostgreSQL connection string. [Each session](../../internal/resource/postgres.go) uses
`READ COMMITTED` isolation and plans every execution of a statement anew, so that a plan made while a table
was empty does not outlive that. Reads and writes share one pool of at most 16 connections, recycled
after five minutes. Binary columns are `bytea`.

Catalog write transactions use [one entry](../../internal/resource/transaction.go) that repeats
the whole transaction after a deadlock (40P01) or a serialization failure (40001), at most three more
times; a nested transaction never repeats alone. Each body derives its results from its own reads. A
JSON Lines import, which consumes its input stream, runs once and reports such an error; file-tree
organization repeats only one primitive's short transaction and records its outcome in the temporary
manifest after the commit. A change of a [tree of paths](#paths) locks the row of its owner, and a change
of a [Media series](media-series.md) member's facts, which are part of its profile, the row of that Media.

No foreign key ties a row to the File or the saved version it refers to, so a transaction that deletes one
of these runs beside no other write transaction, as every transaction does on SQLite: on PostgreSQL an
advisory lock, which the other ones share, is taken before anything else. An import, Trim, a merge, a permanent
removal and the removal of a saved version therefore wait until a running publication batch has committed,
and later writers wait for them. For the same reason, on either database, a transaction that writes a File
below a directory reads that directory itself, and one that deletes a directory looks for Files below it. Two publications still run together and do not see each other's uncommitted
rows: when a Scan records an original while an Archive commits a copy of the same content, neither may
record the saved version of that original, and the next Scan of it does.

Other check-then-insert paths rely on unique constraints rather than locking reads: a directory creation that
loses to a concurrent one adopts the committed directory, while Trash containers fail the losing request
with the constraint error. A statement that fails aborts its transaction, so a name is allocated by an
insert that skips a taken one. Settings saves are single upserts, and Job state and revision changes stay
serialized by the Executor's in-process revision lock.

A metadata export reads one `REPEATABLE READ` snapshot. An import writes rows with their IDs and then
moves the ID sequences past them, never back.

Models, queries and their results are the same on SQLite and PostgreSQL. Only
[`internal/resource`](../../internal/resource) knows which one a Catalog uses, and owns what differs between
them: connections, startup checks, write transactions, snapshots, ID sequences and text matching.

The automatic installer and `yatm-migrate` install, upgrade and validate backups of SQLite Catalogs
only. The [installation guide](../operations/install.md#postgresql-catalog-backup) backs a PostgreSQL
Catalog up with its Job bundles; a metadata export keeps the Library alone and excludes Settings and
Jobs. No tool moves an existing SQLite Catalog to PostgreSQL with its Settings and Jobs; a metadata export
imported into a new PostgreSQL Catalog carries the Library alone.

## Paths

The [path limits](contracts.md#path-limits) bound every stored path; they are the common `PATH_MAX` and `NAME_MAX`.

`positions` and `file_locations` are trees in their own tables, one for each Media and one for each
Location, and [one implementation](../../internal/library/path_tree.go) finds, places and removes the rows
of both:

- Every directory above a copy or an original is a row. `parent_id` is the row of the directory above, 0 at
  the top, and `name` one path component. The owner (`media_id` or `location_id`) with `parent_id`, `name`
  and `is_dir` is unique, so a file and a directory may have one path: the record of a file that is gone
  stays beside a directory that took its place.
- `path` is the whole path, on every row, and a directory's ends with a slash. It always agrees with
  `parent_id` and `name`, because one function derives them from it. No index holds a whole path:
  PostgreSQL limits an index entry to about 2,700 bytes. A condition on `path` therefore stands only beside
  one that already selects few rows through an index.
- An exact path is resolved from the top, a level at a time, with pairs of `parent_id` and `name`; the
  directories of a batch are resolved once. Everything below a directory is read by walking its
  directory rows down in bounded pages. Pages over a whole Media or Location follow `(parent_id, name)`, so
  the files of one directory stand together, while the directories have no order of their own.
- Moving a directory changes the place of its row and the `path` of every row below it.
- A directory row exists exactly while something is below it: it is created before the first row in it
  and removed with the last, and nothing removes one while a row can be added below it. A transaction that
  adds, moves or removes rows therefore locks the row of the Media or Location before any of them, two
  Locations in the order of their IDs, unless it runs beside no other writer, as one that deletes Files does.

A row of `file_locations` has its own `id`, by which it is written once that is known. `file_id` is unique and
finds the original of a File; it is NULL on a directory.

A Location's root path is unique among those of its Executor without an index, so it may take the whole path
limit; [Library](library.md#registered-originals) owns that check.

## Derived Tape Data

Tape [position maps](tape.md#position-maps) are not stored; each read Session derives its
own from current drive observations. An existing Catalog may still contain the nullable
`media.tape_position_map` column; it is neither mapped, read nor written, and new Catalogs do not
create it.

## Timestamps

Persisted instants use signed 64-bit Unix nanoseconds in explicitly named `_ns` columns and
fields. This includes the Catalog, Settings, Job manifests and attempt records, metadata backups,
Job bundle metadata. SQLite stores integers; JSON and JSONL store decimal
strings, so a browser never rounds an instant through a floating-point number. Optional unknown
dates remain absent; existing nonoptional unknown/unset sentinels remain zero. Epoch zero remains
a valid value where presence is represented separately, such as an optional Restore cutoff.

Sources with second or millisecond precision fill the remaining digits with zero. Nanoseconds
retain available precision but do not guarantee uniqueness or preserve a source timezone. Out-of-range
instants are rejected by the [checked conversion](contracts.md#time-values) before persistence.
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

## Mutation and Pagination Rules

- Application reads and writes use GORM so hooks, nullable signature handling, and timestamp semantics remain active. Job catalog timestamps and soft deletion follow the shared nanosecond storage contract.
- Library catalog updates use operation-local GORM model values because update callbacks and save hooks can mutate the model passed to a write.
- Current Job mutations use the Executor's `withNextJobRevision` allocator and explicit GORM writes/transactions, not Job-model revision hooks. Every mutated row gets a distinct revision; polling orders by `(revision, id)` but exposes a revision-only cursor because those revisions are unique. Initial/older pages use the snapshot revision and Job ID; tombstones remain visible to change polling. High-frequency progress is not a catalog fact.
- Explicit transactions are avoided by default: an existing operation boundary or a single statement carries ordinary writes. A transaction is introduced only for a concrete consistency requirement that nothing else satisfies; the invariant that requires it is documented, its scope stays minimal, and it never substitutes for operation admission, validation or recovery. Catalog transactions never span physical I/O or long-running work. The supported operating model has one service process and one operator, so a transaction is not a guard against concurrent writers, and code does not re-read or re-check a fact it has just written or validated. Bulk work commits in bounded batches, each leaving a valid state on its own, so a crash or cancellation keeps the finished batches and a repeat continues from them; atomicity across a whole bulk operation is not a requirement unless the owning document states the invariant that needs it. Moving a directory of originals has one: the directory's row and every path below it name the same place, so the move is one transaction, which rewrites the paths with one statement for up to 100 directories of a level.
- Separately queried or indexed values are columns, and so are the facts a file has in every table: `signature`, `size`, `mode` and `mtime_ns` are the same columns in `positions`, `file_locations` and `file_versions`. Location's unindexed Ignore and mmap settings share one Protobuf `config` column; its separately queried Restore preference remains a column. Typed protobuf blobs hold cohesive specification/results or backend metadata; Scanner/Valuer implementations handle their encoding.
- Location revisions advance through GORM save hooks for configuration and successful publication changes. A live Search cursor binds the Location, path, query and lexical continuation, not a directory snapshot. Request references name the Location and relative path; an operation resolves the current object once for the action it is performing.
- Global configuration uses `settings(key, value)`; the [Settings module](settings.md#groups-and-storage) owns its typed groups, defaults and table rules.
- Large manifests and Positions use ordered, indexed pages or streams. Query aggregates from authoritative rows instead of adding duplicate counters when the query is bounded and indexed.
- Restore's optional complete read plan is a disposable execution index under `work/temporary/`, not part of the Job bundle or Library. It maps computed ranks to existing Copy IDs, retains physical locators unchanged and is rebuilt for a new explicit attempt. The [read-order owner](read-planning.md#software-read-ordering) defines its bounded planning and cleanup; no retained schema migration or automatic resume is involved.
- File, Tag, duplicate-group and duplicate-member cursors have distinct centrally declared operation kinds as well as query bindings. A cursor from another operation cannot be reused as a directory continuation.
- Keep Library transactions metadata-only and limited to their publication work; perform source reads, transfers, mount operations, and validation before opening them.

Maintenance constraints require new catalog-visible mutation paths to maintain revisions through the path that owns them: GORM save hooks for Library rows and the Executor's revision allocator for Job rows.

## Recovery Boundary

The [Job lifecycle](jobs.md#shared-lifecycle) owns durable states, live phases and which failures return to `READY`. Normal shutdown lets an active operation finish or clean up; process restart does not resume an interrupted live phase, and settles a Job that was still being prepared as `FAILED`.

Library and Job commits are separate. A successful Library commit remains authoritative even if the following Job checkpoint fails; there is no distributed transaction, mid-operation attempt journal, or extra SIGKILL/power-loss recovery protocol. Archive initialization resets leftover STAGED rows. Unexpected Volume files can be examined through explicit Scan.

[Media publication](../../internal/library/media_commit.go), which ends an Archive and applies a Media Scan of a medium without a record, reads and validates its ordered files outside the Catalog and commits them in batches of 200,000. The first batch creates a new Media record. Each batch commits its files' Positions with the versions and save times an Archive selected, the directories above them, the Media's written bytes and capacity, and the versions of the originals whose content its copies hold, so every committed batch is a valid Library: each Position is a verified copy, and the totals count exactly the committed files. A failure or crash keeps the committed batches. Repeating the same publication skips the leading files whose path the Media already holds with the same signature and size, and ends with the Catalog one uninterrupted publication produces; a held path with other content fails it. A new Media whose identity and profile are already registered continues only when it holds the publication's first copy; otherwise the identity is taken. A new Scan of a medium whose publication failed compares with the copies the committed batches recorded. An Archive does not repeat a publication: its next Media attempt resets the STAGED rows and copies those files again, so the copies the committed batches published stay as valid additional copies. A Tape or Volume record the first batch created is written again only by APPEND, and a Disc is never written again.

Media deletion removes each Media's copies in pages of 1,000, each its own write together with the directories it leaves empty, and then the Media row; an interruption leaves that Media with the rest of its copies under their directories, and deleting it again continues. A Media series member it keeps has its profile marked lost first, which every publication to the member checks under the same row lock, then its copies marked missing in ID pages of 1,000, each its own write, and then the parity shards it holds; deleting every member of a series removes the series' scratch directories, then its parity shards, before its members, so a repeat continues in each case. Its dry run counts on the reader pool. Unregistering a Location likewise removes its originals with their tracking keys and the directories they leave empty in batches of 1,000, each one write, and then the Location row, and [Trim](library.md#trim) deletes each batch of 1,000 as one write.

A [Media series](media-series.md) spreads over the Library, the scratch directories and the Media, and each step leaves them in agreement for the next one. A member's row and the rows of the parity shards it holds commit in one transaction once the Media holds them, and their local copies are deleted afterwards. A data object commits, with the member's seal when the member is full, after the local data shards are synced and before the object's files are published. The data shards of a parity group are deleted once every parity shard of the group is a complete local file. A closed series is recorded after its scratch directories are gone. Startup continues the computations of sealed members in the background, and the next Job that opens the series removes what an interruption left beyond the records: the unrecorded end of the last member's data shards, those of a member never registered, temporary files and shard files no longer needed. Nothing else is resumed: a new write follows the [failure rules](media-series.md#failures).

A Restore's intermediate results are files in the parity-shard [scratch directory](media-series.md#scratch-directories), which hold nothing the Media and the other scratch files do not; the Job database names each one only after it is durable, and Job deletion removes them.

[Restore](restore.md#restore-outcomes) publishes Library associations before its Job checkpoint, and a [Media Scan](scan.md#media-scans) applies the copy health its read observed once Session Finalize confirms the medium. Detailed per-item results remain in each Job bundle.

[File operations](file-operations.md#physical-file-operations) own their outcomes, partial failure and explicit follow-up, and [Library publication](library.md#file-operation-publication) writes no result row.

[Recovery](../../internal/executor/recovery.go) removes only literally empty incomplete Job directories. A missing bundle preserves its catalog entry and reports an error. Missing metadata/state files, invalid manifests/configuration, symlinks and nonempty orphan bundles are reported and preserved for inspection, not recursively deleted as unfinished creations. [Catalog updates](../../internal/executor/job.go) and each kind's runner ([Archive](archive.md), [Restore](restore.md), [Scan](scan.md) and [Calibration](calibration.md)) define the implemented checkpoints. [Offline migration](../operations/migration.md) owns temporary staging/backup tables; those tables are not part of the runtime schema.
