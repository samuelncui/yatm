# Archive, Restore and Scan

Run the three kinds of Job: copy files to Media, restore saved versions to a Location, and observe
files or Media to publish content facts, inventory and integrity results. Loading a Tape for these
Jobs is described in [Devices and Tape operations](devices.md).

## Archive and Restore

Archive and Scan with Preview accept Library selections or live Location entries without prior content analysis. Accumulate Archive files/directories across folders in the Chonky waitlist. A Library File without an original association has no Add to Archive action; a directory can be added without checking its descendants. The dialog requests no estimate; creation submits directly and the Job's preparation reports its counts. For Library selections, preparation skips Files without original associations and counts the rest; live Location selections count their observed ordinary files. Preparation requires at least one eligible regular File. Expansion is bounded, overlap is deduplicated, and unknown sizes are reported separately by the Job. Archive preparation establishes File identities and freezes Library-relative archive targets without reading file content; the copy to Media reads each file once and records its content. Physical selection does not imply mirrored archive paths.

    yatm-cli archive create --location 2:photos --location 3:reports
    yatm-cli archive create --file-id 42 --file-id 43
    yatm-cli files versions 42
    yatm-cli restore create 17 18 --target-location 3 --directory recovered

Preparation alone is not Archive completion. Choose Media on the resulting Job to copy and verify. An original that is missing, cannot be read by then, or changes its size before its copy ends, as a log in use does, stays pending while the other files are written, and the Job names the first such file. The same holds for a file whose extended attributes are larger than the filesystem of the Media allows: 4 KiB for each on LTFS, and about one block, usually 4 KiB, for all of a file on ext4. A tar Tape stores such a file. Another duplicate File never takes the place of an original. Preview failure does not undo analysis or archival.

Restore selects FileVersions and permits confirmed authorized destinations without previous analysis. The browser chooser lists Preferred Locations, starts from the destination of the most recently created Restore and revalidates it; it does not collect browsed files. The [Restore contract](../architecture/restore.md) owns candidates, frozen paths, collisions, actual-content verification and automatic association. Existing originals are never displaced; ignored outputs stay unlinked. Explicit damaged-copy recovery never labels mismatched bytes as a verified version.

## Target Media Count

An Archive's optional **Target Media count** N archives only content held by fewer than N Media.
The count is the number of different Media holding a usable copy of the same content, from any Job;
several copies on one Media count once, and damaged or missing copies do not count. Leave it empty
to archive every selected file.

Only content whose current state is already known and confirmed is skipped. Preparation never reads
a file to find out, so a new or changed file, or one whose content was never analyzed, is always
archived. Preparation leaves out files already on N or more Media; if that leaves nothing, it fails
and says so. While writing, a file is also skipped when the chosen Media already holds its content,
including a copy this Job just wrote there, or when the copies written so far reach N. A skipped file
is finished: it is not written to a later Media. The Job shows both skip counts. Before creating
it, `yatm-cli archive estimate --target-media N` reports how many selected files already reach N;
the browser dialog requests no estimate.

N=1 archives only content that is not archived yet, such as newly added files. One Job may add
more than one Media for some content, for example when duplicate files land on two Tapes. To give
content a second copy, archive the same selection again with N=2 and write it to a different Tape;
**Recreate** opens the earlier Job's form with its selections and choices, where N can be changed
before submitting.

    yatm-cli archive estimate --file-id 42 --target-media 2
    yatm-cli archive create --file-id 42 --target-media 2

## Media Series

