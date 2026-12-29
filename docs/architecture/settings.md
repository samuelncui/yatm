# Settings

What the Settings module decides: the typed settings groups and the `settings` table rules, the Device settings (tar record defaults, capacity polling, read order, read parameters and their selection, the planning budget and the Disc read-back preference), the Compression settings with the compression options every write carries, and the Execution limits of the Job pipeline. [Persistence](persistence.md) owns the Catalog, [Jobs](jobs.md#execution-settings) how an attempt consumes the limits and [read planning](read-planning.md) what the read parameters price.

## Groups and Storage

Global configuration uses `settings(key, value)`. The independent typed groups in the [Settings module](../../internal/settings/settings.go) bind `general`, `library`, `preview`, `jobs`, `devices` and `compression` to protobuf JSON values, defaults and validation. The DEVICE group occupies one `devices` row; its configured-device entries are preferences, not hardware authorization or persisted capability reports. The process composition root migrates the `settings` table after the Library, and Library migration does not create it. Reads never insert defaults, and each save replaces one complete group. A malformed stored group is reported instead of becoming defaults. Fields unknown to the running build are ignored on read and omitted by the next save. A stored group that lacks a value the running build requires is reported as unusable until it is saved again. Visibility of Files without saved versions (Library group) and Trash-removal confirmation (General group) default on and remain independent; preference changes never collect files. Queries resolve visibility before filtering/paging, and jobs freeze the resolved scope. Library metadata backups do not contain Settings.

## Device Settings

Device settings are user-owned; each save replaces the whole group. Getting or saving Device settings issues no hardware command and grants no access to an unconfigured device; saving validates all entries structurally, including inactive entries, and deployment configuration alone authorizes devices. A device's Tape read order is LOGICAL or AUTO and defaults to LOGICAL when unset; [read planning](read-planning.md#software-read-ordering) owns what each does.

A device that saves no format writes `tar_pax_v1`. The built-in tar choice, used when the device saves none, is variable records with a 512 KiB (524288-byte) maximum.
A saved or submitted tar record size is a multiple of 512 bytes of at most 4 MiB; a write also requires
it to fit the [device and driver limits](tape-formats.md#tape-profile).

The Device capacity-polling interval is an execution preference for tar FORMAT and APPEND,
independent of the cartridge profile. Its admitted snapshot resolves omission to five seconds,
explicit zero to Off, and other values to an interval of at least five seconds. Saving it performs
no hardware operation and cannot change an active attempt.

The same Device group carries optional `read_planning_seconds` (omitted means 300; explicit values must be
positive).

A Disc device's entry holds `DiscDeviceSettings.read_back` (absent is on); [Media targets](jobs.md#media-targets) own the target field that carries it.

### Read Parameters

The repeated `TapeDeviceSettings.read_parameters` is replaced with its group and snapshot at [admission](jobs.md#media-admission) like every Device setting.
It holds at most one set per recorded density code; each set names its `applies_to.density_code`
and optionally a `drive_serial`, and contains nominal geometry, nonnegative positioning terms,
READ-rate/overhead estimates, separate normal-unload `completion` timings and descriptive provenance.
Validation requires the density code and rejects a repeated one within a device.
Completion has optional `full_span_seconds`, `fixed_seconds` and `ltfs_unmount_seconds`; supplied
full-span time must be positive and fixed and LTFS unmount time nonnegative. Supplied values are type/range checked;
partial measurements retain absent fields, separately from explicit zero.
The seek-speed coefficient is seconds per complete longitudinal span (`seek_seconds_per_wrap`).
Reading-speed positioning has no field; it derives from record bytes and `bytes_per_second`.
Explicit zero positioning terms are valid; omitted measurements stay unknown. Saving input does not establish its
accuracy; read preparation selects the set by the loaded cartridge's density and checks map coverage.
`TapePreparedRead.parameters_source` is `configured` for a Device settings set, `builtin` for the
built-in values and `unavailable` without a Tape report.
The read-only `DeviceSettings.builtin_read_parameters` lists the built-in set for every recorded
density code with a known layout, ordered by code, each with its `applies_to.density_code`, no drive
serial and its built-in source reference; they are the values read preparation uses for a cartridge
of that density without an applicable configured set. Get and Update return them; Update ignores
and never stores a supplied copy, so replacing the group with an earlier reply is accepted.
There is no measurement RPC, registry, cartridge-position table or new tar metadata.

Record size and encryption take no part in selection. Each set is entered by the operator or stored by a [Calibration](calibration.md#fit-and-stored-parameters). A read uses the set whose density code equals the loaded cartridge's recorded
density; a set that names a `drive_serial` other than the one the drive reports does not apply, and
the Prepared read's applicability reason says so. Otherwise the read uses the
[built-in initial values](../../internal/settings/device_builtin.go). They combine the wraps, native rate,
rewind and unload time of the cartridge's format in the [table of LTO formats](tape.md#lto-formats) with the
fixed times that a calibration sequence measured on one HP LTO-5 drive and that no maker publishes. A density
that the table does not know has no built-in values. Missing values in a configured set stay unknown and are never filled from
the built-in values, so the affected estimates are unknown and the read keeps LOGICAL.

Admitted settings and parameters remain frozen through the current operation ([admission](jobs.md#media-admission)). The Device group itself strips the built-in read
parameters before a save and attaches them to every value it returns. Saves and Calibration's
replacement of one device's set for a density are serialized under the group's lock, but a
whole-group save based on an earlier read still replaces parameters written after that read. The page save of the
web interface therefore keeps the parameters of a fresh read.

## Compression Settings

Every write carries concrete compression options ([Media targets](jobs.md#media-targets)).

`TapeDeviceSettings.compression` holds one write's `CompressionOptions` (`enabled`, `algorithm`,
`level`, `workers`, `frame_size_mib`); an absent field uses the built-in value. The algorithm is a string, `zstd` or `lz4`,
the same names a copy's storage metadata and the transfer engine's encoder use. Validation rejects any other algorithm
name, an unspecified or unknown level, workers outside 1 to 256 and a frame size outside 1 to 128 MiB; a Disc entry has no such field. The read-only
`DeviceSettings.builtin_compression` has every field set (off, `zstd`, Default,
`runtime.GOMAXPROCS(0)` workers clamped to 1 to 256, and 16 MiB frames) and follows the `builtin_read_parameters` rule: Get and
Update return it and Update ignores and never stores a supplied copy.
`entity.MergeCompressionOptions` layers a device's choice over the built-in one into concrete options, and
`compression.ParseAlgorithm` is the one check of an algorithm name and `compression.LevelOf` maps the wire
level enum to the codec's level (`entity` does not import the codec).

The frame size is the most content in one frame of the [compression codec](media-io.md#compressed-streams).
A tar write uses it also with Compression off, because every
[tar Tape file](tape-formats.md#framed-pax-tar) is stored in frames. The codec section owns the memory a
choice costs, which the settings state beside the field without limiting it.

The Compression group (`SETTINGS_GROUP_COMPRESSION`) holds two optional extension lists for every
write, `excluded_extensions` and `only_extensions`. Each extension is nonempty, at most 255 bytes, and has no `.`, `/`, NUL or
whitespace; Update stores it lowercase and rejects a case-insensitive duplicate within a list, while an
extension may appear in both lists. An absent list uses its built-in value (the built-in excluded
extensions, and an empty only list); a present empty list is explicit. The read-only
`builtin_excluded_extensions` follows the `builtin_read_parameters` rule: Get and Update return it and
Update ignores and never stores a supplied copy. `settings.EffectiveExtensions` resolves a value's lists
for a write.

## Execution Settings

The typed `jobs` Settings group supplies one complete set of pipeline limits. Defaults are
`read_batch=256`, `read_buffer_max=4096`, `write_buffer_max=4096`,
`write_batch_size=256`, `flush_interval_ms=1000`, `disk_turn_mib=64` and `buffer_memory_mib=1024`.
Read batch and write batch must be at least 1; each buffer is limited to 1–1,000,000 items; the write
batch cannot exceed the write buffer; and the flush interval must be at least 100 milliseconds. Queue
counts are item counts, not byte or memory limits. A [disk turn](media-io.md#disk-scheduling) is
1–1024 MiB; the buffer memory, which bounds the file content one running operation holds, is
32–65536 MiB and at least four disk turns. [Media I/O](media-io.md#buffers) divides it. A malformed saved group is an error rather than permission
to substitute defaults.
