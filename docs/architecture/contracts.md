# Interface contracts

Status: Current v1 development architecture.

These rules bind every published surface together: the [gRPC and HTTP API](api.md), the
[user interface](ui.md) and the [command-line interface](../operations/cli.md). A surface document
describes what its surface publishes; a rule that governs more than one surface belongs
here, so one decision has one owner and no surface restates it.

## IDL naming

[Protobuf sources](../../entity) are authoritative; Go and TypeScript outputs are generated. The public
control API remains gRPC. All current API and entity sources in `entity/` use `package yatm.v1` and
`option go_package = "github.com/samuelncui/yatm/entity;entity"`; the frozen v0 migration adapter is
separate. Protobuf filenames use `lower_snake_case.proto`. A source file declares at most one service,
and its RPC request and response messages live in that file. Reusable entity messages can live in
another source file. The source layout stays flat because protobuf package names do not need to
mirror directories.

Service names are `PascalCase` domain nouns followed by `Service`, such as `ArchiveJobService`.
Read a method together with its service: `ArchiveJobService.Create`, `FilesService.List`, and
`LocationService.GetAccess` each name one operation without repeating the service's resource in the
method. Use a short verb for the service's primary resource. Add the secondary object when the
service exposes several resources or capabilities, such as `GetProgress`, `ListVersions`, and
`BrowsePaths`. Methods use imperative `PascalCase` verbs and established [domain words](../../CONTEXT.md);
an implementation detail, transport mode, or redundant service noun is not part of the method name.

Every RPC owns one request and one response message, including empty messages and streaming RPCs.
These are package-level names, so they carry the full operation and resource:
`ArchiveJobService.Create` uses `CreateArchiveJobRequest` and `CreateArchiveJobResponse`;
`ArchiveJobService.GetProgress` uses `GetArchiveJobProgressRequest` and
`GetArchiveJobProgressResponse`. The paired names differ only by `Request` and `Response`. No RPC
returns an entity directly, reuses another RPC's envelope, or uses `Req`, `Resp`, or `Reply`.
The `Request` and `Response` suffixes are reserved for RPC envelopes; reusable messages have noun
names such as `FileOperationResult` or `IdenticalScope`.

