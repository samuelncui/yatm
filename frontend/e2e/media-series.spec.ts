import { expect, test, type Locator, type Page, type Route } from "@playwright/test";
import {
  ArchiveItem,
  ArchiveWriteMode,
  CompressionLevel,
  CopyStatus,
  CreateArchiveJobRequest,
  CreateArchiveJobResponse,
  CreateSeriesRequest,
  CreateSeriesResponse,
  DeviceKind,
  DeviceSettings,
  EntryKind,
  FileScope,
  FilesEntry,
  GeneralSettings,
  GetArchiveJobCreationResponse,
  GetArchiveJobProgressRequest,
  GetArchiveJobProgressResponse,
  GetJobRequest,
  GetJobResponse,
  GetSettingsRequest,
  GetSettingsResponse,
  InspectDeviceResponse,
  InspectSeriesRequest,
  InspectSeriesResponse,
  Job,
  JobKind,
  JobStatus,
  LibrarySettings,
  ListArchiveJobFilesResponse,
  ListDevicesResponse,
  ListFilesResponse,
  ListLocationsResponse,
  ListMediaResponse,
  ListSeriesRequest,
  ListSeriesResponse,
  Media,
  MediaKind,
  MediaSeries,
  SeriesMember,
  SeriesWriteState,
  SettingsGroup,
  WriteArchiveMediaRequest,
  WriteArchiveMediaResponse,
} from "../src/entity";
import { tapeProfile } from "../src/test/media-profile";

// The Media series workflow through the rendered application: create a series in the write
// dialog, write its first member, follow the series page and close a series. Every service request is
// intercepted, so no Media, device or Library is touched.
const fulfill = async (route: Route, data: Uint8Array) => {
  const header = Buffer.alloc(5);
  header.writeUInt32BE(data.length, 1);
  const trailer = Buffer.from("grpc-status: 0\r\n");
  const trailerHeader = Buffer.alloc(5);
  trailerHeader[0] = 0x80;
  trailerHeader.writeUInt32BE(trailer.length, 1);
  await route.fulfill({ contentType: "application/grpc-web+proto", body: Buffer.concat([header, data, trailerHeader, trailer]) });
};
const requestBytes = (route: Route) => route.request().postDataBuffer()!.subarray(5);
const select = async (page: Page, scope: Page | Locator, name: string, option: string) => {
  await scope.getByRole("combobox", { name, exact: true }).click();
  await page.getByRole("option", { name: option, exact: true }).click();
};
const expectFits = async (scope: Locator) => {
  const geometry = await scope.evaluate((element) => ({
    left: element.getBoundingClientRect().left,
    right: element.getBoundingClientRect().right,
    viewport: window.innerWidth,
    overflow: element.scrollWidth > element.clientWidth + 1,
    pageOverflow: document.documentElement.scrollWidth > window.innerWidth + 1,
  }));
  expect(geometry.left).toBeGreaterThanOrEqual(0);
  expect(geometry.right).toBeLessThanOrEqual(geometry.viewport);
  expect(geometry.overflow).toBe(false);
  expect(geometry.pageOverflow).toBe(false);
};

const gib = 1n << 30n;
const tape = (id: bigint, number: bigint, init: Parameters<typeof Media.create>[0] = {}) =>
  Media.create({
    id,
    kind: MediaKind.TAPE,
    identity: `PHT00${number}`,
    name: `Photos tape ${number}`,
    profile: { kind: { oneofKind: "tape", tape: tapeProfile("tar_pax_v1") } },
    capacityBytes: 1397n * gib,
    writtenBytes: 1390n * gib,
    encryptionKeySaved: true,
    createdAtNs: 1787000000000000000n + id,
    seriesId: 5n,
    seriesNumber: number,
    writeState: SeriesWriteState.SEALED,
    ...init,
  });
const photos = MediaSeries.create({ id: 5n, name: "Photos 2026", k: 4, m: 2, shardSizeBytes: 232n * gib, createdAtNs: 1786000000000000000n });
const closedSeries = MediaSeries.create({ ...photos, id: 4n, name: "Photos 2025", closedAtNs: 1785000000000000000n });

