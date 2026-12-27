<img src="https://raw.githubusercontent.com/samuelncui/yatm/main/frontend/favicon.svg" alt="YATM Logo" style="height: 100px; width:100px;"/>

# YATM aka Yet Another Tape Manager

YATM is an open-source archive manager for LTFS tapes and hard-disk Volumes. It separates logical Library organization from physical archive copies, keeping archived files recoverable without a YATM-specific storage format.

**The v1 Alpha line is intended for evaluation.** Alpha releases do not guarantee compatibility with each other, forward or backward: a newer one may be unable to open the Library, Jobs or settings an earlier one stored, or to read its tar Tapes, and nothing converts them. Files on LTFS, Disc and hard-disk Volumes stay ordinary files, except compressed copies (`name.yatm.zst` or `name.yatm.lz4`) and the files of a [Media series](docs/operations/jobs.md#media-series) member, which are packed into tar objects under `.yatm/`. Compatibility between releases is guaranteed from the first v1 Beta. The Alpha line includes live Location file management, persistent saved versions and a unified Scan workflow. See [GitHub Releases](https://github.com/samuelncui/yatm/releases) for available versions, changes and limits. [v0.1.x remains the stable release](https://github.com/samuelncui/yatm/releases/latest).

## Features

- Archive and Restore on Tape, HDD, and HM-SMR Media, with streaming SHA-256 verification.
- LTFS storage-order reads and sequential tar workflows with configurable records;
  both use configured encryption scripts.
- Auto read order for Tape Restore and Media Scans: it plans the whole selection to cut tape
  positioning, and keeps recorded order when that is fastest. On the tested hardware it substantially
  shortened Restores of files scattered across a tar cartridge; see
  [Faster Restores with Auto Read Order](docs/operations/read-order.md#faster-restores-with-auto-read-order).
- A logical Library with folders, Tags, notes, paginated boolean search, and [Chonky](https://github.com/TimboKZ/Chonky)-based dual-pane browsing.
- Optional [Media series](docs/operations/jobs.md#media-series), in which each new Media also carries parity shards of earlier ones, so Restore can rebuild files of lost or damaged Media from the others.
- A SQLite or PostgreSQL Catalog.
- Content-addressed image/video Previews independent of archive Media.
- Hard-disk Volume content access, automatic validated Scan publication, and metadata-only Media deletion.
- Live registered directories, optional basic collection, shared Library/Location organization and query filters, and selected Archive.
- Durable Archive, Restore and Scan Jobs, typed gRPC services and a scriptable CLI. Scan supports optional hashing, content lookup, previews, inventory publication and recorded-copy verification.

LTFS uses compatible hardware/software and configured adapters. Raw tar Tape uses the eligible Linux
device path; physical qualification is reported separately from protocol support. Volume-only
workflows do not require a Tape drive. See [installation requirements](docs/operations/install.md#requirements).

## Get Started

The default installer selects the stable release. Install an Alpha with its exact-version installer; no local compilation is required. Replace `vX.Y.Z` with a [release tag](https://github.com/samuelncui/yatm/releases):

```shell
VERSION=vX.Y.Z
curl --fail --location --output install-release.sh \
  "https://raw.githubusercontent.com/samuelncui/yatm/$VERSION/install-release.sh"
sudo bash install-release.sh --version "$VERSION" --check
sudo bash install-release.sh --version "$VERSION"
```

Run with permission to manage the installation and systemd service. The [installation guide](docs/operations/install.md) walks through a new installation step by step. A `v0.1.x` installation follows the [v0.1.x upgrade guide](docs/operations/migration.md), which the installer displays from the verified release package before it asks for approval to stop the service. An installation of an earlier Alpha cannot be upgraded; the [v1 upgrade guide](docs/operations/upgrade.md) applies from the first Beta.

For an isolated local review environment from a source checkout, run:

```shell
make demo
```

See [Local Demo](docs/development/demo.md#local-demo) for reset behavior and safety boundaries. The Demo uses disposable data and does not exercise a physical Tape drive.

The release includes `yatm-cli` and an optional [agent Skill](docs/operations/install.md#optional-agent-skill). Linux amd64/systemd is the primary installation target; other platform archives are experimental.

## Documentation

- [User Guide](docs/operations/index.md): installation, configuration, daily workflows and operation
  through the CLI or an agent.
- [Developer Documentation](docs/README.md): architecture, interfaces, research, tests and contribution
  rules.

Architecture and user documentation describe the current implementation and operating procedures, and architecture documentation also records decided designs in marked sections until they are implemented; research records evidence and open questions. Published change history belongs to [GitHub Releases](https://github.com/samuelncui/yatm/releases); unsettled proposals and implementation plans live in Issues or pull requests.

## Thanks

- [lto-info](https://github.com/speed47/lto-info) provides the basis for Tape inspection, extended here to read the cartridge barcode. Thanks, @speed47!