Message and enum type names use `PascalCase`; initialisms are ordinary words in protobuf names,
such as `LtfsMetadata` and `Sha256Digest`. Field and oneof names use `lower_snake_case`. Repeated
fields use plural nouns, Boolean names express the fact without an `is_` prefix, and measurable
values carry their units or count in the name where ambiguity is possible (`size_bytes`,
`timeout_seconds`, `file_count`). Retain established domain terms, such as `mtime_ns`, when their
meaning is already explicit. Enum values use the full enum type as an `UPPER_SNAKE_CASE` prefix;
the zero value is `<ENUM_TYPE>_UNSPECIFIED = 0`. Stable published contracts reserve removed field
numbers and names; the [pre-stable compatibility policy](../README.md#pre-stable-compatibility)
does not retain reservations solely for earlier v1 Alpha shapes. Until v1.0.0, a removed protobuf field or enum value is deleted outright without a `reserved` statement, because the only compatible path is the v0.1.x migration, which reads database tables directly and never these v1 messages.
These names follow the [protobuf style guide](https://protobuf.dev/programming-guides/style/) and
[Google API naming guidance](https://google.aip.dev/190); the [IDL check](../../dev/check-idl.go)
enforces package, type, RPC-envelope and field syntax, plus unambiguous unit and plural cases during
generation and `make check`. Review the subject and units of other fields against their actual values.

The shared typed action router dispatches a request oneof to per-variant handlers; conversion, validation,
migration, and external events can use direct type switches.

## Time values

Every instant follows the [nanosecond storage contract](persistence.md#timestamps): protobuf
uses signed `int64` fields ending in `_ns`, and protobuf JSON emits decimal strings. Generated
TypeScript represents these values as `bigint`. Consumers retain that representation for
comparisons and requests; converting to a JavaScript `Date` is a display boundary. In particular,
opening and submitting an unchanged Restore creation form preserves its exact cutoff, including
sub-millisecond digits. Durations and video positions remain in their explicitly named units.
The IDL check rejects older instant-unit suffixes and unsigned or narrower `_ns` fields.

## Path limits

Every surface accepts relative paths of at most 4096 bytes, names of at most 255 bytes and
Location roots of at most 4096 bytes, on either Catalog dialect. A longer path is rejected where it
enters, with an error naming it; the [path rules](persistence.md#paths) own the limits and the
indexes that rely on them.

## Cross-surface naming

One word per concept on every surface, in the [domain vocabulary](../../CONTEXT.md) spelling. The Job kind that writes Media is **Archive** in protobuf, JSON, the CLI, the interface and persisted records; `backup` names the installation and Library-metadata backups that the installer and `library export`/`import` produce, never a Job, its kind or a copy of File content. File rows report whether content has an archived copy in the `archive` field, and the Library keeps saying archive, archived copy and archive date. Pre-stable clients move with a renamed field or enum instead of retaining a second vocabulary.

A Job publishes one durable state and, while an attempt is active, one live phase. `QUEUED` identifies an admitted resource wait; an idle Job reports no phase even when its runner is cached. A surface reads the durable state for the retained result and reads the live phase to identify admitted execution, including resource queueing. Media actions require an idle `READY` Job; no surface derives permission from counters, a retained manifest or a phase name.

No surface offers Job-level retry or restart; the [Job lifecycle](jobs.md#shared-lifecycle) owns which failures return a Job to `READY` and which are terminal. Transport and page-read Retry actions repeat only their reads.

## Tape options and selection

A Tape FORMAT target carries concrete values: `ArchiveMediaTarget.profile` names the format (its `tape` profile sets `ltfs`
or `tar`), and a tar FORMAT requires both `record_mode` and `record_bytes` in `profile.tape.tar` (the saved Device
setting `tar_format` is the same `TarFormat`). `profile.tape.encryption_key` stays empty: FORMAT generates the key.
The server fills in nothing and reads no Device settings to resolve the values; a missing value is a field error.
A blank `name` is the one value a FORMAT may leave out: the new Tape is named by the given name, else the identification script's valid suggested name, else its barcode.
The submitter chooses the values: the web form and the CLI copy the selected device's saved
format and tar record policy, or the built-in tar format with variable records of 512 KiB
(524288 bytes) when none is saved, and the user may change them. Native record and transport limits remain mandatory: an incompatible
choice fails preparation rather than silently changing the mode or size.
LTFS FORMAT requires a drive not known to
lack LTO-5 or later densities ([Tape](tape.md#tape)). Unsupported record
choices and controls are field errors. Tar writes always turn
[drive compression off](tape.md#drive-compression); APPEND enforces the immutable record policy after
validating its physical tail. Read preparation leaves compression controls untouched. The configured `scripts.tape.encrypt` adapter owns encryption setup
for tar and LTFS. FORMAT generates the existing key representation; APPEND/read uses the saved
Media key through a temporary 0600 file. Native encryption modes are diagnostics, not new write options or key-presence evidence. No extra persistent key copy is made.

`ArchiveMediaTarget.compression` is required with every field set, for a Tape, a Volume and a Disc alike; each write chooses its Compression for itself, for FORMAT and APPEND alike, and `ArchiveJobSpec`
carries none. The UI and the CLI copy the selected Tape device's saved compression
over the built-in values, or the built-in values with the switch off for a Volume or a Disc, and the user may
change them. The server rejects a missing or incomplete choice before the Tape, Volume or Disc write
starts and fills in nothing; a write that turns it on also freezes the Compression Settings'
extension lists. The write's Compression is frozen before the Media operation waits for its device.

The UI and the CLI submit their concrete choices. Job admission snapshots Device Settings before
asynchronous work or a device wait; subsequent saves affect later reads and the capacity polling
cadence of an attempt, not a submitted FORMAT target. Resolved non-secret choices are visible in diagnostics.
APPEND and reads use the immutable cartridge profile, with conflicting APPEND options rejected.
Saving Device Settings validates all entries structurally, including inactive entries, without
opening hardware; deployment configuration alone authorizes devices. Tape read order defaults to
LOGICAL. AUTO requests a bounded permutation only with an eligible provider; unknown geometry,
freshness or costs preserve the complete logical selection. Eligible LTFS uses the same planner
and retains native file paths; optional raw observations finish before its mount.

A read target names the kind and the device and never an expected identity: the Job fills `expected_media_id`,
`expected_identity` and `expected_profile` from its own records, and a client sends none. A Scan's Tape target may also carry
`profile` with the format, tar record options and key of a Tape the Library has no record of, which build that
Tape's profile; a Scan of a recorded Tape does not use it, and Restore and every other kind refuse it. Restore
identifies the loaded Tape and selects a pending candidate by its barcode, with the physical
identity checks and [Job settlement](jobs.md#shared-lifecycle) of every read.

## Media targets

Every Media kind is written through one `ArchiveMediaTarget` and read through one `ReadMediaTarget`; `kind` selects the
medium and `device` is a Tape or Disc device, or a Hard disk's `/dev/disk/by-id` path. `mode` is FORMAT or APPEND:

| Kind | Modes | `identity` | Refused fields |
| --- | --- | --- | --- |
| Tape | FORMAT, APPEND | the barcode; required | `read_back`, `script_group` |
| Volume | FORMAT, APPEND | APPEND: optional filesystem UUID the disk must report; FORMAT: empty | `profile`, `read_back` |
| Disc | FORMAT (always a new burn) | empty | `profile`, `script_group`; `read_back` is required |

A Volume FORMAT erases the whole Hard disk and gives it a new filesystem; its `name` is the new record's name (the given name, else the identification script's valid suggested name, else the identity) and the device-name confirmation is client-side only. An APPEND to a Volume without a Library record creates the record when the write publishes, named by the given `name`, else the identification script's valid suggested name, else the filesystem identity. `script_group` names the Script group that mounts a Hard disk; empty takes the group
recommended for the disk's type, else the only configured group. A Media Scan of a Hard disk stores its `ReadMediaTarget` in
`ScanJobSpec.target`. Shape errors are request errors that start no attempt: a refused field or mode, an invalid Tape barcode, format, tar record field or key, a non-Tape profile, an invalid name or label and an incomplete compression choice. Whatever depends on the device or a stored record, such as an APPEND profile equal to the stored one or a disk that differs from the expected identity, fails the attempt and returns the Job for another Media choice.

## Synchronous operation reports

A synchronous operation reports what it would do under the `dryrun` field of its own request and writes when the field is absent, so it needs no separate read RPC and no per-command confirmation flag. `--dryrun` is the CLI spelling of that field: `rm`, `mv`, `mkdir`, `files remove-version`, `files locate-original`, `identical keep`, `identical merge`, `location delete`, `library import`, `library trim`, `media delete` and `job delete` all resolve and report the same entries they would change, and a report's entries keep the `UNPROCESSED` outcome rather than claiming completed work. Adding Media content to the Library (`files import-positions`) has no dry run: it finds Files by Library path, so repeating it changes nothing while those Files stay at their paths. A background Job cannot close that loop in one call and therefore gets its own `Estimate` method instead, as `ArchiveJobService.Estimate` and `RestoreJobService.Estimate` do.
