# Tape Read Planning

How Tape reads choose an order: Logical and Auto read order, the planner, the [cost model](#cost-model), the use of a position map and the tar and LTFS planning. [Tape formats](tape-formats.md) own cartridge formats and locators, [Settings](settings.md#read-parameters) which saved read parameters apply to a device, and [Tape](tape.md#position-maps) how a drive's position maps are derived.

## Software Read Ordering

The Device's LOGICAL/AUTO preference and parameters are frozen at admission and reach the
[LTFS](../../internal/media/ltfs_backend.go) and [tar](../../internal/media/tar_backend.go) Backends as the
Attempt's Tape settings, with the hook that publishes the prepared-read record. LOGICAL retains the
manifest order, eligible member seek and the same per-member cost decisions as AUTO. AUTO plans
all selected pending reads on the loaded Media after identification and Session preparation, before
feeding the transfer engine. Verified local Restore outputs are excluded first. Other cartridges and explicit Media
attempts get their own plan; Library edits do not retarget a Job's frozen content or locators.
A Media Scan plans, after its inventory walk, the content read of what the walk left unread; a Location
Scan keeps its enumeration/read flow. `read_batch` controls delivery to the transfer engine,
not optimization scope. Native source paths remain native transfer inputs.
Native paths can still supply Media extents for planning.

LTFS plans with the extents frozen with the selection. A copy whose record has none, such as a
migrated LTFS copy, and every file a Media Scan lists while reading, because LTFS captures its Index only at unmount, has no ranges to price; it is ordered by
the start the mounted LTFS reports for it ([LTFS reads](tape-formats.md#ltfs-reads)), never by its path. A
Restore whose loaded Media still has such a pending copy with content sorts all of that Media's pending copies by
the order key of their first block, the recorded key or the one built in the same form from the
reported start, in a disposable SQLite index under `Work/temporary`. It reads them in that LOGICAL
order, records the reason in the Device read-optimization status and the read-order log, and
makes no cost plan. A Media Scan's LOGICAL order is the storage order its listing recorded; AUTO
keeps it because the listed files have no ranges. No Job or Library locator is rewritten, and the transfer engine
still receives the original native paths. Extents must fit the declared file length; sparse holes
remain valid.

The [planner](../../internal/media/readplan/plan.go) orders one complete selection in a disposable
SQLite index under `Work/temporary`; Job and Library locators are never rewritten and the engine receives the
original sources. Providers must quote every member transition, a certified incoming-independent exit
state, spatial neighbourhood coordinates and the terminal action. The search starts from the complete
LOGICAL route and keeps only a lower complete-route estimate that covers every member exactly once;
it is a heuristic, not a proof of optimality, and its steps are deterministic, but where it stops
depends on elapsed time (the payback stop and the budget below), so the same selection can end on a
different route on a faster or slower host. The best route is adopted only when its
predicted saving over LOGICAL is at least one `base_seconds` of the applied parameters, the fixed
cost every LOCATE pays, and never less than the built-in `base_seconds`, so a configured
value of zero cannot remove the floor: a smaller saving removes less than one LOCATE and lies within
the route estimate's accumulated per-move error, so LOGICAL is kept and the reason states both values. A
candidate move whose cost is unknown is
skipped; LOGICAL is kept with a recorded reason when a member's range, exit state or spatial
coordinate is unknown, when the current route cannot be priced, or when no lower route is found.

The total includes the prepared initial position to the first file, complete target reads, each
later transition and the provider's terminal action from the forecast exit. Tar preparation rewinds, which leaves the counted host-next address at Tape file 0's first object; its terminal action is
synchronous unload, priced as fixed work plus the physical longitudinal fraction times full-span
rewind time. Missing completion parameters keep LOGICAL. LTFS delegates completion to the configured
unmount adapter and prices the same rewind/unload from the final forecast position plus
`ltfs_unmount_seconds` (absent is zero) for the adapter and Session finalization, assuming
completion does not rewrite the Index; an adapter-caused Index rewrite lies outside this estimate. The assumption changes neither mount scripts nor write protection. Scores are
route-comparison estimates, not elapsed-time guarantees. A provider with an unknown initial position
fixes the first LOGICAL file and compares only the remainder; otherwise an unknown origin keeps LOGICAL.

One planning budget covers indexing and search: `read_planning_seconds`, whose default and validation the [Device settings](settings.md#device-settings) own. Within it, planning also has to pay for itself: planning precedes
every read, and search returns diminish, so after each search round the planner stops once the time
spent since planning began exceeds the predicted saving achieved so far and keeps that route. Expiry keeps the last completely verified route or the LOGICAL
manifest, never a partial selection. Cancellation, index corruption and temporary-disk failure remain
errors. A candidate route whose changed-edge estimate disagrees with its complete score, a
current route that loses a priced edge and a route that no longer covers every member exactly once
each break a planner invariant; because ordering is optional, the attempt then keeps LOGICAL and
logs that reason as a warning instead of failing. Closing the index removes it; abandoned directories follow the shared [temporary cleanup](persistence.md#catalog-connections)
policy. After planning or its fallback, the Session records the effective order (AUTO only when a
lower route was adopted) and its reason in the Device read-optimization status; the attempt's [read-order log](jobs.md#read-order-log) records the planning time and estimates.
The order is chosen from the difference between two routes over the same files, so a cost every
order pays alike, such as the drive regaining speed after each positioning, cancels and is not
modelled; it makes both absolute estimates slightly low without changing the choice.

## Cost Model

The cost model applies only to uncompressed content (every tar Media, and LTFS volumes whose label
records compression off) and has no compression term; its read rate is the density's native rate (or the configured one), because gap reads are discarded on the host and member reads cost the same in every order.

The [cost model](../../internal/media/read_cost.go), built from the read parameters and a position map by [Media](../../internal/media/tape_read_model.go), prices a LOCATE from a to b in one partition with
nonnegative terms, choosing the first of three ways the drive can arrive:

- Streaming: b is logically ahead of a (its logical object at or after a's) by at most
  `streaming_bytes` (the streaming distance) divided by the applicable record bytes, in any wrap, because the drive keeps
  reading instead of positioning. It costs the skipped objects at reading speed (their record bytes
  divided by `bytes_per_second`) plus one `approach_reversal_seconds` for each wrap turn crossed,
  and no other positioning term. Absent or zero `streaming_bytes`, or an unknown record size, never
  streams.
- A read-speed locate: b is in the same wrap interval and half as a and does not lie behind it (b
  at or after a in the wrap's read direction). It costs `base_seconds` plus the objects between
  them at reading speed, so reading speed has no separate parameter.
- A seek, for every other move (a same-wrap move behind the head, a forward move across the
  midpoint and every wrap change): `base_seconds` plus the physical longitudinal distance at seek
  speed (`seek_seconds_per_wrap`), plus one whole `approach_reversal_seconds` when the signed
  longitudinal distance of the move along b's wrap read direction is negative, that is, when the
  tape arrives moving against that direction. Changing wrap or band adds no term of its own.

Halves split the wrap at its physical
midpoint, which belongs to the second half. This follows the CERN observation that drives position
at reading speed unless they cross a high-speed positioning zone, rather than a constant midpoint
crossing term; the [research](../research/tape-read-ordering.md) records the evidence.
`seek_seconds_per_wrap` prices one whole longitudinal tape span using normalized coordinates 0–1
and midpoint 0.5. Reverse wraps reflect that coordinate. Nonfinite or overflowing predictions cannot quote elapsed time, and the estimates are
not guaranteed latency bounds.

Reading follows the same rule: continuous reading from one logical object to a later one in the same
partition costs its objects at reading speed plus one `approach_reversal_seconds` for each wrap turn
crossed between them, because logical order runs through a partition's wraps in increasing number
and the drive reverses at each wrap end. A read is priced up to its host-next position, so one that
ends with a wrap's last object pays that turn and the following move, which starts at host-next in
the next wrap, does not pay it again. LTFS extent reads and tar transfers with a position map are
priced this way, and an endpoint the map does not resolve leaves the quote unknown. A tar transfer
without a position map prices its records at the read rate alone.

Each read uses the [read parameters](settings.md#read-parameters) selected for the loaded cartridge. The time to pass one object at reading speed
and the streaming distance use the Session's actual record size (the tar Media profile's record
bytes, or the LTFS volume block size). Tar content with an unknown record policy, and LTFS volumes
whose label records compression on or unknown, retain ordinary reading and exact seek but are
excluded from linear smart ordering. Changing current drive compression does not change an LTFS
volume's written policy.
The optional `completion` parameters keep full-span rewind, fixed unload work and the additional
LTFS unmount time separate.

## LTFS Reads

LTFS uses the same planner with its existing file extents and native transfer paths. The
[LTFS Backend](../../internal/media/ltfs_backend.go) acquires the optional device facts under the
lease before mount, from the Device settings the attempt froze; that raw descriptor closes before LTFS
owns physical I/O. That pre-mount step reads only the geometry facts; it does not read the
LTFS Labels. A LOGICAL Device does not take it.

Mounted LTFS supplies the written block size, compression policy and partition map.
The map must be exactly `I:a,D:b`: every known formatter (IBM/OpenLTFS and HPE `mkltfs`) places the
Index partition `a` on physical partition 0 and the data partition `b` on physical partition 1, so
that convention fixes the mapping `{a: 0, b: 1}`. Any other map keeps LOGICAL with its reason. A wrong
convention can only leave extents outside the map, which are unknown and keep LOGICAL, never change data.
Mount reads the current Index from the Index partition near BOT, so the post-mount position is
assumed, not observed, to be the Data partition's first object.
The read-only `indexLocation` must place the current Index on the Index partition for this normal
completion comparison. A missing/invalid pointer, unknown matching data-partition EOD or incomplete
completion parameters withdraw optimization. The old Index start is never substituted for EOD.
`ltfs.sync` is not a probe: reading it can write an Index and is not used.
Missing or conflicting facts retain LOGICAL
without changing native reads. No raw command is issued after LTFS mounts.

The LTFS evaluator visits a file's extents in file-offset order, retaining sparse gaps and partial
block uncertainty. It prices the demonstrated last-block cache, adjacent reads and ordinary seeks;
it grants no unimplemented gap-discard benefit. The first file is priced as an ordinary move from
the assumed post-mount position, without a cached block or streaming (mount leaves the
head on the Index partition, so the drive is not reading ahead in the data partition), so any member can be read first; when the
position map cannot resolve that object (its first wrap has no endpoint), every route keeps the same complete, unquoted first file. This terminal model only prices data-partition content;
other or cross-partition selections retain LOGICAL. It selects parameters as tar does; native Tape timing estimates do not validate LTFS whole-file latency. Finalization invalidates the Session's model before another attempt can use it.

## Position Maps

The planner reads the position map that [Tape](tape.md#position-maps) derives for the Session.

Without a current report or with timing parameters that omit the nominal layout, the Session has no
position map and keeps LOGICAL order. Missing or ambiguous coverage refuses cost estimates without changing exact logical seek addresses. Session
invalidation withdraws live estimates. The four-band, alternating-wrap interpolation assumption uses
a sourced nominal wrap count; complete intervals use their own boundaries. A partial final interval
uses the greater of its observed length and typical complete interval length for scale, while actual
EOD still bounds readable data. Locations whose wrap classification is ambiguous remain unknown.

### Wrap Evenness

Interpolation places objects by count. LTFS ends every file with a short block, so a wrap of many small
files holds more objects, and a wrap the drive [rewrote parts of](../research/tape-capacity.md) while writing holds fewer; both
misplace them. A partition is even when no full wrap's object count [differs from their
median](../../internal/device/tape/wraps.go) by more than 0.5%: that keeps the misplacement below 0.5% of a span, 0.48 seconds at the
built-in full-span seek and about the held-out LTFS positioning error, while recorded maps of healthy HP
LTO-5 cartridges deviate by at most 0.34%. An LTFS Session ([planned in
Media](../../internal/media/ltfs_read_prepare.go)) with an uneven partition has no position map, and the read keeps LOGICAL. A
[Calibration](calibration.md) refuses such a cartridge.

## Tar Planning

Tar planning and execution share one full-range evaluator for retained-record reuse, continued READ
with gap discard/filemarks, and LOCATE plus target reads. A member's range follows from its stored
offset and stored size ([locators](tape-formats.md#framed-pax-tar) give the logical object holding a byte). Headers, trailers, padding, cross-record ends and
the counted host-next/cache state are included. Missing seek costs never justify reading an avoidable
gap; immediately adjacent or retained records can still be reused. A continued read crosses a
filemark only when a LOCATE quote also exists ([how the reader executes it](tape-formats.md#tar-reads-and-inventory)). Every move that needs SPACE (a gap, another Tape file or a record
behind the cursor) stays unquoted: the reader then reaches it by SPACE over records, whose time no
read parameter measures, since the read rate and filemark overhead time reading and a drive may space
faster or slower than it reads. A Session without LOCATE also has no position map, so it keeps
LOGICAL order. Actual reads validate header,
path, content length, padding and trailer. A safe state mismatch, or a medium error that ends only its
member, withdraws further estimates; other physical I/O failure retains the existing
[Tape error/cleanup boundary](tape-formats.md#tar-reads-and-inventory). A planned sequence remains a fixed estimate,
not a physical cursor observation. The optimizer is a heuristic, not a global optimum.
