# Install YATM

Follow these steps for a new installation. To upgrade from v0.1.x, follow the
[v0.1.x upgrade guide](migration.md). An installation of an earlier Alpha cannot be upgraded; the
[v1 upgrade guide](upgrade.md) applies from the first Beta.
The examples install into `/opt/yatm` as the `yatm-httpd.service` unit. Set `VERSION` to the tag you
want from the [releases page](https://github.com/samuelncui/yatm/releases); the commands below use it.

## Requirements

- LTFS Tape workflows require an LTFS-capable LTO drive (LTO-5 or later), its SCSI generic mapping, compatible LTFS software and the configured adapters. Raw tar Tape uses the Linux protocol requirements below and does not require LTFS. Volume-only workflows do not require a Tape drive.
- Linux amd64 is the primary deployment target; the existing deployment scripts have been exercised on Debian 11/12. Other release architectures are experimental, releases carry no packages for Intel Macs, and Windows is unsupported by the Unix-oriented mount workflow.
- Historical CPUs such as Pentium III are outside the maintained runtime targets. Source ports to these systems are user-maintained; a Linux 386 experimental archive does not establish support for every 32-bit x86 CPU.
- Place the required tools in PATH or adapt the configured scripts: LTFS formatting/mounting, `mt`, `fuser` from psmisc and device inspection where applicable. Both tar and LTFS use `scripts.tape.encrypt` for encryption setup; the bundled adapter uses [Stenc](https://github.com/scsitape/stenc). The bundled unmount adapter uses `fuser` to verify device release. The repository's Tape scripts target HPE LTFS conventions; other LTFS implementations may require script changes.
- The optional Image/Video Preview helper ships its own private native libraries; a system ffmpeg/ffprobe installation is not required. The main service and existing Preview reads work without this helper. See [native build targets](../../previewworker/build/README.md) for the helper's separate platform requirements.

Tape device access, raw tar protocol requirements and device diagnostics are described in
[Device requirements](devices.md#device-requirements). Installation never runs raw preparation or
hardware qualification.

## Step-by-Step Installation

1. **Download the installer** for the version you want. Alpha releases need an explicit version.
   Replace `vX.Y.Z` with the [release tag](https://github.com/samuelncui/yatm/releases):

   ```shell
   VERSION=vX.Y.Z
   curl --fail --location --output install-release.sh \
     "https://raw.githubusercontent.com/samuelncui/yatm/$VERSION/install-release.sh"
   bash install-release.sh --help
   ```

   `--help` lists the command-line tools the installer needs. On Debian, a missing tool is usually
   one `sudo apt install` away (for example `jq` or `psmisc`).

2. **Run the read-only check.** It downloads and verifies the package and reports missing tools or
   an unusable installation directory. It changes nothing:

   ```shell
   sudo bash install-release.sh --version "$VERSION" --check
   ```

3. **Install.** Run the same command without `--check`:

   ```shell
   sudo bash install-release.sh --version "$VERSION"
   ```

   The installer asks, in order:
   - whether to install the optional [Preview helper](#preview-helper) (`--with-preview` or
     `--without-preview` answers in advance);
   - to edit the configuration template in `$EDITOR` (default `vi`). Set at least:
     - `listen`: `127.0.0.1:8080` serves only this machine. Use `0.0.0.0:8080` to open the UI from
       another computer, or keep it local behind a [reverse proxy](#reverse-proxy). Leave
       `domain: ""`; it follows the page's own address.
     - `paths.access`: the directories YATM may read and restore into, such as `/srv/files`.
     - `scripts.volume.info` and `scripts.volume.groups`: the [Script groups](devices.md#hard-disks-and-script-groups)
       for Hard disks. A Volume is a Hard disk's filesystem, so no directory is configured for it.
     - `tape_devices`: your drive's non-rewinding device such as `/dev/nst0`, or `[]` without Tape.
     - `disc_devices`: optical drives such as `/dev/sr0`, or `[]` without Disc.
   - to confirm the installation.

   It then installs the programs, the bundled Tape, Disc and Volume scripts and the systemd unit, starts the service
   and checks that it answers. Without a terminal, pass a reviewed file with `--config FILE`.

4. **Check the service.**

   ```shell
   systemctl status yatm-httpd.service
   /opt/yatm/yatm-cli --server http://127.0.0.1:8080 status
   ```

   Open `http://<host>:8080` in a browser. `journalctl -u yatm-httpd.service` shows the service log.

5. **Set up what you use.**
   - Register original directories and Restore destinations under **Settings → Locations**; see
     [Locations](locations.md).
   - For Volumes on Hard disks, see [Library and Volumes](library.md).
   - For Tape, review **Settings → Devices** ([Devices](devices.md)) and adapt the configured
     scripts to your LTFS distribution and drive ([Tape scripts](tape-scripts.md)) before the
     first Tape Job. Installation never runs Tape scripts.

6. **Optional.** Add `/opt/yatm` to `PATH` for the bare `yatm-cli` commands in these guides
   (`export PATH="/opt/yatm:$PATH"`), and install the [agent Skill](#optional-agent-skill).

Use `--install-dir` and `--service` for a different directory and unit. For a local candidate
package, add `--archive FILE --checksum FILE`, plus `--preview-archive FILE --preview-checksum FILE`
for its Preview helper:

```shell
sudo bash install-release.sh --version "$VERSION" \
  --archive "./yatm-linux-amd64-$VERSION.tar.gz" \
  --checksum "./yatm-linux-amd64-$VERSION.tar.gz.sha256" --check
```

v1 packages require a matching SHA-256 checksum before any included program executes. Recognized official `v0.1.x` releases predate publisher checksums; the installer identifies this limitation before confirmation. An explicitly supplied checksum is always checked. Alpha, Beta and RC versions accept dot-separated numeric revisions, such as `alpha.2.1`; revisions compare numerically and a patch follows its parent. Lower-version installation is rejected; rollback restores a matching complete backup.

## Manual Installation

For a fresh manual installation from a downloaded archive, verify its companion checksum before extraction. Then install the package and bind acceptance to the versioned programs and the systemd-owned process. `vX.Y.Z` is the release tag of the archive:

```shell
VERSION=vX.Y.Z
sha256sum --check "yatm-linux-amd64-${VERSION}.tar.gz.sha256"
sudo mkdir -p /opt/yatm
sudo tar -xzf "yatm-linux-amd64-${VERSION}.tar.gz" -C /opt/yatm
sudo cp /opt/yatm/templates/config.example.yaml /opt/yatm/config.yaml
sudo cp -a /opt/yatm/templates/scripts /opt/yatm/scripts
sudo cp /opt/yatm/templates/yatm-httpd.service /opt/yatm/yatm-httpd.service
sudoedit /opt/yatm/config.yaml
sudo systemctl daemon-reload
sudo systemctl enable /opt/yatm/yatm-httpd.service
sudo systemctl start yatm-httpd.service
/opt/yatm/yatm-httpd --version
/opt/yatm/yatm-cli --version
sudo systemctl show yatm-httpd.service --property MainPID,WorkingDirectory,FragmentPath
/opt/yatm/yatm-cli --server http://127.0.0.1:8080 --timeout 3s status
```

Compare each program's reported version/commit with the package `VERSION` and `COMMIT`, and confirm that the readiness endpoint belongs to the unit's `MainPID`; the automatic installer performs [these checks](upgrade.md#readiness-checks). Review paths, database settings, listener/domain, optional Tape devices/scripts, and Preview settings before starting. Manual commands above are for a new installation only. If installing elsewhere, update the service and scripts for that location. The Catalog uses SQLite or [PostgreSQL 15 or later](../architecture/persistence.md#postgresql-catalog); per-Job state uses SQLite bundles. A PostgreSQL Catalog needs a database created with `TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER libc LC_COLLATE 'C' LC_CTYPE 'C'` and has its own [backup steps](#postgresql-catalog-backup).

Automatic upgrade and the documented offline migration cover standard SQLite layouts contained in the installation backup. External databases, Job storage, scripts or captured indexes need a layout-specific migration procedure and coordinated backup before Prepare or Commit; the contained-layout command sequence does not cover them. See the [offline migration scope](offline-migration.md#offline-migration). Other platform archives use manual installation and carry explicit runtime-validation or experimental labels.

## Service Configuration

The SQLite Catalog always uses WAL, so Catalog reads proceed during a write and a long Library write does not stall the UI or other Jobs.
Keep the SQLite database on a local disk even when the service runs on a NAS. Do not place it on an
SMB/NFS share; [Backups](#backups) explains how to copy it safely.

When a PostgreSQL server runs on the same host, YATM can also connect through its Unix socket, for
example `postgres://yatm:CHANGE_ME@/yatm?host=/var/run/postgresql` in `database.dsn`, with the socket
directory of your server. The server then needs no TCP port for YATM; the speed is about the same.
Socket connections follow the `local` lines of the server's
[`pg_hba.conf`](https://www.postgresql.org/docs/current/auth-pg-hba-conf.html), which many
distributions set to `peer`; allow the role to use its password there.

`paths.access` defines administrator-approved directory roots and optional ordered gitignore exclusions. Daily original/Restore directory choices live in **Settings → Locations**, not YAML. `paths.work` owns execution artifacts and is relative to the service working directory when not absolute. A relative `preview.root` resolves under it, defaulting to `previews`; an absolute Preview root is used directly. `paths.data_shard_scratch` and `paths.parity_shard_scratch` are the optional scratch directories of [Media series](jobs.md#media-series), relative like `paths.work`. Restore destinations are not archive Media. See [Location configuration and migration](#locations).

For LTFS, scripts isolate environment-specific LTFS and device behavior from the service. Operators may edit configured scripts and helpers for local tool versions, platforms and hardware; bundled commands are starting points. Review the [Tape script contract](tape-scripts.md) before Tape use. The default unmount script ejects the cartridge. Once Archive has finished and the final Index is captured, use physical write protection when retaining a cartridge offline. Retain unexpected LTFS/index diagnostics for investigation.

## Locations

Register original directories and Restore destinations after installation in the
[Location guide](locations.md). An upgrade from v0.1.x converts legacy `paths.source` and
`paths.target`, as listed in [What Changes](migration.md#what-changes).

## Backups

Two things are called a backup:

| Backup | Contains | Owner |
| --- | --- | --- |
| Installation backup | The installation directory except Previews, taken by the installer before an upgrade | [Installation backups](upgrade.md#installation-backups) |
| Library metadata backup | Library, Locations, original links and saved Media keys, as JSONL; no file contents or global Settings | [Metadata backup](library.md#metadata-backup) |

File contents on Tape or Volume Media are archived copies, not backups; see
[Archive, Restore and Scan](jobs.md).

To back up a running installation, export Library metadata or stop the service and copy the
complete installation; a [PostgreSQL Catalog](#postgresql-catalog-backup) is outside the installation
and needs its own dump. Installation backups leave out Previews: a Scan regenerates them from originals, but content whose only copy is on Tape needs a Restore first. Copying only a live main database file is not a backup: WAL sidecars may
contain committed data.

### PostgreSQL Catalog Backup

With `database.dialect: postgres`, a backup is a dump of the database together with a copy of the
installation directory, both taken while the service is stopped. The installer takes neither: it
installs and upgrades only installations with a SQLite Catalog. Use the `pg_dump` and `pg_restore` of
the server's major version. A newer `pg_dump` can write a dump that the older server does not load,
and an older one refuses to dump.

The commands use the role and database `yatm` on `127.0.0.1:5432`; take yours from `database.dsn` in
`/opt/yatm/config.yaml`. `pg_dump` and `pg_restore` ask for the role's password unless
[`.pgpass`](https://www.postgresql.org/docs/current/libpq-pgpass.html) has it.

#### Back Up

Let running Jobs finish, then run:

```shell
sudo systemctl stop yatm-httpd.service
sudo install -d -m 700 /var/backups/yatm
sudo pg_dump --format=custom --file=/var/backups/yatm/catalog.dump \
  "postgres://yatm@127.0.0.1:5432/yatm"
sudo tar --create --gzip --acls --xattrs --numeric-owner \
  --file=/var/backups/yatm/installation.tar.gz --directory=/opt/yatm .
sudo systemctl start yatm-httpd.service
```

The backup is complete only when both `pg_dump` and `tar` succeed. The next run overwrites these two files, so keep
a copy of each backup elsewhere, and keep it private: it holds the database password and the Media
encryption keys. The two files belong together; do not combine a dump and an installation copy taken
at different times.

The commands cover what is inside `/opt/yatm`. Copy a `paths.work`, `preview.root`, Media series
[scratch directory](../architecture/media-series.md#scratch-directories) or configured script that is
kept elsewhere at the same time, and put it back at the same path. Originals and Media are not part of
this backup.

#### Restore

Restore into a new, empty database and an empty `/opt/yatm`, on a server of the same PostgreSQL major
version. On a machine that still has the installation, stop the service and move `/opt/yatm` aside
first. With the two backup files in `/var/backups/yatm`:

1. Create the role and the database, with the password of `database.dsn`. Skip the first command if
   the role exists. If the server still has the old database, choose another database name here, in
   the `pg_restore` and `vacuumdb` commands below, and in `database.dsn` after unpacking. YATM refuses
   to start on a database with another encoding, collation or character type, so create it exactly like this:

   ```shell
   sudo -u postgres psql -c "CREATE ROLE yatm LOGIN PASSWORD 'CHANGE_ME'"
   sudo -u postgres psql -c "CREATE DATABASE yatm OWNER yatm TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER libc LC_COLLATE 'C' LC_CTYPE 'C'"
   ```

2. Unpack the installation and load the dump:

   ```shell
   sudo install -d /opt/yatm
   sudo tar --extract --gzip --acls --xattrs --numeric-owner \
     --file=/var/backups/yatm/installation.tar.gz --directory=/opt/yatm
   sudo pg_restore --exit-on-error --single-transaction --no-owner \
     --dbname="postgres://yatm@127.0.0.1:5432/yatm" /var/backups/yatm/catalog.dump
   sudo -u postgres vacuumdb --analyze-only --dbname=yatm
   ```

   `pg_restore` loads everything or nothing: an error, such as tables that already exist, leaves the
   database as it was.

3. Start the service and check it:

   ```shell
   sudo systemctl daemon-reload
   sudo systemctl enable /opt/yatm/yatm-httpd.service
   sudo systemctl start yatm-httpd.service
   systemctl status yatm-httpd.service
   /opt/yatm/yatm-cli --server http://127.0.0.1:8080 status
   /opt/yatm/yatm-cli --server http://127.0.0.1:8080 job list
   ```

   Then open the UI and check the Library, Jobs and **Settings**.

## Optional Agent Skill

Fresh installation, successful upgrade and same-version reruns offer the bundled YATM Skill after the service installation succeeds. The existing Skills CLI provides the interactive agent selection and replacement confirmation. It installs a user-level copy, so removing the downloaded package does not remove the Skill.

The installer uses the ordinary invoking user (`SUDO_USER` when applicable). Missing Node/npm, cancellation or Skill installation failure leaves the successful YATM installation intact. It does not install Node/npm. A root-only, unresolved-user or noninteractive session receives a manual command to run after logging in as the ordinary agent user:

```shell
DISABLE_TELEMETRY=1 DO_NOT_TRACK=1 \
  npx --yes --registry=https://registry.npmjs.org skills@1.5.0 \
  add /opt/yatm/skills/yatm --global --copy
```

Run this as the user of the selected agent. `npx --yes` allows fetching the pinned tool; Skills still asks which agents to use and confirms installation. The bundled Skill belongs to the installed YATM release and documents its supported CLI commands.

## Preview Helper

The installer offers the optional helper before changing the service. `--with-preview` selects it explicitly; `--without-preview` skips it. Noninteractive installation skips it unless explicitly selected. The helper package must match the main package's version and commit and pass its checksum and capability probe before installation. For an unpublished local candidate, add `--preview-archive /path/to/yatm-preview-linux-amd64-VERSION.tar.gz --preview-checksum /path/to/archive.sha256` to the ordinary install command. A same-version rerun can add the helper later. No helper source or system-wide native libraries are installed. To enable generation afterwards, see [Scan signatures and Previews](jobs.md#scan-signatures-and-previews).

## Reverse Proxy

`listen` is the service's local binding; `domain` is the browser-facing URL used for API
and Library import/export requests. They are already independent. An explicit public URL
includes the scheme and external port when non-default, with no trailing slash:

```yaml
listen: 127.0.0.1:8080
domain: https://example.com
```

Alternatively, `domain: ""` uses root-relative `/services` and `/files` URLs, so browser
requests follow the page's current origin. CLI clients select their address independently
with `--server`. `domain` does not configure TLS, bind a socket or restrict incoming Host
values. YATM is served at the origin root; adding a path such as `/yatm` to `domain`
does not provide subpath deployment support. The [API address contract](../architecture/api.md#browser-endpoint-addresses)
describes how the browser derives its request URLs.

YATM serves its control API and frontend through the configured HTTP endpoint with gRPC support. The existing Nginx deployment example below uses TLS and basic authentication; adapt its certificates, authentication file, host, and upstream to the installation:

```nginx
server {
    listen 443 ssl http2;
    listen [::]:443 ssl http2;
    server_name example.com;
    include includes/ssl.conf;

    proxy_connect_timeout 60;
    proxy_send_timeout 3600;
    proxy_read_timeout 3600;
    send_timeout 3600;
    client_max_body_size 4g;
    proxy_buffer_size 1024k;
    proxy_buffers 4 2048k;
    proxy_busy_buffers_size 2048k;
    http2_max_requests 10000000;

    location / {
        auth_basic "restricted";
        auth_basic_user_file includes/passwd;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_pass http://127.0.0.1:8080;
    }
}
```

See [Library/Volume workflows](library.md) for normal operations.
