# Command-Line Reference

The `yatm-cli` executable is the scripted and agent-facing surface. It calls the same
[gRPC and HTTP API](../architecture/api.md) the browser does, so a CLI request carries no separate
server semantics; [Interface contracts](../architecture/contracts.md) owns the rules shared with those
surfaces.

## Agents and Connection

The [bundled Skill](../../.agents/skills/yatm/SKILL.md) routes agent work to command domains
and defines operating rules. It ships inside the release package beside the
[operations guides](library.md) that own the workflows. Agents read the
matching installed `--help` down to the selected command for its inventory, arguments and
flags, and interpret its JSON output as the operational source of truth. The Skill's
domain table does not duplicate the installed command inventory; this document owns the
surface rules.

Connection settings are global flags or their `YATM_*` environment variables:
`--server`, `--timeout` (30 seconds when unset; `0` removes the deadline; commands that inspect a
Tape device, such as `media inspect tape`, `device inspect` and `archive write tape`, allow at least
10 minutes because the device-information script may load the cartridge), `--basic-user` and
`--basic-password-file`. Registered Location paths, Hard disk and Tape
devices are paths on the server; `--input`, `--output` and `--basic-password-file` are
paths on the machine running the agent.

Unary replies print protobuf JSON, and streaming operations print JSON Lines with one
item result per line and a final summary. A Files listing is the one stream with no
summary: it writes one message per batch as the server produces it, so a reader sees the
first rows before the read finishes. Exit status distinguishes intent from
execution: `0` succeeded, `1` failed at runtime, and `2` rejected the command as a
usage or safety error, including a request the server rejects as invalid input. Job creation
commands default `--priority` to 1, as the Web does. An executed stream that settles with failed, unprocessed or
publication-pending items exits nonzero even when the request itself completed.
A completed `--dryrun` plan succeeds even though its proposed entries remain
`UNPROCESSED`; planning failures and pending Library publication still exit nonzero.

A read that returns a complete directory takes no page size and no cursor; those flags
belong to the query form of the same command, which returns one bounded page and the
cursor that continues it. Passing either for a complete read is a usage error rather
than a silently ignored argument.

Job result listings continue with `--cursor` set to the last row's order key: `file.target_path`
for `archive files`, `media_id` for `restore media`, `candidate.media_id:id` for `restore files`,
and `id` for `scan results` and `analyze entries`; `--order desc` walks backward from it. Their
`--offset` only jumps to a distant row. `media list` continues its default newest-first order with
`--before-id` set to the last row's ID, or ID-ascending order with `--after-id`.

Long work belongs to a Job, and `job wait` always has a timeout. A command that calls a write
method waits until the server finishes unless `--timeout` is set; the server finishes an accepted
write either way, so a deadline only stops the command waiting, and its error says so. `library
import` also waits unless `--timeout` is set, after a status check that keeps the ordinary deadline,
but its single transaction stops and rolls back with the command. Physical
decisions such as choosing a device, loading Media, formatting, or continuing writes stay
explicit rather than implicit in another command. There is no file or Preview download
command; full archived content is obtained through Restore. The CLI has no command for an
operation the API does not expose.

