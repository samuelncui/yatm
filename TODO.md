# TODO

Confirmed pending work. Keep entries concise, link a source Issue when available, and remove completed
items. Unsettled designs and implementation plans belong in an Issue or pull request; a decided
design belongs in its owning document's marked section. This list does not define implemented
behavior or authorize API/data changes.

- [ ] Accept optical disc support with a physical USB reader: reading, burning with read-back and adding a disc burned by other tools with a Media Scan ([#16](https://github.com/samuelncui/yatm/issues/16); [Media I/O](docs/architecture/media-io.md#disc), [Scan](docs/architecture/scan.md#media-scans)).
- [ ] Accept Volumes on a real hard disk: FORMAT, APPEND, Restore and Media Scan with the bundled `ext4` and `btrfs-zoned` Script groups, including mounting a `btrfs-zoned` FORMAT with the default DUP metadata profile on a Linux 5.18 or later kernel ([Devices](docs/architecture/devices.md#hard-disks)).
- [ ] Accept the read and write error rules on physical Tape: LTFS reads after an I/O error, and tar medium-error relocation on a defective cartridge ([Jobs](docs/architecture/jobs.md#read-failures), [Tape formats](docs/architecture/tape-formats.md)).
- [ ] Recover through a Media series where Restore cannot do it yet: recover from a lost Library through Media headers and parity shards; recover lost scratch and repair a local data shard from Media; restore a failed member's files and archive them again; replace a failed member with a new Media ([Media series](docs/architecture/media-series.md#later-work)).
- [ ] Read a Tape drive's counters at the end of a Media read too, and the rewrites and changes of direction of drives other than HP's, after confirming their log pages on a physical drive ([Tape](docs/architecture/tape.md#write-reports)).
- [ ] Accept the Tape write reports on physical Tape: the values of an Archive write on a real drive against the drive's manual, and the 10 GB below which a write is not judged ([Library](docs/architecture/library.md#tape-write-records)).
