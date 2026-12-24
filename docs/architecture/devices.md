# Devices

What the device layer decides outside a Tape drive's raw transport: the lease queue every Media kind shares, the identification scripts and their input vocabulary, Hard disks with their Script groups, Disc devices and burning, and the discovery and inspection answers. [Tape](tape.md) owns the Tape drive, [Media I/O](media-io.md) the Backends that use these handles and [Jobs](jobs.md#media-admission) the Executor's side of admission.

## Device Leases

An [attempt lease](../../internal/device/leases.go) (a Tape drive resolves to its physical identity once per attempt in the [Tape drives](../../internal/device/tapes.go)) exclusively reserves a Tape device, a Disc device (by its canonical block device, so two spellings of one drive share a lease) or a Hard disk (by its canonical disk, then by the filesystem identity it reports); these locks also prevent conflicting YATM operations, not just removable-media swaps. A conflicting Job waits for the holder in arrival order ([`QUEUED`](jobs.md#shared-lifecycle)), so a device in use never fails a Job; an unconfigured Tape or Disc device remains an explicit configuration error. Each lease key has its own FIFO queue in resource-arrival order, without preemption or Job-priority scheduling. Different resources run independently. The attempt retains the lease through finalization and settlement.

## Identification and Scripts

Every identification script shares one contract: `config.yaml` groups the adapter scripts by kind under
`scripts.tape`, `scripts.disc` and `scripts.volume`. The three info scripts (`scripts.tape.info`,
`scripts.disc.info`, `scripts.volume.info`) write one common report, carrying the type, serial number,
label and capacity the script reports, and the adapter scripts of every kind keep one contract shape: a
key or input added for one kind is defined for all of them, with a kind-specific default where a kind has
nothing to report. Every kind reads one input vocabulary: `DEVICE`, `OUT` (the identification report),
`MOUNT_POINT`, `MEDIA_FORMAT` (the filesystem type), `MEDIA_IDENTITY` (the barcode or filesystem UUID),
`MEDIA_NAME` and `WORK_DIR` (the Tape artifact directory), and an input only one kind has a meaning for
keeps its own name (`KEY_FILE`, `FILE_LIST`). `MEDIA_NAME` is the resolved name for a Tape format or
encrypt and a Disc burn, but only the name the user gave (possibly empty) for a Volume format. A Tape script also receives the earlier names of three of them ([Tape script compatibility](tape.md#tape-script-compatibility)); Disc and Volume scripts receive only the common names.

## Hard Disks

A [Hard disk](../../internal/device/harddisk.go) is leased, identified and mounted by the device layer with a Script group's scripts (listing, the `scripts.volume.info` script, the group scripts, the mount-point table and the leftover-mount recovery are [device-layer code](../../internal/device/harddisks.go)); the [Volume Backend](media-io.md#volume) serves Archive, Restore and Media Scan on top of it. A Volume's device is a whole disk by its `/dev/disk/by-id` path, and an attempt does the following once, in order; the Restore and Scan runners take steps 1 and 2 themselves, and an Archive's Volume Backend takes them when it opens the write, before the disk is admitted by kind (Restore requires a pending Volume of the Job, a Scan matches the Library record of the identity or reads an unrecorded disk, an Archive APPEND requires a filesystem identity; an Archive FORMAT takes no identity, since the new filesystem names the Volume), and the Session takes the rest. A [FORMAT](media-io.md#volume-format-and-probe) runs between steps 3 and 4, and the probe of the mounted disk follows step 4.

1. It holds the lease `volume:<canonical disk>` (two links of one disk share it), then asks the disk provider to check the disk: still attached, and not claimed by holders or a failed exclusive open. A disk that is mounted passes the check and reports where it is mounted; step 3 decides. Listing opens no disk; this is the one exclusive open. The leased key stays with the session: the identification is refused when the link resolves to a disk the attempt does not hold right after the check, the session refuses again before FORMAT and before the mount when the link no longer resolves to that key, and a failed unmount retains that key even after the link has vanished.
2. It identifies the disk with `scripts.volume.info` (`identity` is the filesystem UUID, `format` is required with it, and the optional `name` is the name a new Volume record takes when the user gives none, ignored when it is not a valid path component; an identity must be one non-empty path component of at most 128 bytes without control characters, since it names the mount directory, and the Library stores it as reported) and takes the Script group: the requested one, else the one recommended for the reported `type`, else the only configured group, and an ambiguous choice is an invalid request. FORMAT never falls back to the only group: its group must list the disk's type and have a `format` script. Outside FORMAT, an empty identity, or one that differs from the identity the Archive target or the selected Media gives, fails before the identity lease, the leftover unmount and the mount script. A disk that reports an identity then also holds the lease `volume:<identity>`, the key of that identity, so two disks with one filesystem UUID never share a mount point at once; a second disk waits for the first.
3. A disk mounted at its own `<paths.work>/volumes/<identity>` is a leftover of an earlier run, since nothing else holds that identity's lease and no session open in this process uses the point: the group's unmount script runs first and is not canceled with the attempt. A disk mounted anywhere else is refused with where it is mounted, and so is a mount of a session that is still open. `<paths.work>` is made absolute first, whatever the configured value.
4. The disk's link is checked against the leased key once more, then the group's mount script runs at the empty directory `<paths.work>/volumes/<identity>` with `DEVICE`, `MOUNT_POINT` and `MEDIA_FORMAT` (the reported `format`), and only its exit code is trusted. A failed or canceled mount runs the unmount script and fails the Session.
5. Finalize runs the unmount script and removes the empty directory. An unmount failure retains the disk and its identity as unavailable until the service restarts; after a write it also makes the result unusable, so nothing from that write is published and its files stay pending.

## Disc Devices

The [Disc devices](../../internal/device/discs.go) list the configured devices, lease them by their canonical block device and keep a failed cleanup unavailable; the [leased Disc](../../internal/device/disc.go) runs the mount, unmount and burn scripts. A Disc is identified by the configured `scripts.disc.info`, which receives `DEVICE` and `OUT` and reports `identity` (the filesystem UUID, empty when the disc has none or is blank), `format` (`iso9660` or `udf`, required with an identity), `label`, `type` (the medium type, such as `BD-R`), `capacity_bytes` and `blank` through the [one device-layer identification runner](#identification-and-scripts) that identifies a Tape. The [bundled script](../../scripts/disc/info) asks `blkid -p -o export`, whose facts equal `lsblk` and `/dev/disk/by-uuid`, and asks `xorriso` for a blank or unformatted disc. A Disc's identity is its filesystem UUID, like a Volume's, and the UUID alone identifies it: its profile keeps the label, which no read compares; a disc without a UUID has no identity. The disc is read without mounting. An attempt identifies its Disc once (read Session open, Scan, Restore, Inspect, and Archive before and after its burn) and the Session uses that result.

### Disc Burn

Before any file is copied, the burn plans a filesystem UUID that is the current UTC time to the hundredth of a second, in the form Linux reports for an ISO 9660 volume time. It writes the [path list](../operations/devices.md#disc-devices) of the accepted copies in Media path order, one line per file mapping its path on the disc to the file the burn reads (the original of a copy stored as is, the staged file of a compressed one, the staged [objects of a Media series member](media-series.md#writing-the-objects)), and runs `scripts.disc.burn`, through the leased Disc handle, with `DEVICE`, `FILE_LIST` (that file), `MEDIA_NAME` (the name) and `MEDIA_IDENTITY` (the planned UUID, such as `2024-03-04-05-06-07-08`), and trusts the exit code.

## Device Discovery

MediaService.ListDevices returns all configured Tape entries, then all configured Disc entries, then
every Hard disk, as DeviceSummary values with the device spelling, kind (`DEVICE_KIND_TAPE`,
`DEVICE_KIND_DISC` or `DEVICE_KIND_VOLUME`), busy status and detail. It reports configuration and lease
state without hardware access. A Hard disk is listed only when at least one Script group is configured,
by its `/dev/disk/by-id` path, with `capacity_bytes`, a `state` (`DEVICE_STATE_USABLE`,
`DEVICE_STATE_MOUNTED_ELSEWHERE` or `DEVICE_STATE_CLAIMED`, the last two with the reason in `detail`) and
`busy` while a Job or an inspection holds its lease; Tape and Disc entries leave `state` unspecified. The
response also lists the configured `script_groups` in configuration order, with the medium `types` each is
recommended for and whether it `can_format`. Busy
entries remain visible; Job resource admission retains its existing queued behavior.

MediaService.InspectDevice accepts one configured Tape device and returns transient passive observations; a `write_target` whose device differs from the inspected one is an invalid request.
Busy devices return a typed reason without hardware queries.
The optional `prepared_read` is separately timestamped last-prepared-read information from this
process, including Job/Media, requested/prepared order, parameter and position sources, applicability
and coverage. It can accompany a busy response; it never identifies the
currently loaded cartridge or claims the final execution route. It adds no hardware query. Optional identity/mode/limit facts
remain absent when unknown; feature support and current availability are separate.
`supported_density_codes` lists the drive's reported primary density codes, deduplicated and
ascending; an empty list means unknown.
Capacity limits report optional native bytes before EW, partition and observation timestamps, with
estimate quality. Existing feature fields distinguish
support and availability.
They are transient diagnostics, not a per-file fit guarantee or persisted FORMAT preference.
Encryption limits expose public algorithm names, device-local indexes and key sizes, plus optional
current mode, scope, parameter-control and key-instance observations. Indexes are resolved on each
reader and are not FORMAT preferences. Encryption setup belongs to the configured Tape script;
these observations do not add native key management. A key counter is not evidence that a key is present or correct,
and an unknown or absent algorithm is not evidence of plaintext;
neither keys nor key-associated data enter inspection responses.
Geometry limits expose the reported all-wrap command form and source, with count only after an
interpretable response. Command-form support is not proof of full coverage. Software ordering
retains separate qualification and availability.
Permission, missing tools, no medium, clean unsupported forms, malformed responses and unknown
ownership have distinct reasons. No capability report is saved in the Catalog. The
[Tape device contract](tape.md#device-observation-and-raw-transport) defines physical access and cleanup.
InspectDevice supplies no write recommendations. MediaService.Inspect takes a `kind` and a `device`: a
configured Tape or Disc device, or a Hard disk's `/dev/disk/by-id` path as ListDevices returns it. It takes
the device's non-waiting lease (a busy device is an error) and identifies the loaded medium once with the
kind's identification script, never mounting, ejecting or writing, and never creating Media. The reply's
`identity` is the Tape barcode, or the Disc's or Volume's filesystem UUID; an optional request `identity`
is a Tape's fallback when the script reports none. `profile` holds what identification reported (type,
serial number, label), `default_name` the name a new record takes when the user gives none: the identification script's suggested `name` (ignored for a Disc when it is not a valid label), else the identity (for a Tape, the barcode), and when a record with that identity exists, `media` with its file count and
last-written time. A medium with no identity, such as a disc without a filesystem UUID or a blank Hard
disk, returns its profile with an empty identity and no Media. For a Hard disk, Inspect refuses a disk that
is not usable, with its detail, checks it under the lease, and names in `recommended_script_group` the
first Script group whose types list the profile's type, empty when none does. For a Hard disk it also returns `signatures`, the existing filesystems, partition tables and member data (type, UUID, label, offset) on the disk and its partitions as `wipefs --no-act` reports them, which a FORMAT would erase. An empty drive, an
unconfigured device and read failures are errors. Tar tail verification occurs under the operation lease.
An optional `write_target` asks about one tar Archive write on the inspected device. The reply
then answers with `writable` and, when false, `write_detail`, after the
[Tape option resolution](contracts.md#tape-options-and-selection). The answer comes from the
attempt's own resolution and Media checks (FORMAT needs an unregistered barcode, APPEND an
available registered tar profile that explicit options match) plus known physical blockers: busy,
write protection, or a device reason other than an optional diagnostic (unsupported, malformed or
unimplemented) or an unloaded cartridge (no medium, not ready), which the attempt loads. The answer is
advisory; the attempt repeats its checks under the device lease. An LTFS target is not writable
through this answer.
