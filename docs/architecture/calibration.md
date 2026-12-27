# Calibration

What the Calibration Job kind decides: the measurement sequence of one drive, the fit and the read parameters it stores. [Jobs](jobs.md) owns the lifecycle every kind shares; [Tape read planning](read-planning.md) owns how a stored set is used.

[CalibrationJobService](../../entity/job_calibration.proto) owns the CALIBRATION kind and its
[runner](../../internal/executor/calibration/runner.go). The specification names the device and
whether to write test data first (`write_test_data`). Create validates it, builds the
bundle (the frozen specification, the fitted parameters, with the measured moves appended to `moves.jsonl` in the Job directory as protojson lines; a last line cut short by a crash is skipped when read) and runs the
Job's only attempt at once, like a Volume Scan: `PREPARING` to `COMPLETED`, or `FAILED` with its
reason. There is no `READY` state, Media step, GetCreation or retry. The Job's target name is the
device.

1. `PREPARING_MEDIA`: take the drive's attempt lease through the Executor (`QUEUED` while waiting)
   and open the native SG path tar uses, loading the cartridge first as tar work does; LTFS is never
   mounted and no Tape script runs.
   - Without `write_test_data`, consult neither the Library nor the cartridge's contents. For
     another partition than zero the Job first locates its beginning, where the sequence starts.
   - With `write_test_data`, identify the cartridge through the configured `scripts.tape.info` script before
     the drive is opened, and refuse a cartridge whose identity is registered Media (FORMAT's check)
     or that cannot be identified; examine nothing else. FORMAT's preparation and initialization establish a
     single partition at the beginning of tape, then zero records with drive compression off and
     the default tar record policy overwrite it. After each 4 GiB the stream is synchronized, the
     descriptor is reopened and the drive's wrap report is read; writing continues at the reported
     end of data until it shows wraps 0 and 1 complete. No Media is created, no barcode is
     written, and nothing erases or reformats the cartridge afterwards.

   The position source is the wrap endpoint map read planning uses; the recorded density must be
   reported and have built-in geometry. The Job works in the partition holding the most wraps
   (partition zero of a tar cartridge, the data partition of an LTFS one), whose wraps must be
   contiguous and begin on a forward wrap; its first two wraps must be complete, or the Job fails
   stating the bytes two wraps need on this cartridge. Every full wrap of the partition must also hold
   its data evenly by the [rule read planning uses](read-planning.md#wrap-evenness), with and without
   `write_test_data`: the sequence places its targets by interpolation, which an uneven wrap misplaces.
   Otherwise the Job fails before the first timed LOCATE. The Job log records the cartridge's barcode,
   when it has one, and the logical objects of every full wrap. Two full wraps that are short by the
   same amount, and data uneven only inside a wrap, pass this check and can fail the fit.
2. `CALIBRATING`: run the fixed [sequence](../../internal/executor/calibration/sequence.go). Each
   target wrap and span fraction becomes a logical object by linear interpolation inside that
   wrap's endpoint interval (wrap 0 forward, wrap 1 reverse); one LOCATE is timed on a monotonic
   clock and READ POSITION must then equal the target. A move under 0.3 seconds did not move the
   tape, which the sequence never expects, and fails the Job. Each move except the first, which
   leaves the load point, is persisted as it completes; cancellation is honoured between moves.
3. Fit the terms as [Fit and Stored Parameters](#fit-and-stored-parameters) describes; moves that do not fit the model fail the Job. The streaming distance and read
   rate are measured in spans and converted to bytes with the recorded density's nominal native
   capacity per wrap from the [table of LTO formats](tape.md#lto-formats).
   Every failure message says what the operator can do next.
4. Unload through the tar finish path and time the unload. A failure or cancellation after the
   load also unloads, untimed, as failed tar work does; a registered cartridge refused for test
   data stays loaded.
5. Replace the Device settings set with the same density code for this device, or add one, through
   the settings group's validated save, then complete the Job. The Job log records each move, the
   fitted terms and the largest residual.

Deleting the Job removes only its bundle; stored parameters stay.

## Fit and Stored Parameters

The Job measures the set for one drive and recorded density. Its fixed sequence
times at least 21 fitted LOCATEs in wraps 0 and 1 of a tar Media or written test data: same-half forward moves,
backward moves, forward probes that bisect the streaming distance and wrap changes, the fixed
sequence the [research](../research/tape-read-ordering.md#locate-time-shape-and-a-fixed-calibration-sequence)
measured. A least-squares fit yields the base, seek and approach-reversal terms, the reading time
of one span and the streaming distance. The fit fails, and Device settings stay unchanged, when no
move streamed, when fewer than two same-half LOCATEs were observed, when their slope differs from
the streaming reading speed by more than 10%, when a term is negative or unidentified, or when any
move misses the fit by more than 3 seconds.

The stored set applies to the drive's reported serial and the cartridge's recorded density. Its
positioning terms come from the fit; `streaming_bytes` is the streaming distance times the bytes in
wrap 0 (its logical objects times the Media's record bytes) and `bytes_per_second` is those bytes
over the reading time of one span. `completion.full_span_seconds` is the fitted seek time of one
span, and `completion.fixed_seconds` is the timed unload minus that seek time times the final span
fraction, not below zero. Geometry and `ltfs_unmount_seconds` are copied from the built-in values
for the density, so the set is complete on its own. Seconds are rounded to 0.01 and bytes to whole
numbers; `source_reference` names the Job.
