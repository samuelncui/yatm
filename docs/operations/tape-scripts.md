# Tape Scripts

Configured Tape scripts adapt YATM to the local LTFS distribution, drive and helpers. This guide
owns their inputs, outputs and completion requirements; the
[Tape contract](../architecture/tape.md#tape-script-compatibility) owns the compatibility policy.

## Responsibilities

Scripts are the environment adaptation boundary: they own LTFS executable paths, device mapping, vendor options and local helper logic. Preserve that customization. Installation checks never run Tape scripts, mount a cartridge, format Media or establish physical Tape readiness.

## Inputs and Outputs

`config.yaml` names the Tape scripts under `scripts.tape`:

```yaml
scripts:
  tape:
    info: ./scripts/tape/info        # identifies every LTFS and tar Tape
    mount: ./scripts/tape/mount      # or ./scripts/tape/mount.openltfs
    umount: ./scripts/tape/umount
    format: ./scripts/tape/format
    encrypt: ./scripts/tape/encrypt  # LTFS and tar
```

Tape scripts use the input names every Media kind shares ([Disc and Volume scripts](devices.md#disc-devices)
use the same ones). Each Tape input that has an earlier name is also passed under that name with the same
value (`TAPE_BARCODE` and `TAPE_NAME` from v0.1.x; `TAPE_DIR` from earlier v1 builds, not v0.1.x), as the
table lists. A v0.1.x script still needs the [Tape Script Adaptation](migration.md#tape-script-adaptation).
The bundled templates read the common names; a script that differs from a template only by the earlier names needs no change.

| Input | Also passed as | Scripts | Meaning |
| --- | --- | --- | --- |
| `DEVICE` | | all | Configured Tape device; helpers may resolve its SCSI generic mapping. |
| `OUT` | | `info` | Output filename for the identification script's JSON result. |
| `KEY_FILE` | | `encrypt` | Temporary owner-only key file for both LTFS and tar; removed by operation cleanup. |
| `MOUNT_POINT` | | `mount`, `umount` | Mount destination for the current operation. |
| `MEDIA_IDENTITY` | `TAPE_BARCODE` | `format`, `encrypt` | The cartridge's barcode. |
| `MEDIA_NAME` | `TAPE_NAME` | `format`, `encrypt` | The Tape's name. The scripts receive the Media's current name, which a rename changes, so a script must not derive anything durable from it. |
| `WORK_DIR` | `TAPE_DIR` | `format`, `encrypt`, `mount`, `umount` | Per-Job, per-cartridge artifact directory once identity is known; write captured indexes and LTFS diagnostics here. |

The identification script (`scripts.tape.info`) runs once for each attempt that identifies a
Tape (Archive, Restore and Media Scan), and its result serves the whole attempt: the Session does not
run it again. It writes one JSON object to `OUT`. `identity` is the Tape's barcode; the historical
`barcode` key is accepted as the identity when `identity` is absent, and `identity` wins when both
are present, so a script that only writes `{"barcode":"ABC001L5"}` works unchanged. The other keys
report facts YATM shows and never matches on: `type` (such as `LTO-8`), `serial_number`, `label`,
`format`, `sequential_write` and `capacity_bytes` (an integer, at least 0). `name` is optional and
common to every identification script (`scripts.tape.info`, `scripts.disc.info`, `scripts.volume.info`): the
name a new Media record takes when the user gives none; absent, empty or invalid (not a valid Media name, and for a Disc not a valid volume label) is ignored and keeps the kind's
default (a Tape's barcode; a Disc's or a Volume's identity). The bundled `info` does not print
`name`, so a FORMAT keeps naming a new Tape after its barcode; a script you install may print one.
Unknown keys are ignored.
The service accepts the historical full cartridge label (for example `ABC001L5`), takes its first six
characters and normalizes the identity to uppercase. Explicit user-supplied Tape identities remain
six-character values. A missing `identity` and `barcode` key is an error.
Successful output with an empty identity (`{"identity":""}` or `{"barcode":""}`) means the cartridge memory barcode is unassigned: FORMAT uses the
explicit user-supplied barcode and writes it through the formatting script. APPEND and Restore
require an existing device identity. An unreadable field or failed probe exits nonzero rather than
reporting an unassigned barcode. FORMAT still erases existing content regardless of barcode state.
Check this distinction in customized probes: historical shell pipelines can hide a failed helper
and return an empty barcode with exit status zero. Preserve local device/helper choices while
propagating failures; the [bundled probe](../../scripts/tape/info) uses `yatm-lto-info --json`, which reads the
cartridge in one drive access and prints the barcode as `identity`, the generation as `type` (`LTO-N`
from the medium density), the cartridge `serial_number` and `capacity_bytes`, the sum of every partition's maximum capacity (LTFS keeps
its index on partition 0, so one partition alone understates the cartridge), leaving
out a fact the cartridge does not report, and exits nonzero when the barcode is unreadable. A cartridge
without a barcode attribute (absent, or answered with ILLEGAL REQUEST 24h/00h or 20h/00h) prints an empty `identity`. `yatm-lto-info --barcode` still prints only the barcode, and the tool stays a superset of the
v0.1.x tool: its full report, `--dump`, `--mock` and the `-d` flag remain, because v0.1.x probes parse
the full report. A configured copy of the script is never replaced; the installer prints its difference from the bundled one.
Scripts run from the service working directory. Migration resolves literal relative capture options
from that same directory, independently of `paths.work`; offline backup validation maps this path
into the preserved installation.

## Mount and Unmount

Choose the bundled mount template that matches the installed LTFS distribution:

| LTFS distribution | Mount template | Index capture arguments |
| --- | --- | --- |
| HPE or older capture-enabled builds using the bare option | [`scripts/tape/mount`](../../scripts/tape/mount) | `-o work_directory="${WORK_DIR}" -o capture_index` |
| Current official LTFS using a capture directory | [`scripts/tape/mount.openltfs`](../../scripts/tape/mount.openltfs) | `-o work_directory="${WORK_DIR}" -o capture_index="${WORK_DIR}"` |

The mount script must make the current cartridge's captured Index available as `WORK_DIR/<barcode>.schema`, where `<barcode>` is the mounted cartridge identity. Mount/unmount receive `WORK_DIR` (and `TAPE_DIR`), not the formatting script's barcode/name inputs. The final Index must describe the completed write before YATM publishes it. Archive needs `capture_index`: it reads that Index after unmount to verify what it wrote and record the extents. A Tape Scan reads it after unmount for the extents of the copies it records, and without it leaves them out. YATM never waits for it after mounting; Restore and Scan list and order files through the mounted filesystem ([LTFS reads](../architecture/tape-formats.md#ltfs-reads)).

Create `WORK_DIR`, then resolve it to an absolute path before passing LTFS its directory options, so background execution does not reinterpret a relative `paths.work`:

```shell
mkdir -p -- "${WORK_DIR}"
WORK_DIR=$(cd -- "${WORK_DIR}" && pwd -P)
```

The [bundled mount template](../../scripts/tape/mount) illustrates this contract; its flags are not universal across LTFS distributions.

Unmount must return only after final Index output is complete, the mount has ended, and the Tape device has been released. A successful `umount` invocation alone may precede background LTFS cleanup. An ejecting setup must also wait for its configured eject completion condition. The [bundled unmount template](../../scripts/tape/umount) shows one bounded wait implementation; retain the equivalent behavior appropriate to the local environment. Check that a customized wait really waits: psmisc `fuser` rejects a `--` separator and exits nonzero, so `while fuser -s -- "${SG_DEVICE}"` ends at once and skips the wait. Do not open the Tape device, for example with `mt status`, until LTFS has released it. Nonzero exit or timeout reports failure rather than claiming successful publication.

## Bundled Templates

The Tape templates are in `scripts/tape/` (`info`, `mount`, `mount.openltfs`, `umount`, `format`,
`encrypt`) with their `get_device` helper, which `format`, `mount` and `umount` call from their own
directory; a copy of one of them needs `get_device` beside it. A release installs them under
`templates/scripts/tape/`.

Bundled mount scripts resolve the Job's Tape artifact directory to an absolute path before passing it to LTFS. LTFS can change its working directory when it runs in the background; captured indexes must still land in the supplied Job directory when `paths.work` is relative.

The official LTFS file-backend adapters select a supported capture option at setup: an absolute
directory value, or bare `capture_index` with an absolute work directory for older builds. They wait
for their mount's LTFS process to exit after FUSE detaches. FUSE detachment alone can precede the final Index
write; the test adapter therefore supplies the same completed-finalization boundary as physical
device release.

The bundled encryption script loads the drive and retries `stenc` at most 60 times. If
every attempt fails, it exits nonzero so the Tape Session cannot proceed. Tar and LTFS both use
this adapter contract; the native tar provider does not replace it with a key-management protocol. Its `stenc` arguments remain part of the environment-specific script contract.
The script includes a commented stenc 2.0.0 command, which reads the barcode descriptor
from the key file's second line instead of accepting `-kd`; operators select the form
supported by their local tool.

Installation checks never run Tape scripts. A successful installer does not certify customized
scripts or physical hardware. When upgrading, `--check` and the installation run compare each
configured Tape script with the candidate's bundled Tape template of the same name (a local copy such as
`mount.openltfs.local` is compared with `mount.openltfs`), or with the template of its role when no
template has its name (a v0.1.x `readinfo` with `tape/info`, `mkfs` with `tape/format`), and print a
unified diff for each difference. Other Tape template-named files beside them, such as `get_device`,
are listed when they differ. The installer reports these differences as manual
checks and never replaces a preserved script. When Tape devices are configured, an unmodified
v0.1.x `encrypt` template blocks the upgrade because it hides encryption failure; the
[upgrade guide](migration.md#tape-script-adaptation) lists each v0.1.x script's required change.
