# Interface contracts

Status: Current v1 development architecture.

These rules bind every published surface together: the [gRPC and HTTP API](api.md), the
[user interface](ui.md) and the [command-line interface](../operations/cli.md). A surface document
describes what its surface publishes; a rule that governs more than one surface belongs
here, so one decision has one owner and no surface restates it. The same rules cover the
[`entity`](../../entity) helpers every surface shares: path validation, the naming function and
time conversion.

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
does not retain reservations solely for earlier v1 Alpha shapes. Until the first v1 Beta, a removed protobuf field or enum value is deleted outright without a `reserved` statement, because the only compatible path is the v0.1.x migration, which reads database tables directly and never these v1 messages.
These names follow the [protobuf style guide](https://protobuf.dev/programming-guides/style/) and
[Google API naming guidance](https://google.aip.dev/190); the [IDL check](../../dev/check-idl.go)
enforces package, type, RPC-envelope and field syntax, plus unambiguous unit and plural cases during
generation and `make check`. Review the subject and units of other fields against their actual values.

The shared typed action router dispatches a request oneof to per-variant handlers; conversion, validation,
migration, and external events can use direct type switches.

Presentation cleanup includes tracing response fields and server calculations to their consumers. Remove
presentation-only data with no remaining business or client use through the protobuf generation path;
retain fields used for validation, selection binding, content identity, pagination and actionable
diagnostics.

## Time values

Every instant follows the [nanosecond storage contract](persistence.md#timestamps): protobuf
uses signed `int64` fields ending in `_ns`, and protobuf JSON emits decimal strings. Generated
TypeScript represents these values as `bigint`. Consumers retain that representation for
comparisons and requests; converting to a JavaScript `Date` is a display boundary. In particular,
opening and submitting an unchanged Restore creation form preserves its exact cutoff, including
sub-millisecond digits. Durations and video positions remain in their explicitly named units.
The IDL check rejects older instant-unit suffixes and unsigned or narrower `_ns` fields. The supported signed range is approximately 1677–2262, and [checked conversion](../../entity/time.go) rejects instants outside it before persistence instead of allowing `UnixNano` to wrap.

## Path limits

Every surface accepts relative paths of at most 4096 bytes, names of at most 255 bytes and
Location roots of at most 4096 bytes, on every Catalog dialect; a
[Location's name](library.md#registered-originals) has a shorter limit. The [shared path
validators](../../entity/job.go) reject a longer path with an error naming it at every entry:
Location registration, Scan, Archive, Restore, Position import, file operations and the v0.1.x
import. A Scan entry with a longer path fails the Scan as an invalid name does. No index of the
Catalog holds the path of a file ([Paths](persistence.md#paths)).

Ordinary names and paths preserve legal UTF-8 text exactly, including literal backslashes,
spaces, tabs and newlines. Slash separates components; NUL, dot/dot-dot components and root
escape are rejected at operation boundaries. Root-relative lookup, in Library path
resolution and the CLI, drops empty and `.` components, applies `..` without clamping
and rejects more than 256 components. Location and Volume names and LTFS Index names
follow the same single-component rule, and a Volume name is trimmed of surrounding whitespace.

## Numbered names

[One naming function](../../entity/name.go) resolves every name YATM chooses. A taken `name.ext` becomes `name.1.ext`, then `name.2.ext`, with `ext` the last extension (`a.tar.gz` becomes `a.tar.1.gz`); a name that starts with a dot and has no other dot has no extension (`.bashrc` becomes `.bashrc.1`). The result stays within 255 bytes by shortening the part before the number at a UTF-8 boundary.

## Cross-surface naming

One word per concept on every surface, in the [domain vocabulary](../../CONTEXT.md) spelling. The Job kind that writes Media is **Archive** in protobuf, JSON, the CLI, the interface and persisted records; `backup` names the installation and Library-metadata backups that the installer and `library export`/`import` produce, never a Job, its kind or a copy of File content. File rows report whether content has an archived copy in the `archive` field, and the Library keeps saying archive, archived copy and archive date. Pre-stable clients move with a renamed field or enum instead of retaining a second vocabulary.

A surface reads a Job's durable state for the retained result and its live phase for admitted execution, including resource queueing, as the [Job lifecycle](jobs.md#shared-lifecycle) defines; no surface derives permission from counters, a retained manifest or a phase name, and none offers Job-level retry or restart. Transport and page-read Retry actions repeat only their reads.

## Tape options and selection

A Tape FORMAT target carries concrete values: `ArchiveMediaTarget.profile` names the format (its `tape` profile sets `ltfs`
or `tar`), and a tar FORMAT requires both `record_mode` and `record_bytes` in `profile.tape.tar` (the saved Device
setting `tar_format` is the same `TarFormat`). `profile.tape.encryption_key` stays empty: FORMAT generates the key.
The server fills in nothing and reads no Device settings to resolve the values; a missing value is a field error.
A blank `name` is the one value a FORMAT may leave out ([Media I/O](media-io.md#session-boundary) names the new record).
The submitter chooses the values: the web form and the CLI copy the selected device's saved
format and tar record policy, or the built-in tar format when none is saved ([Device settings](settings.md#device-settings)), and the user may change them. Unsupported record
choices and controls are field errors; [Tape formats](tape-formats.md#tape-profile) own the limits that fail preparation instead.

`ArchiveMediaTarget.compression` is required with every field set, for every Media kind ([Media targets](jobs.md#media-targets) own the rule). The UI and the CLI copy the selected Tape device's saved compression
over the built-in values, or the built-in values with the switch off for a Volume or a Disc, and the user may
change them. The form and the CLI also copy a Disc device's saved `read_back` value, which the user may change for one burn.


## Error messages

An error has two texts, each with its own form, and [one package](../../internal/usertext/usertext.go) joins them where the error leaves the service or a program. A person reads the user text first and `Details:` with the chain after it:

    The Media is full. Load another Media to continue.
    Details: stream Archive copy failed, archive Media has no space for file, path="a/b", Media target has no space

- **User text.** It tells the reader something they do not know and what to do next: the problem, the cause when it helps, then the action. It is in the style of ASD-STE100 Simplified Technical English: whole sentences that start with a capital letter and end with a full stop, at most 20 words each, active, with one instruction per sentence and the words of the [domain vocabulary](../../CONTEXT.md). "Possibly" marks a cause that YATM did not establish.
- **Values in the user text.** A name, path, amount or limit goes in when the reader needs it and cannot see it, such as the one file of many that failed or the Media to load. What the reader already knows and what only a developer can read stay out.
- **Chain.** Each layer adds the step that failed and its identifiers. It follows the [Go convention](https://go.dev/wiki/CodeReviewComments#error-strings) for composed errors: lower case except for names, no full stop. It carries no advice.

An error that a user can cause or correct gets a user text where its cause is known. The outermost text of a chain is the one shown, so an error that only classifies its cause carries none. An error without a text shows its chain alone. The command line gives an error of the service its text back before it adds its own step. A [test](../../internal/usertext/usertext_test.go) checks the form of every user text.

## Synchronous operation reports

A synchronous operation reports what it would do under the `dryrun` field of its own request and writes when the field is absent, so it needs no separate read RPC and no per-command confirmation flag. `--dryrun` is the CLI spelling of that field: `rm`, `mv`, `mkdir`, `files remove-version`, `files locate-original`, `identical keep`, `identical merge`, `location delete`, `library import`, `library trim`, `media delete` and `job delete` all resolve and report the same entries they would change, and a report's entries keep the `UNPROCESSED` outcome rather than claiming completed work. Adding Media content to the Library (`files import-positions`) has no dry run: it finds Files by Library path, so repeating it changes nothing while those Files stay at their paths. Deleting a Media series (`media series delete`) has none either: it deletes only a series without members, which `media series create` makes again. A background Job cannot close that loop in one call and therefore gets its own `Estimate` method instead, as `ArchiveJobService.Estimate` and `RestoreJobService.Estimate` do.
