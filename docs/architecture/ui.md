# User interface

Status: Current v1 development architecture.

The browser application: routes, browsers, dialogs, selection models and presentation.
[Visual design](visual-design.md) owns its text sizes, spacing, colours and alignment.
[APIs and services](api.md) owns the endpoints it calls, the
[command-line interface](../operations/cli.md) owns the scripted surface over the same operations, and
[Interface contracts](contracts.md) owns the rules shared across them, which this
document does not restate.

**The target environment is one machine or a local network, and this application is
local software rather than a typical web service.** The server reads the same
filesystem the operator browses, over a connection measured in hundreds of megabits
per second at worst, so payload size is never a reason to split a listing, to defer
rows, or to degrade a stated fact into an estimate. A response of the size one
directory produces is not a design constraint here; a slow or partial answer presented
as a complete one is.

**Every file list follows the local file browser model.** Opening a directory presents
that directory as one complete, sorted list, and it shows the total up front: the
operator's first look answers "how many entries are here", never "100 rows, unknown
remainder". One visit reads the directory once. After enumeration and sorting, the pane
renders [projected batches](api.md#listing-projection) as they arrive, so the first rows and the total are on
screen while later rows' metadata is still being read, and the pane keeps saying it
is reading until the last batch settles. Scrolling or rendering a later part of
the list must not re-read it, and the list must not present a moving count while the
directory it describes is unchanged by the operator's own actions. A listing is updated
by the operator's own actions and by an explicit **Refresh**; it does not watch the
filesystem or refresh itself. Where a total is genuinely unknown - a search whose matches
are not counted - the interface shows the count as unknown instead of a number that
describes only what has loaded. This is the contract for every surface that lists files,
whether the rows come from the catalog or from a live filesystem directory. A query is
not a directory listing and keeps its own paged form.

## Browsing and Interaction

### Files Browsing

The shared Files controller records a loaded view only after publishing its successful result. Request replacement before that point, including when Settings resolves the Library scope, remains initial loading. Superseded responses cannot settle the replacement request; each page boundary rejects obsolete work before fetching another page, and obsolete failures do not surface against the new view. A read publishes batch by batch, so a read failure has already shown part of the directory: those rows are discarded rather than presented as the directory, and a failed Library refresh falls back to the listing it last read completely. Navigation or a read failure that clears rows also clears their loaded-view identity; only successful empty responses display the empty state. A list without rows states which of the three it is - reading, empty, or failed - through one [shared placeholder](../../frontend/src/components/list-placeholder.tsx); the loading state never doubles as the empty state, and no placeholder outlives the read that owned it. Navigation publishes the target directory's breadcrumb together with the loading list, before its rows: a Location target is derived from its path, and an opened Library folder from the row or ancestor entry that opened it. A Library directory without a known entry, such as a remembered position or a located parent, keeps its breadcrumb until the response.

Every YATM file browser uses the list view through the shared application FileBrowser. Grid and view-switching actions are unavailable in menus, including selection browsers and waitlists. Browser sorting, folders-first, and Select all apply only when all rows for the current directory or query are loaded. Lists that still stream or have another page hide these actions. When sorting is available, size and date start descending, name starts ascending, and choosing the active sort reverses its direction. Each list remembers its sort, direction and folders-first setting across paths, page visits and reloads. The shared FileBrowser initializes row order and menu indicators from the same preference, including after initial loading. Media hides its hidden-file toggle because its rows have no hidden state, and shows neither size nor time for a directory on a medium.

File selection uses row highlighting without a selection checkbox column. Rows are focusable and named by the file; a plain click replaces the selection, Ctrl/Cmd-click toggles a member, Shift-click selects a range, and Space toggles the focused row. Enter opens the selection, or the focused file when nothing is selected; the row's context menu remains available. That menu lists actions on the selection only: opening, selecting all, clearing the selection and Refresh stay with double-click or Enter, Ctrl/Cmd+A, Escape and the toolbar. View Details appears only in Dual pane, because the Inspector already details the selection. **Edit tags & note** appears only for a multi-file selection, where it adds or removes shared tags and can replace every note; one file's tags and note are edited in its details. **Rename File** appears only for a single selected item. Functional fixes and shared-library updates preserve the reviewed layout, spacing and selection appearance; visual changes require explicit approval.

[Frontend routes](../../frontend/src/app.tsx) retain Library Files/Media/Media series, Jobs All/New, and Settings. Job creation happens at `/archive`, `/restore` and `/scan`, and a Calibration starts from Device settings. Every horizontal tab row renders through one [page navigation](../../frontend/src/components/page-navigation.tsx) component with a documented placement - the module strip above a page, its compact secondary row, a row inside a page, or the compact Inspector row - so a row cannot take its own spacing, sizing or selected treatment on one page and a different one on another. The [Library browser](../../frontend/src/pages/file.tsx) supports compact dual-pane and Inspector modes, metadata editing, active-pane search, and locating a result in the other pane. The [Media page](../../frontend/src/pages/media.tsx) exposes Inspect, physical browsing, and Tape/Volume Job targets. It pairs its browser with a panel the way Files pairs its own: selecting a row details the [row the list already read](../../frontend/src/components/media-inspector.tsx) beside the list - a Media by its identity, access, capacity and written bytes, or one Position by its Media, path, size, **Size on Media**, both timestamps, permission and its own verification result, together with the **Archived copies** of that Position's content. **Size on Media** is the Position's [stored size](library.md#archive-inventory) when YATM compressed the copy and its size otherwise. Interactions inside the detail panel do not clear the selected Media or Position row. Neither needs a dialog, and a Position needs no File identity: its Preview is the content-addressed read of its Signature, and one that records none says its copies cannot be matched. An Archive's **Choose archive storage** offers a Volume as a choice of Hard disk from the device listing, with an unusable disk disabled and showing why. It identifies the chosen disk and shows its identity, label, type, serial number, capacity and whether it is registered in the Library, offers the Script group (the recommended group is preselected) and, for a disk without a Library record, the name of the new Volume, which defaults to the identification script's suggested name, else the identity. A disk with a filesystem is appended to by default; a disk without one offers only FORMAT, and an unregistered one may also be formatted (a registered disk offers no FORMAT). The FORMAT section lists the existing data on this disk that it will erase, says that storage-pool, RAID, LVM and LUKS members and registered disks are refused, offers only Script groups that can format, and enables **Start archive** only after the exact device name is typed in **Confirm FORMAT device name**, as Tape FORMAT asks for its barcode.

Files refresh only on navigation, query changes, explicit Refresh, or completion of an operation affecting that visible page. Timers, focus, visibility and Job completion do not refresh Files; hidden panes do not read. Job lists load an initial snapshot, poll revision changes and tombstones, and fetch older pages on scroll. Per-Job revisions prevent older pages from overwriting newer observations; retained tombstones prevent resurrection. Failed loads/refreshes show an error with retry, preserving cached cards. A typed NotFound response clears a deleted Job's action card. Paging stops after errors until explicit retry. Current transfer speed, historical average and server-derived stage ETA are distinct; the [shared progress contract](jobs.md) owns sampling and estimate availability. Clients render one coherent stage snapshot rather than independently estimating its remaining time.

An open page does not follow changes made elsewhere, such as in another tab or with `yatm-cli`: Settings, Location lists, waitlist entries and the page of a Job that is not running keep what they last read until the page is loaded again. Only the Jobs list, a running Job, and the page of a Media series while its parity is computed poll.

Each visible Files panel requests one complete directory through [Files.List](api.md#listing-projection). UI rows request the attribute, status, operations and navigation groups, without per-row Get/Inspect, Preview prefetch or delayed status enrichment; Search owns query-bound pagination instead. [Location observation](jobs.md#location-observation-and-tracking) preserves metadata with unknown current state on failure, without hashing, admitting or creating a Job. A listing reports what it observed - including `Local file present` for an original whose facts it read - and states `Current content not checked` where the evidence was not confirmed, rather than implying coverage.

An explicit per-entry read error stays in the directory and its total. The shared row mapper
shows the reason using Chonky's status and secondary-detail fields and disables selection,
opening, dragging and operations for that row. Its display-only ID cannot become a file
reference. Directory choosers also retain these disabled error rows, including unknown kinds,
while usable folders and the authorized current destination remain available. A malformed
successful row without a reference remains a protocol error. The [API filename boundary](api.md#listing-projection)
owns literal UTF-8 support and unsupported-byte escaping.

The pane shows the first received batch immediately with the exact directory total. The shared Files controller supplies that count to Chonky's summary, preserving selection and hidden-entry counts; the adjacent size summary does not repeat it. Later displayed prefixes at least double in size and are coalesced into animation frames, limiting repeated full-array copying and Chonky processing. Completion displays every received row immediately. One transport accumulator owns the rows; completed reads reuse its final array. Cancellation, replacement and failure discard pending frames. Failed navigation and Location reads clear rows and expose Retry. A failed Library refresh restores its last complete listing with a visible error and Retry.

Locate ignores metadata responses and failures superseded by navigation or a newer Locate, so an old lookup cannot replace the current directory or reveal an obsolete selection.

**Data Usage** is an icon-only toolbar action using the existing data-usage icon and a hover/focus label. It invokes [Files.Measure](../../internal/apis/files_measure.go) once for the complete directory/query scope, under the [measurement contract](api.md#measurement). Native filesystem I/O may delay cancellation until the operating system call returns.

Measurement updates visible folder sizes, in groups as results arrive, and a query-wide toolbar total; ordinary loaded-row size remains a separately labeled summary. Each pane owns its cancellable measurement and discards it on navigation, query/scope changes, explicit refresh or affected operations. Pagination does not start another measurement. The same button cancels running work.

Library and Location use one stable querystring input, **More filters**, then **Search**, with Clear inside the input. Additional controls live in the dialog and compose the same server grammar ([Search](library.md#annotation-search-and-cleanup) owns scope, predicates and `has:archive`), not a second client parser. Layout does not change with the source. Search clears the preceding directory total immediately; Clear restores the preceding directories of any searched panes and ignores search responses still in flight.

Retain the product logo, build-derived version, contextual Library/Location root labels, compact row height, full-width separators, inherited surfaces, and usable empty spacing. Tape drawers close independently and physical-file panel height stays stable when expanded/collapsed. Visible dot-prefixed directories remain navigable unless a backend explicitly excludes them. Shared browser interaction fixes belong in Chonky, not per-page CSS/event workarounds.

### Locations and Source Navigation

The [Locations page](../../frontend/src/pages/locations.tsx) lives in **Settings → Locations**. Its compact table leads to routed add/detail pages; **Add location** and Refresh sit in that order at the left below the list instead of competing with the page title, and unrelated Library tools are not repeated here. Details separate configuration and live files, with unsaved-change protection. The list shows access only, with the reason when a check failed or a Location is not available: a Location records no latest Job. The detail page repeats the reason in full. The detail header shows the Location's name and availability; the Configuration form owns the root path along with the other values. Its bottom action row places Save changes, Scan, Cancel and Remove location together in that order. The Directory field offers **Browse directories** before registration or while editing. Its read-only chooser uses the existing [authorized path service](api.md), retains exact server paths and pages directories without collecting files; Choose changes only the draft, Cancel leaves it unchanged, and Save registers or updates the Location. Failed pages retain their retry context and closed or superseded navigation discards late replies. Browsing registered contents remains the Files tab's job; the tab fills the height the page leaves it rather than a fixed pane. **Restore destination** is a recommendation, not permission, and the Ignore field edits [verbatim gitignore text, including the registration default](library.md#registered-originals). Matching entries disappear from ordinary live browsing, measurement and Scan/Archive selections, following the [Ignore scope and history rules](library.md#registered-originals) Root/Ignore edits keep. New and imported Locations are immediately usable; registration does not create a collection Job. Access errors and analysis results remain separate. Shared containers unify gutters and panel gaps.

Each Chonky pane has a keyboard-accessible **Library / Locations** root menu. Files' dual panes share one source: both Library or both the same Location. Either menu changes the shared source, including the hidden pane in Inspector mode; source changes discard stale rows and selections. Directory positions, search, pagination and scrolling remain independent, with each pane remembering its directory per source. Selection browsers retain their separate waitlists. Library actions change logical organization; Location cut/paste, rename/move, mkdir and delete change actual disk entries. Only the Library offers Copy. Shared focused-pane hotkeys and drag actions enforce same-source operation boundaries. Cross Library/Location drags never imply a filesystem transfer. Unadmitted regular files support explicit annotation/admission and Archive; unknown content has no invented version or Preview. Library visibility uses [server-side saved-version scope](library.md#visibility-and-selection), independent of Location and duplicate browsing. Root composition and interaction extensions belong to Chonky, not page overlays.

Clicking the root name returns to that source's root; its separate arrow switches sources and restores remembered navigation. Media roots also remain clickable. The compact single-line navbar uses measured available width to fold intermediate ancestors into an accessible menu, retaining root and current directory without wrapping height. Copy path writes a source-qualified display path, not an executable object reference. **Include files without saved versions in Library** belongs to **Settings → Library**, separately from import/export; it is not a Files toolbar control. Settings separates its surfaces the same way the preference groups are stored: **General** holds the browser language and the advisory confirmations, **Library** holds file visibility and the Library backup, **Preview** leads with generation/type/output and places execution, resource limits, extensions and sampling in Advanced, and **Jobs** holds the pipeline limits an attempt runs with. **Devices** holds per-device FORMAT preferences, Tape read order and a Disc device's read-back after burning; [saving them performs no hardware operation](settings.md#device-settings). Each editor loads one complete typed group, keeps a local draft, and replaces that group on Save; Cancel restores the last loaded value. Save/Cancel is one page-level action row below the editable sections, never an action embedded in one section. A field's helper states its effect where the label does not. All Settings surfaces render through one [Settings page shell](../../frontend/src/components/settings-page.tsx), one [page heading](../../frontend/src/components/page-heading.tsx), uniform section cards, one shared action row and one [field](../../frontend/src/components/settings-field.tsx) that carries a control's label, control and explanation. The framework's own components own the frame, widths and spacing, so a title, group or explanation cannot take a different size or place on one surface than on another.

### Settings Surfaces

The [Device editor](../../frontend/src/pages/settings-devices.tsx) uses the existing typed DEVICE
Settings Get/Update group and shared committed cache/editor. Configured devices and saved inactive
entries remain distinct; inactive Device settings grant no access. FORMAT defaults are resolved for the
selected drive in an existing Archive Job's **Choose archive storage** dialog after selecting
**Storage type → Tape**, following manifest preparation. **Storage type → Disc**, offered while a
Disc device is configured, takes a Disc device, the new Disc's name and **Read back after burning**,
which fills the checkbox from the chosen device's setting in the Device settings the Tape choice
already loaded; the user changes it in place for that burn, and the dialog sends the checkbox's
value. Settings that arrive after the device is chosen fill an unchanged checkbox. While the Device
settings are unknown the box shows neither state, and the burn starts only after the user checks or
clears it. The absent
format means Tar, so the Device editor's format select offers only LTFS and Tar and shows an unset
value as Tar. When the displayed device details show the drive cannot FORMAT LTFS under the
[Tape profile](tape-formats.md#tape-profile)'s density rule,
that select and the FORMAT dialog's format choice offer only Tar with one line saying why, and a saved
LTFS default stays visible as unsupported with a warning; unknown densities keep both formats. Its Record mode select likewise offers only Fixed and Variable and shows unset as
Variable. Choosing a drive in the FORMAT dialog copies its saved format and tar record mode and size, or the [built-in tar choice](settings.md#device-settings) when it saves none, into the form; the submitted target carries those concrete values, and edits made there remain when the drive changes.
[APPEND and reads use the cartridge's immutable stored profile](tape-formats.md#tape-profile). **Read order** is an ordinary field beside FORMAT defaults and edits the selected device's
[LOGICAL/AUTO preference](read-planning.md#software-read-ordering); unspecified resolves to LOGICAL and remains unspecified
through unrelated edits. [Saving validates the enum without hardware access and retains inactive
entries](settings.md#device-settings). The Media backend [records the effective order and
fallback reason in the existing Job log](jobs.md#read-order-log). Device inspection is an explicit action
separate from Save. Unknown observations stay unknown; omitted tar record options resolve as the
[Tape option contract](contracts.md#tape-options-and-selection) defines, and [actual admission checks
current device/driver bounds](tape-formats.md#sequential-tar-tape) without clamping. The
[Device guide](../operations/devices.md) owns operator instructions.

The separate collapsed **Read parameters** section edits the device's sets inline, like the other
settings forms: every field writes into the page draft, and the page Save and Cancel keep or
discard it. Each configured set is a bordered block headed by its density code with its LTO
generation name from a local table of the standard codes, with **From device details** and
**Reset to built-in** at the right, then the drive serial, one labelled field per stored value
(grouped as Positioning, Reading, Completion and Geometry, in two columns on wide screens, with its
unit and one line of helper text) and the source reference. The density code of an existing set is
fixed. Rates and the streaming distance are entered in decimal MB/s and MB and stored in bytes.
Each set keeps its typed text and writes to the draft whenever all of it is valid, replacing only
the fields whose text changed so the other stored values stay exact. Field errors mirror the
server's validation and show at once; while any text is invalid the draft keeps the last valid
value, the section opens, and Save is refused. A set that arrives from outside (Reload, Cancel, a
Calibration result, Reset) replaces the text.
The section opens with a table of the values in use, one row per LTO generation in density order: the code
and name, the source (the source reference of a configured set, **Edited** without one, or **Built-in**),
fixed positioning time, seek time for one span, added time against the wrap direction, streaming distance
and read rate. It needs no device query: without device details it lists every generation with built-in
values, and with them only the reported cartridge's density, or otherwise the densities the drive
supports, beside the configured sets. A set for another drive serial number than the reported one is not in
use, so its row shows the built-in values. **Edit** on a built-in row adds a set started from those values
(source reference empty rather than claiming the built-in source). Unless Read order is Auto, the header of the
section says that only reads of tar Tapes use the values.
The add row has a density select of the named codes plus another code (refusing a code another set
of the device uses; defaulting to the reported cartridge's density when unused), **Add read
parameters**, which appends a set started from the built-in values for that code, when there are
any, and **Calibrate…**. **From device details** uses only the displayed report and performs no new
query; it fills only the drive serial and clears the other values instead of relabeling previous
timings, and is unavailable without a report or when the report shows another density code. Reset
to built-in removes the set from the draft, and the table shows the built-in values for that density
code again; a read uses them only after Save. [A partial configured set
keeps priority over the built-in values for its density code, and a missing field stays unknown
rather than zero](settings.md#read-parameters), which may leave insufficient costs for AUTO.

**Calibrate…** in that section's action row opens the [Calibration](calibration.md) form for a
device in service; it is disabled for an inactive entry. Opening it inspects the loaded cartridge
passively, as the Media read dialog does, and **Check Tape** repeats that. The form has one option, **Write test data**, off by default. Without it the Job calibrates on whatever the cartridge holds and the form blocks nothing. **Write test data** shows FORMAT's warning
style and is blocked for a registered barcode. Like FORMAT, an unregistered barcode must be typed;
a cartridge without a readable barcode, including a failed or empty inspection, instead requires the
**Overwrite the cartridge in** *device* checkbox. Successful creation navigates to the Job's detail; failures stay in the dialog, and its
submission never submits the surrounding Settings form. `?device=` selects the named device when the
page opens, which the Calibration Job's link uses.

Advanced also edits the complete-selection [planning budget](read-planning.md#software-read-ordering),
whose default and validation [Settings](settings.md#device-settings) own. [A device's set for the loaded density code takes precedence over the built-in values](settings.md#read-parameters). Device
details show the last prepared read's identity, parameter/position sources and coverage gaps. This historical snapshot does not certify
the currently loaded cartridge or report the final read order; Inspect does not start
measurement or extra planning queries.

Preview runtime tuning and Device tar options use SettingsSection.collapsible in initially collapsed
**Advanced** sections. Hidden fields stay mounted and retain values; validation expands the affected
section and shows its error without discarding the draft. The Jobs page shows the
[execution limits](settings.md#execution-settings) directly, labeled in their actual units: **Pipeline limits** holds the manifest batch, the queues, the results per update and the update interval in milliseconds, and **File reads and writes** the disk turn and buffer memory in MiB. A value that breaks a rule between two limits is flagged
on its field before Save, mirroring the service's rule. Each page keeps its normal Save/Cancel actions. Devices places its **Device** chooser above every
section, since each section applies to the chosen entry; the chosen entry's availability shows under the chooser
and **Refresh devices** below it. The **Device defaults** description of
FORMAT and the Tape's storage profile appears only for a Tape device. Refresh devices reloads availability only and retains the settings draft; refreshing
saved Settings through the editor is a separate action that replaces the page draft after a
successful read, without a discard prompt. A failed reload retains the draft and reports the error.
Read-only Device details are collapsed after the editable sections. Tar offers no compression control.
Encryption setup belongs to the configured adapter for both tar and LTFS ([Encryption](tape.md#encryption)); there are no native
key, encryption-On or algorithm-choice controls.
Settings retains unavailable saved Device settings for explicit correction. No key input or download surface
is added. Device details list the [encryption limits](devices.md#device-discovery) and say a key
instance counter does not establish key presence. Every stored Tape shows one **Encryption** value in Media details, the
APPEND summary and the read chooser: **On** when the Library keeps the Tape's key, or **Off** otherwise.
[Geometry diagnostics](devices.md#device-discovery) distinguish the reported
all-wrap command form from qualified coverage and preserve an unknown reported-wrap count
until its observation exists. Stored Media details show format and non-secret profile facts and link to
the Device editor; there is no recovery RPC or download action.

### Shared Interaction Patterns

Actions for one page or entity belong in one left-aligned inline row after its content, ordered from the main action at the left to less central actions at the right. Editable forms place Save first in that row and Cancel to its right; related actions, including Scan, import, export and removal, share the same row. List-level actions sit below their list; dialogs keep their actions in the footer. Navigation tabs, status indicators, field controls and contextual browser tools stay with the content they control. The [shared action row](../../frontend/src/components/action-row.tsx) owns alignment, spacing and horizontal scrolling on narrow screens, keeping actions together without shrinking their buttons. Settings pages and their forms use the available content width without a separate narrow maximum. Settings groups use one restrained card treatment: a clear section heading, a separated body with consistent field spacing, and explanations next to the setting they describe. Location's Advanced settings use the same section component and are initially collapsed in one bordered section; expanding it reveals default-off mmap content reads without a nested card.

Double-clicking a file in ordinary Library/Location and Archive/Restore source browsing opens details, never a content tab or an implicit waitlist addition. Location entries with a File association use the same Library details and saved versions; unadmitted entries show live properties without forcing admission. Double-clicking a directory navigates into it. Original details link to the live containing folder and reveal the file; they do not add a separate Open button. Archived copies show each copy's **Size on Media**, and health only when it is not Healthy, not an HTTP content link. A dedicated file picker may use double-click to choose its entry; Library search retains its locate-result behavior.

**Settings → General** is the first Settings tab and the destination of the Settings navigation entry. It holds the browser-local **Language** section and the server-stored **Confirmations** section; **Settings → Library** holds **File visibility** and **Library data**, whose Import and Export actions sit in that section's own card, so the page action row carries only Save and Cancel. Every Settings control that the page Save commits is a checkbox; Preview's **Enable generation** and each generator's **Enabled** follow that rule, and numeric fields share the compact size of the shared number field.

The Tape device editor's collapsed **Compression** section holds the switch, **Algorithm**, **Level**, **Workers** and **Frame size (MiB)**, whose help text states [its memory cost](media-io.md#compressed-streams); each field shows the server's `builtin_compression` value until set and has its own **Reset to built-in**. **Settings → Compression** holds **Excluded extensions** and **Only-compress extensions**, each a text box of extensions separated by commas or whitespace and each with **Reset to built-in**; an unchanged list shows the built-in value. A list the box sets, including an empty one, is saved; a reset list is saved absent. General, Library, Jobs, Preview, Compression and Device Settings share the same loading, retry and save feedback; its messages name no group ("Settings saved.", "Loading settings"), so they never disagree with a tab label. Saving a group re-reads its latest committed value and applies only the top-level fields whose draft value differs from the value the page loaded, so a field written elsewhere while the draft was open, such as from another browser or `yatm-cli settings`, is not reverted by the whole-group replacement. Every group reuses its committed Redux value on revisit. Before the first value arrives, the editor shows shared loading feedback and its disabled page action row without inventing field values; an explicit reload retains its existing form while the read runs. A draft rejected before saving reports its error without a reload action, because reloading would discard the draft. Location removal uses the shared confirmation dialog, retaining an error in that dialog for correction and retry.

Composed browsers connect pagination to `FileList.onScroll`; `FileBrowser` is the state container and does not forward that event to an explicitly supplied child. Integration tests render the installed list component as well as testing the paging hook, so a mocked wrapper cannot conceal a disconnected native scroll handler.

The [shared query bar](../../frontend/src/components/library-filters.tsx) keeps optional structured controls out of the workspace. Find identical files opens **Tools → Identical files**. Ordinary queries, including `has:duplicates`, remain flat file results. Duplicate semantics belong to [Library search](library.md#annotation-search-and-cleanup). Inspector is the default unless Dual pane was saved; both keep the complete Chonky toolbar and dot-directory navigation.

Rows use the [Library state matrix](#file-and-version-display-states): present/archive green, present/no-archive yellow, absent/archive blue, absent/no-archive red and uncertainty gray. Current changes and historical anomalies use a supplementary mark, never an implicit health expiry. Files.List computes requested status from [batched existence facts and bounded current-original observations](library.md#annotation-search-and-cleanup). No exact copy counts, versions or signature bytes accompany ordinary list rows.

The [controlled detail flow](../../frontend/src/components/file-detail.tsx) is keyed by a `FileOperationRef` and uses `FilesService.Get` for both Library and live Location entries. The [shared detail surface](../../frontend/src/components/detail-surface.tsx) owns the same compact header, optional status, fixed tab row, Preview region, and scroll boundary in the Files Inspector, Files dialog, and Media/Position Inspector; each caller supplies its own facts and operations. The Files dialog uses the same content as the Inspector and becomes full-screen on small viewports. Basic detail loading does not wait for Preview or history; versions load on first opening Saved versions, and that version's copies load with its detail. Each region owns errors, retry and stale-response rejection. A refresh retains the last coherent snapshot with one unobtrusive indicator; late responses for another entry cannot clear or replace the current selection. Selecting another entry clears the previous snapshot and holds its layout as a skeleton until the new detail arrives, while retaining the selected Overview or Saved versions tab. The [File content](../../frontend/src/components/file-content.tsx) keeps a fixed Overview/Saved versions tab row while Preview stays above the selected tab's content. The image or video display area is a responsive 16:9 frame; video controls sit below it, and media fit without stretching. Overview keeps the original, inline Tags/Note editing with Save/Cancel, and collapsed technical details together. Overview shows **Add to Archive list** only when the entry publishes the Archive operation and a regular Library File has an original association. Directories offer their root without checking descendant original associations. Saved versions use a paginated dated list with the newest loaded archive time first. File details and the Restore picker use one [saved-version choice](../../frontend/src/components/saved-version-choice.tsx) for selected, disabled and keyboard-focus presentation; each caller retains its own content and selection. A version shows its recorded last archive date, then its first archive date; without either it reads **Date not recorded**. Matching copy write dates do not establish when that FileVersion was archived. **Add to Archive list** and **Add to Restore list** lead the bottom action rows of Overview and the selected saved version, respectively. The selected saved version can be added to the Restore waitlist by its exact `FileVersion` identity. Both additions retain the Inspector or dialog, report whether the item was added or already present, and expose **View list**; neither chooses Media or a destination, estimates a Job, or creates one. Copies are immediately visible as individually collapsible MUI cards with a right-side icon arrow; signature, hash and permissions stay in collapsed technical details, each shown only when recorded. A copy card's summary names its Media kind and shows its health only when it is not Healthy. A current original's Preview is never replaced by saved assets. An entry with no current original previews its newest saved version instead, under a label naming that version, and shows no Preview when it has no saved version either. Archive-only Files use the same eligible-history summary as the list. Saved content remains available through [Library publication](library.md#archive-inventory); Restore execution remains the explicit waitlist review and Job creation workflow. Duplicate queries never merge organization. Originals are not archive copies.

Persistent copy is limited to names, paths, facts and actions. Location names are user-defined directory labels, not product modes. Overview labels the association **Location** and shows its name and physical relative path as inline links separated by a slash. The name opens the live Location root; the path opens its containing folder and reveals the file, including later pages. An original hidden by user Ignore opens that folder without appearing in it, because explicit access does not make the entry browsable. It has no redundant location heading or missing-location paragraph. Archive-only entries use the neutral **Saved versions only** label. Location pages, Settings pages and Scan dialogs omit generic introductions and repeated operation descriptions; a page title carries no description line. The selected File header does not repeat the domain model; version lists do not repeat archive rules, and copy lists do not repeat their section context. Empty/unavailable/error states retain concise next steps. The selected version's Preview uses that version's endpoint; switching versions clears the previous image, including when a prior response arrives late. Successful File refreshes update original facts, loaded version/copy pages and selected-version Preview while retaining the tab and selection. A current Preview is read under the content signature the detail published, which the Library only publishes while the live original still agrees with its record. Path review, Ignore semantics, destructive-action scope and Restore destination/non-in-place warnings remain at their relevant operations.

### Job Creation

**Jobs → New → Scan** orders its controls as source, target, signature policy, result handling and Preview. The source is a Location, Files or a Device. A Location uses a required single-choice search field; free text is not a selection. Location choices reuse the shared configured catalog. Search matches registered names and directory paths, treating wildcard characters literally. Loading, empty results and retry stay in the chooser. Stale responses cannot overwrite a newer search or selection. The [Device choice](../../frontend/src/components/scan-device-select.tsx) lists configured Tape drives, configured Disc drives and Hard disks, with a Script group select for a Hard disk. For a Tape drive the form inspects the loaded Tape; when the Tape has no Library record, the [Tape read fields](../../frontend/src/components/scan-tape-read.tsx) ask for its format and, for tar, its record mode, record size and key, with an optional key for LTFS, taken from the Tape's Media profile in a retained Library export. An inspection that is pending or failed, or a Tape without a barcode, never blocks **Start scan**, and Recreate keeps the format and record values but not the key. A Media Scan shows no result handling, since it applies its result to the Media's copies itself; a Tape or Disc shows no signature policy, since it is read completely, and a Tape allows no Preview. The shared Preview select offers **Don’t generate / Generate missing / Regenerate all** in Scan and Archive. [Preview](preview.md) owns execution semantics. All modes use the same SCAN runner and result types.

A new Scan starts from the source and options of the most recently created Scan, read from the server: its device, or its Location when that Scan read one whole Location; a Scan of selected files leaves the source unset. A Scan started from a Media names the kind of device its Media needs, choosing the sole device of that kind. The form reloads that target and checks eligibility/binding before enabling submission; incoming source/selection links take precedence, and an unavailable target cannot silently select another resource. Signature, result and Preview constraints still apply to the starting choices.

Ordinary Library and Location edits share [one controller](../../frontend/src/components/file-operations.tsx), Chonky action handling, name dialogs and `FilesService.Mkdir/Move/Copy/Remove`. Typed references select logical File IDs or live Location entries; mixed-scope requests are rejected before mutation. A copy is never carried out as a move, nor a move as a copy. Scope-specific primitives follow [file operations](file-operations.md), and deletion safety the [Library Trash](library.md#trash). Rows offer exactly the operations the listing returned, which admission accepts alike. The interface derives no fact from a name, path or identifier: it marks Library Trash rows from `FilesEntry.in_library_trash` and takes an entry's Library File from the reported reference or associated File ID. Inside a Location's `.trash` only moving out is offered, and a row there is neither renamed nor dropped into a Trash folder; no Trash folder is a drop target, while dragging an entry out stays. Inside the Library Trash Delete is also offered, for the entries in it and never the Trash folder itself: it first runs a dry run of `FilesService.Remove` with `permanent`, then opens a confirmation that states the counts of files, folders and saved versions and that the deletion is permanent and cannot be undone, and deletes only after the user confirms. [The dry run counts with one query and plans nothing](library.md#trash), so the confirmation opens at once even for a large Trash folder. **Confirm Delete** does not skip this confirmation, and a selection that mixes Trash entries with others is refused before any request.

**Copy** (「复制」, Ctrl/Command+C) sits beside **Cut**: **Paste** then copies into the current folder of either pane and keeps the clipboard. **Copy to…** (「复制到…」) picks the Library folder with the same chooser as **Merge into…**, which allows the selection's own folder but no selected folder. Dragging with the copy modifier (Alt or Option, or Ctrl) copies instead of moving. All are offered for Library entries outside the Trash, never for Location entries or in search results. A File without a saved version, which the listing shows by offering it no [Copy](file-operations.md#copy), does not hide them: a selection holding one copies nothing, and the message gives the server's reason and the first such File by name, so that no selected File is silently left out. A finished copy states how many files were left out without a saved version and how many were already there.

**Merge into…** (「合并到…」) is offered for Library selections only, never for search results, Trash entries or Location entries. It opens a Library folder picker that cannot choose the selection's own folder or a selected folder, then a confirmation that names the chosen folder, explains that same-name folders merge, that a file whose name is taken there merges into that File with differing content becoming a saved version, and that two files with originals both stay, and says the merge cannot be undone; confirming starts the Move with `merge_files`. Ordinary moves never merge files.

Edits do not create Jobs or insert workspace progress rows. Short operations remain silent; requests exceeding 500 ms show a fixed notification. Rename displays **Renaming…** and other file operations their own label, without Cancel: the [server finishes an accepted write](api.md#writes). Name/confirmation dialogs await execution, prevent repeated submission and retain failures. Completion or partial failure refreshes affected panes. Refresh failure after successful mutation is reported separately, without keeping a retryable mutation dialog open. Leaving Files only stops the page waiting; the operation still finishes, and a page that has gone is not refreshed. Bounded item results and the final summary distinguish settlement from complete success.

**Archive** has one creation flow: Library/Location browsing plus a Chonky cross-directory selection list. Restore uses the same accumulation model. Files exposes symmetric **Add to Archive list** and **Add to Restore list** actions for its current multiselection. These actions update the same browser-session waitlists used by `/archive` and `/restore`, retain the current Files pane and selection, and provide **View list**; they never create a Job. Archive accepts only rows whose current observation publishes the Archive operation. Restore regular-file rows use an automatic saved-content selection, while directories retain their bounded root selection. Dragging into the list only adds selections. An empty list says to choose **Add to list** or drag files into it. Directory rows remain roots; expansion and deduplication are bounded on the server. Selection edits request nothing from the server and show no counts or byte totals; unavailable inputs stay marked in the list. Missing signature does not mean missing size. The waitlist footer contains only **Archive…** or **Restore…**, opening an application dialog with options and the final action, and for Archive [**Close a Media series…**](#media-series). Opening or cancelling it creates no Job and preserves the selection and options. The dialog requests no estimate and its final action is enabled as soon as the inputs themselves are valid (a Target Media count of at least 1 when given, a Preview option, a Restore destination, and a cutoff for a Restore's consent to skip unmatched items). Submission creates the Job directly; its preparation phase is the estimate and the authoritative check, and its failure reason (for example unmatched selections without consent, every file already reaching the target Media count, or an item with no usable copy) is shown on the Job card, where Recreate keeps the options. Full paths remain in selection rows and Restore destination controls. Logical bytes do not predict compressed Tape capacity.

Restore keeps automatic File/directory selections distinct from explicit FileVersions. Adding a saved version from File details stores that exact `FileVersion.id`; a Position or archived-copy record is never treated as a version. An explicit version replaces that File's automatic row, and a later automatic addition cannot overwrite it; repeated additions are deduplicated, while different explicit versions of the same File may coexist. The creation dialog chooses latest saved content or the latest recorded archive date at or before a local date/time. Automatic rows follow that policy; custom versions remain fixed. **Change version** or double-click opens a paged version picker with the selected content's Preview and copy availability. **Apply current policy to all** resets custom choices. Unmatched selections stay visible and block preparation until removed, changed or explicitly skipped for that cutoff; missing copies are a separate blocker and are never covered by the skip. Changing selections or the time policy invalidates skip consent. Waitlist selections and policy survive navigation within the browser session. The server owns [historical resolution](library.md#organization-and-content), directory expansion and frozen Job choices; this is not a historical directory snapshot.

Archive and Restore waitlist directories open inside the same pane, with parent/root breadcrumbs and complete immediate children through Files.List. Browsing does not replace the selected roots, collect files, or execute filesystem actions. Removal applies to explicit rows at the waitlist root, not implicit descendants. Nested Restore files use the same version picker; custom choices are submitted alongside the directory root and replace that File's automatic version. The visible rows resolve automatic versions against the global time policy; failed or superseded reads cannot restore stale child rows.

Generic workflow explanations belong in documentation, not persistent Job cards, Scan forms or Media read dialogs. Progress, results, required Media and recovery actions remain visible. Metadata editing and matching-file views use labels and data without repeating what tags, notes or independent Files mean; bulk-edit scope and safety warnings remain explicit. Tag inputs search the server after a short debounce and page matching suggestions through the server cursor without loading the complete Tag set into the browser or imposing a fixed total-suggestion cap. Search text alone is not an edit: a Tag enters the draft only when selected, including the explicit add-new suggestion, or added with Enter.

When an original's content signature becomes unknown, its Preview clears the preceding error and offers no retry for that unknown content.

All Scan entry points open the same [controlled form](../../frontend/src/components/scan-form.tsx) at `/scan`: source/range, Results and Previews, then **Start scan**. Advanced holds signature acquisition, archived-copy counting and the signature cache choice. A compact summary keeps the effective reading/publication choices visible, including remembered non-default choices. Location and Media use required server-search selectors. Location supports the whole root or selected entries within that Location; Files supports Library/Location roots accumulated across directories; Media remains whole-resource. The read-only Chonky range dialog edits a temporary selection: Choose commits it, Cancel discards it. Roots retain their source, path and scope; an empty Location path selects its whole root, and directories expand only on the server. Browsing does not collect files, organize entries or start Jobs.

The route initializes defaults, applicable last-used settings, then explicit [prefill](../../frontend/src/components/scan-input.ts) once per navigation. Files context actions supply editable selections; both file and directory Add to Library supply known-only/original-publication/no-Preview defaults. Location/Media URL shortcuts and `collect=1` resolve into the same prefill, not separate form modes; a Media shortcut opens the Device source with the Media's kind as the hint for choosing a drive. Only actual capabilities constrain options: a Tape or Disc takes no signature policy and a Tape disables Preview. Target changes discard incompatible ranges; late lookups cannot overwrite a newer choice. Invalid or stale targets require correction rather than falling back to a whole Location. Successful creation alone saves final options and a valid whole Location or device; individual file selections are never stored as long-term preferences. All submissions use the existing ScanJobSpec/Create contract. The form offers a choice to read missing
facts because KNOWN_ONLY with Preview skips an unknown content signature without hashing, while
REPORT_ONLY suppresses catalog publication but not content I/O or Preview generation
([signature policy and Preview](scan.md#preview)). Capability errors expose Retry
without leaving the draft.

Confirmations and name prompts use the application-owned [action dialog](../../frontend/src/components/action-dialog.tsx), not browser `alert`, `confirm` or `prompt`; lint enforces this boundary. Dialogs name the operation and target, retain destructive-action scope, and accept operation-specific content/options. The dialog paper is the form, keeping its scrolling content and fixed footer in one flex layout. Cancel/Escape does not execute the action; submission locks dismiss and repeat-submit controls, and failures remain in the dialog. A successful mutation followed by a refresh failure reports the refresh separately instead of inviting another mutation. Inline errors and notifications remain appropriate for non-blocking feedback; browser unload protection is a separate platform capability.

Inline operation errors and Alerts with actions use the shared [Feedback](../../frontend/src/components/feedback.tsx) component. It restores the application theme inside browser slots and owns message wrapping, icon alignment, the optional action slot and responsive layout. Callers supply the message and action and own its callback and request state; lint rejects direct error Alerts, action-bearing Alerts and native alert regions outside this component. Field validation uses the control's helper text with its error state, preserving the input's accessible description instead of adding a separately styled error paragraph.

File Overview offers **Locate original** for regular Library Files, including associated entries viewed through a Location. It reviews the selected Location and observed file before replacing the association through the existing relocation operation. Choosing another Location or file clears the prior selection's error. Successful linking closes its dialog before refreshing details; a refresh failure reports separately and cannot repeat the association change.

### Job Review and Cards

Job creation must have a review surface before execution: Archive/Restore creation dialogs, Scan configuration, and Media read/write dialogs provide it through their target/options and final action button. The Archive and Restore pages use their top tabs as labels, without a heading; the Scan page has the title and layout of a Settings page. Stop and delete require confirmation. Navigation to a creation page, Properties, results or logs does not require confirmation or start a Job.

**Recreate** opens the normal Archive, Restore or Scan form with the retained creation inputs from the [read-only creation API](api.md). It never changes or submits the old Job. Archive/Restore ask before replacing a nonempty waitlist, and concurrent draft edits require a fresh confirmation. Missing roots, versions or destinations stay visible and require correction; a failed lookup never widens a selection or chooses another destination. Original options, priority and an unchanged Restore cutoff are preserved exactly. Submission remains an explicit action through the normal pre-submit checks. Imported Jobs without retained creation inputs explain why the form cannot be restored.

Job cards use one stable metric layout and the server-provided stage percentage/estimate for every kind. One shared module owns the frame, the counter wording and the waiting/active/terminal classification behind the status label and the action buttons; only active work animates a bar of unknown length. Polling keeps the last coherent snapshot through refresh/error/offscreen transitions and rejects obsolete requests, and it never changes an estimate, because every sample is recorded on a work path. Current and session-average byte speeds remain distinct from persisted business results; elapsed time stays the common latest-attempt measurement. The heading names the Job kind and number; the target's name (a Media, device or Location) is a muted one-line subtitle, and on the Job's own page the heading is not a link. The status label names a live phase, so the metric grid has no phase cell.

Job cards offer no Job-level retry or restart, and offer a Media choice only for an idle `READY` Job as the [Job lifecycle](jobs.md#shared-lifecycle) defines. `total_known`, retained counters and an `UNSPECIFIED` phase never enable a `FAILED` Job, and active or queued attempts suppress another Media choice. Storage dialogs reject responses from a cancelled opening, and a successful start closes the dialog before refreshing Jobs; a failed refresh reports separately without reopening the Start action. Page and transport Retry actions repeat reads only.

### Tape Dialogs

Tape Archive uses format-aware preflight. **Check Tape** for raw tar inspects the configured device
passively with the chosen barcode and action as its [write target](devices.md#device-discovery), and
displays the exact Library registration. The server's answer for the form's record options is
information: the form shows its `write_detail` as a warning, a pending or failed check does not
disable Submit, and [the attempt repeats the checks under the device lease](devices.md#device-discovery). FORMAT also requires explicit
barcode confirmation before destructive submission. Editing a record option does not repeat the
inspection. Changing FORMAT/APPEND for a checked
barcode requests the answer for the new action, retaining the selected device and barcode.
A tar write uses the [encryption adapter without the LTFS formatting and mounting workflow](tape-formats.md#backend-sequencing).
Raw APPEND requires an explicit action choice and displays its registered immutable profile; [the
Session verifies the tail under the attempt lease](tape.md#append-tail-proof). Failed submissions retain the
form and error. LTFS retains cartridge inspection and **Check Tape**, together with its
initialization, key, mount and normal unmount workflow.

When Tape inspection cannot identify the cartridge, the Archive storage dialog requests its barcode with an **ABC123** example and helper text specifying six letters or digits without the LTO suffix. Input is trimmed and uppercased for validation and submission; **Check Tape** shows the cartridge's registration and does not gate Submit for a tar write.

### Archive and Restore Details

The selection-review API follows the [Library aggregate contract](library.md#visibility-and-selection), not a hidden output-path preview.

Archive's **Recheck source hashes for previews** sets `force_rehash`, remains an advanced
preparation option, and changes hashing before the [companion Preview Scan](archive.md), not the
integrity check performed while copying Archive content. Disabling Preview keeps its draft value
without making it active.

A new Job's creation form starts each option from the most recently created Job of that kind, read
with [`GetCreation`](jobs.md#getcreation)'s `latest` request before the form appears, so the starting
options are the same in every browser and include Jobs created from the CLI; with no such Job, or
when that read fails, the built-in defaults apply. Recreate starts from the original Job's recorded
options. Nothing about a Job's options is kept in browser storage. The exceptions
are choices that consent to a risk or pick a physical target, which start unset on every new Job:
Allow damaged copies, skipping unmatched versions, a FORMAT confirmation, Calibration's Write test
data and the Media or device a Job step uses; selections and a Restore's version policy are not
carried over either. Archive takes its Preview options, signature cache and target Media count;
Restore its destination and its two signature cache choices; Scan its source and options as
described above.

A Restore card shows one chip for each Media the Job reads; a pending one also says how many files it
helps to [rebuild](restore.md#series-fallback). The summary adds **not restored** for files that ended
without an output. A result names the scratch directory or the Media series when its content came from
there, and a copy is not named. The card shows the folder the Job writes to, as it was when the Job was
created. **Restore without Media** replaces the storage choice when files are pending
and no Media is. The server counts every copy of the Job to list these Media, so a polling card asks for the
list again only when the number of pending files or the phase has changed.

An action whose result can be undone, or repeated without harm, runs without a pop-up
confirmation, except moving to Trash, which **Confirm Delete** under **Settings → General →
Confirmations** controls ([stored preference](library.md#visibility-and-selection)).
Confirmations that guard a loss or interrupt running work, typed FORMAT confirmation, one-off
consents, input dialogs and error messages always appear, and inline notices of a form are not
dismissible.

The Archive Media step's collapsed **Compression** section holds the switch, **Algorithm**, **Level**,
**Workers** and **Frame size (MiB)** with a concrete value in every field and no reset. Selecting a Tape device fills it from the
device's saved compression over the server's `builtin_compression`; a Volume or Disc choice starts from the
built-in values with the switch off, and all need the Device settings to be loaded. The user's edits stay
when another device is selected, an invalid worker count or frame size blocks **Start archive**, and the submitted
target carries that concrete choice, which every write requires ([Media targets](jobs.md#media-targets)).

Archive's collapsed **Advanced** section and Scan's Advanced section hold **Write signature cache**.
Each starts from the most recently created Job of that kind, or on when
there is none; Recreate uses the original Job's recorded choice, treating an unrecorded one as
on. The form always submits an explicit value, and a collapsed section's summary names the
non-default **No signature cache**. Scan disables the control for verification and known-only
reuse, which write no cache, without discarding the remembered choice.

What applies now is readable where it is set. The header of a collapsed section of settings names the main
values inside, or the option that differs from its default; a field that is empty or off shows the default
that applies, and a setting that has no effect under another one says so. The reason of a failure or of an
unavailable item stands in the page, and a tooltip only repeats it.

The Archive dialog's **Target Media count** field is empty (off) or a whole number of at least 1.
It starts from the most recently created Archive like the signature cache, and Recreate
uses the original Job's value, empty when it had none. A nonempty invalid value blocks creation.
The Archive Job's card shows each nonzero skip count that [preparation and settlement](archive.md#target-media-count) record.

Archive and Restore waitlists use Chonky's optional `footer` slot for their creation-dialog entry action. One browser frame owns the outline, divider and outer corners; there is no separately rounded list inside another card. The list scrolls independently of its footer. Configuration scrolls inside the modal, with Cancel and final preparation in its action bar. The [shared component integration](../../frontend/README.md) documents the published dependency and consumer regression coverage.

Rows containing path or version details use content-measured heights in the shared virtual list, including after details change. Ordinary single-line rows remain compact. Waitlists omit a secondary path when it is identical to the displayed name.

Restore shows a compact destination path control. Its compact save-location dialog puts a preferred-Location selector above the live directory browser, compact breadcrumbs and **Choose / New folder / Cancel** actions. The dialog follows content height; only the directory list scrolls, without a fixed-height sidebar or empty space below its actions. Double-click enters a directory; Choose confirms the current directory. Re-selecting the current breadcrumb, including the root, is a no-op rather than a reload. New folder performs an immediate checked creation; Cancel does not undo it. Navigation and cancellation do not collect files or change Library. There is no preferred/all toggle or fallback; an empty preferred list links to Settings. Failed navigation clears old rows; Retry reloads the complete directory. Advanced damaged-copy recovery remains off by default; enabling it shows that complete mismatched
output is retained without a verified original association. [Job indexing](restore.md#destination-and-output) freezes contents, logical targets, destination bindings and collision-safe outputs.

The target picker filters preferred Locations on the server before pagination; additional-page requests cannot overlap or append duplicate IDs. Closing the modal invalidates its pending responses. A new Restore starts from the destination of the most recently created Restore: the form reloads that Location and reuses the directory only if the Location remains preferred with the same root path. Deleted, moved or ineligible targets require selection again; a late lookup cannot override a new choice. Cancel leaves the prior choice intact. This starting value changes neither CLI destinations nor server write authorization.

### Jobs Pages

All creation results and Jobs rows link to the canonical `/jobs/:id` detail. The detail names the Job and when it was created through the shared page heading, and the navigation strip's **All** tab is what returns to the list, so the page carries no back link. Returning to Jobs preserves the Job type filter, loaded pages and list position. The same detail component owns progress, results, logs, cancellation and explicit Media actions. **View Log** opens **Log of Job** *n* at the newest lines in a bounded virtual list that fills the dialog; reaching either end loads the older or newer page by cursor, with no load buttons, and the list follows new lines while the operator is at the bottom or the filtered view is empty. It keeps raw lines copyable and colors a structured line's fields: each raw `key=value` token stays in place, so copying yields the original text: the `time` value is dimmed, the `level` value takes its severity color, the `msg` value is emphasized, key names are dimmed and an `error` value is red; any other line stays plain. It filters by level or text across the retained log and shows a searching status only while a filter is set. An oversized line fragment whose match cannot be confirmed is labeled as such, and the filtered search continues. A filter or closed dialog invalidates pending reads; a search with no confirmed match in one byte page continues through the log and can be stopped. Settled Jobs do not poll; a failed progress read retries until one succeeds. Restore offers its Media chooser only after candidate IDs are known; retained snapshots remain usable during progress refresh, while a known empty list reports no pending Media. The Restore read dialog offers only the kinds represented by required Media: a single-kind Job opens directly on that kind. It names every required Media of the chosen kind. Restore with several kinds defaults to Volume, then Tape, then Disc, and allows switching among the kinds it needs; a Volume read picks a Hard disk, inspects it and shows whether its identity matches a required Volume as information, with the Script group select; a Disc read offers only configured Disc devices (busy ones disabled, a sole available one preselected), names the required Disc without a Media choice or cartridge inspection, and submits the Disc device so the server selects the pending Disc from the loaded disc's own facts, and Tape reads never list Disc devices; a Tape read inspects the loaded Tape with the cartridge adapter, LTFS and tar alike, shows whether its identity matches a required Tape as information and submits only the drive, and when a required Tape is tar it also shows the drive's passive details. Submit needs a chosen drive or disk but never waits for the inspection or a match: a pending, failed, unidentified or mismatched inspection stays visible, and the Job reports a wrong medium after the attempt checks it. Missing catalog Media is an error, not a fallback choice. Job creation is never presented as a finished Archive or Restore.

The top **All** tab and sidebar **Jobs** preserve an originating `/jobs` list URL and its
filters; other origins and direct detail links go to `/jobs`. Navigation tabs use route links so an already
selected tab still works; duplicate Library/All-jobs header buttons are absent.

Jobs filters use labeled, wrapping fields with explicit all-values and application-owned layout classes, independent of the MUI class-name prefix. Filters retain usable widths on narrow layouts rather than collapsing to truncated single-letter labels.

Jobs supports a kind filter before pagination. Media actions are contextual: **Properties** inspects identity/capabilities (on a Volume it asks for a Hard disk, listing every disk with why an unusable one is disabled, so only usable ones can be chosen, and then shows what the disk identifies as and its recommended Script group; Tape and Disc pickers never list Hard disks), **Scan** opens the Scan form for the device that reads the Media, **Add existing inventory to Library** admits a whole Media's recorded inventory without copying bytes, and **Add to Library** admits selected archive entries. In the Archive storage dialog a new Media's Name placeholder is its [default name](media-io.md#naming-a-new-media), from `InspectMediaResponse.default_name`, and an empty field creates the record with that name; for a tar FORMAT the Tape placeholder stays the barcode, because the tar inspection does not return `default_name`, so a name that the Tape info script suggests is used only when the field is left empty; the Disc burn dialog keeps the filesystem UUID placeholder because it inspects no blank disc before the burn. **Rename Media** appears for a single selected Media row and opens the application-owned name prompt prefilled with the current name; it changes only the Library name, and on success the row and the detail panel show the new name. A Media Scan's card names the Media its result was recorded to once it has applied it, and on a Volume counts the pending differences the read left for the Media page. A completed card whose listing skipped entries says the read did not reach every file and how many recorded copies keep their records; when the read stopped early, the failed card says the read stopped, that what it read was recorded and how many recorded copies it did not reach keep their records. A read that stopped before it read a file of a medium without a Library record recorded nothing, and its card shows only the failure. The results list what the read did not reach as Not read. A Media with pending differences offers **Resolve differences…** (「处理差异…」), as does a Volume whose check for them failed, since the dialog reads them itself and offers **Try again**; it lists the pending copies, labeled **Changed, pending** (「内容已变化，待处理」) or **Gone, pending** (「已不在介质上，待处理」), and asks, per kind and with nothing chosen in advance, whether they are the user's own edits or problems; a kind left unchosen stays pending. Health observations remain independent of accessibility and Job completion.

All Job kinds use the same card title/status/body/footer spacing and one shared virtualized result list. Archive, Restore and Scan results and their unloaded placeholders use one [row frame](../../frontend/src/components/job-file-list-item.tsx) with one fixed 72-pixel height that holds the path and up to two lines about it, insets, separators and text spacing; each Job supplies its own content. The list spans the whole result set from its first load, which requests its size through `include_total`, so the scrollbar covers every row and there is no page counter or Previous/Next control. Loaded pages form a sparse window cache bounded to 1,200 nearby rows. A visible range continues forwards or backwards from a nearby edge through the order key cursor; distant jumps use an offset request. Ten rows of viewport overscan fetch ahead without retaining the entire manifest. Cached scrolling does not start another request or loading indicator, and closing the dialog aborts its pending read. A path longer than its line and details longer than two lines use ellipsis with their full text available on hover; actions remain visible. Placeholders and populated rows have the same height, so resolving a page cannot change the scrollbar geometry. Unloaded positions render as placeholders, a failed window keeps its already loaded rows, and each Job kind declares only its listing, order key, empty label and row renderer. Paging a Job manifest listing outside the shared module fails `pnpm lint`. Scan uses one file findings view for both Location and Media inputs; its per-file rows omit a passed check and say Not checked only for a Media Scan's recorded copy that is unchanged or moved by its signature cache entry alone, never for a row of a Location or Library Scan; they retain every other Scan finding alongside Preview generation failures.

The card of a Media Scan of a [Media series member](scan.md#series-members) adds **Media header**, with its
finding, and **Parity shards passed**, out of those the Library records on the Media, to its counters. One
warning lists a Media header that did not pass and each damaged, missing or unreadable parity shard by
group and index, each with its finding and reason. A Media whose series data the Library does not record
shows a warning that says so instead. Neither announces pending differences, which a member's copies never
have.

A Calibration card uses the shared card shell, status label, failure alert, Cancel, View Log and
Delete; it has no result list and no Recreate. Its frame shows the shared
elapsed time, whether the Job writes test data, and **Measured Moves** as measured out of the sequence's total, which is also the bar's
percentage while `CALIBRATING`; writing test data has no denominator. A compact table lists the
measured moves in order, and fitted parameters appear with units under the labels of the Read
parameters form, with a link to that device's Read parameters. A card that observes its Job
complete reads the DEVICE Settings group again, because the Job replaced a set there.

Job cards keep their bodies mounted while offscreen; visibility gates only a shared serialized progress hook. One shared progress card owns the frame, its counter wording and the waiting/active/terminal classification that the status label and the action buttons read, so the three kinds render the same frame for the same phase and counter set. `QUEUED` displays **Queued — waiting for Media**, keeps **Cancel** available and suppresses another start and **Delete**; active attempts also suppress deletion. Live working phases take precedence over `COMPLETED` and `FAILED` while cleanup is active. Counter wording names the phase's own work: discovery reports **Found**, Preview reports **Generated**, comparison reports **Compared**, content, verification and publication report **Processed**, and copy reports **Copied**. An idle Scan keeps **Processed** for its retained counters; Archive and Restore keep **Copied**. A phase measured in items alone reports no byte counter, because the bytes beside a decoder count describe the source rather than the stage; the Job's own total rows stay visible beside it. The bar animates only while the Job is active on a stage of unknown length. An idle completed Job shows 100%, including before its counters load or when the workload is empty; active cleanup still uses its live stage progress. Other waiting or settled Jobs show a still bar at the percentage they have. The failure alert keeps its own space under the title. A settled attempt that carries a reason is shown as a failure whatever settled it, including the operator's own cancellation. Leaving a Job or hiding its card aborts its current read and prevents late publication, while completed snapshots remain visible. The Jobs list owns the bounded flex scroll region and pagination observer. Chonky synchronizes controlled rows before paint so loading completion cannot briefly show an empty folder.

### Media

Media names stay separate from the row's secondary line, which shows only the kind, for a Volume its recorded disk type when known, and the remaining capacity, with a [Media series](#media-series) member's place in its series below it, so prompts and breadcrumbs identify only the target; access and profile facts belong to the detail panel. The Media page's **Add existing inventory to Library** admits a Media's whole recorded inventory separately from any Scan, and **Add to Library** admits the selected signed regular archive entries or inventory directories; [directory descendants expand in bounded Media-path pages](library.md#backup-and-legacy-compatibility) and only ordinary signed content is added. Both run at once, without a count review or confirmation, since a File is found by its Library path and adding the same inventory again creates no duplicates while those Files stay where it put them: a pending **Adding to Library…** notice is followed by one naming the destination folder `Unforged/<Media identity>`, or by the error. [A Media Scan reads its device as soon as it holds it, a Disc allows Preview because it reads at random, and a Tape is read through fresh inventory of its recorded format](scan.md#media-scans). Position copies are labeled **Archived copies**, inventory deletion is **Remove from Library**, and **Clean up Library** explains its retention scope before execution. Single-Media operations reject multiple eligible selections with an actionable notice rather than silently doing nothing or choosing one. Context actions use Chonky's filtered action selection.

#### Tape Writes

The detail of a Tape [lists its writes](../../frontend/src/components/tape-writes.tsx), newest first, in the same collapsed
entries as Archived copies. An entry shows the time and the [write quality](library.md#tape-write-records) with the value
that decides it and, once opened, the values the drive reported, the drive and the Job. A value the drive did not report
is left out, an alert, a cleaning request and data that was not written appear only when there are any, and a Tape without
records says so. The list states facts, also above the limit: it is never a warning, names
no cause and recommends nothing. The page of a Job does not show the writes; its log has them.

The [command-line interface](../operations/cli.md) exposes the same named methods and projections to scripts and agents; [CLI E2E](../development/e2e-test.md) records its executable acceptance and the [local Demo](../development/demo.md#local-demo) remains a review surface.

The Media Properties dialog uses the shared detail surface, retaining Tape drive selection and physical inspection results in its body. A Disc offers its configured Disc devices the same way and shows the loaded disc's filesystem type, label and UUID with its identity; it has no create or register action.

Archive, Restore/Scan and Media Properties share the Tape device chooser. It lists all configured
Tape drives (never a Disc device) with busy reasons, disables busy operation choices and selects a drive automatically only
when exactly one available entry remains. Pending or failed device discovery is distinct from a
confirmed empty list. **Refresh devices** refreshes list facts; **Device details** and **Refresh
device details** explicitly request passive diagnostics, including for a busy entry. Reports keep
unknown facts visible and separate support, availability, validation and evidence. Supported
densities show each code with its LTO generation name from the same local table as read
parameters, or Unknown. These actions
do not replace cartridge inspection or authorize an operation. In Restore/Scan, changing Tape Media
preserves a pending device-list refresh, which clears its loading state when it settles. Selection
changes invalidate earlier cartridge inspection and device diagnostics, and in Scan a new
inspection decides again whether the Tape read fields are shown; closing or reopening a
dialog also invalidates its device-list reads. Device details
are not polled automatically; [Media/I/O](tape.md#device-observation-and-raw-transport) owns their
physical access rules.

### Media Series

The [series list](../../frontend/src/pages/media-series.tsx) at `/media/series` is a third tab beside
Files and Media, and each series has its page at `/media/series/:id`. **Create…** below the list opens the
same dialog as the storage dialog below, with no capacity filled in, and then the page of the new series. The page shows k, m, the shard
size, the creation and closing times and the scratch bytes in use; the members in series-number order
with their kind, name, identity, state, parity on Media and count of damaged, missing or unreadable
parity shards they hold; and the parity computation with its progress and remaining time, or why it
stopped. While an open series has a scratch directory that is not configured or cannot be read, the page
shows a hint that names `paths.data_shard_scratch` and `paths.parity_shard_scratch` of the service's
configuration. It reads again only while a computation runs or on **Refresh**. **Close the series…** opens
the Archive creation form for the series, and **Delete**, with a confirmation, is offered only for a
series without members.

On the Media page a member's row adds its series, series number, write state, closing and lost flags,
parity on Media and, when not zero, that count of damaged, missing or unreadable parity shards, from
one `InspectSeries` per listed series; when that read fails the row keeps what the Media list
reported. The detail panel shows the same facts with a link to the series. Before removing members,
the page asks the server with a dry run what the removal does: the confirmation says how many of them
stay marked lost with their copies and parity shards, and that selecting every member of a series
removes them.

The [series fields](../../frontend/src/components/archive-series-fields.tsx) of **Choose archive
storage** appear for a new Media of any kind (FORMAT):

- A searchable, clearable select offers the open series; empty means none. It starts from the
  [default series](media-series.md#writing-members), read each time the dialog opens, until the user
  changes it, and a changed choice stays when the storage type or device changes. A new Media waits for
  this read, because it joins its series for good; an APPEND does not.
- **Create…** asks for the name, k and m (4 and 2 at first) and the estimated capacity of one Media in
  GiB, which starts from the chosen Hard disk's capacity, the only one the dialog knows. It shows the
  shard size and the [scratch peaks](media-series.md#scratch-directories) per directory, while members
  are written and while the series closes, and then selects the new series.
- The dialog names the last member that the write seals. It warns, without stopping the write, when
  the Media's kind differs from the members' or a Volume or Disc joins a series with encrypted
  Tapes. It stops the write with the reason when the series is closed or being closed, and with a hint
  that names the two configuration keys while a scratch directory is not configured or cannot be read. A
  failed parity computation is a warning with its reason and stops no write here: the server
  computes again and decides.
- An APPEND to a member shows its series and series number without a choice. A sealed, lost or closing
  member is refused with the reason.

**Close a Media series…** in the Archive waitlist's footer opens the creation form with an open series
to choose instead of the file selection, the target Media count, Preview and signature cache options.
The series page opens it prefilled through `/archive?close_series=`*id*, and Recreate of such a Job
reopens it; neither touches the unsent selections. The Job's results list its parity shards by group,
index and closing Media, and its card counts parity shards instead of files. Its storage dialog names the
series and the next closing Media, which the Job's progress reports, and offers only an unregistered
Media and FORMAT.

An Archive's card names the phases waiting for parity, computing parity and writing parity shards
and shows their bytes, rate and remaining time from the stage, apart from the Job's own file counters.

### Preview

Video position and duration use the same fields from `days:hours:minutes:seconds`, omitting
leading days and hours only when they are zero in the total duration. The current position
retains those fields even at zero. The first displayed component has no leading zero;
following components have two digits. For example, a 65-second clip starts at `0:00 / 1:05`,
a two-hour clip at `0:00:00 / 2:00:00`, and a one-day clip at `0:00:00:00 / 1:00:00:00`.
Fractional seconds are rounded down; the display retains minutes and seconds for short clips.

The settings editor uses a searchable Type selector and one card at a time, without repeating the selected type as a card heading. Image/video types use descriptive names; multiple routes of the same type are distinguished by extensions. File extensions use a searchable multi-select: selection enables a route, deselection retains it disabled, and custom extensions remain editable. Per-kind helper capabilities supply suggestions; unconfirmed extensions stay visible rather than being discarded. Switching cards preserves unsaved edits, and Save returns to any card with invalid parameters. Basic fields cover generation enablement, type and output dimensions/format. Advanced holds helper execution, resource limits, extensions and video sampling. PNG quality is inapplicable and disabled without clearing its stored value. Video controls are **Minimum sampling interval** and **Maximum timeline frames**: long videos spread samples across the duration, and keyframe reuse can produce fewer frames. The Supported formats section reports the saved helper, not an unsaved command draft. Check and Retry use that saved helper; a successful settings Save refreshes its report. Failed or pending reads retain prior information and the draft. Disabling a kind or extension retains its parameters. The helper path, input pixel limit and timeout are read after a file acquires an execution slot; changes do not alter the Job's frozen output dimensions, format or quality. `yatm-cli preview capabilities` exposes the same [helper probe and generation-enablement check](preview.md#generation) the form relies on. [A later failure creating Archive's companion does not invalidate the prepared Archive](archive.md).

Unchecking an extension retains its disabled route. Deleting its selected chip removes that route, allowing corrections or reassignment to another configured generator without discarding the other draft settings.

## File and Version Display States

The primary color combines current local presence with known default Restore candidates. It does not measure health or archive recency.

| Local original | Known selectable archive copy | Color | Short meaning |
| --- | --- | --- | --- |
| Present | Yes | Green | Local and archived |
| Present | No | Yellow | Local only |
| Missing or unlinked | Yes | Blue | Archive only |
| Missing or unlinked | No | Red | No available content source |
| Either axis unknown | Any | Gray | Identify the unconfirmed axis |

Present requires a current observation; FileLocation existence alone is insufficient. Missing means the associated path was observed absent. Unlinked means no association, not proof that matching bytes do not exist elsewhere. Inaccessible and unobservable originals remain unknown. With unknown current content and no selectable historical copy, archive coverage is unknown rather than definitely absent. A saved version without a selectable Position does not count as an archived copy. Unchecked copies can be candidates; known damaged, missing or unreadable copies are excluded by default. Candidate existence never promises immediate Media accessibility.

| Additional scenario | Primary color and supplement |
| --- | --- |
| Present; current content has a candidate | Green |
| Present; current content uncovered but history has a candidate | Green + unarchived-change marker |
| Present; current content unknown but history has a candidate | Green + unknown-content marker |
| Present; current content unknown and no historical candidate | Gray: archive unconfirmed |
| Missing/unlinked; latest saved version has a candidate | Blue; distinguish missing from unlinked in the tooltip |
| Missing/unlinked; only an older version has a candidate | Blue + latest-version-unavailable warning |
| Missing/unlinked; every saved version lacks candidates | Red |
| Present; known saved copies are all unusable | Yellow + copy-problem marker when current coverage is known; gray when it remains unknown |
| Original inaccessible; history has a candidate | Gray: local inaccessible, archive known |
| Original unchecked; history has a candidate | Gray: local unconfirmed, archive known |
| Candidate remains, but another recorded copy is abnormal | Green or blue by local presence + copy-problem marker |

Lists retain at most one supplement: copy/latest-version problem, then unarchived changes, then unknown content. Inspector and tooltips retain all facts. Shape and accessible text accompany color. Directories reserve the same status-column width but do not invent recursive coverage.

[Copy health](library.md#copy-health) records historical actual-read observations and time, with no automatic expiry, and does not control the primary color. File/FileVersion display states are derived projections, not persisted state machines; [Restore outcomes](restore.md#restore-outcomes) remain separate.

## Identical Files

[The tool](../../frontend/src/pages/identical.tsx) separates Library connected histories from scoped Location originals. One continuous sparse Chonky list spans all groups with a global scrollbar; unloaded positions retain their row geometry with passive placeholders and visible pages load automatically. One list-level indicator reports pending reads; an error leaves quiet gaps and an explicit Retry rather than rows that claim to be loading forever. Group headers are not file identities and show only the member count. **Find** follows the scope controls it runs, and no caption restates what a group means; the Locations no-result state points to Scan for updating content information. Group selection and actions remain scoped, and the right Inspector follows the last operated member while actions consume the full selection.

Selected members remain pinned while pages are replaced, including selection changes made during a pending sort or hidden-file lookup. Page replacement and selected-row position updates happen together, so the virtual list never receives the same member at both its old and new positions. Chonky's selection-change event owns that selection; click/open snapshots describe the action's earlier state and only choose the Inspector member.

Opening the tool queries nothing: an explicit **Find** starts a global search and repeats it on demand, and a source or scope change clears results and selection. The Locations source has a searchable multi-select whose chips are the selected whole Locations. The retained result supplies bounded rows for arbitrary scroll positions; missing pages retry without discarding loaded pages. The hidden-file toggle switches between two positions computed by the same Find, keeping the previous projection visible until replacement rows and selected positions are ready. A transient read failure keeps that projection; a shorter result clamps the viewport to its new end. The list exposes only **Sort by size**, using the same control as ordinary lists. Groups start largest first; selecting it reverses and remembers the direction. Members stay in ascending path order. The retained indexes supply both directions without another Find. Sorting keeps the current rows visible until the replacement viewport, selected rows and collapsed/removed group positions are ready together. Delete, Keep and Merge wait while a sort remaps row positions; sorting also waits for active file operations. Date sorting, view switching, folders-first and Select all are unavailable on this sparse list. A result lost through expiration or restart asks for another Find rather than silently searching again; other failures, including a Merge rejected for a busy or unverified Location, keep the result. Version removal remains available through the shared Saved versions detail.

Independent Remove requests may overlap, including different files in one Location. The action is labeled **Delete**, as in ordinary file lists; its confirmation explains that the selected files move to Trash. Identical Delete and Keep confirmations close after admission; per-file progress and failure remain in the list, allowing another file to be deleted while the first request is pending; at most four Delete requests run at once and later ones queue. Find stays available while Delete, Keep or Merge runs. A new Find closes the previous result at once, and an operation still running updates only the result it started from, so the new result can show rows that operation later changes, as another file browser window would. A physically removed row disappears when its result arrives; a publication-pending row also disappears with an explicit Library warning. Failed and unprocessed rows retain diagnostics. Changed groups show their remaining file count but are not regrouped until Find; Keep and Merge are unavailable on them. Merge confirmation states that the chosen File retains its original while the others move to Library Trash and lose original links without deleting their disk bytes. A successful Merge removes its group; partial Keep updates the affected members, including members that were not loaded. Neither these actions nor Inspector or metadata updates automatically start a new Find. [Library](library.md#identical-file-tools) owns matching, merge, Trash and historical Job semantics.

## Localization

The interface is available in English and Simplified Chinese. The choice is a per-browser preference
stored in `localStorage` as `yatm.locale`, not a server setting; without a stored choice, a browser
language beginning with `zh` selects Simplified Chinese and anything else English. It is changed in
**Settings → General → Language**. Changing it remounts the application under the new language, so
while the page has unsaved changes the choice first asks to discard them and switches only on confirmation.

Translation is gettext-style: the English source text in the code is the message key, and each language has one PO
catalog under [frontend/src/locales](../../frontend/src/locales). The `en` catalog exists because production
builds keep only message ids in code; `zh-CN` carries the translations. A new or changed UI string needs its zh-CN
translation in the same change, and `pnpm check` fails on a stale catalog or an untranslated entry.
The [frontend conventions](../../frontend/README.md#localization) own the authoring pattern.

Scope: the frontend, including the file browser, MUI components and date pickers, is translated. Free text
produced by the backend (gRPC error messages, Job errors, unavailability reasons and other details), the
command-line interface and the CLI Skill stay English. Translating backend text would need error codes, which is an
API change. Chonky's few strings that are hardcoded in the library, such as the path-copy messages, also stay English.

Domain terms use the fixed `_Chinese_` rendering of the matching [CONTEXT](../../CONTEXT.md) entry; Archive is never
rendered as a backup word. A term without a rendering there is proposed to the developer rather than invented.
Units and number or date formats follow the language: dates use the browser's regional format in English and
`zh-CN` otherwise.