Instant fields in JSON use decimal strings and names ending in `_ns`, following the
[shared time contract](../architecture/contracts.md#time-values). Preserve them as signed 64-bit integers when
processing output. Restore `--before` accepts a timestamp with its stated timezone and retains
its nanosecond precision; dates outside the supported range are usage errors.

`job wait` succeeds for a durable `COMPLETED` Job whose phase is `COMPLETED` or
`UNSPECIFIED`, including after a service restart. It keeps waiting while an attached runner
reports `QUEUED` for an admitted attempt waiting for shared Media resources, or a finalizing
phase. An idle `READY` Job reports `UNSPECIFIED` and requires an explicit Media choice; the
[Job lifecycle](../architecture/jobs.md#shared-lifecycle) defines which failures return a Job to
`READY` and which are terminal. Waiting returns nonzero with `action_required` for `FAILED` or idle
`READY`, including the persisted error when present.

`archive creation ID`, `restore creation ID` and `scan creation ID` call their kind's
read-only `GetCreation` method once and print its typed response. `request` contains
the retained creation inputs; a nonempty `unavailable_reason` explains missing original
inputs that require reselection. Reading does not create a Job or change the old Job.
Review the selections and options, resolve missing inputs, and explicitly use the normal
Create flow with its current validation and pre-submit checks to submit new work.
`--latest` in place of the ID reads the most recently created Job of that kind (for `scan`, the
most recent Scan a caller created, not an Archive's companion); the response has no `request` when
there is none. The web forms start a new Job's options from that Job. The CLI never applies them by
itself: `create` commands use only their flags and the documented defaults, so read the latest Job
and pass the options you want to repeat.

`identical find` returns a disposable `result_id` and both row counts for `identical rows --result ID --from-position N`.
A group header row carries the group ID and fingerprint that `identical merge` and `identical keep` take.
An unavailable result fails and requires a new Find instead of silently repeating the complete search;
`identical positions` locates File IDs within both hidden-file projections, and `identical close` releases the
result. An idle result expires after 30 minutes and does not survive a service restart;
run Find again if it is unavailable. Row pages default to 100 and accept at most 200
rows. `identical rows` and `identical positions`
accept the same `--sort-key file-id|name|size` and `--order asc|desc`. The default
is size descending, as in the Web tool; File ID and name start ascending when selected.
Row pages and position lookups use the same requested order under the
[Library sorting contract](../architecture/library.md#identical-file-tools). These reads never scan or hash physical files.

`job log-lines` reads a line page from the tail or a
returned byte cursor, toward older or newer content, with optional exact `--level` and
case-insensitive `--query` filters. The server owns page limits; the CLI supplies no limit.
An empty filtered page can still advance its cursor, so use the returned `has_older` and
`has_newer` flags to continue.
Continuation fragments can appear as context when their line start lies outside the
bounded read, even if that fragment does not establish a filter match. Preserve the original
Job bundle's `job.log` when exact bytes are required.
`job list` pages newest first: `--before-id` with the oldest ID of the previous page reads the
next page, and `--snapshot-revision` freezes the catalog revision across pages.

`library export` retains streamed delivery. Reported HTTP or transport failures return nonzero;
named-file output is published only after the response is received and the file is closed. The CLI
does not validate the JSONL end record. In particular, close-delimited HTTP/1.0 can make an
interrupted download appear complete; import still rejects the missing end record. Stdout may
contain a partial stream on failure, so its exit status must be checked.

The separate [standalone export tool](../../cmd/export-library/main.go) opens the configured local
Catalog and delegates to the same Library snapshot writer. It fails when the configured database
does not exist or holds no Catalog: a relative SQLite path in `database.dsn` starts at the working
directory, so run it in the installation directory. Its default selection is
`file,media,position`; related version groups follow Library selection rules. This selected export
omits Location/original groups and Settings, so it is not a complete installation backup.
Unknown or empty comma-separated type names fail before opening configuration, Catalog or output.
Named regular-file output is staged in the same directory and replaces the resolved target only
after export, resource cleanup, file synchronization and close succeed; failures retain the previous
backup and remove the owned staging file. Existing permission bits and final symlink targets are
preserved; replacement creates a new inode, so other hard links retain the old file. New files keep
the normal creation mode and process umask. Stdout and explicitly named device/pipe outputs remain
streaming and can contain partial data on failure. Interrupt and termination signals cancel the
operation cooperatively. Signal interception is released after the first cancellation, so a later
signal can terminate an operation blocked in an OS call. Cooperative cancellation runs normal
cleanup; forced termination cannot guarantee it.

## Directory paths

`ls` accepts one optional positional directory operand. A bare `ls` selects the Library
root. `/Photos/2026`, `Photos/2026`, `./Photos/2026` and `library:///Photos/2026` all
select the same logical directory relative to that root. The CLI has no persistent
working directory, never uses the client's `PWD` to resolve the operand, and never falls
back from a failed lookup to filesystem paths. Positional path syntax applies only to `ls`; `du`,
`mv`, `cp`, `mkdir`, `rm` and other commands retain their existing arguments and flags.

`location://NAS/DCIM` selects `DCIM` relative to the registered root of the Location
whose full, case-sensitive display name is exactly `NAS`. Both `location://NAS` and
`location://NAS/` select that Location's root. `--server` still selects the YATM server;
the URI's Location name is not a network host. Missing or duplicate display names fail
resolution. Use `--location-id ID --path PATH` to select an ambiguous name by ID.
Lookup enumerates existing registrations in bounded pages and compares names exactly,
including Unicode names, without a fuzzy text filter, aliases or a display-name uniqueness
constraint.

The existing ID selectors remain available: `--file-id` selects a Library directory,
and `--location-id` with optional `--path` selects a registered Location directory.
A positional operand is mutually exclusive with either ID selector and with a nonempty
`--path`. More than one directory operand is a usage error.

Plain paths are literal and are not percent-decoded; a colon alone does not select a URI,
so `library:2026` names an ordinary Library directory. URI components are percent-decoded
once; encode literal `%`, `?` and `#` as `%25`, `%3F` and `%23`. Quote operands containing
spaces for the shell. A percent-encoded slash in a Location name is rejected. After URI
decoding, or directly for a plain path, `.` and `..` segments are normalized within the
selected root; traversal above that root is rejected.

Library path resolution uses existing API reads and compares each candidate directory
name by exact bytes; a fuzzy search match alone never establishes identity. Resolution
and the final List or Search share one command context and the global `--timeout` deadline. No API,
entity or storage changes are required for path lookup.

Ordinary `ls` still reads a complete directory, without `--limit` or `--cursor`.
`--query` selects a paged Search within the resolved directory. `--recursive` also
selects a paged Search over a Library subtree, even without a query expression. Both
search forms accept `--limit` and `--cursor`.
An unreadable child remains in List output with `error` and no actionable reference. The command
drains the remaining rows, then returns the existing failure exit code with `code: incomplete`;
directory or transport failures retain their own errors. Supported filenames are legal UTF-8,
including literal backslashes, whitespace and control characters. Non-UTF-8 names are escaped for
display only and are not usable path operands. Quote shell operands so the shell preserves their bytes.
The [Library guide](library.md#browse-from-the-cli) shows usage.

## Reports and mutations

The [shared rule](../architecture/contracts.md#synchronous-operation-reports) owns which commands report
under `--dryrun`, what a report contains and which operations are excluded. This surface
adds only where the CLI differs: `archive write tape format` keeps `--confirm-format`,
because confirming the Tape barcode authorizes a write to a device rather than a dry-run decision,
and a report needs no follow-up command — the
same command without `--dryrun` performs the resolved work.

## Copying Library entries

`cp --library` takes the `--source`, `--destination`, `--name` and `--dryrun` of `mv --library` and has no Location form:

```shell
yatm-cli cp --library --source 42 --destination 7 --dryrun
yatm-cli cp --library --source 42 --destination 7
```

It creates new Files with the latest saved version, tags and Note of the sources and no original, reading and writing nothing on disks or Media. A summary states `unsaved_count`, the files left out because they have no saved version, and `existing_count`, the files the destination already holds under that name with the same content, each omitted when zero; [Library and Volumes](library.md#organization-and-search) describes the workflow.

## Job creation options

`archive create`, `scan create`, `scan media`, `analyze create` and `preview create` write the
signature cache onto files they read unless `--no-signature-cache` records the Job's choice not to.
`restore create` records its two sides separately: `--no-source-signature-cache` for the Volume
files it reads (a Restore never changes an LTFS or tar Tape or a Disc) and
`--no-target-signature-cache` for restored files.
Omitting the flag sends no choice, and the server writes the cache. The
[Jobs guide](jobs.md#scan-signatures-and-previews) explains the cache.

`archive create --target-media N` archives only content held by fewer than N Media; N must be at
least 1, and omitting the flag archives every selected file. `archive estimate --target-media N`
reports `skipped_target_reached_count` for the same selection. `job progress` on such an Archive
prints `skipped_target_reached_count` and `skipped_already_on_media_count`; neither is printed for
a Job without a target. The [Jobs guide](jobs.md#target-media-count) explains which files are
skipped.

## Media Series Commands

`media series create --name NAME --capacity-bytes BYTES [--k K] [--m M]` creates a
[Media series](../architecture/media-series.md); k and m default to 4 and 2, and the shard size is the
capacity divided by k + m, rounded down to a whole MiB. `media series list` matches `--query` in
series names, leaves out closed series with `--open` and continues its newest-first order with
`--before-id`. `media series show ID` prints the series, its members in series-number order with each
one's `parity_on_media` and `unhealthy_parity_shard_count`, and the bytes in the series' files in the
[scratch directories](jobs.md#media-series) of the server's configuration. `media series delete ID` deletes a series without members. `media delete` keeps a series member
and marks it lost unless every member of its series is selected, and reports the members it keeps as
`lost_media_count`. Selecting every member deletes the series' scratch files without asking, which cannot
be undone: a later Media Scan records each Media outside any series.

`--series ID` on `archive write tape format`, `archive write volume format` and `archive write disc`
makes the new Media the next member of that open series, which seals the member before it. An `append`
to a member continues its series and takes no option. `job progress` prints the web form's default as
`default_series_id`; the CLI applies none by itself. While a write waits for parity or writes it, the
Job's phase is `JOB_PHASE_WAITING_FOR_PARITY` or `JOB_PHASE_WRITING_PARITY`, with bytes and the
remaining time in `stage`.

`archive create --close-series ID` creates the Job that closes a series. It takes no selection and no
file option. `archive files` lists its `parity_shard` items (`group`, `index` and `closing_media`) without
a `file`; page them with `--offset`, as they have no path to continue from. `job progress` prints
`close_series_id` and `next_closing_media`, and its file counters count parity shards. Write each closing
Media with a FORMAT command without `--series`; the phase `JOB_PHASE_COMPUTING_PARITY` precedes the first.
The [Jobs guide](jobs.md#close-a-series) explains when the series stops accepting data.

## Tape Commands

- `settings general` reads the GENERAL group; `--confirm-remove` (`true` or `false`) updates it.
  `settings library --include-files-without-versions` does the same for the Library group.
- `settings compression` reads the COMPRESSION group; `--excluded-extensions` and `--only-extensions`
  take a comma-separated list (an empty value sets an empty list) and `--reset-excluded-extensions` and
  `--reset-only-extensions` return a list to its built-in value. Only the named lists change, and a list
  is either set or reset in one call.
- `settings devices` reads the typed DEVICE group, and `--device-json FILE` replaces the Device
  settings without device access. [Device settings](devices.md#save-device-settings) and
  [Auto read order](read-order.md) explain the fields and give JSON examples.
- `archive write tape format` sends concrete values: omitted `--format`, `--record-mode` and
  `--record-bytes` are copied from the selected device's saved settings, or from the
  [built-in values](../architecture/settings.md#device-settings), and read the Device settings once.
  `--format ltfs_v1|tar_pax_v1`, `--record-mode` and `--record-bytes` override them as
  [Tar Format](devices.md#tar-format) describe; tar always writes with drive
  compression off; LTFS rejects tar options. `--barcode` is normalized to six uppercase letters or digits
  and requires an exact `--confirm-format`; `--name` is optional: without it a new Tape takes its [default name](../architecture/media-io.md#naming-a-new-media). Registered Media and identity conflicts stop before
  writing, and FORMAT erases the cartridge even when its cartridge memory barcode is empty.
- `archive write tape append` uses the registered profile and rejects conflicting explicit options.
- `archive write tape format`, `archive write tape append`, `archive write volume append`,
  `archive write volume format` and `archive write disc` also send a concrete Compression choice, which applies to Tape FORMAT and
  APPEND (LTFS and tar) and to every Volume and Disc write. `--compression on|off`,
  `--compression-algorithm zstd|lz4`, `--compression-level fastest|default|better|best`,
  `--compression-workers N` (1 to 256) and `--compression-frame-size MIB` (1 to 128) override it; an omitted value is copied from the selected
  Tape device's saved compression, else the built-in value, and on a Volume or Disc from the
  built-in value with the switch off. The Device settings are read once, and only when a value is
  omitted, sharing the read FORMAT already makes.
- `archive write volume append JOB_ID --device DISK [--script-group GROUP] [--name NAME] [--expect-identity UUID]`
  appends to the Volume on a Hard disk named by its `/dev/disk/by-id` path from `device list`. The server identifies
  the disk, mounts it with the Script group (omitted, the group recommended for the disk's type, else the only
  configured group) and unmounts it afterwards. A disk without a Library record gets one when the first publication
  adds files, under `--name` or its [default name](../architecture/media-io.md#naming-a-new-media); `--expect-identity` fails the write unless the disk
  reports that filesystem UUID.
- `archive write volume format JOB_ID --device DISK --confirm-format DISK [--script-group GROUP] [--name NAME]` erases the whole Hard disk and gives it a new filesystem with the Script group's `format` script (the group must list the disk's type and have a format script). `--confirm-format` must equal `--device` exactly, or the command stops with the safety code before any request; run `media inspect volume --device DISK` first to see the existing data it would erase. The server refuses a disk that is a storage-pool, RAID or LVM member, holds LUKS data, or whose filesystem is a registered Volume (delete its Media metadata first). The new filesystem UUID is the Volume's identity, and `--name` names its record, which otherwise takes its [default name](../architecture/media-io.md#naming-a-new-media); a FORMAT that publishes no file registers no Media. `media inspect volume` prints the disk's existing data as `signatures`.
- `restore run volume JOB_ID --device DISK
  [--script-group GROUP]` restores from the Volume on a disk that holds a pending Volume of the Job.
- For tar, both commands first send the write as the passive device inspection's
  [write target](../architecture/devices.md#device-discovery) and submit only when the server answers
  it as writable; otherwise they exit with the safety code and the server's `write_detail`.
- `archive write disc JOB_ID --device DEVICE [--name NAME]` burns a new Disc in a configured Disc
  device; its name is its volume label (an ISO 9660 label of at most 32 bytes without control characters), and without `--name` it takes its [default name](../architecture/media-io.md#naming-a-new-media). The loaded disc must be blank, as reported by `scripts.disc.info`; YATM reads the pending
  files from their originals (only compressed copies are staged in its work directory), burns them in one closed session with `scripts.disc.burn` and identifies
  the burned disc with `scripts.disc.info`, which gives the Disc its identity, before it creates the Disc. A disc that is not blank stops before
  anything is copied; a failed burn creates no Disc and leaves every file pending. Without `--read-back` or
  `--no-read-back` the command sends the device's **Read back after burning** setting (on when
  none is saved); either flag chooses for this burn; with
  read-back, files that do not read back intact stay pending. The burn's Compression starts off with the
  built-in values, as a Volume's does, and takes the `--compression on|off`, `--compression-algorithm`,
  `--compression-level`, `--compression-workers` and `--compression-frame-size` flags of the other write commands; a compressed copy is
  named `name.yatm.zst` or `name.yatm.lz4`. A compressed burn needs user extended attributes on the
  [work directory](devices.md#disc-devices) and stops with a message naming it when they are missing.
- `restore run disc JOB_ID --device DEVICE` and `restore run tape JOB_ID --device DEVICE` name only the
  drive; the loaded medium selects the pending Disc or Tape, and the server identifies a Tape with the
  configured `scripts.tape.info` script, LTFS and tar alike.
- `restore run without-media JOB_ID` tries again the pending files whose bytes are all in the
  [Media series](jobs.md#restore-from-a-media-series) scratch directories. Preparation and every Media
  operation restore such files by themselves, so it is needed only after they failed, for example on a
  full destination, or when every Media the Job still lists was marked lost since. In `restore media`,
  `rebuild_file_count` counts the files a Media helps to rebuild; in `restore files`, `source` is
  `RESTORE_SOURCE_COPY`, `RESTORE_SOURCE_SCRATCH` or `RESTORE_SOURCE_SERIES`, an item without
  `candidate.media_id` needs no Media (its cursor starts with `0:`), and `failed` marks a file that ended
  without being restored, which `job progress` counts in `failed_files`.
- `scan media --device DEVICE` reads the medium in a configured Tape or Disc drive, or the Volume on a
  Hard disk named by its `/dev/disk/by-id` path (the kind comes from `device list`), with `--script-group
  GROUP` to choose the group that mounts it; `--signature`, `--force-rehash` and `--script-group` apply only to a Hard
  disk, since a Tape or Disc is read completely. A Tape the Library has no record of takes `--format`, and for
  tar `--record-mode`, `--record-bytes` and `--key-file FILE` (or `-` for stdin), from its Media
  profile in a retained Library export; an LTFS key is optional, and an LTFS Tape (`profile.tape.ltfs`) takes
  `--format ltfs_v1`. The Scan records its result in the Media's copies when its read ends;
  `media resolve-differences ID` resolves the pending differences it leaves on a Volume, with
  `--changed take-current|mark-damaged` and `--vanished remove|mark-missing`. For a
  [Media series](../architecture/scan.md#series-members) member, `scan progress` also prints `series`: the
  finding of its Media header, the number of its parity shards by result and the
  `unhealthy_parity_shards`; `unrecorded` means that the Media carries series data the Library does not
  record. `scan create` scans
  Locations and Library selections.
  [Load Tape for Restore or Scan](devices.md#load-tape-for-restore-or-scan) describes the checks.
- `calibration create --device DEVICE` creates and immediately runs a
  [Calibration](read-order.md#calibration) on the loaded cartridge, which needs its first two wraps written,
  without changing its data. Adding `--write-test-data` overwrites the loaded cartridge from the beginning of
  tape with test data and calibrates on it; never use it on a cartridge holding data, and initialize
  the cartridge with FORMAT before using it for anything else; a cartridge registered as Media is
  refused. Follow either with `job wait` and
  `job progress`, which lists the measured moves and, once fitted, the stored read parameters.
- No command sets encryption: the configured `encrypt` script owns it, and Media output carries
  `encryption_key_saved`, never the key. The Device's read order applies to each read attempt, and
  the Job log records the requested and effective order with any fallback reason.

## Tape Write Reports

`media writes ID` prints what the drives reported at the end of the writes to a Tape, newest first. Each report
has the drive's values under `write`, where a value the drive did not give is absent, `rewritten_percent`
or `extra_capacity_percent`, and the `quality`. `--limit` and `--offset` page through a long history.
[Check How Well a Tape Was Written](devices.md#check-how-well-a-tape-was-written) explains the values.

## Device Diagnostics

`device list` prints every configured Tape entry, then every configured Disc entry, then every Hard disk
(when a Script group is configured), with its kind, busy status and detail, and the Script groups; a
Hard disk also shows its state and capacity. Listing sends no hardware commands. `device inspect --device
DEVICE` takes a Tape device only and explicitly requests passive diagnostics as protobuf JSON; inspect a
loaded disc with `media inspect disc` and a Hard disk with `media inspect volume`. Absent facts stay absent, and inspection never loads,
positions or modifies the cartridge. `media inspect tape` is the separate cartridge identification operation; it uses the
configured LTFS adapter and can load the cartridge. `media inspect disc --device DEVICE` reads the
loaded disc's facts and identity without mounting it and reports the matching Disc, if any. `media inspect volume
--device DISK` does the same for a usable Hard disk, named by its `/dev/disk/by-id` path from `device list`, and
also reports the `recommended_script_group` for the disk's type; a blank disk has an empty identity. Every `media inspect` reply's `default_name` is the name a new record takes when you give none. The profile
(type, serial number, label) of each reply is under `profile`. [Inspect a Device](devices.md#inspect-a-device)
explains the reported fields.
