# APIs and services

Status: Current v1 development architecture.

The published programmatic surface comprises gRPC services, HTTP resource endpoints,
and their contracts. [User interface](ui.md) owns the browser behavior built on them,
the [command-line interface](../operations/cli.md) owns the scripted surface that calls the same
methods, and [Interface contracts](contracts.md) owns the rules shared across surfaces.

| Service | Responsibility |
| --- | --- |
| [LibraryService](../../entity/library_service.proto) | Tags and Library maintenance |
| [MediaService](../../entity/media_service.proto) | Media, rename, inventory listed by directory or health, resolving pending differences, and device discovery |
| [PreviewService](../../entity/preview.proto) | Existing current-content or saved-version Preview metadata and role-bound resource URLs; independent optional-helper capabilities |
| [JobService](../../entity/job.proto) | Common catalog, get/list, delete/cancel and logs |
| [ArchiveJobService](../../entity/job_archive.proto) | Estimate, Create, GetCreation, WriteMedia, progress, manifest pages |
| [RestoreJobService](../../entity/job_restore.proto) | Estimate, Create, GetCreation, RestoreMedia, progress, Media/candidate pages |
| [FilesService](../../entity/files.proto) | Projected List, explicit Measure, basic Get, annotations, Mkdir/Move/Remove, versions, copies, single-signature duplicates, retained identical Find results with bounded rows, [Library-defined sorting](library.md#identical-file-tools), Keep/Merge, inventory admission and original relocation |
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

Registered directory selectors, including Restore targets, use complete `Files.List` reads with navigation and operations, and select directory rows locally. They validate the returned source identity and directory capabilities before enabling selection or creation. `Location.BrowsePaths` discovers unregistered administrator-authorized absolute paths only; CLI users browse registered directories with `ls`.

[HTTP resource endpoints](../../internal/apis/files.go) serve Library JSONL metadata export/import and [Preview assets](../../internal/apis/preview_service.go). They do not serve full original or archived file bytes; obtaining saved content is a Restore workflow. There is no file or Preview Download CLI command. Loopback-only upgrade endpoints report running operations and quiesce admission for preflight.

Library export streams through HTTP/1.0, HTTP/1.1 and HTTP/2 without staging a complete snapshot.
A failure before response commitment returns an error without attachment headers; a later failure
aborts the response without appending JSON. The single HTTP recovery boundary preserves that abort.
HTTP/1.1 framing and HTTP/2 stream resets expose interrupted transfers. Close-delimited HTTP/1.0
cannot distinguish interruption from normal EOF; download success alone does not validate a backup.
The existing JSONL `end` record identifies completed snapshot records, and import rejects a missing
end record while rolling back all changes. The CLI checks transport errors, not JSONL completeness.

`JobService.ListLogLines` is the one Job log read, serving the browser's bidirectional log view and the CLI; the [Job log](jobs.md#job-log) owns its bounded paging, filters and cursors and what the handler does.

Files.Get supplies organization, original navigation and applicable content references for explicit workflows without opening file bytes in the browser. User Ignore hides an entry from browsing, measurement and Location selection but does not prevent explicit admission. Physical mutations accept typed relative references, never shell commands or unrestricted absolute paths.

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

## Status codes

One [server interceptor](../../internal/apis/errors.go), chained after panic recovery, maps
handler errors for every gRPC service, including the Job services registered by the Executor.
Handlers return domain errors; the interceptor matches these sentinels with `errors.Is`, so a
`%w`-wrapped sentinel maps as well:

| Sentinel | Code |
| --- | --- |
| Access excluded by administrator rules | PermissionDenied |
| Location busy, Location unverified, stored Settings unusable | FailedPrecondition |
| Location conflict | Aborted |
| Invalid request (a malformed field, page limit, cursor, log filter or name), invalid Settings, Keep survivor not a group member | InvalidArgument |
| Missing catalog record, File or Job | NotFound |

An error that already carries a gRPC status, directly or wrapped with `%w`, keeps its code.
Other errors remain Unknown. A missing or expired identical result ID returns OutOfRange, which no other
identical-result or Merge path returns, so a client discards its result only when the server no
longer retains it.

## Media Service

[Devices](devices.md#device-discovery) own the answers of `ListDevices`, `InspectDevice` and `Inspect`, including the `write_target` answer; this section states the other Media RPCs.

MediaService.Rename takes a Media `id` and a `name` and returns the updated Media. It trims the name, refuses an empty name or one that is not a valid path component (`InvalidArgument`), reports an unknown id as `NotFound`, and changes only the Library record's name: identity, profile and the medium stay as they are. Job target names are read from the stored name, so they follow a rename.

MediaService.ListPositions with `health` lists a Media's file copies of those health values in path
order with the `after_path` cursor, and refuses a `directory` beside it. MediaService.ResolveDifferences
takes a Media `id` and one choice per kind of [pending difference](library.md#copy-health); an
unspecified choice leaves that kind pending, a request with neither or with an unknown value is
`InvalidArgument`, and the reply counts the copies it resolved.

Media List exposes tar profiles without the saved key; Media responses
report its presence only through `encryption_key_saved`; existing ScanEntry storage and
Library JSONL backups carry the locators. There is no separate recovery export.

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

**One operation layer serves both sources.** A Library directory and a live Location are
two implementations of one `Source` interface that lists, searches and reads with
the `FilesService` meanings; the file operation engine in `internal/files` carries out
the mutations (mkdir, move, remove). Service handlers bind a request to one implementation, ask it for exactly the fact groups the
request asked for, and project the result; they do not branch on which source a request
came from, and neither does the client. Where the two differ is the implementation's
business: on a Location a move changes disk entries, while on the Library it changes logical
organization without moving the physical original.

**A listing offers what admission accepts.** Each source has one operations function, next to the
admission that enforces it. `FilesEntry.operations` is its result for the entry, and a request is
accepted only for an operation the entry offers. Inside a Location's `.trash` an entry offers only Move. Inside the Library Trash it offers Move and
Delete, and the Delete is accepted only with `permanent`. Neither Trash accepts a new directory or a
moved entry. The server decides what lies inside Library Trash by ancestry from the Trash record, not by
path spelling, and reports the result as `FilesEntry.in_library_trash` whenever the reply computed places (operations, navigation or full paths); it is absent otherwise and for Location entries. The web interface marks rows as Library Trash from that field alone, and the server refuses a plain Remove of them either way.

**A listing is enumerated once and projected one batch at a time.** `List` is a server
stream whose batches are work units, not just transport slices: the source enumerates the
directory, sorts compact entries once, states the identity, breadcrumbs and total in the
first batch, and reads each following batch's facts and observations only once the previous
batch has been sent. The first response waits for complete enumeration and sorting plus
one batch's projection. Compact entries take memory proportional to directory size; projected
rows are bounded by the response batch. There is no fixed directory-entry cutoff. A batch's projection is the same bounded metadata round
and filesystem observation whether it holds one row or a thousand; only the number of
rounds follows the batch size. Location reads never use index fallback.

Ordinary names and paths preserve legal UTF-8 text exactly, including literal backslashes,
spaces, tabs and newlines. Slash separates components; NUL, dot/dot-dot components and root
escape are rejected at operation boundaries. Root-relative lookup, in Library path
resolution and the CLI, drops empty and `.` components, applies `..` without clamping
and rejects more than 256 components. Location and Volume names and LTFS Index names
follow the same single-component rule; a Location name is also nonblank and at most 200
bytes, and a Volume name is trimmed of surrounding whitespace. The string protocol does not support arbitrary
non-UTF-8 filename bytes. Such a listed name is escaped for display, with an explicit
`FilesEntry.error` and no actionable reference. A child's attribute-read failure likewise
retains its row and reason. Unknown size, time and kind remain absent or unspecified;
enumerated totals and independent usable rows remain available. A directory-level access,
read, transport or cancellation failure still fails the request. Search, measurement and
workflow consumers retain their explicit failure/incomplete-result semantics rather than
silently skipping unreadable children.

A Location listing prepares directory authorization and checks administrator rules for every leaf.
Native identity is derived from the same stat observation; tracking never opens a file or reads
an xattr. Missing native evidence leaves identity unconfirmed rather than inventing continuity.
Mixed pages of associated and unlinked Files retain each row's observation while the
associated rows are checked with at most eight workers. A request reuses source and parent
checks and batches association lookups. Missing parents mark only their affected rows missing;
other observation failures make those rows unavailable. Request cancellation still stops the operation.

[LocationDirectoryReader](../../internal/executor/location_directory.go) owns one open directory
and sequential bounded reads for List, Search, Measure, selection, Scan and file operations.
Administrator access remains mandatory; each caller explicitly decides whether to apply user
Ignore. [FilesQuery](../../internal/library/live_query.go) compiles a request's predicates once
and reuses them across batches. Ordinary Search keeps bounded page candidates and its existing
continuation semantics; it does not retain a directory snapshot.

## Measurement

[Files.Measure](../../internal/apis/files_measure.go) answers one complete
directory/query scope, independently of Search pagination. Matching directories include
all accessible descendants without reapplying the root filter; overlapping matches
contribute once to the final total. Bounded postorder traversal streams per-root known
bytes/completeness and a final deduplicated summary. Cancellation or a failed stream
cannot produce a completed total. Unknown facts and inaccessible ranges retain known
subtotals with an incomplete result. Library measurement uses stored original attributes
or the latest saved version; Location measurement includes dot entries, omits entries
matching Location Ignore, skips linked/special-file bytes, and preserves runtime,
registration and mount boundaries, which the [Executor's measurement reader](../../internal/executor/location_read_directory.go) owns. It never hashes, admits or creates a Job. Streaming
consumers render the same scope, and an incomplete result is reported as incomplete
rather than as a subtotal that stands for the whole.
