# Upgrade a v1 Installation

Follow these steps to move an existing v1 installation to a newer release. A v0.1.x installation
follows the [v0.1.x upgrade guide](migration.md) instead; a new installation follows the
[installation guide](install.md). Until the first v1 Beta release this guide has no supported use
between Alpha builds: a newer Alpha may fail to start or to read the data an earlier one stored, and
nothing detects or converts that data. Install the new Alpha fresh instead; see
[Pre-stable Compatibility](../README.md#pre-stable-compatibility). The examples use `/opt/yatm` with the
`yatm-httpd.service` unit; add `--install-dir` and `--service` for another installation.

## Step-by-Step Upgrade

An installation with a PostgreSQL Catalog cannot use these steps, because the installer refuses it.
Before changing its programs by hand, take a
[PostgreSQL Catalog backup](install.md#postgresql-catalog-backup).

1. **Read the release notes** for every release between the installed version
   (`cat /opt/yatm/VERSION`) and the target on the
   [releases page](https://github.com/samuelncui/yatm/releases). They name Settings or Tape script
   changes that need your attention.

2. **Let running Jobs finish.** The upgrade stops before touching the service while a Job is
   running. `yatm-cli --server http://127.0.0.1:8080 job list` shows their state.

3. **Download the target version's installer.** Do not reuse the copy inside the installation.
   Replace `vX.Y.Z` with the target [release tag](https://github.com/samuelncui/yatm/releases):

   ```shell
   VERSION=vX.Y.Z
   curl --fail --location --output install-release.sh \
     "https://raw.githubusercontent.com/samuelncui/yatm/$VERSION/install-release.sh"
   ```

4. **Run the read-only check** and read its output:

   ```shell
   sudo bash install-release.sh --version "$VERSION" --check
   ```

   - An `error:` line is a blocker; nothing was changed. Fix it and rerun.
   - `Settings:` lines and the YAML diff are the configuration changes the upgrade will apply. A
     configuration that still names its scripts with flat keys (`mkfs`, `read_info`, `disc_info`,
     `volume_groups` and the like) has them moved under `scripts.tape`, `scripts.disc` and
     `scripts.volume` with the same paths, as the
     [configuration review](migration.md#configuration-review) describes.
   - `Manual check:` lines show how each configured script differs from this release's template of
     its kind: every configured Tape and Disc script, with or without a device of its kind, and the
     Volume scripts when Script groups are configured. Your scripts are never replaced; compare the differences with
     [Tape scripts](tape-scripts.md), [Disc Devices](devices.md#disc-devices) or
     [Hard disks and Script groups](devices.md#hard-disks-and-script-groups) before the next Job that
     uses them. A Disc or Volume script that still reads an input name this release no longer passes
     is named with the variable to rename; see
     [Disc and Volume Script Inputs](#disc-and-volume-script-inputs). A script that differs from the template only by
     the earlier input names `TAPE_BARCODE`, `TAPE_NAME` or `TAPE_DIR` needs no change; the report says
     so instead of showing a diff. The Disc script keys are optional, and an installation that sets
     none needs no action. A configured Tape or Disc script must be inside the installation
     directory, where the backup covers it, even without a device of its kind; once a device is
     configured it must also be an executable file. Once a Script group is configured, the Volume
     info script and every group's scripts must be inside the installation directory and executable
     files too. Otherwise the check reports an `error:`.

5. **Upgrade.** Run the command again without `--check` and confirm. The installer stops the
   service, writes a [backup](#installation-backups) under `.backup/<datetime>.XXXXXX/`, replaces
   the programs, starts the service and runs its [readiness checks](#readiness-checks). It prints
   the backup and report paths at the end. Add `--with-preview` to keep or add the Preview helper
   without being asked.

6. **Check the result.** `cat /opt/yatm/VERSION` shows the new version, and
   `yatm-cli --server http://127.0.0.1:8080 status` answers. Open the UI and check the Library,
   Jobs and **Settings**.

7. **Add Disc or Volume scripts** if you will configure Disc devices or Volume Script groups; see
   [New Disc and Volume scripts](#new-disc-and-volume-scripts).

8. **Remove old backups** once you no longer need to roll back; see
   [Remove Old Backups](#remove-old-backups).

If the upgrade fails, the installer prints the failed stage and the backup to use. A failure before
the service stopped leaves it running unchanged; after that, the service stays stopped until you
[restore the backup](#restore-a-backup).

## New Disc and Volume Scripts

An upgrade replaces the programs but installs no new script: `/opt/yatm/templates/scripts/` is copied
into the installation only on a fresh install, and the configuration update adds no `scripts.disc` or
`scripts.volume` entry. Before configuring Disc devices or Volume Script groups on an upgraded
installation, copy the scripts you need from `/opt/yatm/templates/scripts/disc/` or
`/opt/yatm/templates/scripts/volume/` into the installation's scripts directory and add their
`scripts.disc` or `scripts.volume` entries from `/opt/yatm/templates/config.example.yaml` to
`config.yaml`. Then follow [Disc Devices](devices.md#disc-devices) or
[Hard disks and Script groups](devices.md#hard-disks-and-script-groups).

## Disc and Volume Script Inputs

Disc and Volume scripts receive the input names every Media kind shares, and no longer the earlier
Disc and Volume names. A Disc or Volume script you installed from an earlier v1 build must read the new
name before its next use; the `Manual check:` line names each such script and variable:

| Earlier name | Script | New name |
| --- | --- | --- |
| `DISC_FS` | Disc `mount` | `MEDIA_FORMAT` |
| `VOLUME_FS` | Volume group `mount` | `MEDIA_FORMAT` |
| `VOLUME_LABEL` | Volume group `format` | `MEDIA_NAME` |
| `VOLUME_ID` | Disc `burn` | `MEDIA_NAME` |
| `VOLUME_UUID` | Disc `burn` | `MEDIA_IDENTITY` |

`MEDIA_IDENTITY` carries the UUID as Linux reports it, with dashes (`2024-03-04-05-06-07-08`), where
`VOLUME_UUID` carried its 16 digits; remove the dashes where a tool needs the digits, as the bundled
[burn template](../../scripts/disc/burn) does for `xorriso -volume_date uuid`. Tape scripts keep receiving
their earlier names ([Tape scripts](tape-scripts.md#inputs-and-outputs)).

## Restore a Backup

Program/resource replacement is not atomic. Interruption can leave a mixed tree; once Commit is uncertain or replacement has begun, keep the service stopped. Replacing only a binary or only a database is not a rollback.

Restore a complete backup by its directory name under `.backup/`:

```shell
sudo bash /opt/yatm/install-release.sh --restore-backup 20261101002201.lmnljR
```

The command checks that the service unit belongs to this installation, verifies the archive
checksum and free space, asks for confirmation, stops the service, moves the current installation
into a new `.backup/replaced-<datetime>.XXXXXX/` directory, extracts the backup into the same root,
then reloads systemd and starts the service. The live Preview root never moves. A backup made before
Previews were excluded has no `preview-root` file and contains its own Previews; restoring it moves
the current Previews into the replaced directory with everything else. If the restore fails partway,
the message names the replaced directory to recover from. Add `--install-dir` and `--service` for a custom installation. If the installed script is
damaged, run the same option from the verified release package. Compare the Library, historical
Jobs and configuration with the pre-upgrade state, then remove the replaced directory when it is no
longer needed.

Rollback restores software and metadata; it does not undo file moves, deletions, Restore outputs or Media writes performed after the new version started.

## Remove Old Backups

Each backup holds the whole installation except Previews. Keep the newest complete backups and remove
the rest with:

```shell
sudo bash /opt/yatm/install-release.sh --prune-backups 1
```

It keeps at least one, lists what it keeps and removes and asks before deleting. `replaced-*` directories and incomplete
attempts are listed for manual review and never removed.

## Installation Backups

All retained installer artifacts stay below the existing installation root:

```text
/opt/yatm/
  config.yaml
  scripts/
  yatm-httpd
  tapes.db
  jobs/
  .backup/
    <datetime>.XXXXXX/
      yatm.tar.gz
      yatm.tar.gz.sha256
      config.diff
      preview-root      # when the Preview root is inside the installation
      upgrade.log
      migration.json    # when legacy database migration is needed
```

Every replacement or configuration/data update retains a complete compressed installation, including hidden files, databases, Jobs, logs and custom files. Top-level `.backup/` and a Preview root inside the installation are excluded: the attempt records its path in `preview-root` and a restore leaves the live directory in place. A Scan regenerates Previews from originals; content whose only copy is on Tape needs a Restore first, because Tape sources do not generate Previews. The unique attempt directory and reports have restrictive permissions; `.backup` must be a real directory. Archive creation streams through GNU tar, preserving ownership, modes, modification times, links and supported ACLs/xattrs. Content comparison and a second deterministic archive stream verify the stopped source before the final archive and checksum are published. Filesystem access/change times are not restored.

Automatic preflight accepts relative symbolic links whose resolved targets stay inside the archived installation. It rejects absolute symbolic links even when they currently point inside that directory, and links into the excluded `.backup` tree. Such layouts need a reviewed manual backup before upgrade. Initial inspection runs in temporary scratch before the installer creates reports or locks inside the installation; accepted relative links retain their targets in the extracted backup.

Space checks cover the backed-up installation, candidate and migration work on the installation filesystem. External databases, work directories or symlink targets require coordinated manual backup. `.backup/` is excluded from live Location access and Scan.

## Upgrade Phases

| Phase | Result and failure boundary |
| --- | --- |
| Verify and preflight | Verified candidate, version/layout checks, YAML diff, Settings changes and retained attempt log; no service interruption before consent. |
| Stop and backup | Recheck active work, quiesce supported service admission, stop normally, revalidate the reviewed inputs, and create/verify the complete archive before changing data. |
| Prepare (v0.1.x only) | Create staging tables and complete Job bundles; retain the JSON report on success, failure or cancellation. Existing legacy database rows remain available until Commit. |
| Report approval (v0.1.x only) | [Review the migration report](migration.md#review-the-migration-report). Declining or failing Prepare removes only prepared output through Abort before the old service can restart. |
| Commit (v0.1.x only) | Activate current tables. An uncertain Commit keeps the service stopped. |
| Cleanup and replace | Cleanup fully compares migrated Library, every historical Job/item and logs against the explicit complete backup before removing obsolete active tables, old Job storage and transferred logs. Failed validation or cleanup keeps the service stopped. Apply the approved configuration/Settings conversion after legacy evidence has been consumed, then replace release-owned files/trees completely. |
| Start and accept | Run the [readiness checks](#readiness-checks). Remove successful-attempt `.work/` scratch. Report installation readiness separately from manual Tape adaptation. |

`upgrade.log` records the attempt and opens with the review lines printed before it: the inspection's `Passed:` and `Manual check:` lines, script differences included, or a `v0.1.x` candidate's missing-checksum notice; `config.diff` retains the reviewed YAML changes. Migration additionally retains `migration.json`. Candidate downloads, extracted releases, private review JSON and extracted legacy evidence live in `.work/`; success removes this scratch. Failures retain relevant evidence and the failed stage. A `.partial` archive is not a recovery backup. Failures before mutation restore the original service state; failures after mutation keep it stopped. A declined Prepare first aborts its staging output before restoring the old service.

Same-version reruns compare version, commit, complete managed resources and configuration conversion needs. A truly unchanged run verifies readiness and offers the [optional Skill](install.md#optional-agent-skill) without making another archive. Same-version candidate replacements use the full backup flow. Initial installations have no old installation to archive.

The installer has no durable phase-resume protocol. After an uncertain mutation in the new flow, recover the complete archive before starting another upgrade.

## Readiness Checks

After systemd starts, acceptance binds to the direct-loopback API process identity and the unit's running process; another instance occupying the configured port cannot satisfy the check. The installer then reads the Library root with `yatm-cli ls`, lists Jobs, checks the served frontend assets and compares each program's version identity. Recovery waits for both the old unit and its admission endpoint instead of treating normal restart delay as failure.
