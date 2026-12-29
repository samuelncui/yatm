# Faster Restores with Auto Read Order

Restoring files scattered across a Tape is usually dominated by positioning, not reading. LTO
records data in wraps that run back and forth along the tape, so files read in recorded
(**Logical**) order can send the drive along the tape length again and again. **Auto** plans the
complete selection on the loaded cartridge before reading, to find an order it predicts to be faster.
It keeps Logical when it cannot predict one or the predicted saving is too small. The order
never changes which files are read or how they are verified.

On one HP LTO-5 drive (Z6ED firmware) reading uncompressed tar, Auto took 47–69% less time to
restore files scattered across wraps or at wrap and band boundaries, and kept Logical when the
selected members were adjacent. The
[research record](../research/tape-read-ordering.md#software-read-ordering) has the measurements, method and limits.
These results are not a guarantee on other drives, compressed media or LTFS. The project has only this
drive, so qualification on other drives, generations or LTFS depends on reports from users with that
hardware; report results or problems in [Issue #14](https://github.com/samuelncui/yatm/issues/14).
Unrecognized inputs keep Logical order rather than failing. Planning stops within
the [Read planning budget](#read-planning-budget) and always keeps a complete order.

## Use Auto

Choose **Read order → Auto** under **Settings → Devices**, or set `readOrder` to
`TAPE_READ_ORDER_AUTO` with `yatm-cli settings devices`. Saving performs no hardware operation. Each Job log reports the
order used and any fallback reason, and **Device details** shows the last prepared read. After a
planned read completes, the Job log repeats the predicted Logical and selected costs
(`estimated_logical_ms`, `estimated_planned_ms`) beside the measured `realized_ms`; the predictions
also include the final rewind/unload, which the measured time does not. Logical
remains the default because Auto has been measured only on the hardware above.

## How Auto Decides

**Read order** applies to each later read attempt on the selected device. **Logical** is the default
and preserves file order; eligible exact seek can still be used. **Auto** evaluates another order
when it can predict what the moves cost, and otherwise keeps Logical and reports the reason in the
Job log. Saving Auto is allowed offline and does not qualify the hardware. The prediction uses the
cartridge's position map, read from the drive or else from the cartridge memory, and the device's
[read parameters](#read-parameters) for the loaded cartridge's density code, else the built-in
initial references, which are not a measurement of your drive. Cartridge memory support has
[documented limits](../research/tape-read-ordering.md#direct-physical-coordinates).

On LTFS, Auto also keeps Logical when the mounted partition map is not the conventional one or when
complete wraps hold very different object counts, as wraps of many small files do. The scores
compare candidate orders and are not a complete ETA.
[Tape read planning](../architecture/read-planning.md) owns what is priced, when another order is
adopted and when a read keeps Logical.

Migrated LTFS tapes do not need a historical XML file. A copy whose record has no extents is read
in the order of the start LTFS reports for it on the mounted filesystem, not planned by cost
([LTFS reads](../architecture/tape-formats.md#ltfs-reads)).

Current **Auto** ordering requires a Tape written without hardware compression. Tar always writes
with drive compression off; files already compressed before Archive are not excluded.
For LTFS, the formatting script decides: the bundled [`format`](../../scripts/tape/format) formats with
`mkltfs --no-compression`. A customized script without that option writes compressed LTFS volumes,
so Auto keeps Logical on them; reformatting is the only way to change an existing volume.

## Read Planning Budget

**Read planning budget (seconds)**
defaults to 300 when blank and accepts positive whole seconds. Planning completes before content
reading; the budget bounds planning and preserves a complete Logical or improved order.
It does not include device preparation or mounting.
Changing these Device settings never changes the current attempt or a cartridge's written profile.

## Read Parameters

**Read parameters** is a table with one row for each LTO generation the drive reads. A read uses the values
of the loaded cartridge's generation; record size and encryption take no part in that choice. Every
generation starts with built-in values, and your own or those of a [Calibration](#calibration) take
their place. While the drive is in use it cannot be asked which generations it reads, so the table
then lists all of them.

**Edit** opens the values of one generation, and **Save** in that dialog stores them at once. Times are
entered in seconds, **Read rate** in MB/s and **Streaming distance** in MB (decimal megabytes; stored as
bytes per second and bytes). An empty field is unknown. A field you do not change keeps its stored value
exactly. Invalid values show their error beside the field and disable **Save**. **Reset to built-in**
fills in the built-in values; **Save** then makes the generation use them again.

With **Read order** set to **Logical**, a read of a tar Tape still uses the values to decide between
reading on and positioning; a read of an LTFS Tape does not use them.

In the Device settings JSON, `read_parameters` holds the device's own sets, at most one per density
code, and `settings devices` lists the built-in ones as `builtin_read_parameters`; a replacement may
include those unchanged, and the server ignores them.
A set takes precedence even when incomplete, so a partial set can retain Logical order. Leave unknown
values empty; do not fill them with zero to make a complete set. In the stored set (and the CLI's
JSON), time values use seconds, rates use bytes per second, and `streaming_bytes` uses a decimal
string to preserve unsigned 64-bit values. The source reference is free text that describes the
measurement conditions.
The form labels these values **Fixed positioning time** (`base_seconds`), **Seek time for one
complete span** (`seek_seconds_per_wrap`), **Added time when arriving against the wrap direction**
(`approach_reversal_seconds`), **Streaming distance** (`streaming_bytes`), **Read rate**
(`bytes_per_second`), **Filemark overhead** (`filemark_overhead_seconds`), **Fixed time**,
**Full-span time** and **LTFS unmount time** under Rewind and unload (`fixed_seconds`,
`full_span_seconds`, `ltfs_unmount_seconds`) and **Nominal wraps** (`nominal_wraps`).
Every value is nonnegative. `seek_seconds_per_wrap` is the time to move one complete longitudinal
tape span at seek speed, not the time to read all data in a wrap. The
[cost model](../architecture/read-planning.md#cost-model) owns how these values price a move and a
read.
Deriving geometry from a live wrap report requires
an explicit nominal wrap count and assumes four equal bands with alternating wrap directions; without
it the read keeps Logical order. Validate the applicable layout
and measurements for the actual device. The final partial wrap retains its real end of data.
The optional `completion` object describes normal unload with `full_span_seconds` and
`fixed_seconds`; LTFS completion adds `ltfs_unmount_seconds` for the unmount script and YATM's
finalization, and tar ignores it. The full span is one physical tape length, independent of the serpentine
logical block count. Omitted values remain unknown; LOCATE timings do not fill them automatically.

## Calibration

A **Calibration** Job measures a drive's positioning times on one cartridge and stores them as
that device's read parameters for the cartridge's recorded density. It names only the device; the
Job loads the cartridge. It runs on one of two cartridges:

- Any cartridge with two full wraps of data (about 37 GB on LTO-5; a failed run states the amount
  for the loaded cartridge), whether or not the Library knows it, tar or LTFS. The data must be evenly
  distributed: the Job compares the full wraps right after it loads the cartridge, and refuses the
  cartridge without a measurement when they differ. A cartridge with many small files on LTFS, or one the
  drive rewrote parts of while writing, can be refused; use a different cartridge or write test data.
  Start it with `yatm-cli calibration create --device <configured device>`.
  The Job reads no files, changes no data and runs no Tape script, so the cartridge's encryption
  key is not needed. It converts wraps to bytes with the nominal native capacity of the
  cartridge's recorded density (1.5 TB over 80 wraps on LTO-5), which was 2.7% below the measured
  wrap on the LTO-5 test cartridge; the times themselves are measured. It works in the partition
  that holds the most wraps: the only partition of a tar cartridge, the data partition of an LTFS
  one, which it positions in without mounting LTFS. On the LTO-5 test drive an LTFS cartridge gave the
  same terms as a tar one, within 0.15 s per span.
- A spare cartridge: `yatm-cli calibration create --device <configured device> --write-test-data`.
  **This overwrites the cartridge from the beginning of tape. Never use it on a cartridge that holds
  data you need.** The Job does not look at what the cartridge holds; it only refuses a cartridge
  whose barcode is registered as Media in the Library, as FORMAT does; turn the option off to
  calibrate on that Media instead. The refusal comes after the
  Job has loaded the cartridge, because only a loaded cartridge reports its barcode; nothing is
  written and the cartridge stays loaded. It writes zero records with
  drive compression off and 512 KiB records until the drive reports wraps 0 and 1 complete,
  then calibrates on them. Afterwards the cartridge holds that test data and is no longer blank.
  To use it again, initialize it with FORMAT as described in
  [Load Tape for Archive](devices.md#load-tape-for-archive).

In the web interface, open **Settings → Devices**, choose the device, expand **Read parameters** and
select **Calibrate…**. The dialog identifies the loaded cartridge as **Check Tape** does. Without
**Write test data** it calibrates on whatever the cartridge holds. **Write test data** shows the overwrite warning and is unavailable for a registered cartridge. It requires typing the cartridge's barcode, as
FORMAT does, or, for a cartridge without a readable barcode such as a new one, ticking **Overwrite
the cartridge in** followed by the device name. **Start calibration** creates the Job and opens its
page, which shows the measured moves, the elapsed time and, once fitted, the parameters with a link
back to **Read parameters**; opening or cancelling the dialog creates nothing.

From the CLI, follow either with `yatm-cli job wait` and `yatm-cli job progress`. The Job waits for the drive like
any other Media step, loads the cartridge, so one an earlier step ejected need not be reinserted, and then moves the tape through a fixed sequence of about 22 LOCATEs in wraps
0 and 1. It takes about nine minutes on LTO-5, including the final unload, plus the time to write
the test data when requested.
Progress lists each measured move as it completes. At the end it fits the positioning and reading
terms, unloads the cartridge, timing the unload for the completion terms, and replaces the device's
set for that density code (or adds one) in **Read parameters**, with source reference
`Calibration Job <id>`. Times are stored rounded to a hundredth of a second,
the read rate to a whole byte per second and the streaming distance to a whole byte. The geometry and LTFS unmount time come from the
built-in values for that density, so the stored set is complete on its own.

The result applies to that device and density code only; after you replace the drive, calibrate again. Edit it or use **Reset to built-in** like
any other set. Deleting the Job keeps the stored set. If the positioning times are too irregular
for the read planner's model, the Job fails and leaves Device settings unchanged; so does any other
failure or cancellation, which also unloads the cartridge unless it was the wrong cartridge (a
different barcode, or a registered one for test data). There is no retry: create a new
Calibration.

## Last Prepared Read

Device details show **Last prepared read** with its timestamp, Job, Media, parameter/position sources,
applicability and available validation errors. It is historical preparation information, not the
currently loaded cartridge or the final read order selected by planning. It remains available while the
drive is busy; after a service restart it is absent until another read is prepared.