const fixture = async (page: Page) => {
  const state = {
    series: [photos, closedSeries],
    members: new Map<bigint, SeriesMember[]>([
      [
        5n,
        [
          SeriesMember.create({ media: tape(11n, 1n), parityOnMedia: 2 }),
          SeriesMember.create({ media: tape(12n, 2n), parityOnMedia: 1 }),
          SeriesMember.create({ media: tape(13n, 3n, { writeState: SeriesWriteState.WRITING, writtenBytes: 600n * gib }), parityOnMedia: 0 }),
        ],
      ],
    ]),
    creates: [] as CreateSeriesRequest[],
    writes: [] as WriteArchiveMediaRequest[],
    archives: [] as CreateArchiveJobRequest[],
    seriesReads: [] as bigint[],
    unexpected: [] as string[],
  };
  await page.route("**/services/**", async (route) => {
    const method = new URL(route.request().url()).pathname.replace(/^\/services\//, "");
    switch (method) {
      case "yatm.v1.LocationService/List":
        return fulfill(route, ListLocationsResponse.toBinary(ListLocationsResponse.create()));
      case "yatm.v1.SettingsService/Get": {
        const { group } = GetSettingsRequest.fromBinary(requestBytes(route));
        const value =
          group === SettingsGroup.DEVICE
            ? {
                oneofKind: "device" as const,
                device: DeviceSettings.create({
                  builtinCompression: { enabled: false, algorithm: "zstd", level: CompressionLevel.DEFAULT, workers: 4, frameSizeMib: 16 },
                }),
              }
            : group === SettingsGroup.GENERAL
              ? { oneofKind: "general" as const, general: GeneralSettings.create() }
              : { oneofKind: "library" as const, library: LibrarySettings.create() };
        return fulfill(route, GetSettingsResponse.toBinary(GetSettingsResponse.create({ value: { value } })));
      }
      case "yatm.v1.FilesService/List":
        return fulfill(
          route,
          ListFilesResponse.toBinary(
            ListFilesResponse.create({
              scope: FileScope.ALL,
              directory: FilesEntry.create({
                name: "Library",
                kind: EntryKind.DIRECTORY,
                reference: { target: { oneofKind: "fileId", fileId: 0n } },
              }),
              totalEntryCount: 0n,
            }),
          ),
        );
      case "yatm.v1.MediaService/ListDevices":
        return fulfill(route, ListDevicesResponse.toBinary(ListDevicesResponse.create({ devices: [{ device: "/dev/nst0", kind: DeviceKind.TAPE }] })));
      case "yatm.v1.MediaService/InspectDevice":
        return fulfill(route, InspectDeviceResponse.toBinary(InspectDeviceResponse.create({ writable: true })));
      // The detail of a Tape lists its writes; none is recorded here.
      case "yatm.v1.MediaService/ListTapeWrites":
        return fulfill(route, new Uint8Array());
      case "yatm.v1.MediaService/List": {
        const media = [...state.members.values()].flat().flatMap((member) => (member.media ? [member.media] : []));
        return fulfill(route, ListMediaResponse.toBinary(ListMediaResponse.create({ media })));
      }
      case "yatm.v1.MediaService/ListSeries": {
        const { openOnly } = ListSeriesRequest.fromBinary(requestBytes(route));
        const series = state.series.filter(({ closedAtNs }) => !openOnly || closedAtNs === undefined);
        return fulfill(route, ListSeriesResponse.toBinary(ListSeriesResponse.create({ series })));
      }
      case "yatm.v1.MediaService/InspectSeries": {
        const { id } = InspectSeriesRequest.fromBinary(requestBytes(route));
        state.seriesReads.push(id);
        const reply = InspectSeriesResponse.create({
          series: state.series.find((series) => series.id === id),
          members: state.members.get(id) ?? [],
          dataShardScratchBytes: 1624n * gib,
          parityShardScratchBytes: 232n * gib,
          computation: id === 5n ? { group: 2n, doneBytes: 420n * gib, totalBytes: 1392n * gib, remainingMs: 2100000n } : undefined,
        });
        return fulfill(route, InspectSeriesResponse.toBinary(reply));
      }
      case "yatm.v1.MediaService/CreateSeries": {
        const request = CreateSeriesRequest.fromBinary(requestBytes(route));
        state.creates.push(request);
        const created = MediaSeries.create({
          id: 6n,
          name: request.name,
          k: request.k,
          m: request.m,
          shardSizeBytes: 232n * gib,
          createdAtNs: 1787200000000000000n,
        });
        state.series = [created, ...state.series];
        return fulfill(route, CreateSeriesResponse.toBinary(CreateSeriesResponse.create({ series: created })));
      }
      case "yatm.v1.JobService/Get": {
        const { id } = GetJobRequest.fromBinary(requestBytes(route));
        return fulfill(route, GetJobResponse.toBinary(GetJobResponse.create({ job: Job.create({ id, kind: JobKind.ARCHIVE, status: JobStatus.READY }) })));
      }
      case "yatm.v1.ArchiveJobService/GetCreation":
        return fulfill(route, GetArchiveJobCreationResponse.toBinary(GetArchiveJobCreationResponse.create()));
      // Job 20 archives files; Job 21 closes the series.
      case "yatm.v1.ArchiveJobService/GetProgress": {
        const { id } = GetArchiveJobProgressRequest.fromBinary(requestBytes(route));
        const reply = GetArchiveJobProgressResponse.create({
          progress: { totalKnown: true, totalFileCount: 9n },
          defaultSeriesId: id === 20n ? 5n : undefined,
          closeSeriesId: id === 21n ? 5n : undefined,
          nextClosingMedia: id === 21n ? 1 : 0,
        });
        return fulfill(route, GetArchiveJobProgressResponse.toBinary(reply));
      }
      case "yatm.v1.ArchiveJobService/WriteMedia":
        state.writes.push(WriteArchiveMediaRequest.fromBinary(requestBytes(route)));
        return fulfill(route, WriteArchiveMediaResponse.toBinary(WriteArchiveMediaResponse.create()));
      case "yatm.v1.ArchiveJobService/Create":
        state.archives.push(CreateArchiveJobRequest.fromBinary(requestBytes(route)));
        return fulfill(route, CreateArchiveJobResponse.toBinary(CreateArchiveJobResponse.create({ job: { id: 21n, kind: JobKind.ARCHIVE } })));
      case "yatm.v1.ArchiveJobService/ListFiles": {
        const items = [
          [2n, 2, 1],
          [3n, 1, 1],
          [3n, 2, 2],
        ].map(([group, index, closingMedia], position) =>
          ArchiveItem.create({
            id: BigInt(position + 1),
            status: CopyStatus.PENDING,
            sizeBytes: 232n * gib,
            parityShard: { group: BigInt(group), index: Number(index), closingMedia: Number(closingMedia) },
          }),
        );
        return fulfill(route, ListArchiveJobFilesResponse.toBinary(ListArchiveJobFilesResponse.create({ items, totalFileCount: 3n })));
      }
      default:
        state.unexpected.push(method);
        return route.abort();
    }
  });
  return state;
};

for (const viewport of [
  { name: "desktop", width: 1440, height: 1000 },
  { name: "narrow", width: 390, height: 844 },
]) {
  test(`a Media series is created, joined, followed and closed on ${viewport.name}`, async ({ page }, info) => {
    await page.setViewportSize(viewport);
    const state = await fixture(page);
    const shot = (name: string) => page.screenshot({ animations: "disabled", path: info.outputPath(`${name}-${viewport.name}.png`) });

    // The write dialog preselects the default series and says what joining it does.
    await page.goto("/jobs/20");
    await page.getByRole("button", { name: "Choose archive storage", exact: true }).click();
    const write = page.getByRole("dialog", { name: "Choose archive storage", exact: true });
    await select(page, write, "Storage type", "Tape");
    const series = write.getByRole("combobox", { name: "Media series", exact: true });
    await expect(series).toHaveValue(/^Photos 2026 /);
    await expect(write.getByText("The new Media gets series number 4.")).toBeVisible();
    await expect(write.getByText(/^Photos tape 3 \(series number 3\) is not sealed/)).toBeVisible();
    await series.scrollIntoViewIfNeeded();
    await expectFits(write);
    await shot("write-dialog");

    // Closed series are not offered.
    await series.fill("Photos");
    await expect(page.getByRole("option", { name: /^Photos 2026/ })).toBeVisible();
    await expect(page.getByRole("option", { name: /^Photos 2025/ })).toHaveCount(0);
    await page.getByRole("option", { name: /^Photos 2026/ }).click();
    await expect(series).toHaveValue(/^Photos 2026 /);
    await series.hover();
    await write.getByRole("button", { name: "Clear", exact: true }).click();
    await expect(series).toHaveValue("");
    await expect(write.getByText("Optional. Parity lets the Media of a series replace a lost one.")).toBeVisible();

    await write.getByRole("button", { name: "Create…", exact: true }).click();
    const create = page.getByRole("dialog", { name: "Create Media series", exact: true });
    await create.getByRole("textbox", { name: "Name" }).fill("Documents");
    await create.getByRole("spinbutton", { name: /^Estimated capacity/ }).fill("1397");
    await expect(create.getByText("Shard size: 232.83 GB")).toBeVisible();
    await expect(create.getByRole("table", { name: "Scratch space" })).toBeVisible();
    await expectFits(create);
    await shot("create-series");
    await create.getByRole("button", { name: "Create", exact: true }).click();
    await expect(create).toHaveCount(0);
    expect(state.creates.map(({ name, k, m, capacityBytes }) => ({ name, k, m, capacityBytes }))).toEqual([
      { name: "Documents", k: 4, m: 2, capacityBytes: 1397n * gib },
    ]);
    await expect(series).toHaveValue(/^Documents /);
    await expect(write.getByText("The new Media gets series number 1.")).toBeVisible();
    await write.getByRole("textbox", { name: "Tape barcode" }).fill("DOC001");
    await write.getByRole("textbox", { name: "Confirm FORMAT barcode" }).fill("DOC001");
    await write.getByRole("button", { name: "Start archive", exact: true }).click();
    await expect(write).toHaveCount(0);
    expect(state.writes).toHaveLength(1);
    expect(state.writes[0].target).toMatchObject({ mode: ArchiveWriteMode.FORMAT, identity: "DOC001", seriesId: 6n });

    // The Media page reads each series once for all of its members.
    state.seriesReads.length = 0;
    await page.goto("/media");
    await expect(page.getByText(/Photos 2026 · series number 2 · Sealed · parity on Media 1\/2/)).toBeVisible();
    expect(state.seriesReads).toEqual([5n]);
    await page.locator('[data-chonky-file-id="13"]').click();
    const facts = page.getByRole("region", { name: "Media series" });
    await expect(facts).toContainText("Not sealed");
    await expect(facts).toContainText("0/2");
    await shot("media-page");
    // The Inspector column has no room for its values at the narrow width, so the link is opened by keyboard.
    await facts.getByRole("link", { name: "Photos 2026" }).press("Enter");
    await expect(page).toHaveURL(/\/media\/series\/5$/);

    // The already selected tab returns from the series to the list.
    await page.getByRole("tab", { name: "Media series", exact: true }).click();
    await expect(page).toHaveURL(/\/media\/series$/);
    await expect(page.getByRole("row", { name: /Photos 2025/ })).toContainText("Closed");
    await shot("series-list");
    await page.getByRole("link", { name: "Photos 2026", exact: true }).click();
    await expect(page.getByRole("heading", { name: "Photos 2026", exact: true })).toBeVisible();
    await expect(page.getByText(/Parity group 2 · .* · Remaining: About 35:00/)).toBeVisible();
    await expect(page.getByRole("row", { name: /PHT002/ })).toContainText("1/2");
    await expectFits(page.locator(".app-page"));
    await shot("series-page");

    // Its close action opens the Archive form for this series, without file options.
    await page.getByRole("link", { name: "Close the series…", exact: true }).click();
    const closing = page.getByRole("dialog", { name: "Close a Media series", exact: true });
    await expect(closing.getByRole("combobox", { name: /^Media series/ })).toHaveValue(/^Photos 2026 /);
    await expect(closing.getByRole("textbox", { name: "Target Media count" })).toHaveCount(0);
    await expectFits(closing);
    await shot("closing-form");
    await closing.getByRole("button", { name: "Prepare archive", exact: true }).click();
    await expect(page).toHaveURL(/\/jobs\/21$/);
    expect(state.archives).toHaveLength(1);
    expect(state.archives[0].spec).toMatchObject({ closeSeriesId: 5n, selections: [] });

    // The Job lists parity shards and writes only new Media.
    await page.getByRole("button", { name: "Results", exact: true }).click();
    const results = page.getByRole("dialog", { name: "Archive results" });
    await expect(results.getByText("Parity group 3 · parity shard 2")).toBeVisible();
    await expect(results.getByText(/closing Media 2/)).toBeVisible();
    await expect(results).toHaveCSS("opacity", "1");
    await shot("closing-results");
    await results.getByRole("button", { name: "Close", exact: true }).click();
    await page.getByRole("button", { name: "Choose archive storage", exact: true }).click();
    await expect(write.getByText(/Next is closing Media 1 of 2/)).toBeVisible();
    await select(page, write, "Storage type", "Tape");
    await expect(write.getByRole("textbox", { name: "Confirm FORMAT barcode" })).toBeVisible();
    await expect(write.getByRole("combobox", { name: "Media series" })).toHaveCount(0);
    await write.getByText(/Next is closing Media 1 of 2/).scrollIntoViewIfNeeded();
    await expectFits(write);
    await shot("closing-write-dialog");
    expect(state.unexpected).toEqual([]);
  });
}