A Media series lets a set of Media protect each other: each new member also carries parity shards of the
members before it, so that with the default 4+2 any two of six Media in a row can be lost. Files on a
member are restored like those on any other Media, and those of a lost one are [rebuilt from the
others](#restore-from-a-media-series). A series does not replace a copy in another place.

Before the first member, set the two scratch directories in `config.yaml` and restart the service:

    paths:
      data_shard_scratch: /srv/scratch
      parity_shard_scratch: /srv/scratch

They must exist, may be one directory, as here, or two on separate disks, and need a lot of space: about
3.25 TB in one directory for a 4+2 series of LTO-5 Tapes, for as long as the series is open. The
[table of scratch sizes](../architecture/media-series.md#scratch-directories) has other k+m and two separate
directories, and the form that creates a series shows the space its own values need. They hold the
archived data unencrypted. Choose places outside the installation directory, because a backup or an upgrade
copies all of that.

In **Choose archive storage**, a new Media of any kind (FORMAT) has a **Media series** field. It starts
with the series of the Media this Job wrote last, or with the open series written most recently; clear
it to write an ordinary Media, or use **Create…** for a new series, whose estimated capacity should be
that of the Media you will use. The form takes it in GiB, about 1396 for a 1.5 TB LTO-5 Tape, and the command line in
bytes. **Create…** in **Library → Media series** creates one ahead of time. Then:

- Starting a member seals the one before it, which takes no more data after that. To fill a Tape or
  Volume member first, choose APPEND for it instead; a series needs no choice there. A Disc is closed
  after its burn and cannot be continued.
- A new member needs the parity of the one before it, which the server computes while that one is still
  written, as far as the scratch disks have time beside the write; an SSD or a disk of their own helps. When
  it is not ready, the Job shows **Waiting for parity** with the remaining time, up to an hour for an LTO-5
  Tape. It uses no device meanwhile and can be canceled; the computation goes on.
- One Job writes to a series at a time. Another one stops at once and names the Job that writes.
- A member stays in the series even when no file was written to it, because it already holds parity.
  Choose APPEND to write to it, unless it is a Disc.
- A file larger than the space for data on a member, four shards for 4+2, cannot be archived to the
  series. The Job names it; archive it to a Media outside the series.
- The Job log warns when a Media differs from the others in kind, encryption or capacity. It is written
  all the same.

Losing or deleting a member does not end the series: **Remove from Library** on one member marks it lost,
and the next Media follows it. If the Media turns up again, run a Media Scan of it: the mark goes away,
and what the Scan reads well can be used again. Removing every member at once cannot be undone: it also
deletes the series' scratch files, which the newest members depend on, and a later Media Scan records each
Media outside any series. Keep the scratch directories until the series is closed; the newest members are
protected only by what is in them. The series' page and the Media page show how many parity shards on a
member are damaged, missing or unreadable, as a Media Scan found or because the member is lost. **Parity on
Media** counts the damaged ones like the others, but none on a lost member.

    yatm-cli media series create --name Yearly --capacity-bytes 1500000000000
    yatm-cli archive write tape format JOB_ID --device /dev/nst0 --barcode ABC123 \
      --confirm-format ABC123 --series SERIES_ID

### Change the Scratch Directories

The files of an open series stay where they were written, so move them when you change a directory:

1. Stop the service.
2. Move the `series-<id>` directories from each old directory to the new one, and from the old
   parity-shard directory also the `restore-<id>` directories of unfinished Restores. When one directory
   becomes two, the `data-…` files of a series go to the data-shard one and its `parity-…` files to the
   parity-shard one; when two become one, the two directories of a series merge.
3. Change the paths in `config.yaml` and start the service.

The service does not find files left behind, and the newest members of an open series are protected only
by them.

### Close a Series

Closing writes the parity that no member carries yet to m more Media, two for 4+2, protects the last
members with it and frees the scratch directories. It is optional. Choose **Close a Media series…** in
the Archive list, or **Close the series…** on the series' page, and prepare the Job; it takes no files.
Then choose a new Media for it, of any kind, once for each closing Media. The Job computes what is
missing first, shown as **Computing parity**.

Until the first closing Media is started you can still add members. Starting it computes the parity of
the last members without further data, and the series then accepts no more data, even when that write is
canceled or fails. Only when it leaves none of that parity behind can the series still take a member: in a
series with k = 1, or when the service stops or the computation fails before the first of it is complete.
Nothing is lost then. If you delete the Job halfway, create it again: the new one continues with what is
missing.

    yatm-cli archive create --close-series SERIES_ID
    yatm-cli archive write tape format JOB_ID --device /dev/nst0 --barcode END001 --confirm-format END001

## Restore Saved Versions

Add files or directories from multiple folders to the Restore waitlist. Ordinary
selections follow **Latest saved version**, or **At or before** a local date/time
chosen in the Restore dialog's application-owned calendar. Double-click a regular waitlist entry or use **Change version**
to choose explicit content. Custom versions remain selected when the global time
changes; **Apply current policy to all** returns them to automatic selection.

A file with no saved version, such as one an Archive never finished writing, is left out
of the Restore: the Job log names each one.
Files without a matching dated version remain in the waitlist. Change the cutoff,
choose an explicit version, remove the entry, or tick **Skip items with no version matching this policy** (it needs a date)
before creating; without it, preparation fails and the Job card names the cause. A version with no usable copy that its [Media series](#restore-from-a-media-series)
cannot replace remains an error; skipping a date mismatch never substitutes newer content or bypasses a copy failure. Selecting a
date chooses recorded file content, not a historical directory snapshot. Older
metadata may retain only first/last archive dates, not every intermediate save.

The CLI uses RFC3339 with an explicit timezone; the cutoff is inclusive:

```shell
yatm-cli restore estimate --file-id 12 --before '2026-09-01T23:59:59+08:00'
yatm-cli restore create --file-id 12 --before '2026-09-01T23:59:59+08:00' --skip-unmatched-versions --target-location 7
yatm-cli restore create 42 --file-id 12 --before '2026-09-01T23:59:59+08:00' --target-location 7
```

The last example pins version 42 for its File while other Files under selection
12 follow the cutoff. Omit `--skip-unmatched-versions` to keep missing time matches
blocking. Creation prepares a frozen Job; later waitlist/policy changes do not
change that Job's selected content. [Restore execution](../architecture/restore.md)
owns output and retry rules.

A restored file has a setuid or setgid bit only if the copy it came from has it, as a Volume's can, so after a
Restore from a Tape set these bits again yourself; the Job log names each file that lacks one.

A restored file that the Library cannot link, for example because a Scan linked it to another File before the
Restore ended, stays pending with the reason, and the other files complete. Remove the cause and load the
same Media again; the file itself is not read again.

A Restore leaves the files it wrote last to the operating system to write to the disk. If the power fails or
the system crashes during a Restore or within about a minute of its end, files written just before can lack
their content although the Job counts them as restored, also after you continue it. A Scan of their Location
with **Read every file** and **View results only** lists them as changed. Delete them in YATM, which also
removes their original link, and restore them again. A file that had no result yet and holds other content now
stays pending with that reason; remove it and load the same Media again.

## Restore from a Media Series

When no copy of a version can be used, because the copies are damaged, missing or unreadable or their
Media is lost, Restore gets the file from the [Media series](../architecture/media-series.md) of one of
those copies without being told to. It reads the raw copy that is still in the scratch directory, which
needs no Media at all, or rebuilds the file from other members. The Job lists the Media it needs like
any other, and says how many files each one helps to rebuild. With the default 4+2 series, one file
takes four of the other members and all files of one lost member take six; load them in any order. Each
load adds its part to intermediate results in the parity-shard scratch directory, which therefore needs as
much free space as the files being rebuilt; a load that does not fit is refused with the bytes needed and
free.

A copy or parity shard that turns out bad during a Restore is recorded, and when the operation ends the
Job looks for other sources and lists the Media they need. A file is checked against its saved content
in the end. When no combination is left, creating the Restore fails and names the version; in a Job that
is already running, the file ends as **Not restored** with the reason and the other files go on.
**Allow damaged copies** is used only after that.

When you mark a Media lost that a prepared Job still lists, the Job replaces it in the same way at the end
of its next operation. If no other Media is left to load, `yatm-cli restore run without-media JOB_ID` does it.
A file that nothing else gives ends as **Not restored**, so scan a Media that turned up again first.

Files that need no Media are restored when preparation or a Media operation ends. If they fail there, for
example because the destination is full, use **Restore without Media** on the Job, or
`yatm-cli restore run without-media JOB_ID`, once the cause is gone.

## Scan

Use **Scan** for selected files, directories, a Location or Media. Choose the signature policy and result handling independently; Preview is an optional stage of the same Job. Refresh only reads the current directory.

    yatm-cli scan create --location-id 2 --path photos --signature fill-missing --result originals
    yatm-cli job wait 9 --wait-timeout 2m
    yatm-cli scan results 9 --limit 100

`--signature known-only` reuses applicable facts or cache entries without hashing on a miss; `fill-missing` reads unknown or changed files; `force-read` reads every selected ordinary file. `--result report` leaves Library facts unchanged, while `originals` publishes successful original observations. `--preview-policy missing-only` generates missing derivatives; `regenerate-all` also replaces existing ones, and `none` disables generation. Without a usable content identity, known-only skips Preview rather than hashing implicitly. See [Scan policies and publication boundaries](../architecture/scan.md#reads-and-publication).

`analyze create` and `preview create` are convenient presets for this same Scan service and Job kind, not separate runners. `analyze create --mode basic/incremental/force` selects known-only/fill-missing/force-read and publishes originals; `preview create` publishes originals with Preview enabled. Use `scan create --help` for the full combination of controls.

Jobs continue after navigation. A file the Scan cannot read (missing, permission denied, an I/O error such as a damaged disk block, or a size that changed before the read ended, as that of a log in use does) is listed as Missing or Unreadable in Scan results with its error and counted in the Job's progress; the Scan continues, publishes the other files and leaves that file's Library record as it was. Any other failure stops Scan at that Location and leaves its prior records intact; earlier fully published Locations remain committed. A failed or cancelled preparation is terminal, and so is one that the end of the service interrupted, as a power loss does: the Job is Failed after the next start. Create and explicitly submit a new Scan to read the complete selection again; the earlier Job can be retained with its evidence. A Scan is neither a filesystem snapshot nor a durable archive.

## Scan Signatures and Previews

Preview generation is an optional Scan stage. Archive can request a companion Scan, which starts once every file is archived and reuses the content the copies read. Scan keeps source/range, Results and Previews visible; Advanced holds signature acquisition, the signature cache choice and optional archived-copy counting. Its summary explains the effective choices. Signature policy selects cache-only reuse, filling missing content facts, or uncached reads. Preview policy independently selects no generation, missing-only generation, or regeneration of every eligible bundle. Cache-only misses are skipped rather than hashed; choose reading missing facts when new files need Previews. Known-only can still read known content for decoding. Results-only avoids catalog publication but still performs requested reads and Preview writes. Comparison reports recorded archived copies, not fresh health checks. Existing Preview metadata is read independently with `preview get`. See [Preview](../architecture/preview.md) for bundle ownership and [transfer integrity](../architecture/media-io.md#transfer-and-integrity) for cache versus verification guarantees.

The signature cache is the `user.acp.signature` extended attribute that Archive and Scan write onto each Linux original after reading it, keyed by its size and modification time. It changes no file content or other metadata. On a read-only source or a filesystem without user xattrs the write fails with a logged warning and the Job continues.

Each Archive and Scan decides whether it writes the signature cache. The Archive dialog's **Advanced** section and the Scan form's **Advanced** section hold **Write signature cache**; it starts from the most recently created Job of the same type, in any browser or from the CLI, or on when there is none, and Recreate keeps the original Job's choice. Off still reads an existing cache where the signature policy reuses it, but writes none onto archived copies on a Volume or LTFS Tape, including through an Archive's companion Scan, except that a compressed copy's marker always holds the hashes of both its stored bytes and its content. From the CLI, `--no-signature-cache` on `archive create`, `scan create`, `scan media`, `analyze create` and `preview create` turns it off; omitting the flag writes the cache. Known-only Scans and Scans of a Tape or Disc never write it. The Archive dialog also starts its Preview options from the last submitted Archive. Restore chooses the two sides separately in its **Advanced** section, under the same last-choice and Recreate rule: **Write signature cache onto Media** covers the Volume files it reads, and **Write signature cache onto restored files** covers its output; both start on. A Restore from an LTFS or tar Tape or from a Disc never changes the Media, whatever the Media choice. From the CLI, `restore create` takes `--no-source-signature-cache` and `--no-target-signature-cache`.

Installing the helper does not enable generation. In **Settings → Preview**, enable generation, choose Image or Video and edit the corresponding extensions and output options. Shared controls set concurrent files, timeout, input-pixel limit and an optional helper command override. Disabled controls preserve their values. Existing Preview assets remain accessible when generation is disabled or the helper is absent. Check installation independently with `yatm-cli preview capabilities`.

## Media Inventory and Integrity

- A Media Scan names a device: `scan media --device <device>` for a Tape or Disc drive, or for a Hard disk by its `/dev/disk/by-id` path. Load the medium first: the Scan reads whatever the device holds when it gets the device, and identifies it by its barcode or filesystem UUID. The CLI never chooses or formats a device.
- A Tape or Disc is always read completely, which also checks every recorded copy. A Volume reuses valid signature cache entries unless you pass `--force-rehash`; `--signature known-only` reads nothing else.
- A tar Tape, and a member of a Media series, is read once, front to back: listing its files also reads their content, so until the listing ends the Job reports indexing. For a recorded Media it shows the bytes read out of those recorded on the Media, with the speed and the remaining time; a Media that holds more than its record stays at 100% until the listing ends. A Media without a record shows only the files and bytes found so far. A member's parity area is read before the files, without a percentage.
- When the read ends, the Scan classifies every file as new, unchanged, likely damage, content changed, unreadable, gone or moved, and records the result in the Media's copies itself; it never adds Library files. A medium without a Library record gets one. [Scan](../architecture/scan.md#media-scans) owns what puts a file in each class and what it does to the copy.
- Changed and gone copies keep their records. A Tape or Disc copy is marked damaged or missing; on a Volume, some wait as pending differences for you to decide, for example whether a change is your own edit. List them with `media positions ID --health pending-changed --health pending-vanished` and resolve them per Media with `media resolve-differences ID --changed take-current|mark-damaged --vanished remove|mark-missing`; a kind you leave out stays pending. A pending copy is neither restored from nor counted toward a Target Media count until you resolve it.
- A listing skips an entry it cannot read because of an I/O error and goes on; such a Scan completes with an incomplete result. A device error, ten I/O failures in a row or a cancellation stop the read; the Scan still records what it read and then fails with the cause. `scan progress` reports `incomplete` and `unread_count` (0 when no recorded copy was left unread, as on a medium without a record), `scan results` lists each skipped entry, and the one where the read stopped, as Not read with the error as its detail, and the Job log has the cause. The copies it did not reach keep their records. Files it did not read are never added.
- Damage never replaces a recorded signature unless you take a pending difference's current content. See [historical checks and Media health](../architecture/library.md#copy-health). Unknown archives on recorded Media still require explicit **Add to Library**.

## Job Execution Settings

**Settings → Jobs** holds the pipeline limits that every new Archive, Restore and Scan attempt reads
when it starts: manifest batch, queued reads, queued results, results per update and the update
interval. Queue limits count items, not bytes or memory.

The same page sets **Disk turn**, how much one file reads or writes on a disk before another file's
turn, and **Buffer memory**, the memory for file content of one running operation. Every running
operation may hold up to that much at the same time, so lower it on a server with little memory.

A running attempt keeps the limits it started with. From the CLI, read the group with `yatm-cli settings
job`. `--execution-json FILE` replaces the pipeline limits, Disk turn and Buffer memory together, so the
file holds every one of these fields. The [execution settings contract](../architecture/settings.md#execution-settings)
lists the defaults and valid ranges.

