# APIs and services

Status: Current v1 development architecture.

The published programmatic surface comprises gRPC services, HTTP resource endpoints,
and their contracts. [User interface](ui.md) owns the browser behavior built on them,
the [command-line interface](../operations/cli.md) owns the scripted surface that calls the same
methods, and [Interface contracts](contracts.md) owns the rules shared across surfaces.

| Service | Responsibility |
| --- | --- |
| [LibraryService](../../entity/library_service.proto) | Tags and Library maintenance |
| [MediaService](../../entity/media_service.proto) | Media, rename, inventory listed by directory or health, resolving pending differences, Media series, and device discovery |
| [PreviewService](../../entity/preview.proto) | Existing current-content or saved-version Preview metadata and role-bound resource URLs; independent optional-helper capabilities |
| [JobService](../../entity/job.proto) | Common catalog, get/list, delete/cancel and logs |
| [ArchiveJobService](../../entity/job_archive.proto) | Estimate, Create, GetCreation, WriteMedia, progress, manifest pages |
| [RestoreJobService](../../entity/job_restore.proto) | Estimate, Create, GetCreation, RestoreMedia, progress, Media/candidate pages |
| [FilesService](../../entity/files.proto) | Projected List, explicit Measure, basic Get, annotations, Mkdir/Move/Copy/Remove, versions, copies, single-signature duplicates, retained identical Find results with bounded rows, [Library-defined sorting](library.md#identical-file-tools), Keep/Merge, inventory admission and original relocation |
| [ScanJobService](../../entity/job_scan.proto) | Location/Library selections or one device as the source, content/result policies, GetCreation, progress and paged entries |
| [CalibrationJobService](../../entity/job_calibration.proto) | Create and run a Calibration on the cartridge loaded in the device: the data it holds, or test data written over it, progress with measured moves and fitted parameters |
| [LocationService](../../entity/location.proto) | Register/list/get/update/delete, access summary and administrator discovery of unregistered paths |
| [SettingsService](../../entity/settings.proto) | Typed Get/Update for General (removal confirmation), Compression extension lists, Library visibility, Preview generation, Job pipeline limits and Device settings, served from the [Settings module](settings.md) the process composition passes to the API |

Archive/Restore use typed Tape/Disc/Volume operation targets. Archive Tape FORMAT carries optional
format/write choices; APPEND uses the registered immutable profile. Read Tape targets name only the
drive; Restore selects the pending Tape by the loaded Tape's barcode, and a Scan names its
device in its specification. The WriteMedia and RestoreMedia envelopes remain the Media operation
boundary, with no separate Media-selection RPC; a Media Scan reads its device in Index and
applies its result there. [Interface contracts](contracts.md#tape-options-and-selection)
owns option resolution; [Jobs](jobs.md) owns attempt admission; [Archive](archive.md), [Restore](restore.md) and [Scan](scan.md) each own their own publication.

A kind's service is registered with its runner; [Jobs](jobs.md#shared-lifecycle) owns the target name a listing shows. New input browsing reads registered Location directories or administrator-authorized paths. Archive accepts Library/Location `selections`; [Scan](scan.md) accepts those `selections` or one device and reports its primary target.

`JobFilter` filters by kind only, with no status, Location or Media filter, and JobService exposes no Job retry or restart operation. The [shared lifecycle](jobs.md#shared-lifecycle) owns Media operation admission and settlement.

Each `GetCreation`, where the kind has one, returns that kind's typed Create request and an `unavailable_reason`; [Jobs](jobs.md#getcreation) owns which kind has none and what it reads and when it is unavailable.

Registered directory selectors, including Restore targets, use complete `Files.List` reads with navigation and operations, and select directory rows locally. They validate the returned source identity and directory capabilities before enabling selection or creation. `Location.BrowsePaths` discovers unregistered administrator-authorized absolute paths only; CLI users browse registered directories with `ls`. `Location.BrowsePaths` skips explicit policy/resource exclusions and lists only real (non-symlink) child directories; a filesystem or resource-discovery failure fails the request instead of returning a false empty page.

[HTTP resource endpoints](../../internal/apis/files.go) serve Library JSONL metadata export/import and [Preview assets](../../internal/apis/preview_service.go). They do not serve full original or archived file bytes; obtaining saved content is a Restore workflow. There is no file or Preview Download CLI command. Loopback-only upgrade endpoints report running operations and quiesce admission for preflight.

Library export streams through HTTP/1.0, HTTP/1.1 and HTTP/2 without staging a complete snapshot.
A failure before response commitment returns an error without attachment headers; a later failure
aborts the response without appending JSON. The single HTTP recovery boundary preserves that abort.
HTTP/1.1 framing and HTTP/2 stream resets expose interrupted transfers. Close-delimited HTTP/1.0
cannot distinguish interruption from normal EOF; download success alone does not validate a backup.
The JSONL `end` record ([Library backup](library.md#backup-and-legacy-compatibility)) identifies a
completed snapshot. The CLI checks transport errors, not JSONL completeness.

`JobService.ListLogLines` is the one Job log read, serving the browser's bidirectional log view and the CLI; the [Job log](jobs.md#job-log) owns its bounded paging, filters and cursors and what the handler does.

Files.Get supplies organization, original navigation and applicable content references for explicit workflows such as Archive and Preview without opening file bytes in the browser; references are not content identities or transferable authorization. [Location Ignore](library.md#registered-originals) decides what browsing, measurement and Location selection omit. Physical mutations accept typed relative references, never shell commands or unrestricted absolute paths.

## Writes

[`WriteMethods`](../../entity/write_methods.go) lists every RPC that changes persistent state, and a
test requires each RPC to be classified as a write or a read. The shared
[interceptors](../../internal/apis/errors.go) give a write a context that keeps the request's
values but not its cancellation, so a write the server has accepted runs to completion after its
caller disconnects; a streaming write whose caller has gone stops sending results but not working.
Server shutdown cancels that context. A multi-step write stops early only on server shutdown or an
explicit stop the operation offers, and then at its next check between atomic steps. Reads, and the
Library snapshot import, stop with their caller. The CLI waits for a write until it finishes unless
`--timeout` is set.

## Paged reads

A paged read takes a `limit` and a cursor and returns where the next page starts; it pages by
cursor, never by offset, with the one jump described below. The cursor is a keyset position, such as `after_id` or `after_path`, or an opaque string the
server returns as `next_cursor`, so a page stays correct while rows before it are added or removed.
A dense position in a frozen result, such as an identical-file Find result, is such a key. A list
that spans its whole height and lets the user drag to any row, such as the Job result dialog, may
also send an offset, but only to jump to a distant row; the pages around it still come by cursor
([Manifest paging](jobs.md#manifest-paging)).
Every new or changed paged read follows this rule. `MediaFilter` pages newest first by `before_id`
or ID-ascending by `after_id`, and `ListIdenticalRows` reads from a `from_position`.

## Retained Identical results

[One explicit Find](library.md#identical-file-tools) retains its complete result for bounded paging. The service retains at most two results and expires each after 30 minutes idle, and a restart invalidates every result ID. A row read or position lookup requires the result ID; a missing or expired ID fails without collecting again, so an unavailable result requires another explicit Find.

## Status codes

One [server interceptor](../../internal/apis/errors.go), chained after panic recovery, maps
handler errors for every gRPC service, including the Job services registered by the Executor.
Handlers return domain errors; the interceptor matches these sentinels with `errors.Is`, so a
`%w`-wrapped sentinel maps as well:

| Sentinel | Code |
| --- | --- |
| Access excluded by administrator rules | PermissionDenied |
| Location busy, Location unverified, stored Settings unusable, Media series with members, Media series that another Job writes, copying a File without a saved version | FailedPrecondition |
| Location conflict | Aborted |
| Invalid request (a malformed field, page limit, cursor, log filter or name), invalid Settings, invalid Media series record, Keep survivor not a group member, copying Location files | InvalidArgument |
| Missing catalog record, File or Job | NotFound |

An error that already carries a gRPC status, directly or wrapped with `%w`, keeps its code.
Other errors remain Unknown. A missing or expired identical result ID returns OutOfRange, which no other
identical-result or Merge path returns, so a client discards its result only when the server no
longer retains it.

## Media Service

[Devices](devices.md#device-discovery) own the answers of `ListDevices`, `InspectDevice` and `Inspect`, including the `write_target` answer; this section states the other Media RPCs.

MediaService.Rename takes a Media `id` and a `name` and returns the updated Media. It trims the name, refuses an empty name or one that is not a valid path component (`InvalidArgument`), reports an unknown id as `NotFound`, and changes only the Library record's name: identity, profile and the medium stay as they are. Job target names are read from the stored name, so they follow a rename.

MediaService.ListPositions lists the children of a `directory` by name; a file stands before a directory
of its name. With `health` it lists a Media's file copies of those health values instead, those of one
directory together and by name, and refuses a `directory` beside it. Both page with the `after_path`
cursor, the path of the last Position of the previous page. A `health` page whose cursor names a directory
that is gone meanwhile is `InvalidArgument`: the list starts again. MediaService.ResolveDifferences
takes a Media `id` and one choice per kind of [pending difference](library.md#copy-health); an
unspecified choice leaves that kind pending, a request with neither or with an unknown value is
`InvalidArgument`, and the reply counts the copies it resolved.

MediaService.ListTapeWrites lists the [write records](library.md#tape-write-records) of one Tape, newest first, each with its
shares and quality and the names of its TapeAlert flags, without the two that every write can set: the drive locks the
cartridge, and an LTFS cartridge has less than its native capacity. A page holds 50 records, or up to 200 with `limit`,
and `offset` continues. Media responses omit `profile.tape_writes`.

Media List exposes tar profiles without the saved key; Media responses
report its presence only through `encryption_key_saved`; existing ScanEntry storage and
Library JSONL backups carry the locators. There is no separate recovery export.

## Media Series API

MediaService.CreateSeries takes a name, k, m and a member's estimated capacity. The shard size is the
capacity divided by k + m, rounded down to a multiple of 1 MiB and at least 1 MiB, and the code is Cauchy
Reed–Solomon over GF(2^8). A capacity that is not positive, and a name, k or m the
[Library](library.md#media-series-records) refuses, are `InvalidArgument`. ListSeries matches a literal,
case-insensitive name substring, leaves out closed series with `open_only` and pages newest first by
`before_id`; `closed_at_ns` is absent while a series is open. InspectSeries returns the series, its members
in series-number order as Media, each with its parity on Media, and the bytes in the series' directory of
each configured [scratch directory](media-series.md#scratch-directories), absent when that directory is
not configured or cannot be read, which does not fail the reply. A member's parity on Media is, over the
parity groups of its data shards that hold data, the fewest parity shards of one group recorded on Media
that are not lost, out of m; it is absent for a member without such a shard, such as a closing Media. Its
`unhealthy_parity_shard_count` counts the parity shards it holds whose latest check found them damaged,
missing or unreadable. `computation` is present while parity shards are computed and after the last
computation failed, with the parity group, the bytes done and in total, the estimated remaining time and,
after a failure, its error. A failed computation does not close the series to writes: the next one computes
again and is refused for a damaged local data shard. DeleteSeries deletes a series without members and
removes its scratch directories; a series with members is `FailedPrecondition`.

`Media` reports a member's series ID and series number, its write state and its closing and lost flags,
and omits `profile.series`. Media Delete keeps a member and marks it lost unless the request selects
every member of its series, as the [Library](library.md#media-series-records) states, and
`lost_media_count` counts the members it keeps.

A Media Scan reports its check of a member in
[`GetScanJobProgressResponse.series`](scan.md#series-members).

The Archive contracts carry a [series write](archive.md#media-series-writes):

| Contract | Content |
| --- | --- |
| `ArchiveMediaTarget.series_id` | The open series a FORMAT joins, absent for none; `InvalidArgument` on APPEND and in a Job that closes a series |
| `ArchiveJobSpec.close_series_id` | The series the Job closes; `InvalidArgument` beside selections, a target Media count or Preview and for a closed series or one without a data member, and `FailedPrecondition` while another unfinished Job closes it |
| Archive progress | `default_series_id` for the next new Media while the Job waits for one; for a Job that closes a series `close_series_id` and `next_closing_media`, from 1, 0 when none is left. The counters of such a Job count parity shards |
| `ArchiveItem.parity_shard` | Group, index and closing Media of a parity shard, in place of `file` |

What depends on the Library or the disks, such as a series that another Job writes or a scratch directory
that is not configured, fails the attempt and is the Job's error, as for any [Media
target](jobs.md#media-targets).

### Restore from a Series

A Restore falls back to a [Media series](restore.md#series-fallback) by itself, so creating and starting one
takes no option for it. `RestoreMedia.rebuild_file_count` gives those of `file_count` for which the Media
holds a source of a rebuild instead of a copy. `RestoreItem.source` is a copy, the scratch directory or a
series; the candidate of an item that needs no Media has no Media ID, which its cursor writes as `0`, and
`failed` marks an item that ended without being restored, counted in `RestoreSummary.failed_files`.
An estimate counts a version without a usable copy in `missing_copy_count`, and in `series_copy_count` as
well when one of its copies is on a member, without planning whether a rebuild succeeds.
`RestoreMediaRequest` takes `without_media` instead of a target to try again the pending files that need no
Media; both together, or neither, are `InvalidArgument`.

## Browser Endpoint Addresses

`listen` selects the bound service address. `domain` independently selects the browser's
API base as `<domain>/services`, and the frontend derives Library import/export URLs as
`<domain>/files`. An explicit value is the public URL, including scheme and external port,
without a trailing slash. An empty or omitted value yields `/services` and `/files`, using
the page's current origin. Preview resource URLs are always root-relative `/files/preview`
URLs; CLI consumers select their own server address. Each response opens its bundle once and
carries an ETag from the stored entry's CRC-32 and size, with `Cache-Control: no-cache`; a
matching `If-None-Match` returns 304 without the body.

The service does not infer this address from Host or forwarded headers. The
[reverse-proxy guide](../operations/install.md#reverse-proxy) owns operator configuration and
deployment limits.

## Listing projection

Each visible Files panel requests one complete directory through Files.List. Fixed include
groups select attributes, status, operations and navigation; omitted groups avoid their
queries and observations. A minimal request asks for none, while `ls -l` adds
attributes and `--status` adds content availability, and UI rows request all four. Only
File ID zero denotes the virtual Library root; the reserved Trash ID -1 is looked up as
a persisted directory, and a missing ID returns NotFound rather than an empty
directory. Read commands accept that ID without relaxing mutation validation.

**One operation layer serves both sources.** Service handlers bind a request to one implementation of the [`Source` read contract](file-operations.md#source-read-contract), ask it for exactly the fact groups the
request asked for, and project the result; they do not branch on which source a request
came from, and neither does the client.

**A listing offers what admission accepts.** `FilesEntry.operations` is the [operations function](file-operations.md#offered-operations)'s result for the entry. The server decides what lies inside Library Trash by ancestry from the Trash record, not by
path spelling, and reports the result as `FilesEntry.in_library_trash` whenever the reply computed places (operations, navigation or full paths); it is absent otherwise and for Location entries. The web interface marks rows as Library Trash from that field alone, and the server refuses a plain Remove of them either way.

**A listing is enumerated once and projected one batch at a time.** `List` is a server
stream whose batches are work units, not just transport slices: the source enumerates the
directory, sorts compact entries once, states the identity, breadcrumbs and total in the
first batch, and reads each following batch's facts and observations only once the previous
batch has been sent. The first response waits for complete enumeration and sorting plus
one batch's projection. Compact entries take memory proportional to directory size; projected
rows are bounded by the response batch. There is no fixed directory-entry cutoff: List has no cursor or limit, and the client sorts, filters and virtualizes the complete directory, while Search stays paged and query-bound. A batch's projection is the same bounded metadata round
and filesystem observation whether it holds one row or a thousand; only the number of
rounds follows the batch size. Location reads never use index fallback.

The [path limits](contracts.md#path-limits) own the name and path rules. The string protocol does not support arbitrary
non-UTF-8 filename bytes. Such a listed name is escaped for display, with an explicit
`FilesEntry.error` and no actionable reference. A child's attribute-read failure likewise
retains its row and reason. Unknown size, time and kind remain absent or unspecified;
enumerated totals and independent usable rows remain available. A directory-level access,
read, transport or cancellation failure still fails the request. Search, measurement and
workflow consumers retain their explicit failure/incomplete-result semantics rather than
silently skipping unreadable children.

The [Executor](jobs.md#location-observation-and-tracking) owns what a Location listing observes.

## Measurement

[Files.Measure](../../internal/apis/files_measure.go) answers one complete
directory/query scope, independently of Search pagination. Matching directories include
all accessible descendants without reapplying the root filter; overlapping matches
contribute once to the final total. It streams known bytes and completeness of every
match and a final deduplicated summary. In the Library the database adds up the Files of
each directory in one statement, and only the directories are held in memory; a Location is
walked in bounded postorder. Cancellation or a failed stream
cannot produce a completed total. Unknown facts and inaccessible ranges retain known
subtotals with an incomplete result. Library measurement uses stored original attributes
or the latest saved version; Location measurement includes dot entries, omits entries
matching [Location Ignore](library.md#registered-originals), skips linked/special-file bytes, and preserves runtime,
registration and mount boundaries, which the [Executor's measurement reader](../../internal/executor/location_read_directory.go) owns. It never hashes, admits or creates a Job. Streaming
consumers render the same scope, and an incomplete result is reported as incomplete
rather than as a subtotal that stands for the whole.
