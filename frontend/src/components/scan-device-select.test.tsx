import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { DeviceKind, DeviceState, ScanJobSpec } from "@/entity";

const { listDevices } = vi.hoisted(() => ({ listDevices: vi.fn() }));
vi.mock("@/api", () => ({ mediaCli: { listDevices } }));
import { deviceKey, deviceTarget, parseDeviceKey, ScanDeviceSelect as Select, specDevice, type ScanDevice } from "./scan-device-select";
import { useScriptGroup } from "./script-group-select";
import { useTapeDevices } from "./use-tape-devices";

const call = (value: unknown) => ({ response: Promise.resolve(value) });
const drive = (device: string, kind: DeviceKind, busy = false) => ({ device, kind, busy, detail: "", state: DeviceState.UNSPECIFIED, capacityBytes: 0n });
const disk = (device: string, state: DeviceState, detail = "") => ({ device, kind: DeviceKind.VOLUME, busy: false, detail, state, capacityBytes: 8n << 30n });
const scriptGroups = [
  { name: "ext4", types: ["hdd"], canFormat: true },
  { name: "btrfs-zoned", types: ["hm-smr"], canFormat: false },
];
const onChange = vi.fn();
const ScanDeviceSelect = ({
  value,
  hint,
  recommendedScriptGroup,
  onChange,
  onScriptGroupChange,
}: {
  value: ScanDevice | null;
  hint?: ScanDevice["kind"];
  recommendedScriptGroup?: string;
  onChange: (device: ScanDevice) => void;
  onScriptGroupChange?: (name: string) => void;
}) => {
  const list = useTapeDevices("Could not load devices", "media");
  const scriptGroup = useScriptGroup(list.scriptGroups, recommendedScriptGroup);
  return (
    <Select
      value={value}
      hint={hint}
      list={list}
      scriptGroup={{
        ...scriptGroup,
        choose: (name) => {
          scriptGroup.choose(name);
          onScriptGroupChange?.(name);
        },
      }}
      onChange={onChange}
    />
  );
};
const Harness = ({ hint, initial = null }: { hint?: ScanDevice["kind"]; initial?: ScanDevice | null }) => {
  const [value, setValue] = useState<ScanDevice | null>(initial);
  return (
    <ScanDeviceSelect
      value={value}
      hint={hint}
      onChange={(device) => {
        onChange(device);
        setValue(device);
      }}
    />
  );
};
beforeEach(() => {
  vi.resetAllMocks();
  listDevices.mockReturnValue(
    call({
      devices: [
        drive("/dev/nst0", DeviceKind.TAPE),
        drive("/dev/nst1", DeviceKind.TAPE, true),
        drive("/dev/sr0", DeviceKind.DISC),
        disk("/dev/disk/by-id/ata-A", DeviceState.USABLE),
        disk("/dev/disk/by-id/ata-B", DeviceState.MOUNTED_ELSEWHERE, "mounted at /mnt/b"),
      ],
      scriptGroups,
    }),
  );
});

describe("device keys", () => {
  it.each<[ScanDevice, string]>([
    [{ kind: "tape", device: "/dev/nst0" }, "tape:/dev/nst0"],
    [{ kind: "disc", device: "/dev/sr0" }, "disc:/dev/sr0"],
    [{ kind: "volume", device: "/dev/disk/by-id/ata-A" }, "volume:/dev/disk/by-id/ata-A"],
  ])("round-trips %o through its key and specification", (device, key) => {
    expect(deviceKey(device)).toBe(key);
    expect(parseDeviceKey(key)).toEqual(device);
    expect(specDevice(ScanJobSpec.create({ target: deviceTarget(device) }))).toEqual(device);
  });

  it.each(["", "tape", "tape:", "usb:/dev/sda"])("rejects the malformed key %j", (key) => {
    expect(parseDeviceKey(key)).toBeNull();
  });

  it("reads no device from a specification that names none", () => {
    expect(specDevice(ScanJobSpec.create())).toBeNull();
  });
});

