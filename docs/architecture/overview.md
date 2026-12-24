# Architecture Overview

Status: Current v1 development architecture.

The [glossary](../../CONTEXT.md) owns domain definitions. YATM organizes ongoing Files with at most
one original, saved FileVersions, and signature-linked independent Tape/Volume copies.

## Ownership

| Module | Responsibility | Interface |
| --- | --- | --- |
| Library | Files, annotations, versions, Media/Positions and health, Locations, originals and tracking | Metadata transactions; no physical copy orchestration |
| Settings | Typed [settings groups](settings.md#groups-and-storage) | Complete independently stored groups; not part of Library metadata backup |
| Executor | Job catalog projections, runner lifetime, cancellation, Job locking, accessible paths and each attempt's device leases, which the device layer's queue grants | One execution owner per Job and attempt-scoped Media leases |
| Job runner | Typed specification, durable manifest, live phase and progress | Archive, Restore and Scan own their operation-specific execution |
| Media Backend/Session | Physical preparation, safe paths, capabilities and finalization: the format layer between the device layer and the Job flow | One Backend per Media kind and Tape format, picked once, opening short-lived read/write sessions |
| Preview manager | Generators and content-addressed derivative bundles | Independent of Media identity and device leases |
| gRPC/HTTP, frontend and CLI adapters | Typed operations, browsing, Preview/metadata resources and polling | No second execution state machine in clients |

Application entry and configuration are in the [HTTP service](../../cmd/httpd/main.go) and the
[server wiring](../../internal/server/server.go) it shares with the Demo,
[configuration](../../internal/config/config.go), and [example configuration](../../config.example.yaml).
The configuration package holds plain YAML structs and imports no other module; the server wiring maps them
onto the Executor and Preview inputs.
[Executor construction](../../internal/executor/executor.go), [Job registration](../../internal/executor/job_type.go),
and [API wiring](../../internal/apis/api.go) connect the modules. Source ownership and build entrypoints
follow the [repository layout](../../AGENTS.md#repository-layout).

## Supported operating model

YATM is one local service for one operator, not a multi-user or distributed service. It does not
coordinate independent users or another service instance sharing its Library or Locations. The
operator does not issue conflicting mutations against the same catalog objects or paths and does not
alter selected files, referenced configuration or mounted Media while an operation uses them.
Behavior outside this model is unspecified, and requests do not add filesystem locks, repeated observations or publication-time filesystem checks to manufacture multi-user semantics. Internal pipeline parallelism and independent Jobs remain
supported only where a workflow requires them.

The expected deployment is local or on a low-latency LAN. A directory browser's memory is
proportional to the directory, while metadata queries, projection and rendered DOM remain
bounded by batches or the visible window ([Listing projection](api.md#listing-projection)).
Performance decisions use this deployment model and measured large-directory workloads rather
than Internet latency assumptions.

Required guards are limited to administrator authorization and path containment, refusing a target
observed to exist, physical Media/device identity and lifecycle, atomicity of one metadata mutation,
bounded resource use, and integrity of the bytes actually transferred or verified. Do not add
filesystem or catalog locks, revalidation, change detection, snapshot or token protocols, automatic
repair, replay, or cross-store transactions for unsupported concurrent change. No-overwrite does not
promise race-proof behavior against an external writer. Catalog import is a quiesced operator action
and assumes no Job is running.

An explicit Find can retain its read-only result for bounded paging; that result is not a guard for
concurrent mutations. Keep and Merge validate their current connected component before acting.

## Main Flows

- Archive: filesystem selection -> durable manifest -> transfer layer copy -> backend validation -> Library publication -> submitted Job items.
- Restore: explicit FileVersion selection -> signature-matched candidates -> ordered Media reads -> verified output -> Library association publication -> Job checkpoint.
- Scan: recorded Location/Library/Media scope -> bounded enumeration -> policy-controlled facts/reads -> optional Preview -> selected publication -> Job checkpoint.
- Files browsing: actual Location directory or logical Library directory -> requested projections and visible observations; reads never admit Files or fall back to cached physical rows.
- File operations: shared bounded planner -> guarded Library/filesystem primitives -> exact successful association publication and per-item results; no Job.
- Library-selected Archive: frozen File identities and logical targets -> usable originals -> verified transfer -> ordinary Media publication.

Accessibility, copy health, Job state, live phase and UI summaries are separate facts. Library organization never renames or removes physical
Media files. LTFS/filesystem files and tar members use ordinary public formats, and
[Media/I/O](media-io.md) owns their on-Media layout. Reading Media without YATM is not a product
requirement: the public formats are a current property, not a constraint, and a design may store
data on Media that only YATM can use.

## Source Modules and Dependency Direction

A Go package is an ownership and behavior boundary, not a folder for one technical kind of type.
The source tree therefore follows the business modules above:

- Device access, including the user's scripts (`internal/device`), the data format written on a
  medium (`internal/media`) and the Job flow (`internal/executor`) are separate layers.
- Tape, Disc and Volume are symmetric, and tar and LTFS differ only in where the data is written.
  A Media kind or Tape format differs only through its Backend, picked once. Only the edges that map
  the data model keep per-kind handling: CLI flags, API request checks, Library profiles and
  migration.
- Shared logic is reused through small helpers without flags or modes, and each flow composes them.

| Source | Owns | May depend on |
| --- | --- | --- |
| `entity/` | Protobuf sources, generated wire types, encoding helpers and protocol facts shared by the CLI, Preview and services: Tape format IDs, the Tape device defaults for an unset preference, the tar record-policy and Compression-option merges and the Disc read-back default the CLI copies, Media identity and Volume identity validation, tar write-option validation, the nanosecond time conversion and the file signature encoding | Go standard library and wire-format dependencies; no implementation package |
| `internal/library/` | Library catalog rows, metadata transactions and Library projections; it reads only its own Library Settings group, through a reader passed in at construction | `entity` and focused infrastructure helpers; never `internal/settings` |
| `internal/settings/` | Typed Settings groups, validation, persistence and the `settings` table migration; the Device group owns the built-in Tape read parameters and one device's read-parameter replacement; the Compression group owns the extension-list validation and effective lists | `entity`, `internal/compression` (built-in excluded extensions) and its Settings store |
| `internal/files/` | The `Source` read contract of the Files service and the Library and Location file operations: admission, preflighted execution, Trash and Keep this | `entity`, Library, `internal/treeops`, `internal/executor` capabilities, `internal/resource`; never `internal/apis` |
| `internal/executor/` | Job catalog, execution admission, composition of runners, the state machine and progress holder Archive and Restore share, and the bounded read of a Job log | `entity`, Library, Settings, `internal/media` and `internal/media/readplan`, `internal/transfer`, `internal/fileio/signature`, `internal/device` with its `disc/` and `disk/` subpackages (its own code imports no `device/tape`), `internal/preview`, `internal/compression`, `internal/parity` and the helpers `internal/resource`, `internal/tools`, `internal/dataformat` and `internal/ignore` |
| `internal/executor/archive/`, `restore/`, `scan/`, `calibration/` | One Job kind's bundle rows, runtime pipeline and results, owned by [Archive](archive.md), [Restore](restore.md), [Scan](scan.md) and [Calibration](calibration.md); each registers its runner, service and [Job facts](jobs.md) | Executor capabilities plus the Library and Media operations that Job kind uses |
| `internal/device/` (`tape/`, `disk/`, `disc/`) | The lease queue, each attempt's leases and device unavailability; the Hard disks with their Script groups' scripts and mount points, the Disc devices with their mount, burn and information scripts; the Tape drives, for LTFS and tar alike, with alias resolution, the Tape info script identification, passive observation and the leased drive's raw access, including a Calibration's drive session (its LOCATE timing and the test-data overwrite), and Encrypt, format, mount and unmount scripts; the identification runner; device access: the raw Tape transport, the attached hard disks and what a Disc burn writes, with the test doubles that stand in for them (`volumetest/`, `disc/disctest/`, `tape/tapetest/`) | `entity`, `internal/tools`, `internal/resource`, the standard library and its own subpackages; never `internal/media`, the Executor, Library or Settings |
| `internal/media/` | Backend and session contracts, the LTFS, tar, Volume and Disc Backends, and the tar Sessions with their record packing for physical Media behavior; Tape record I/O (`tape.Records`) belongs to the device layer | `entity`, `internal/device` with its `tape/` and `disc/` subpackages, `internal/compression`, `internal/resource`, `internal/media/readplan`, `internal/transfer` content endpoints and its `framedtar/`, `internal/fileio` with `signature/`; Library facts only through the Attempt's lookups, never a Library row or Job database |
| `internal/transfer/` | The transfer engine: buffering, hashing, signature-cache policy, result batches and the disk turns of file I/O; the framed PAX tar codec (`framedtar/`) | `internal/fileio`, and `internal/compression` in `framedtar/`; never `internal/media`, Library or Settings |
| `internal/fileio/` | Native file reads and exclusive output publication, portable metadata and the managed signature record (`signature/`) | Operating system interfaces only |
| `internal/lto/` | The [table of LTO formats](tape.md#lto-formats) | No other YATM package |
| `internal/parity/` | Parity coding and the placement of a Media series' shards | No other YATM package |
| `internal/media/readplan/` | Software read ordering of one frozen selection in a disposable index | `entity`, temporary resources; never `internal/media`, Tape I/O or locators |
| `internal/apis/`, `cmd/` | Transport and process composition; `cmd/httpd` and Demo build and migrate the Settings module and pass it to the Executor and the API | Public module interfaces; no duplicate domain state |

Dependencies point toward contracts and owning modules. A physical Media session receives the facts
needed for I/O and returns physical results; the Archive runner alone changes Archive rows, and the
Library alone publishes catalog rows. Likewise, continuity matching uses an explicit observation-store
interface: Archive observation rows and Scan entry rows each map their own schema to that interface.
Extract shared behavior when it materially removes duplication between current callers or establishes
one independently testable ownership or invariant boundary. Similar structs, a hypothetical future
caller, or a generic `models`, `services` or `repositories` layer are not sufficient.
