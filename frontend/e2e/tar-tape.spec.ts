import { expect, test, type Locator, type Page, type Route } from "@playwright/test";
import {
  ArchiveWriteMode,
  CopyStatus,
  DeviceKind,
  DeviceFeature,
  DeviceFeatureKind,
  DeviceFeatureSupport,
  DeviceFeatureAvailability,
  DeviceFeatureEvidence,
  TapeGeometryLimits,
  TapeReadOrder,
  TapeReadParameters,
  CompressionLevel,
  DeviceSettings,
  DeviceSummary,
  GetArchiveJobProgressResponse,
  GetJobRequest,
  GetJobResponse,
  GetRestoreJobProgressResponse,
  GetSettingsRequest,
  GetSettingsResponse,
  InspectDeviceRequest,
  InspectDeviceResponse,
  InspectMediaRequest,
  InspectMediaResponse,
  Job,
  JobKind,
  JobStatus,
  ListDevicesResponse,
  ListLocationsResponse,
  ListMediaRequest,
  ListMediaResponse,
  ListRestoreJobMediaResponse,
  Media,
  MediaKind,
  Progress,
  ReadMediaTarget,
  RestoreMediaRequest,
  RestoreMediaResponse,
  SettingsGroup,
  TapeRecordMode,
  TarFormat,
  UpdateSettingsRequest,
  UpdateSettingsResponse,
  WriteArchiveMediaRequest,
  WriteArchiveMediaResponse,
} from "../src/entity";
import { tapeProfile } from "../src/test/media-profile";

