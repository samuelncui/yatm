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
before creating; without it, preparation fails and the Job card names the cause. A version with no usable copy remains an error; skipping a date
mismatch never substitutes newer content or bypasses a copy failure. Selecting a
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
- A tar Tape is read once, front to back: listing its files also reads their content, so until the listing ends the Job reports indexing. For a recorded Media it shows the bytes read out of those recorded on the Media, with the speed and the remaining time; a Media that holds more than its record stays at 100% until the listing ends. A Media without a record shows only the files and bytes found so far.
- When the read ends, the Scan classifies every file as new, unchanged, likely damage, content changed, unreadable, gone or moved, and records the result in the Media's copies itself; it never adds Library files. A file whose content is unchanged counts as unchanged even when its permissions or modification time changed, and its copy records them. A medium without a Library record gets one.
- On a Tape or Disc, changed copies become damaged and gone copies missing, keeping their records. On a Volume, likely damage (other content behind the same size and modification time) becomes damaged, and other changed or gone copies become pending differences that keep their records. List them with `media positions ID --health pending-changed --health pending-vanished` and resolve them per Media with `media resolve-differences ID --changed take-current|mark-damaged --vanished remove|mark-missing`; a kind you leave out stays pending. A pending copy is neither restored from nor counted toward a Target Media count until you resolve it.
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

