# Library and Volumes

These workflows cover Library browsing, organization and search, Volumes on Hard disks, metadata backup and identical-file tools under the [daily-use constraints](index.md#daily-use). [Archive, Restore and Scan](jobs.md) owns those Jobs; the [Location guide](locations.md) owns registered originals and live browsing.

## Browse from the CLI

Use `ls` with a logical Library path or the display name of an existing registered Location:

```shell
yatm-cli ls
yatm-cli ls /Photos/2026
yatm-cli ls library:///Photos/2026
yatm-cli ls location://NAS
yatm-cli ls location://NAS/DCIM
yatm-cli ls /Photos/2026 --query 'name:*.jpg' --limit 20
```

The bare command lists the Library root; `Photos/2026` and `./Photos/2026` also start
there, regardless of the client's working directory. In the Location examples, `NAS`
is the exact, case-sensitive display name on the YATM server selected by `--server`,
and `DCIM` is below its registered root. `location://NAS/` also selects the root.
For duplicate display names, use `yatm-cli ls --location-id ID --path PATH`.

Quote spaces, for example `yatm-cli ls 'location://Home NAS/DCIM'`. A literal Library
path such as `'/Photos/100% ready?#'` can be written as the URI
`'library:///Photos/100%25 ready%3F%23'`; plain paths keep those characters literally.
Names containing a colon are also literal: `yatm-cli ls library:2026` selects the same
directory as `yatm-cli ls /library:2026`.
The [CLI path rules](cli.md#directory-paths) define decoding,
root containment and selector conflicts.

An ordinary listing reads the complete directory. `--query` and Library `--recursive`
use paged Search; `--recursive` can be used without a query expression. Continue a
search with its returned `--cursor`. Existing `--file-id` and
`--location-id`/`--path` selectors remain available without a positional operand.
These positional paths apply only to `ls`; other commands keep their existing syntax.

## Volume on a Hard disk

Configure a Script group (`scripts.volume.groups`) and `scripts.volume.info` in [configuration](../../config.example.yaml); [Hard disks and Script groups](devices.md#hard-disks-and-script-groups) owns the contract. A Volume is the filesystem of a Hard disk, identified by its filesystem UUID:

1. A disk that already has a filesystem needs no preparation. In an Archive's **Choose archive storage**, choose the Hard disk: the dialog identifies it and shows its identity, label, type, serial number, capacity and whether it is registered in the Library, and offers the Script group (the recommended one is preselected) and, for a disk without a record, the name of the new Volume. The publication that adds its first files creates its Library Media, named after the name you give, else the name `scripts.volume.info` suggests (the bundled script suggests the disk's model and serial number, which the dialog shows as the placeholder), else the filesystem identity. `yatm-cli archive write volume append JOB_ID --device DISK [--script-group GROUP] [--name NAME]` does the same. Files already on the disk are neither read nor changed. A disk without a filesystem, or one whose filesystem has no Library record, may instead be formatted: the dialog lists the existing data on the disk that FORMAT would erase, refuses storage-pool, RAID, LVM and LUKS members and registered disks, and asks for the device name to be typed again; `yatm-cli archive write volume format JOB_ID --device DISK --confirm-format DISK` does the same. FORMAT erases the whole disk.
2. A Volume whose Library metadata was deleted is archived to the same way, or recreated by a Media Scan of its disk, without archiving; the files stay unchanged.
3. Archive copies ordinary files to the Volume. HDD supports concurrent random writes; HM-SMR writes sequentially. A formatted disk that joins a [Media series](jobs.md#media-series) instead packs its files into `.yatm/`, one after another.
4. Restore copies selected FileVersions to a locally confirmed Location and chosen subdirectory; target recommendations are not permissions. [Restore](../architecture/restore.md) defines automatic association and collision handling. Choose the Hard disk that holds a pending Volume of the Job.
5. A Media Scan of a Volume reads it and records added, unchanged and moved files in its copies when the read ends. A removed file, and one whose size or modification time changed, becomes a pending difference that **Resolve differences…** or `media resolve-differences` settles; other content behind an unchanged size and time is likely damage and is marked damaged at once. A copy on a [Media series](jobs.md#media-series) member is never pending ([Media Inventory and Integrity](jobs.md#media-inventory-and-integrity)); **Signatures → Read every file** bypasses caches. A Scan whose read stopped records what it read and fails; an unavailable medium or a failed finalization leaves the Library unchanged.
6. Media Delete removes only catalog metadata. A later Archive to the Volume, or a Media Scan of it, creates its record again from the unchanged filesystem. Removing every member of a [Media series](jobs.md#media-series) also deletes the series' scratch files, which no Scan brings back, and a later Scan records each Media outside any series.
7. Renaming a Media of any kind (Media page **Rename Media**, or `yatm-cli media rename ID NAME`) changes only its Library name, which a Media Scan or an Archive sets when it creates the record: a Volume takes the name `scripts.volume.info` suggests, else its identity (the filesystem UUID); a Tape takes the valid `name` that `scripts.tape.info` suggests, else its barcode, and a Disc the valid label that `scripts.disc.info` suggests, else its identity. Nothing is written to the medium: a Disc's burned label and a Tape's barcode stay as they are, and identity and profile are untouched. The name is trimmed, must not be empty and follows the Volume name rule (at most 255 bytes, no `/`).

A Job mounts the disk for its attempt and unmounts it afterwards; a disk that is mounted elsewhere or claimed by another system is refused. A Volume is matched to its record by its filesystem UUID alone: one whose reported type, serial number or label differs from the record is still that record's Media, which keeps its recorded profile. Media List shows no mounted state; a Volume's remaining capacity is its capacity minus its written bytes, as for a Tape. See [Media/I/O](../architecture/media-io.md) for identity, integrity, and capacity guarantees.

## Organization and Search

Tags and notes belong to logical File/directory identity, not content or shared archive copies. Rename, move, and Trash preserve annotations without changing physical files. [Library](../architecture/library.md) defines normalization, limits, versions and cleanup protection.

To fold content that was added under `Unforged` into an organized folder, select it in the Library and choose **Merge into…** (`yatm-cli mv --library --merge-files`): same-name folders merge, and a file whose name is taken there merges into that File, its content becoming a saved version when it differs and its tags, Note and original joining. When both files have an original, both are kept and the moved one takes a numbered name. A merge cannot be undone. An ordinary move gives a taken name the next numbered name instead.

To keep one archived file in two folders, copy it: **Copy** and then **Paste** in either pane, **Copy to…**, or drag with Alt, Option or Ctrl held (`yatm-cli cp --library`). A copy is a new Library File with the name, Note, tags and latest saved version of its source and no original: nothing on disks or Media is read or written, and it restores from the same archived copies. After that the two are independent. Copying a folder copies its tree, merging same-name folders and numbering taken file names; a file the destination already holds under that name with the same content is left alone, so repeating an interrupted copy finishes it. A file without a saved version cannot be copied, since there is nothing to restore: a selection holding one is refused and names it, and inside a copied folder it is left out. The result counts the files left out and already there. The Trash offers no copy, and Location entries are not copied.

Search runs in the active pane and keeps the other pane available for **Locate in Other Pane**. Fields are `name`, `tag`, `note`, `type`, `size`, `mtime`, `location`, and `has`; bare terms match name, Tag, or note. Text in a name or note matches as typed, except that the letters A to Z match in either case. Use `location:<id>` with a positive Location ID; `has:original`, `has:archive` (the current content has a healthy recorded copy; the search checks no Media), `has:unknown` and `has:duplicates` select by content presence; the [Library search contract](../architecture/library.md#annotation-search-and-cleanup) defines them. Adjacent conditions mean AND. Boolean operators, parentheses, and `*`/`?` wildcards use the query parser's native rules. Use decimal bytes and quoted RFC3339 timestamps:

```text
name:report AND (tag:finance OR note:"final")
type:file AND size:>=1048576
mtime:>="2026-01-01T00:00:00Z" AND NOT tag:obsolete
```

## Library Settings

**Settings → Library** holds one default-on preference and the Library backup:

- **Include files without saved versions** affects only Library visibility. Saved-only mode retains editable logical directories and Files with any saved version, including versions whose last copy is lost. Location browsing and duplicate groups are independent.
- **Library data** exports and imports the Library backup.

**Settings → General** holds the browser-local interface language and the **Confirmations** section. **Confirm Delete** controls the browser's move-to-Trash dialog, not the confirmation of a permanent delete from the Library Trash. Server checks always run; a CLI mutation reports its resolved plan under `--dryrun` and writes when the flag is omitted.

Adding a Media's inventory to the Library asks for no confirmation, since adding the same inventory again creates no duplicates while those Files stay under `Unforged`. Confirmations that guard a loss (deleting a Job, removing Media, FORMAT and the like) and one-off consents always appear.

    yatm-cli settings library
    yatm-cli settings library --include-files-without-versions=false
    yatm-cli settings general
    yatm-cli settings general --confirm-remove=false
    yatm-cli ls --file-id 0 --scope saved

The CLI reads the current group before applying supplied fields, so omitted flags preserve other preferences. Startup never silently traverses existing roots. There is no watcher or periodic full scan.

## Compression Settings

**Settings → Compression** holds the file types Compression leaves as is, for every write; they describe file types, not devices.

- **Excluded extensions** are never compressed. The built-in list names already-compressed formats such as `zip`, `jpg` and `mp4`.
- **Only-compress extensions**, when not empty, restrict Compression to those extensions. The built-in list is empty, which allows every extension the excluded list allows.

A file's last extension is compared case-insensitively. An extension in both lists is excluded, and files below 4 KiB are written as is. Enter extensions without a dot, separated by commas or whitespace. **Reset to built-in** returns one list to its built-in value; an empty list that you save stays empty. The lists apply to later Archive writes.

    yatm-cli settings compression
    yatm-cli settings compression --excluded-extensions "jpg,mp4" --reset-only-extensions
    yatm-cli settings compression --only-extensions ""

## Trim

`yatm-cli library trim --positions [--files] [--dryrun]` removes invalid Positions and, with
`--files`, Files with neither an original nor saved history. Review the dry-run report first; saved version history is
kept. A dry run only reads, so it does not wait for other writes; a real Trim removes rows in bounded batches, so other writes proceed between them. The [Trim contract](../architecture/library.md#trim) owns the exact rules.

## Metadata Backup

Export creates a Library metadata backup, including Locations, original links and saved Media encryption keys, not physical content or global preferences. Protect it like the keys it contains. Import replaces the entity types declared by that backup, including Location configuration when present. It preserves global Library/Preview/Job/Device preferences and rolls back on invalid references or unique-key conflicts; review the [backup contract](../architecture/library.md#backup-and-legacy-compatibility) before replacement.

Use `yatm-cli library import --input library.jsonl --dryrun` to validate a downloaded backup without
replacing Library data. The dry run replays the import into a disposable staging database in the Work directory, so it neither
holds the Catalog writer nor changes the Library, and it rejects invalid input with the same error as the real import. Downloads remain streamed on all supported HTTP versions. With an HTTP/1.0
connection, including a proxy's upstream connection, a truncated download can appear successful;
import validation rejects the missing JSONL end record.

Import is a quiesced operator action taken with no Job running. It validates live relationships,
keeps imported registrations immediately usable, and imported facts cannot authorize local retries.
The scratch directories of a [Media series](jobs.md#media-series) belong to no backup. After you import one
that is older than them, the next write to the series removes the parity there that was computed from data the
Library no longer records and computes it again, or fails and names the data shard that this would need and
that is gone.
An import stops and leaves the Library unchanged when its caller goes away before it finishes:
closing or reloading the browser page that started it, interrupting the command, or reaching the
command's `--timeout`.

## Identical Files

Open **Tools → Identical files**, or **Find identical files** from Files. Nothing is queried until **Find** runs in the tool; changing the source or scope clears the results. Library matches current and saved-version content, including transitive relationships. Results use one scrollable grouped list and load visible rows automatically. Select one target and choose **Merge into** to combine the whole group and its version history. The chosen File retains its original; other File identities move to Library Trash and lose their original links while their disk bytes remain. The Locations source searches complete selected Locations; search by name and see each selection as a chip. Choose **Keep this** for one survivor or **Delete** for a selection. Physical removals use each Location's Trash. Completed removals disappear without repeating Find; a changed group needs another explicit Find before Keep or Merge. Click a member for the ordinary right-side Inspector.

**Duplicates in Locations** groups known signatures without automatic full-disk hashing. Expanded pages check members and distinguish confirmed, changed and unavailable entries; unopened ranges remain unchecked. Scan selected ranges to improve coverage. Unknown content does not mean unique content. Duplicate Files keep independent organization, tags and Note.

```shell
yatm-cli identical find --source library
yatm-cli identical find --source locations --root 12 --root 18
yatm-cli identical rows --result <result-id> --from-position 100 --limit 100
yatm-cli identical rows --result <result-id> --sort-key size --from-position 100 --limit 100
yatm-cli identical positions --result <result-id> --file-id <id>
yatm-cli identical close --result <result-id>
yatm-cli identical merge --group <id> --fingerprint <fingerprint> --target-file <id> [--dryrun]
yatm-cli identical keep --source locations --root 12 --root 18 --group <id> --fingerprint <fingerprint> --keep-location 12 --keep-path Photos/image.jpg [--dryrun]
yatm-cli files remove-version --file-id <id> --version-id <id> [--dryrun]
```

`find` returns a `result_id` and row counts; `rows` reads the result from a row position, a group header row carries the `--group` ID and `--fingerprint` that `merge` and `keep` take, and `close` releases the result early. A result expires after 30 minutes idle or a service restart, and then requires a new Find. Reuse the exact source/root scope and current fingerprint for mutations; changed groups require refresh. Keep acts on the whole current group, including members not yet loaded. Version removal deletes the catalog record only; later existing coverage reconciliation can recreate it.
