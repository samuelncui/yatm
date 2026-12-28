import { expect, test, type Page, type Route } from "@playwright/test";
import {
  DeviceKind,
  DeviceSummary,
  ListDevicesResponse,
  ListLocationsResponse,
  ListMediaPositionsResponse,
  ListMediaResponse,
  ListTapeWritesRequest,
  ListTapeWritesResponse,
  Media,
  MediaKind,
  TapeWriteQuality,
  TapeWriteReport,
} from "../src/entity";
import { tapeProfile } from "../src/test/media-profile";

// The detail of a Tape shows what the drives reported at the end of its writes, with a mocked service.
const gigabytes = (value: number) => BigInt(Math.round(value * 2 ** 30));
const at = (value: string) => BigInt(Date.parse(value)) * 1_000_000n;
const tapes = [
  { id: 1n, name: "ABC123L5", identity: "ABC123L5" },
  { id: 2n, name: "ABC124L5", identity: "ABC124L5" },
];
const media = tapes.map((tape) =>
  Media.create({
    ...tape,
    kind: MediaKind.TAPE,
    profile: { type: "LTO-5", kind: { oneofKind: "tape", tape: tapeProfile("tar_pax_v1") } },
    capacityBytes: 1_500_000_000_000n,
    writtenBytes: 325_000_000_000n,
    createdAtNs: at("2026-11-02T09:00:00Z"),
  }),
);
const report = (job: bigint, time: string, data: number, used: number, percent: number) =>
  TapeWriteReport.create({
    write: { writtenAtNs: at(time), jobId: job, driveSerial: "DRIVE00001", dataBytes: gigabytes(data), usedBytes: gigabytes(used), failedDataSets: 0n },
    rewrittenPercent: percent,
    extraCapacityPercent: (used / data - 1) * 100,
    quality: percent > 5 ? TapeWriteQuality.ABOVE_LIMIT : TapeWriteQuality.GOOD,
  });
const reports = new Map([
  [1n, [report(33n, "2026-12-26T14:02:00Z", 140.2, 152.9, 8.7), report(21n, "2026-11-02T11:30:00Z", 152.4, 153.1, 0.4)]],
  [2n, [report(34n, "2026-12-27T20:15:00Z", 420.6, 422.1, 0.3)]],
]);

const fulfill = async (route: Route, data: Uint8Array) => {
  const header = Buffer.alloc(5);
  header.writeUInt32BE(data.length, 1);
  const trailer = Buffer.from("grpc-status: 0\r\n");
  const trailerHeader = Buffer.alloc(5);
  trailerHeader[0] = 0x80;
  trailerHeader.writeUInt32BE(trailer.length, 1);
  await route.fulfill({ contentType: "application/grpc-web+proto", body: Buffer.concat([header, data, trailerHeader, trailer]) });
};
const mock = async (page: Page) => {
  await page.route("**/services/**", async (route) => {
    switch (new URL(route.request().url()).pathname.replace(/^\/services\/yatm\.v1\./, "")) {
      case "LocationService/List":
        return fulfill(route, ListLocationsResponse.toBinary(ListLocationsResponse.create()));
      case "MediaService/ListDevices":
        return fulfill(
          route,
          ListDevicesResponse.toBinary(ListDevicesResponse.create({ devices: [DeviceSummary.create({ device: "/dev/nst0", kind: DeviceKind.TAPE })] })),
        );
      case "MediaService/List":
        return fulfill(route, ListMediaResponse.toBinary(ListMediaResponse.create({ media })));
      case "MediaService/ListPositions":
        return fulfill(route, ListMediaPositionsResponse.toBinary(ListMediaPositionsResponse.create()));
      case "MediaService/ListTapeWrites": {
        const { id } = ListTapeWritesRequest.fromBinary(route.request().postDataBuffer()!.subarray(5));
        return fulfill(route, ListTapeWritesResponse.toBinary(ListTapeWritesResponse.create({ reports: reports.get(id) })));
      }
      default:
        return fulfill(route, new Uint8Array());
    }
  });
};

for (const [name, viewport] of [
  ["wide", { width: 1280, height: 900 }],
  ["narrow", { width: 390, height: 844 }],
] as const) {
  test(`the detail of a Tape lists its writes, ${name}`, async ({ page }) => {
    await page.setViewportSize(viewport);
    await mock(page);

    await page.goto("/media");
    await page.getByText("ABC123L5").first().click();
    const writes = page.getByRole("region", { name: "Tape writes" });
    await expect(writes.getByRole("button")).toHaveCount(2);
    await writes.getByRole("button", { name: /Above limit, 8.7% rewritten/ }).click();
    await expect(writes.getByRole("link", { name: "Job 33" })).toBeVisible();
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth + 1)).toBe(true);
  });
}
