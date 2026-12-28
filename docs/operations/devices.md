# Devices and Tape Operations

Configure Tape entries under `tape_devices` and Disc entries under `disc_devices` in the service
configuration described in the [installation guide](install.md). Device names refer to entries on the server, not paths on the
browser or CLI client. LTFS operations retain the configured scripts and their local helpers;
[upgrades](migration.md#tape-script-adaptation) preserve those adapters.

## Disc Devices

`disc_devices` lists absolute block device paths: an optical drive such as `/dev/sr0`, or a
read-only loop device holding a disc image. Disc devices are listed with their busy status like Tape
devices; their only Device setting is **Read back after burning**, and they have no Calibration or
**Device details**. The list sends no hardware commands. Each entry is leased by its configured
path, so list each drive once (for example only `/dev/sr0`, not also `/dev/cdrom`). Tape work never
offers or uses a Disc device.

YATM identifies a disc with `scripts.disc.info`, once for each attempt that reads it, and for a burn
once before it and once after. The
filesystem UUID it reports is the Disc's identity. The info script also takes the optional `name` output
common to every identification script: the name a new Disc record takes (and burns as its volume
label) when the user gives none, ignored when it is not a valid volume label; absent or empty means
the burn's new UUID. The bundled script does not print `name`. The bundled script uses `blkid` from util-linux,
and `xorriso` for a blank or unformatted disc; both must be installed on the server.

Disc devices use four scripts configured under `scripts.disc`: `info` to identify a disc, `mount` and
`umount` for reading, and `burn` for [burning](#burn-a-disc):

```yaml
scripts:
  disc:
    info: ./scripts/disc/info
    mount: ./scripts/disc/mount
    umount: ./scripts/disc/umount
    burn: ./scripts/disc/burn
```

The bundled templates are [`disc/info`](../../scripts/disc/info), [`disc/mount`](../../scripts/disc/mount),
[`disc/umount`](../../scripts/disc/umount) and [`disc/burn`](../../scripts/disc/burn); the burning
templates need `xorriso`. Disc scripts use the input names every Media kind shares
([Tape scripts](tape-scripts.md#inputs-and-outputs) use the same ones), and an input only Disc
scripts have, `FILE_LIST`, keeps its own name. `MEDIA_NAME` is the resolved name for a Tape format or encrypt and a Disc burn, but only the name you gave (possibly empty) for a Volume format. Like Tape scripts they
are user-owned adapters: YATM trusts only their exit codes and an upgrade never replaces them.
Installation never runs them. An upgrade does not install them either; [copy them from the release](upgrade.md#new-disc-and-volume-scripts).

- Both receive absolute paths in `DEVICE` and `MOUNT_POINT`; the mount script also receives
  `MEDIA_FORMAT`, `iso9660` or `udf`.
- The mount script mounts `DEVICE` read-only at `MOUNT_POINT` with filesystem type `MEDIA_FORMAT`, UTF-8
  names and the kernel's default name tree, and exits nonzero unless that mount took effect. The
  bundled template verifies the device, filesystem type and read-only option itself and unmounts a
  mismatch.
- Mount options such as `norock`, `nojoliet`, `session=` or `unhide` change the file names YATM
  records and must not be used.
- The unmount script exits nonzero if the unmount fails and returns only after the mount has ended. YATM also runs it after a failed mount and after every burn, once the burned disc is identified, so a mount point that is not mounted must count as unmounted rather than as a failure.
  Ejecting is optional; the template ejects when the drive has a tray.
- The info script receives `DEVICE` and `OUT` and writes one JSON object to `OUT`, for example
  `{"identity": "2026-11-23-08-15-42-07", "format": "iso9660", "label": "Family Photos", "blank": false}`
  for a written disc and `{"identity": "", "type": "BD-R", "blank": true, "capacity_bytes": 25025314816}`
  for a blank one. `identity` is the filesystem UUID, empty when the disc has none or is blank, and
  `format`, `iso9660` or `udf`, is required with an identity: it is passed to the mount script as
  `MEDIA_FORMAT`. `label` is the filesystem label and `type` the medium type, which are shown and never
  matched. `blank` says whether the disc has never been written and `capacity_bytes` is the space a
  new session can take (a burn requires both). The key `identity` must be present; unknown keys are
  ignored and a nonzero exit is a failed probe.
- The burn script receives `DEVICE`, `FILE_LIST`, `MEDIA_NAME` (the Disc's name, which is its label)
  and `MEDIA_IDENTITY` (the filesystem UUID the disc is to report, the UTC time to the hundredth of a
  second as Linux reports it, such as `2024-03-04-05-06-07-08`) and writes the listed files to the blank
  disc as one ISO 9660 session with Rock Ridge and Joliet names, the given label and that UUID, then
  closes the disc. The bundled script passes the UUID's 16 digits, without the dashes, to
  `xorriso -volume_date uuid`. `FILE_LIST` is the absolute path of a text file with one line
  per file: the path the file takes on the disc, a tab and the absolute path of the file to read its
  bytes from. In both paths a backslash is written `\\`, a newline `\n`, a carriage return `\r` and a
  tab `\t`; every other byte stands for itself, so a record never spans lines. The directories on the disc
  follow from the paths. The listed files are the originals of the files stored as is, which the burn
  reads directly instead of from a staged copy, and the staged files of compressed copies. A compressed
  burn stages its copies in a temporary directory under the server's work directory, whose
  filesystem must support user extended attributes, because YATM marks each compressed copy with one;
  the write checks that when it opens and fails at once with a message naming the work directory.
  The bundled
  script turns each line into one `xorriso -map` command that reads the same escapes. It must not eject: YATM identifies the burned disc with the
  info script afterwards, which gives the Disc its identity, and then runs the unmount script, which ejects when the drive has a tray.

## Hard disks and Script groups

A Hard disk is a whole disk named by its `/dev/disk/by-id` path. The scripts that identify, mount,
unmount and format one are configured under `scripts.volume`: the info script `scripts.volume.info`
and a list of Script groups, `scripts.volume.groups`. The contract below is what the scripts follow. With at least one Script group
configured, `yatm-cli device list` and the web interface list every Hard disk with its capacity and
whether it is usable, mounted elsewhere (the detail says where) or claimed by something else (the detail
says why); without one, no Hard disk is listed. Listing sends no I/O to a disk. Inspecting a usable Hard
disk (`yatm-cli media inspect volume --device DISK`, or **Properties** on a Volume in Media) identifies it
with `scripts.volume.info` without mounting it, shows its type, serial number and label, and names the
Script group recommended for its type. Archive, Restore and Media Scan take a Hard disk as their device: `archive write volume append|format JOB_ID --device DISK`, `restore run volume JOB_ID --device DISK` and `scan media --device DISK`, each with an optional `--script-group`; a Job mounts the disk with the group for the attempt and unmounts it afterwards. Inspecting a Hard disk also lists the existing filesystems, partition tables and member data that `wipefs --no-act` reports on it and its partitions, which is what a FORMAT would erase. `archive write volume format JOB_ID --device DISK --confirm-format DISK` erases the whole disk with the Script group's `format` script (a group without one cannot format, and the group must list the disk's type), after the user repeats the exact device name; it refuses a disk that is a storage-pool, RAID or LVM member, holds LUKS data, or whose filesystem is a registered Volume, and gives the disk a new filesystem whose UUID names the Volume.

```yaml
scripts:
  volume:
    info: ./scripts/volume/info
    groups:
      - name: ext4                         # unique; letters, digits, dot, dash and underscore
        types: [HDD, SSD]                  # info types this group is recommended for
        mount: ./scripts/volume/mount
        umount: ./scripts/volume/umount
        format: ./scripts/volume/format    # optional: without it the group cannot format a disk
      - name: btrfs-zoned
        types: [HM-SMR]
        mount: ./scripts/volume/mount
        umount: ./scripts/volume/umount
        format: ./scripts/volume/format.btrfs-zoned
```

Several groups can be configured because disks of different types may need different scripts, for
example one for host-managed SMR disks. The bundled groups are `ext4` for `HDD` and `SSD`, and
`btrfs-zoned` for `HM-SMR`. Starting with a configuration that repeats a name, omits
`mount` or `umount`, recommends one type for two different groups, or has groups without
`scripts.volume.info` fails with a message naming the entry. The bundled templates are
[`volume/info`](../../scripts/volume/info), [`volume/mount`](../../scripts/volume/mount),
[`volume/umount`](../../scripts/volume/umount), [`volume/format`](../../scripts/volume/format) and
[`volume/format.btrfs-zoned`](../../scripts/volume/format.btrfs-zoned), for one filesystem on a whole
disk: ext4 in the `ext4` group, zoned btrfs in the `btrfs-zoned` group. Both groups use the same mount
and unmount scripts, which follow the filesystem the info script reports. They need `blkid`, `lsblk`,
`blockdev`, `findmnt`, `mountpoint`, `mount`, `umount` and `wipefs` from util-linux, plus `mkfs.ext4` from
e2fsprogs or `mkfs.btrfs` from btrfs-progs. The `btrfs-zoned` group needs a kernel whose btrfs supports
zoned mode with the DUP metadata profile that `mkfs.btrfs` chooses by default (Linux 5.18 or later; earlier
kernels cannot mount the result), btrfs-progs built with zoned support, and util-linux 2.38 or later, whose
`blkid` and `wipefs` find and erase a zoned btrfs superblock. A group for another filesystem, such as
f2fs on a host-managed SMR disk, is user-owned and not bundled.
Like Tape and Disc scripts they are user-owned adapters: YATM trusts only their exit codes and the info
JSON, an upgrade never replaces them, and installation never runs them. They run from the service working directory
and use the input names every Media kind shares.

- `scripts.volume.info` receives `DEVICE`, the whole disk by its by-id path, and `OUT`, and writes
  one JSON object to `OUT`, for example `{"identity": "7c3b1a52-0c7e-4a43-9b5e-1f0d2e8a9c11",
  "format": "ext4", "label": "Archive 01", "type": "HDD", "serial_number": "WD-SER1",
  "name": "WDC_WD40EFRX_WD-SER1", "sequential_write": false, "capacity_bytes": 4000787030016}`. `identity` is the filesystem UUID,
  empty when the disk holds no filesystem YATM can mount, and its key must be present. `format`, the
  filesystem type, is required with an identity and is passed to the mount script as `MEDIA_FORMAT`.
  `label`, `type` (`HDD`, `SSD` or `HM-SMR`) and `serial_number` are shown and never matched.
  `name` is optional: it is the name a new Volume record takes when you give none, and an absent or
  empty `name` means the identity. The bundled script reports the disk's model and serial number
  (`<model>_<serial>`, read from sysfs, with each run of spaces written as `_`, as `/dev/disk/by-id` writes them; sysfs keeps the first 16 characters of a SCSI or ATA model, so the name can be shorter than the by-id one) and leaves it empty when either is missing. An info script
  you installed earlier keeps working without `name`; to get readable default names, print a `name`
  key from your own script.
  `sequential_write` says the disk accepts only sequential writes, and `capacity_bytes` is the size of
  the whole disk, which listing and inspection show; a Volume's record takes the size of its mounted
  filesystem instead. Unknown keys are ignored and a nonzero exit is a failed probe. The bundled script
  reads the signature with `blkid -p` on the disk, or on its only partition when the disk carries a
  partition table, without mounting. Only a signature `blkid` classes as a filesystem gives an
  identity: a blank disk, a disk with several partitions, two conflicting signatures, a storage pool,
  RAID or LVM member, swap and LUKS report an empty identity, and a disk that cannot be read fails the
  probe instead of looking blank. `HM-SMR` comes from `queue/zoned` being host-managed, otherwise
  `queue/rotational` gives `HDD` or `SSD`. Partitions are the script's business: YATM sees only the disk.
- A group's `mount` receives `DEVICE`, `MOUNT_POINT`, an empty directory YATM creates, and
  `MEDIA_FORMAT`. It mounts the filesystem read-write at `MOUNT_POINT` and exits nonzero unless the
  mount took effect. The bundled script mounts with `nodev,nosuid,noexec` and verifies the source
  device, filesystem type and read-write option itself, unmounting a mismatch.
- A group's `umount` receives `DEVICE` and `MOUNT_POINT`. It flushes and unmounts, and returns only
  after the mount has ended. YATM also runs it after a failed or canceled mount, so a mount point that
  is not mounted counts as unmounted rather than as a failure. Spinning the disk down is optional and
  the script's choice. The bundled script flushes only that filesystem and unmounts every mount stacked
  at the point. YATM records a written Volume by this exit code, so the flush has to report a write that the
  disk refused: `sync -f`, which the bundled script uses, does so since Linux 5.8.
- A group's `format` receives `DEVICE` and `MEDIA_NAME`, the name the user gave, possibly empty. It
  erases the old signatures and creates one filesystem that the same group's `mount` can mount, and
  must not mount it. A nonzero exit fails the format. YATM reads the result with the info script. The
  bundled script resolves `DEVICE` once and refuses anything but a whole physical disk, and a
  host-managed zoned disk, before it wipes the signatures with `wipefs` (which leaves a mounted or held
  disk alone), creates one ext4 filesystem with no reserved blocks over the whole disk, and cuts the
  label to the 16 bytes ext4 keeps at a character boundary. `volume/format.btrfs-zoned` is the same
  but accepts only a host-managed zoned disk (conventional disks belong to the `ext4` group), creates
  the filesystem with `mkfs.btrfs -f -O zoned`, and cuts the label to the 255 bytes btrfs keeps.

## Device Requirements

Device diagnostics and raw tar need Linux SG_IO
access to the configured entry's resolved generic device, read/write permission for the service
account, and `fuser` from psmisc; **Device details**
reports permission, missing-tool, busy or unknown-ownership reasons when that access is missing.
Listing devices sends no hardware commands.

Raw tar additionally needs a standard sequential-access drive (SPC-3 with SSC-2/3 command
behavior), supported record operations and an observed partition layout. Reads and APPEND require
the initialized single data partition; FORMAT also requires supported destructive initialization,
including any transition from an LTFS layout. A missing or uncertain required fact fails admission
with a reason, and a model name alone establishes no qualification. LTFS workflows instead rely on
the configured [Tape scripts](tape-scripts.md) and compatible LTFS software.

## Inspect a Device

Open **Settings → Devices**, select a device, and explicitly request its **Device details**. Refreshing
the device list reports configured entries and busy reasons without sending SCSI commands.
Device details report observed identity, readiness, record limits, the densities the drive
supports, current encryption state when known, and feature support, availability and validation
separately. Missing values
remain unknown. A passive report neither positions the Tape nor proves that writing or seeking works on that
hardware.

Capacity diagnostics, when available, show native bytes estimated to remain before early warning,
the observed partition and observation start/end times. Unknown error/buffer-lag allowances remain unknown.
An estimate is not a guarantee that a file fits. Counter support and measured performance remain
separate observations; enabling polling does not mark a device as physically validated.

```shell
yatm-cli device list
yatm-cli device inspect --device /dev/nst0
```

Raw Tape access requires Linux, the configured device's SCSI generic mapping, suitable permissions,
and `fuser`. A busy or unknown ownership result must be resolved before
raw access. `media inspect tape` is a separate Tape action that runs the configured `scripts.tape.info` adapter, which can
load the cartridge; passive diagnostics do not replace it.

## Save Device Settings

In **Settings → Devices**, choose the device in **Device** at the top; every section below applies to
that device, and **Refresh devices** below it updates device availability without changing the saved Device
settings or draft. Choose **Default Tape format** and **Read order**. Expand **Advanced**
for tar records, capacity polling and the planning budget.
**Default Tape format** offers LTFS and Tar, and **Record mode** offers Fixed and Variable; an unset
value shows as the one used when unset (Tar, Variable), and choosing an entry stores it. After
**Device details** report that the drive supports no LTO-5 or later density, the format select offers
only Tar, and a saved LTFS default shows as unsupported.
**Compression** has its own collapsed section for a Tape device: a switch, **Algorithm** (Zstandard or LZ4),
**Level** (Fastest, Default, Better, Best), **Workers** (1 to 256) and **Frame size (MiB)** (1 to 128). Each
shows its built-in value until you change it, and **Reset to built-in** returns that field to it. The
built-in values are off, Zstandard, Default, one worker per CPU of the server and 16 MiB. The frame size is
the most content one frame holds. A larger one compresses slightly better, and damage to a frame
costs more content. Compressing holds up to (workers + 3) × 2 × the frame size in memory, which YATM does not
limit. A tar Tape uses the frame size with Compression off, too, because it stores every file in frames; the
workers matter only while compressing. The saved values are a Tape device's
default for later writes; the file types left uncompressed are the global
[Compression settings](library.md#compression-settings). Disc and Volume have no such setting. An
Archive's **Choose archive storage** step copies the selected Tape device's switch and values into
its collapsed **Compression** section, and a Volume's section starts from the built-in values with the
switch off; change them in place for that write. Each write stores its concrete choice, for Tape
FORMAT and APPEND alike, and an edit stays when you select another device.
**Read parameters** has its own collapsed section: a table of the [values in use](read-order.md#read-parameters) for each LTO
generation, a form for each set of your own, and, for a device in service, **Calibrate…**, which starts a [Calibration](read-order.md#calibration). **Device details** follows in a separate collapsed section. Saving changes
only persisted Device settings; it performs no hardware operation. Entries removed from service configuration remain editable as inactive Device settings and do not authorize
access to those devices. Validation errors retain the edited values and reveal the affected fields.

For a Disc device, **Settings → Devices** shows only **Read back after burning**, which is on until
it is saved off. In Device settings JSON a Disc device's entry is
`{"device": "/dev/sr0", "disc": {"read_back": false}}`; an absent `read_back` is on.

Read order, the planning budget and read parameters are explained in
[Faster Restores with Auto read order](read-order.md), which also describes how a
[Calibration](read-order.md#calibration) measures and stores a drive's read parameters.

The CLI reads or replaces the complete DeviceSettings group using protobuf JSON. Read the current
group before editing; replacement must retain every entry you want to keep:

```shell
yatm-cli settings devices
yatm-cli settings devices --device-json device-settings.json
```

For example, a saved tar preference for one configured entry is:

```json
{"devices":[{"device":"/dev/nst0","tape":{"defaultFormat":"tar_pax_v1","tarFormat":{"recordMode":"TAPE_RECORD_MODE_VARIABLE","recordBytes":524288},"readOrder":"TAPE_READ_ORDER_LOGICAL"}}]}
```

A device's compression choice is `"compression":{"enabled":true,"algorithm":"lz4","level":"COMPRESSION_LEVEL_BETTER","workers":4,"frameSizeMib":16}`
inside its `tape` object; an omitted field uses the built-in value, listed in the read-only
`builtin_compression` of `settings devices` (which a replacement may echo).

The example size is an explicit preference. Omitted options remain
absent. `readOrder` accepts `TAPE_READ_ORDER_LOGICAL`
or `TAPE_READ_ORDER_AUTO`; omission/unspecified uses Logical when the attempt is admitted.
The optional `capacityPollIntervalSeconds` uses Auto when omitted, preserves explicit `0` as Off,
and accepts custom unsigned 32-bit values of at least `5` seconds.

## Tar Format

The available formats are `ltfs_v1` and `tar_pax_v1`. Without a saved format, FORMAT uses Tar.
LTFS needs a drive of LTO-5 or later. When the drive reports its supported densities and none is
LTO-5 or later, the FORMAT dialog offers only Tar and an LTFS FORMAT is refused before any script
runs or the Tape moves. A drive that does not report its densities keeps both formats.
Tar accepts fixed or variable records. A device that saves no record choice uses the [built-in one](../architecture/settings.md#device-settings); the submitted
FORMAT carries its concrete values; APPEND and reads keep the cartridge's recorded size. Saving refuses
a record size outside the [allowed sizes](../architecture/settings.md#device-settings), and the operation
checks the current device, driver and transfer limits before allocating buffers or writing: an
incompatible size fails rather than being silently reduced. For variable records, record bytes is the
maximum physical record size; for fixed records, it is the size of every physical record.

Each tar Tape file is an ordinary `tar.zst`, or `tar.lz4` when the write compressed with LZ4, so its files
can be extracted without YATM. The commands need the `mt` of the mt-st package, not the one of GNU cpio.
An encrypted Tape first needs its key in the drive: a Library export holds the key of each Tape, and
`scripts/tape/encrypt` shows how `stenc` loads it. Then set the drive's record mode,
space to the Tape file and read it with `dd`'s `bs` equal to the Tape's record size (**Record size** in
the Media's details), here the second Tape file of a Tape with variable records of 512 KiB:

```shell
mt -f /dev/nst0 setblk 0
mt -f /dev/nst0 rewind
mt -f /dev/nst0 fsf 1
dd if=/dev/nst0 bs=512K | zstd -dc | tar -xvf -
```

For fixed records, pass the record size in bytes to `setblk` and keep the same size as `bs`. Use `lz4 -dc` for LZ4. A Tape file cut short, as when the
Tape filled, ends with an error from these tools after its complete files. A file whose original could
not be read to its end is extracted at its full size with zeros for the rest; the Library does not list that copy.

Tar always writes with drive compression off: FORMAT and APPEND turn the drive's compression off
for the attempt, verify it, and restore the previous setting afterwards. There is no drive compression
setting. Reads leave the drive's compression controls untouched.

## Encryption

Encryption for tar and LTFS follows the configured `scripts.tape.encrypt` adapter. There is no separate
FORMAT encryption switch or algorithm selector. FORMAT generates the existing key representation;
APPEND/read uses the key saved in the Media profile. A temporary 0600 file passes it to the adapter
and is removed during cleanup. Changing formats does not replace a customized encryption script.

Published keys remain in the existing Media/Job profiles and Library exports. No extra persistent
JSON or `.key` copy is created. Media deletion removes its profile and key;
Job deletion removes the Job's attachments. Diagnostics expose only non-secret facts; an unknown
algorithm is not evidence of plaintext and a key counter is not key presence.

## Capacity Polling

Tar capacity polling defaults to **Auto (5 seconds)** unless the device reports that the
required query is unsupported. Leave the interval empty for Auto, enter `0` for Off, or enter a whole
number of at least `5` seconds for a custom cadence. FORMAT and APPEND freeze this preference
when admitted; it is independent of the stored record profile. File admission uses cached results, and writing
does not wait for the query to return.
Unsupported counters use EW/error handling and any available preparation estimate. A missing counter value
remains unknown, and neither periodic estimates nor the selected interval guarantee that a file fits.
Writing deducts space from the cached estimate; periodic capacity samples only correct it. A settled
query timeout, busy response, unreadable payload or missing value keeps the cached debits and
ordinary polling cadence. Repeated misses do not stop Archive or disable later capacity polling.
Failed capacity samples appear as warnings in the Job log, including the error and consecutive failure
count; the first successful value after failures logs recovery. Investigate repeated warnings using
the device and host logs. Ordinary shutdown does not generate failure warnings.
Actual write errors, medium loss, device resets or unknown native command outcomes stop the
attempt and withhold all of its Archive results. A write already admitted before a terminal failure may
finish; a failed optional capacity sample alone does not establish such a failure.
LTFS and Volume retain their existing capacity paths.

## Load Tape for Archive

Create and prepare the Archive Job with the normal file selection. Format selection belongs to
**Choose archive storage → Storage type → Tape**. Select a device and **FORMAT**, review its saved defaults,
and override them for this operation when needed. The form starts from the
saved Device settings, or the [built-in values](#tar-format), and the Job stores the values
submitted. Validated
passive recommendations can supply other remaining choices. Review the reported limits and any
admission error.

FORMAT is destructive even when the cartridge memory barcode is empty. Enter the six-character
alphanumeric barcode and, optionally, a Tape name; an empty name takes the Tape's [default name](../architecture/media-io.md#naming-a-new-media). Then confirm the
exact barcode before submission. A reported
different barcode or an existing Library registration stops FORMAT. To reinitialize registered
Media, explicitly delete its metadata first; metadata deletion alone never erases Tape contents.
Tar FORMAT identifies the cartridge through the `scripts.tape.info` script, as LTFS does, and does not use the
LTFS format or mount scripts. Like `mkltfs`, when `scripts.tape.info` reports no barcode it writes the confirmed
barcode into cartridge memory and verifies it before writing data. A failed write or readback stops FORMAT; it is not retried. A FORMAT that
ends without publishing any file, for example when it is canceled or reaches early warning before
the first file completes, registers no Media for tar or LTFS; FORMAT the cartridge again, with the
same barcode, for the remaining files. A Tape that joins a [Media series](jobs.md#media-series) is
registered as soon as its parity is written; continue it with APPEND.
LTFS retains its cartridge checks, initialization, mount and normal unmount flow.

```shell
yatm-cli archive write tape format JOB_ID --device /dev/nst0 \
  --barcode ABC123 --name 'Archive Tape' --confirm-format ABC123 \
  --format tar_pax_v1 --record-mode variable --record-bytes 524288
```

Omit `--format` to send the selected device's saved format (Tar when none is saved), or supply `--format ltfs_v1` for an
explicit LTFS override. Omitted `--record-mode` and `--record-bytes` are copied from the device's saved tar options, or the built-in values; the server never fills them in. Tar-only record options are invalid for LTFS. An edited operation choice
is retained while reviewing the form; selecting another device does not erase explicit overrides.
Omitted `--compression`, `--compression-algorithm`, `--compression-level`, `--compression-workers` and
`--compression-frame-size` are likewise copied from the device's saved compression, or the built-in values, for FORMAT and APPEND.

Choose **APPEND** explicitly for an existing registered Tape. Its stored format and tar record
profile are immutable: current Device write-profile defaults do not apply. The separate capacity
polling preference still applies to the new attempt. APPEND verifies the loaded identity;
tar additionally verifies its recorded tail before adding an independent archive.
A mismatching override fails instead of rewriting the profile.

```shell
yatm-cli archive write tape append JOB_ID --device /dev/nst0 --barcode ABC123
```

Successful raw Archive completion writes a standard tar terminator and a confirmed Tape filemark
before publishing completed copies. Every tar Archive, Restore, Scan and Calibration step first
loads the cartridge, so one an earlier step ejected but left in the drive is used without
reinserting it, and an empty drive fails with a missing-medium reason. Each step ends by restoring
owned controls and unloading the cartridge, including its rewind and eject, whether it succeeded,
failed, including an encryption script failure, or was canceled. A cartridge with a different
barcode stays loaded, and a drive whose command outcome became unknown is left untouched and
unavailable. LTFS follows the configured unmount adapter; the bundled adapter ejects. An LTFS operation that
fails or is canceled after its cartridge check but before mounting, such as an encryption or
format script failure, unloads the cartridge through the same raw access tar uses; without that
access the cartridge stays loaded and the Job log says why. Early warning is handled as a normal capacity boundary only
when the provider supplies validated accepted-count evidence. A canceled tar Archive, or one that
fails for a reason outside the drive such as an unreadable source file, also closes its Tape file
with a filemark, unloads and publishes the files written completely before it stopped; the
interrupted file and any still buffered stay pending for the next Media choice. A write, hardware
or unknown command error, or a failed filemark or unload, publishes nothing. Completion errors remain
visible; accepted bytes alone do not establish a completed copy.

Tar can use a cached preparation estimate to refuse the next complete file before its header and
close a normal archive. File admission does not wait for a space query or pause to synchronize each
file. Unknown capacity permits baseline writing; actual EW still stops data writing and may leave
an incomplete final member. That member stays pending for another explicitly selected cartridge.

## Check How Well a Tape Was Written

A drive checks what it writes and writes a part again further on when the check fails. Your data is good
in the end, but it takes more Tape. Many rewrites can have several causes, such as a worn Tape or dirty heads. At the end
of every Archive write YATM asks the drive how much it wrote again and keeps the answer with the Tape. This
adds no noticeable time and reads nothing back.

List the writes to a Tape by its Media ID:

```shell
yatm-cli media writes 12
```

| Quality | Meaning |
| --- | --- |
| Good | The drive wrote at most 5% of the data again |
| Above limit | The drive wrote more than 5% again or, when it does not report this, the write took over 5% more Tape than its data. Also when the drive could not write some of the data |
| Unknown | The drive reported too little, or the write was shorter than 10 GB |

In the web interface, the detail of the Tape in Media lists its writes. The log of the Archive Job has one line for
each. YATM changes nothing about the Tape or the drive because of the quality.

- Rewrites are known for HP drives. For other drives the quality depends on the capacity the write took.
- LTFS passes the drive's values on. An LTFS that does not provide them leaves them unknown.
- The records belong to the Tape. They end when you delete its Media, which formatting it again requires.
  The Job log keeps the line of each write until you delete the Job. A FORMAT that wrote no complete file and
  the test data of a Calibration are only in the Job log.
- A Tape written by a YATM version without these records shows no writes.

## Inspect a Disc

Load a disc and inspect it to see its filesystem label, its filesystem UUID, which is the Disc
identity, and the matching Disc in the Library, if any. Inspection takes the Disc device's lease
without waiting, identifies the disc with `scripts.disc.info` without mounting or ejecting it, and creates nothing.
A disc without a filesystem UUID shows its label but no identity. In the web interface, open
**Properties** on a Disc in Media and choose its Disc device.

```shell
yatm-cli media inspect disc --device /dev/sr0
```

## Read a Disc

Scan and Restore read a Disc through a configured Disc device. Load the disc and name only the
device; the loaded disc's filesystem UUID selects the Disc. A Scan reads the disc as soon as it
gets the device and records its result when the read ends; a disc without a Library record is
added then. The UUID alone identifies a disc, so a relabeled disc is still its Disc. A
Restore fails before the mount script runs when the loaded disc is not one of its pending Discs or
the drive is empty.

```shell
yatm-cli scan media --device /dev/sr0
yatm-cli restore run disc JOB_ID --device /dev/sr0
```

If the unmount script fails, the device stays unavailable until you investigate and restart the
service.

## Burn a Disc

An Archive Job burns a new Disc in a configured Disc device. Load a blank disc and name the device:

```shell
yatm-cli archive write disc JOB_ID --device /dev/sr0
```

Add `--name NAME` for a name, and `--read-back` or `--no-read-back` to change the device's read-back setting for
this burn. A Disc's name is its volume label, the name other computers show, so it is the name to write on the
sleeve. It must be a valid ISO 9660 label, at most 32 bytes without control characters, and a longer
or invalid name is rejected as an invalid request before any attempt starts. A Disc is identified by the filesystem UUID the burned
disc reports, not by its name, and a Disc you give no name takes its
[default name](../architecture/media-io.md#naming-a-new-media).

YATM checks with `scripts.disc.info` that the disc is blank and copies pending files until the disc is
full (or, for compressed copies, the work filesystem). A file stored as is is read from its original
twice, once to hash it and once by the burn, and is not staged; only a compressed copy is written to a
temporary directory in the work directory first, because the burner needs every file's size before it
writes the directory. YATM then burns the listed files with `scripts.disc.burn` and
identifies the burned disc with `scripts.disc.info` again, without mounting; the Disc takes the
identity it reports. With read-back on, it then mounts the disc
with `scripts.disc.mount`, reads every burned file and keeps only files whose size and SHA-256 match
what was copied; those get a healthy check. Files that do not match or cannot be read return to
pending for the next blank disc, and ten consecutive I/O errors stop the read-back with the unread
files pending too. The Disc is created with the kept files; with read-back off it is
created with every burned file and no check.

Read-back starts from the Disc device's **Read back after burning** setting, and the Job's burn
carries the concrete choice. In the web interface's
**Choose archive storage** dialog, **Storage type → Disc** prefills it from the chosen device and a
change applies to that burn only; the CLI sends the device's setting unless it takes `--read-back` or `--no-read-back`. A disc that is
not blank stops before anything is copied.

A new Disc can join a [Media series](jobs.md#media-series): `--series SERIES_ID`, or the dialog's
**Media series** field. Its files are then packed into `.yatm/` on the disc instead of lying there as
ordinary files.

Compression is a choice of each burn, off with the built-in values unless it is changed: the dialog
has the same **Compression** group as a Volume, and the CLI the `--compression`, `--compression-algorithm`,
`--compression-level`, `--compression-workers` and `--compression-frame-size` flags. A compressed copy is named `name.yatm.zst` or
`name.yatm.lz4`, and the disc filesystem cannot mark it, so the Library's algorithm, stored size and stored signature
are what know it; a disc inventoried without Library records takes it as an ordinary file. The read-back
decodes it and checks both its content signature and its stored signature.
A failed burn, or a burned disc that reports no identity, creates no Disc and
leaves every file pending; load another blank disc. Cancelling the Job before the burn starts burns nothing; once
the burn runs it finishes, and with read-back on a cancel during the burn or the read-back keeps no
file, so that disc is wasted. The work directory needs free space for the compressed copies of one
disc, which is none when compression is off. An original that changes between its hash and the burn
is caught only by the read-back.

Burning has been checked with disc images, not yet with a physical burner.

## Load Tape for Restore or Scan

Restore and Media Scan name only the drive. The server runs the configured `scripts.tape.info` adapter for an
LTFS and a tar Tape alike, so a cartridge an earlier step ejected but left in the drive is loaded
and identified without reinserting it. For a Restore the barcode it reports selects the Job's
pending Tape; for a Scan it selects the Tape's Library record. A barcode that names no pending
Tape, an empty barcode and an empty drive stop the read. For tar the Session still checks the
barcode against the Tape's record before reading.

A Scan can also read a Tape the Library has no record of, such as one written by another
installation, when you give the values of its Media profile from a retained Library export: its
format, and for tar its record mode, record size and key; an LTFS key is optional. An LTFS Tape's
profile in the export holds `ltfs`: give `ltfs_v1`. The Scan form
asks for them when its inspection of the loaded Tape finds no record. Missing values stop the Scan
before it reads the Tape's filesystem, and a tar Tape written with another record policy fails when its
records are read. Applying the result creates the record under its [default name](../architecture/media-io.md#naming-a-new-media), with the key and the given record policy.
Values given for a Tape that has a record are not used.

```shell
yatm-cli restore run tape JOB_ID --device /dev/nst0
yatm-cli scan media --device /dev/nst0
yatm-cli scan media --device /dev/nst0 --format tar_pax_v1 --record-mode fixed --record-bytes 524288 --key-file key.txt
```

Tar reads use the stored record policy; they do not use a current FORMAT default. LTFS keeps its configured adapter, identity, key, mount and normal unmount path. Each
tar locator records the member's first byte on Tape, from which the read computes the record to
reach: it uses LOCATE when the drive reports an applicable standard READ POSITION/LOCATE pairing in
the prepared record/partition envelope, and otherwise spaces over records, counting the filemarks
between Tape files, without reading other Tape files. Device details reports physical validation
separately from protocol support. A real positioning or record-read failure, or a SPACE whose
filemarks or records disagree with the locator, stops that attempt rather than silently retrying by
another path; a current medium error inside one tar member fails only that file, and the read then
reaches the next member by LOCATE or, without that pairing, by rewinding and spacing from the
beginning of the Tape.
Use `yatm-cli job log-lines JOB_ID` or the Job's log to inspect requested/effective read order and its
reason. Geometry diagnostics retain unknown freshness; a reported all-wrap command form is not
proof of a fresh complete map or an ordering recommendation. A reported-wrap count requires a
decoded response; command-form support alone leaves that count unknown.

LTFS Auto preparation reads the drive's geometry before mounting and maps the LTFS partitions by
convention (`I:a,D:b` is physical 0 and 1), checked against the mounted partition map; LTFS owns all
subsequent reads. Missing partition, geometry or timing evidence retains the normal logical order.

Media details display the stored format and record profile.