describe("ScanDeviceSelect", () => {
  it("groups Tape drives, Disc drives and Hard disks, leaving unusable disks unavailable", async () => {
    render(<Harness />);
    await userEvent.click(screen.getByRole("combobox", { name: "Device" }));
    const options = await screen.findAllByRole("option");
    expect(options.map((option) => option.textContent)).toEqual([
      "Tape drives",
      "/dev/nst0",
      "/dev/nst1 (busy)",
      "Disc drives",
      "/dev/sr0",
      "Hard disks",
      "/dev/disk/by-id/ata-A · 8 GB",
      "/dev/disk/by-id/ata-B · 8 GB · mounted at /mnt/b",
    ]);
    expect(options[7]).toHaveAttribute("aria-disabled", "true");
    expect(onChange).not.toHaveBeenCalled();
  });

  it("chooses a Hard disk and offers the Script groups, preselecting the recommended one until the user chooses", async () => {
    const choose = vi.fn();
    const view = render(<ScanDeviceSelect value={null} onChange={onChange} />);
    await userEvent.click(screen.getByRole("combobox", { name: "Device" }));
    await userEvent.click(await screen.findByRole("option", { name: /ata-A/ }));
    expect(onChange).toHaveBeenCalledExactlyOnceWith({ kind: "volume", device: "/dev/disk/by-id/ata-A" });
    view.rerender(
      <ScanDeviceSelect
        value={{ kind: "volume", device: "/dev/disk/by-id/ata-A" }}
        recommendedScriptGroup="btrfs-zoned"
        onChange={onChange}
        onScriptGroupChange={choose}
      />,
    );
    expect(await screen.findByRole("combobox", { name: "Script group" })).toHaveTextContent("btrfs-zoned");
    await userEvent.click(screen.getByRole("combobox", { name: "Script group" }));
    await userEvent.click(await screen.findByRole("option", { name: /^ext4/ }));
    expect(choose).toHaveBeenCalledExactlyOnceWith("ext4");
  });

  it("shows no Script group for a Tape or Disc drive", async () => {
    render(<Harness initial={{ kind: "disc", device: "/dev/sr0" }} />);
    await screen.findByRole("combobox", { name: "Device" });
    expect(screen.queryByRole("combobox", { name: "Script group" })).not.toBeInTheDocument();
  });

  it("chooses the sole drive of the hinted kind", async () => {
    render(<Harness hint="disc" />);
    await waitFor(() => expect(onChange).toHaveBeenCalledExactlyOnceWith({ kind: "disc", device: "/dev/sr0" }));
    expect(screen.getByRole("combobox", { name: "Device" })).toHaveTextContent("/dev/sr0");
  });

  it("leaves the choice to the user when several drives of the hinted kind exist or a device is already chosen", async () => {
    const view = render(<Harness hint="tape" />);
    await waitFor(() => expect(listDevices).toHaveBeenCalled());
    await screen.findByRole("combobox", { name: "Device" });
    expect(onChange).not.toHaveBeenCalled();
    expect(screen.getByRole("combobox", { name: "Device" })).not.toHaveTextContent("/dev/");
    view.unmount();

    render(<Harness hint="disc" initial={{ kind: "tape", device: "/dev/nst0" }} />);
    await waitFor(() => expect(screen.getByRole("combobox", { name: "Device" })).toHaveTextContent("/dev/nst0"));
    expect(onChange).not.toHaveBeenCalled();
  });

  it("never chooses a device for a Volume hint and keeps a chosen device the lists do not show", async () => {
    const view = render(<Harness hint="volume" />);
    await screen.findByRole("combobox", { name: "Device" });
    expect(onChange).not.toHaveBeenCalled();
    view.unmount();

    render(<Harness initial={{ kind: "volume", device: "/dev/disk/by-id/GONE" }} />);
    expect(screen.getByRole("combobox", { name: "Device" })).toHaveTextContent("/dev/disk/by-id/GONE");
  });

  it("says when no drive or Hard disk is available", async () => {
    listDevices.mockReturnValue(call({ devices: [], scriptGroups: [] }));
    render(<Harness />);
    expect(await screen.findByText("No drive or Hard disk is available.")).toBeInTheDocument();
  });

  it("shows a failed device list", async () => {
    listDevices.mockImplementation(() => ({ response: Promise.reject(new Error("Device list offline")) }));
    render(<Harness />);
    expect(await screen.findByText("Device list offline")).toBeInTheDocument();
  });
});