// Rendered consumer acceptance uses the existing browser runner and generated API messages.
// It exercises forms and submissions; it does not qualify physical I/O or a release package.
const baseline = TarFormat.create({ recordMode: TapeRecordMode.VARIABLE, recordBytes: 262144 });
const devices = [DeviceSummary.create({ device: "drive-a", kind: DeviceKind.TAPE }), DeviceSummary.create({ device: "drive-b", kind: DeviceKind.TAPE })];
const rawTape = Media.create({
  id: 7n,
  name: "Tar cartridge",
  identity: "ABC123",
  kind: MediaKind.TAPE,
  profile: {
    kind: {
      oneofKind: "tape",
      tape: tapeProfile("tar_pax_v1"),
    },
  },
});
const ltfsTape = Media.create({ ...rawTape, profile: { kind: { oneofKind: "tape", tape: tapeProfile("ltfs_v1") } } });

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
const fixture = async (page: Page) => {
  const state = {
    settings: DeviceSettings.create({
      builtinCompression: { enabled: false, algorithm: "zstd", level: CompressionLevel.DEFAULT, workers: 4, frameSizeMib: 16 },
      devices: [
        {
          device: "drive-a",
          options: {
            oneofKind: "tape",
            tape: { readOrder: TapeReadOrder.UNSPECIFIED, defaultFormat: "tar_pax_v1", tarFormat: baseline, readParameters: [] },
          },
        },
        {
          device: "drive-b",
          options: {
            oneofKind: "tape",
            tape: { readOrder: TapeReadOrder.UNSPECIFIED, defaultFormat: "ltfs_v1", tarFormat: { ...baseline, recordBytes: 131072 }, readParameters: [] },
          },
        },
      ],
    }),
    registered: [] as Media[],
    readTape: rawTape,
    inspections: [] as string[],
    cartridgeInspections: 0,
    writes: [] as WriteArchiveMediaRequest[],
    reads: [] as ReadMediaTarget[],
    settingsUpdates: 0,
    supportedDensityCodes: [] as number[],
    unexpected: [] as string[],
  };
  await page.route("**/services/**", async (route) => {
    const method = new URL(route.request().url()).pathname.replace(/^\/services\//, "");
    switch (method) {
      case "yatm.v1.LocationService/List":
        return fulfill(route, ListLocationsResponse.toBinary(ListLocationsResponse.create()));
      case "yatm.v1.SettingsService/Get": {
        const request = GetSettingsRequest.fromBinary(requestBytes(route));
        expect(request.group).toBe(SettingsGroup.DEVICE);
        return fulfill(route, GetSettingsResponse.toBinary(GetSettingsResponse.create({ value: { value: { oneofKind: "device", device: state.settings } } })));
      }
      case "yatm.v1.SettingsService/Update": {
        const request = UpdateSettingsRequest.fromBinary(requestBytes(route));
        expect(request.value?.value.oneofKind).toBe("device");
        const value = request.value?.value;
        if (value?.oneofKind !== "device") throw new Error("Device Settings update required");
        state.settings = DeviceSettings.clone(value.device);
        state.settingsUpdates++;
        return fulfill(route, UpdateSettingsResponse.toBinary(UpdateSettingsResponse.create({ value: request.value })));
      }
      case "yatm.v1.MediaService/ListDevices":
        return fulfill(route, ListDevicesResponse.toBinary(ListDevicesResponse.create({ devices })));
      case "yatm.v1.MediaService/InspectDevice": {
        state.inspections.push(method);
        // A requested tar write is answered as writable.
        const inspected = InspectDeviceRequest.fromBinary(requestBytes(route));
        return fulfill(
          route,
          InspectDeviceResponse.toBinary(
            InspectDeviceResponse.create({
              device: devices.find((value) => value.device === inspected.device),
              ...(inspected.writeTarget ? { writable: true } : {}),
              report: {
                oneofKind: "tape",
                tape: {
                  supportedDensityCodes: state.supportedDensityCodes,
                  encryptionEnabled: false,
                  features: [
                    DeviceFeature.create({
                      feature: DeviceFeatureKind.END_OF_WRAP_POSITION,
                      support: DeviceFeatureSupport.SUPPORTED,
                      evidence: DeviceFeatureEvidence.REPORTED,
                      limits: {
                        oneofKind: "geometry",
                        geometry: TapeGeometryLimits.create({ allWraps: true, reportedWraps: 0, source: "synthetic long REOWP response" }),
                      },
                    }),
                    DeviceFeature.create({
                      feature: DeviceFeatureKind.SOFTWARE_READ_ORDER,
                      availability: DeviceFeatureAvailability.UNAVAILABLE,
                      detail: "No qualified geometry/timing model; Auto falls back to Logical",
                    }),
                  ],
                },
              },
            }),
          ),
        );
      }
      case "yatm.v1.MediaService/Inspect": {
        state.cartridgeInspections++;
        const request = InspectMediaRequest.fromBinary(requestBytes(route));
        const reply =
          new URL(page.url()).pathname === "/jobs/20"
            ? InspectMediaResponse.create({ identity: request.identity ?? "" })
            : InspectMediaResponse.create({ identity: state.readTape.identity, media: state.readTape });
        return fulfill(route, InspectMediaResponse.toBinary(reply));
      }
      case "yatm.v1.MediaService/List": {
        const request = ListMediaRequest.fromBinary(requestBytes(route));
        const media =
          request.param.oneofKind === "ids"
            ? [state.readTape].filter((value) => request.param.oneofKind === "ids" && request.param.ids.ids.includes(value.id))
            : request.param.oneofKind === "list" && request.param.list.kinds.includes(MediaKind.TAPE)
              ? state.registered
              : [];
        return fulfill(route, ListMediaResponse.toBinary(ListMediaResponse.create({ media })));
      }
      case "yatm.v1.JobService/Get": {
        const request = GetJobRequest.fromBinary(requestBytes(route));
        const kind = request.id === 20n ? JobKind.ARCHIVE : JobKind.RESTORE;
        return fulfill(
          route,
          GetJobResponse.toBinary(
            GetJobResponse.create({
              job: Job.create({ id: request.id, kind, status: JobStatus.READY }),
            }),
          ),
        );
      }
      // The write dialog reads whether its Job closes a Media series; this one archives files.
      case "yatm.v1.ArchiveJobService/GetCreation":
        return fulfill(route, new Uint8Array());
      case "yatm.v1.ArchiveJobService/GetProgress":
        return fulfill(
          route,
          GetArchiveJobProgressResponse.toBinary(GetArchiveJobProgressResponse.create({ progress: Progress.create({ totalKnown: true, totalFileCount: 1n }) })),
        );
      // The card reads the folder the Job writes to; this request was not kept.
      case "yatm.v1.RestoreJobService/GetCreation":
        return fulfill(route, new Uint8Array());
      case "yatm.v1.RestoreJobService/GetProgress":
        return fulfill(
          route,
          GetRestoreJobProgressResponse.toBinary(GetRestoreJobProgressResponse.create({ progress: Progress.create({ totalKnown: true, totalFileCount: 1n }) })),
        );
      case "yatm.v1.RestoreJobService/ListMedia":
        return fulfill(
          route,
          ListRestoreJobMediaResponse.toBinary(ListRestoreJobMediaResponse.create({ media: [{ mediaId: state.readTape.id, status: CopyStatus.PENDING }] })),
        );
      case "yatm.v1.ArchiveJobService/WriteMedia": {
        state.writes.push(WriteArchiveMediaRequest.fromBinary(requestBytes(route)));
        return fulfill(route, WriteArchiveMediaResponse.toBinary(WriteArchiveMediaResponse.create()));
      }
      case "yatm.v1.RestoreJobService/RestoreMedia": {
        const target = RestoreMediaRequest.fromBinary(requestBytes(route)).target!;
        state.reads.push(target);
        return fulfill(route, RestoreMediaResponse.toBinary(RestoreMediaResponse.create()));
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
  test(`Device Settings preserves inactive values and exposes Advanced errors on ${viewport.name}`, async ({ page }, testInfo) => {
    await page.setViewportSize(viewport);
    const state = await fixture(page);
    await page.goto("/settings/devices");
    await expect(page.locator('meta[name="yatm-commit"]')).toHaveAttribute("content", process.env.YATM_BROWSER_COMMIT!);
    const advanced = page.getByRole("button", { name: /^Advanced/ });
    await expect(advanced).toHaveAttribute("aria-expanded", "false");
    await advanced.click();
    const size = page.getByRole("spinbutton", { name: "Record size (bytes)" });
    await size.fill("513");
    await advanced.click();
    await page.getByRole("button", { name: "Save", exact: true }).click();
    await expect(advanced).toHaveAttribute("aria-expanded", "true");
    await expect(page.getByText(/Record size must be a multiple/)).toBeVisible();
    await expect(size).toHaveValue("513");
    await size.scrollIntoViewIfNeeded();
    await page.screenshot({ animations: "disabled", path: testInfo.outputPath(`device-settings-error-${viewport.name}.png`) });
    expect(state.settingsUpdates).toBe(0);
    await size.fill("524288");
    // Read order remains available outside Advanced after correcting a hidden field.
    await select(page, page, "Read order", "Auto");
    await select(page, page, "Default Tape format", "LTFS");
    await page.getByRole("button", { name: "Save", exact: true }).click();
    await expect(page.getByText("Settings saved.")).toBeVisible();
    expect(state.settings.devices[0].options.oneofKind === "tape" && state.settings.devices[0].options.tape.tarFormat).toEqual({
      ...baseline,
      recordBytes: 524288,
    });
    expect(state.settings.devices[0].options.oneofKind === "tape" && state.settings.devices[0].options.tape.readOrder).toBe(TapeReadOrder.AUTO);
    expect(state.settings.devices[1].options.oneofKind === "tape" && state.settings.devices[1].options.tape.readOrder).toBe(TapeReadOrder.UNSPECIFIED);
    // The page asked the drive once when it opened; Save asks it nothing.
    expect(state.inspections).toHaveLength(1);
    await page.getByRole("combobox", { name: "Read order" }).scrollIntoViewIfNeeded();
    await expectFits(page.locator(".app-page"));
    await page.screenshot({ animations: "disabled", path: testInfo.outputPath(`device-settings-${viewport.name}.png`) });
    expect(state.unexpected).toEqual([]);
  });

  test(`Device read parameters are one table with one dialog for every LTO generation on ${viewport.name}`, async ({ page }, testInfo) => {
    await page.setViewportSize(viewport);
    const state = await fixture(page);
    state.supportedDensityCodes = [0x44, 0x46, 0x58];
    const builtin = (densityCode: number, nominalWraps: number, seekSecondsPerWrap: number, streamingBytes: bigint, bytesPerSecond: number) =>
      TapeReadParameters.create({
        appliesTo: { densityCode },
        geometry: { nominalWraps },
        positioning: { baseSeconds: 6.15, approachReversalSeconds: 4.78, seekSecondsPerWrap, streamingBytes },
        reading: { bytesPerSecond },
        completion: { fullSpanSeconds: 96, fixedSeconds: 19, ltfsUnmountSeconds: 12.61 },
      });
    state.settings.builtinReadParameters = [
      builtin(0x44, 44, 75.81, 507885714n, 80e6),
      builtin(0x46, 56, 90.38, 761828571n, 120e6),
      builtin(0x58, 80, 93.3, 888800000n, 140e6),
      builtin(0x5a, 136, 95.24, 1015771428n, 160e6),
    ];
    const tape = state.settings.devices[0].options;
    if (tape.oneofKind !== "tape") throw new Error("Tape settings required");
    tape.tape.readParameters = [builtin(0x58, 80, 93.52, 799804688n, 140461415)];
    await page.goto("/settings/devices");
    const section = page.getByRole("button", { name: /^Read parameters/ });
    await section.focus();
    await page.keyboard.press("Enter");
    const table = page.getByRole("table", { name: "Read parameters", exact: true });
    await expect(table.getByRole("button", { name: /^Edit read parameters for/ })).toHaveCount(3);
    await table.scrollIntoViewIfNeeded();
    await expectFits(page.locator(".app-page"));
    await page.screenshot({ animations: "disabled", path: testInfo.outputPath(`read-parameters-${viewport.name}.png`) });

    await table.getByRole("button", { name: "Edit read parameters for LTO-4", exact: true }).click();
    const dialog = page.getByRole("dialog", { name: "Read parameters for LTO-4", exact: true });
    const field = dialog.getByRole("textbox", { name: "Fixed positioning time (s)", exact: true });
    await field.fill("-1");
    await expect(dialog.getByText("Must be nonnegative.")).toBeVisible();
    await expect(dialog.getByRole("button", { name: "Save", exact: true })).toBeDisabled();
    await expectFits(dialog);
    await page.screenshot({ animations: "disabled", path: testInfo.outputPath(`read-parameters-dialog-${viewport.name}.png`) });
    await field.fill("5.2");
    await dialog.getByRole("button", { name: "Save", exact: true }).click();
    await expect(dialog).toHaveCount(0);
    await expect(table.getByRole("row", { name: /^LTO-4 5\.20 s/ })).toBeVisible();
    expect(state.settingsUpdates).toBe(1);

    // The generation with values of its own is edited and returned to the built-in values in the same way.
    await table.getByRole("button", { name: "Edit read parameters for LTO-5", exact: true }).click();
    const own = page.getByRole("dialog", { name: "Read parameters for LTO-5", exact: true });
    await expect(own.getByRole("textbox", { name: "Read rate (MB/s)", exact: true })).toHaveValue("140.461415");
    await own.getByRole("button", { name: "Reset to built-in", exact: true }).click();
    await own.getByRole("button", { name: "Save", exact: true }).click();
    await expect(own).toHaveCount(0);
    await expect(table.getByRole("row", { name: /^LTO-5 6\.15 s 93\.30 s/ })).toBeVisible();
    expect(state.settingsUpdates).toBe(2);
    const saved = state.settings.devices[0].options;
    expect(saved.oneofKind === "tape" && saved.tape.readParameters.map((value) => value.appliesTo?.densityCode)).toEqual([0x46]);

    // Nothing is left for the page itself to save.
    await expect(page.getByRole("button", { name: "Save", exact: true })).toBeDisabled();
    expect(state.inspections).toHaveLength(1);
    expect(state.unexpected).toEqual([]);
  });

  test(`Load Tape resolves FORMAT defaults and keeps APPEND immutable on ${viewport.name}`, async ({ page }, testInfo) => {
    await page.setViewportSize(viewport);
    const state = await fixture(page);
    await page.goto("/jobs/20");
    await page.getByRole("button", { name: "Choose archive storage", exact: true }).click();
    const dialog = page.getByRole("dialog", { name: "Choose archive storage", exact: true });
    await select(page, dialog, "Storage type", "Tape");
    await select(page, dialog, "Tape device", "drive-a");
    await expect(dialog.getByRole("combobox", { name: "Tape format" })).toContainText("Tar");
    await dialog.getByRole("button", { name: /^Advanced/ }).click();
    await dialog.getByRole("spinbutton", { name: "Record size (bytes)" }).fill("524288");
    await select(page, dialog, "Tape format", "LTFS");
    await select(page, dialog, "Tape format", "Tar");
    await select(page, dialog, "Tape device", "drive-b");
    await expect(dialog.getByRole("combobox", { name: "Tape format" })).toContainText("Tar");
    await dialog.getByRole("button", { name: /^Advanced/ }).click();
    await expect(dialog.getByRole("spinbutton", { name: "Record size (bytes)" })).toHaveValue("524288");
    await dialog.getByRole("textbox", { name: "Tape barcode", exact: true }).fill("NEW123");
    await dialog.getByRole("button", { name: "Check Tape", exact: true }).click();
    await dialog.getByRole("textbox", { name: "Tape Name", exact: true }).fill("New tar Tape");
    await expect(dialog.getByRole("button", { name: "Start archive", exact: true })).toBeDisabled();
    await dialog.getByRole("textbox", { name: "Confirm FORMAT barcode" }).fill("NEW123");
    await expectFits(dialog);
    await page.screenshot({ animations: "disabled", path: testInfo.outputPath(`tar-format-${viewport.name}.png`) });
    await dialog.getByRole("combobox", { name: "Storage type", exact: true }).scrollIntoViewIfNeeded();
    await page.screenshot({ animations: "disabled", path: testInfo.outputPath(`tar-format-top-${viewport.name}.png`) });
    await dialog.getByRole("textbox", { name: "Confirm FORMAT barcode" }).press("Enter");
    await expect.poll(() => state.writes.length).toBe(1);
    const written = state.writes[0].target;
    const profile = written?.profile?.kind;
    expect(written).toMatchObject({ kind: MediaKind.TAPE, mode: ArchiveWriteMode.FORMAT });
    expect(profile?.oneofKind === "tape" && profile.tape.format.oneofKind === "tar" && profile.tape.format.tar).toMatchObject({
      ...baseline,
      recordBytes: 524288,
    });

    state.registered = [rawTape];
    await page.getByRole("button", { name: "Choose archive storage", exact: true }).click();
    await select(page, dialog, "Storage type", "Tape");
    await select(page, dialog, "Tape device", "drive-a");
    await select(page, dialog, "Tape action", "APPEND");
    await dialog.getByRole("textbox", { name: "Tape barcode", exact: true }).fill("ABC123");
    await dialog.getByRole("button", { name: "Check Tape", exact: true }).click();
    await expect(dialog.getByText(/APPEND uses tar_pax_v1\./)).toBeVisible();
    await expect(dialog.getByRole("combobox", { name: "Tape format" })).toHaveAttribute("aria-disabled", "true");
    await expect(dialog.getByRole("spinbutton", { name: "Record size (bytes)" })).toHaveCount(0);
    await dialog.getByRole("button", { name: "Start archive", exact: true }).click();
    await expect.poll(() => state.writes.length).toBe(2);
    expect(state.writes[1].target?.profile).toBeUndefined();
    expect(state.unexpected).toEqual([]);
  });
}

test("an unset default format uses Tar, and a drive without LTO-5 or later offers only Tar", async ({ page }) => {
  const state = await fixture(page);
  const unset = state.settings.devices[0].options;
  if (unset.oneofKind !== "tape") throw new Error("Tape settings required");
  unset.tape.defaultFormat = undefined;
  state.supportedDensityCodes = [0x44, 0x46];
  const reason = "This drive does not support LTFS (needs LTO-5 or later).";

  // Device settings show the unset default as Tar and offer only Tar for this drive.
  await page.goto("/settings/devices");
  const format = page.getByRole("combobox", { name: "Default Tape format", exact: true });
  await expect(format).toContainText("Tar");
  await page.getByRole("button", { name: /^Device details/ }).click();
  await expect(page.getByText("Supported densities: 0x44 LTO-3, 0x46 LTO-4")).toBeVisible();
  await expect(page.getByText(reason)).toBeVisible();
  await format.click();
  await expect(page.getByRole("option")).toHaveText(["Tar"]);
  await page.keyboard.press("Escape");

  // The FORMAT flow resolves Tar for the unset default and offers only Tar for this drive.
  await page.goto("/jobs/20");
  await page.getByRole("button", { name: "Choose archive storage", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "Choose archive storage", exact: true });
  await select(page, dialog, "Storage type", "Tape");
  await select(page, dialog, "Tape device", "drive-a");
  const tapeFormat = dialog.getByRole("combobox", { name: "Tape format", exact: true });
  await expect(tapeFormat).toContainText("Tar");
  await expect(dialog.getByText(reason)).toBeVisible();
  await tapeFormat.click();
  await expect(page.getByRole("option")).toHaveText(["Tar"]);
  await page.keyboard.press("Escape");
  expect(state.cartridgeInspections).toBe(0);
  expect(state.unexpected).toEqual([]);
});

for (const viewport of [
  { name: "desktop", width: 1440, height: 1000 },
  { name: "narrow", width: 390, height: 844 },
]) {
  test(`tar and LTFS Restores identify the loaded Tape with Media inspection on ${viewport.name}`, async ({ page }, testInfo) => {
    await page.setViewportSize(viewport);
    const state = await fixture(page);
    await page.goto("/jobs/21");
    await expect(page.getByText("Tar cartridge: pending", { exact: true })).toBeVisible();
    await page.getByRole("button", { name: "Choose archive storage to read", exact: true }).click();
    const tarDialog = page.getByRole("dialog");
    await select(page, tarDialog, "Tape device", "drive-a");
    await expect(tarDialog.getByRole("button", { name: "Start restore", exact: true })).toBeEnabled();
    await expect(tarDialog.getByRole("combobox", { name: "Tape Media" })).toHaveCount(0);
    await expectFits(tarDialog);
    await page.screenshot({ animations: "disabled", path: testInfo.outputPath(`tar-read-${viewport.name}.png`) });
    await tarDialog.getByRole("button", { name: "Start restore", exact: true }).click();
    await expect.poll(() => state.reads.length).toBe(1);
    const read = state.reads.at(-1)!;
    expect(read).toMatchObject({ kind: MediaKind.TAPE, device: "drive-a", expectedMediaId: 0n });
    expect(state.cartridgeInspections).toBe(1);
    state.readTape = ltfsTape;
    await page.goto("/jobs/21");
    await expect(page.getByText("Tar cartridge: pending", { exact: true })).toBeVisible();
    await page.getByRole("button", { name: "Choose archive storage to read", exact: true }).click();
    const dialog = page.getByRole("dialog");
    const rawInspections = state.inspections.length;
    await select(page, dialog, "Tape device", "drive-a");
    await expect(dialog.getByRole("button", { name: "Start restore", exact: true })).toBeEnabled();
    // Start restore does not wait for the inspection. The matched Tape's encryption line renders from its reply, after which
    // an LTFS Tape asks for no device details.
    await expect(dialog.getByText("Encryption: Off.", { exact: true })).toBeVisible();
    expect(state.cartridgeInspections).toBe(2);
    expect(state.inspections).toHaveLength(rawInspections);
    await dialog.getByRole("button", { name: "Start restore", exact: true }).click();
    await expect.poll(() => state.reads.length).toBe(2);
    expect(state.reads.at(-1)?.expectedMediaId).toBe(0n);
    expect(state.unexpected).toEqual([]);
  });
}

for (const viewport of [
  { name: "desktop", width: 1440, height: 1000 },
  { name: "narrow", width: 390, height: 844 },
]) {
  test(`tar read preparation reports unqualified Auto on ${viewport.name}`, async ({ page }, testInfo) => {
    await page.setViewportSize(viewport);
    const state = await fixture(page);
    await page.goto("/jobs/21");
    await expect(page.getByText("Tar cartridge: pending", { exact: true })).toBeVisible();
    await page.getByRole("button", { name: "Choose archive storage to read", exact: true }).click();
    const dialog = page.getByRole("dialog");
    await select(page, dialog, "Tape device", "drive-a");
    await expect(dialog.getByRole("button", { name: "Start restore", exact: true })).toBeEnabled();
    await expect(page.getByRole("listbox")).toHaveCount(0);
    await expectFits(dialog);
    await dialog.getByRole("button", { name: "Device details", exact: true, expanded: false }).click();
    await expect(dialog.getByText("No qualified geometry/timing model; Auto falls back to Logical")).toBeVisible();
    await dialog.getByText("software read order", { exact: true }).scrollIntoViewIfNeeded();
    await page.screenshot({ animations: "disabled", path: testInfo.outputPath(`tar-read-order-${viewport.name}.png`) });
    await dialog.getByRole("button", { name: "Device details", exact: true, expanded: true }).click();
    await dialog.getByRole("button", { name: "Start restore", exact: true }).click();
    await expect.poll(() => state.reads.length).toBe(1);
    expect(state.unexpected).toEqual([]);
  });
}
