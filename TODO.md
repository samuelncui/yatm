# TODO

Confirmed pending work. Keep entries concise, link a source Issue when available, and remove completed
items. Unsettled designs and implementation plans belong in an Issue or pull request; a decided
design belongs in its owning document's marked section. This list does not define implemented
behavior or authorize API/data changes.

- [ ] Accept optical disc support with a physical USB reader: reading, burning with read-back and adding a disc burned by other tools with a Media Scan ([#16](https://github.com/samuelncui/yatm/issues/16); [Media I/O](docs/architecture/media-io.md#disc), [Scan](docs/architecture/scan.md#media-scans)).
- [ ] Accept Volumes on a real hard disk: FORMAT, APPEND, Restore and Media Scan with the bundled `ext4` and `btrfs-zoned` Script groups, including mounting a `btrfs-zoned` FORMAT with the default DUP metadata profile on a Linux 5.18 or later kernel ([Devices](docs/architecture/devices.md#hard-disks)).
- [ ] Accept the read and write error rules on physical Tape: LTFS reads after an I/O error, and tar medium-error relocation on a defective cartridge ([Jobs](docs/architecture/jobs.md#read-failures), [Tape formats](docs/architecture/tape-formats.md)).
- [ ] Research letting one File appear in several Library folders. Deferred by the developer; if resumed, the preferred direction is several names for one regular File, like a hard link, rather than shortcut entries.
- [ ] Make three timing-dependent tests deterministic. `TestArchiveEndpointSettledSourceFailureFailsOnlyItsFile` and `TestTarWriteStreamContinuesAfterNativeSourceFailure` truncate a source that ACP may already have read ahead; `TestScanReadFailureStopsPreviewBeforeTheComparison` timed out waiting for Preview to start. Each failed once in the v1.0.0-alpha.6 candidate runs on GitHub's runners and passed on rerun; repeated runs on a Linux host, with and without CPU load, did not reproduce them.
- [ ] Provide a tested path that moves an existing SQLite installation, Catalog and Job history, to a MySQL Catalog, and confirm that multi-row INSERT ID back-fill stays correct with concurrent writers under InnoDB's interleaved auto-increment mode.
