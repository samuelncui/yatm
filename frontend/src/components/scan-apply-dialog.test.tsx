import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { GetScanJobProgressResponse, Media, MediaKind, ScanContentChoice, ScanUnreadChoice, ScanVanishedChoice } from "@/entity";

const { list, apply } = vi.hoisted(() => ({ list: vi.fn(), apply: vi.fn() }));
vi.mock("@/api", () => ({ mediaCli: { list }, scanJobCli: { apply } }));
import { RefreshContext } from "./job-list-state";
import { resultKinds, ScanApplyDialog } from "./scan-apply-dialog";

const call = (value: unknown) => ({ response: Promise.resolve(value) });
const scan = (values: Partial<GetScanJobProgressResponse>) =>
  GetScanJobProgressResponse.create({ mediaKind: MediaKind.VOLUME, mediaId: 5n, mediaIdentity: "VOL-5", ...values });
const media = (mutable: boolean) => Media.create({ id: 5n, kind: MediaKind.VOLUME, capabilities: { mutable } });
const open = async (value: GetScanJobProgressResponse, refresh = vi.fn().mockResolvedValue(undefined), targetName?: string) => {
  render(
    <RefreshContext.Provider value={refresh}>
      <ScanApplyDialog jobID={12n} scan={value} targetName={targetName} />
    </RefreshContext.Provider>,
  );
  await userEvent.click(screen.getByRole("button", { name: "Apply result" }));
  return refresh;
};
// A group is its form control: the label and the radio group it holds.
const group = (name: RegExp) => screen.getByText(name).parentElement as HTMLElement;
const applyButton = () => screen.getByRole("button", { name: "Apply" });

beforeEach(() => {
  vi.resetAllMocks();
  list.mockReturnValue(call({ media: [media(true)] }));
  apply.mockReturnValue(call({}));
});

describe("resultKinds", () => {
  it("separates likely damage from changed content and counts the other kinds", () => {
    expect(resultKinds(scan({ changedCount: 5n, damagedCount: 2n, unchangedCount: 3n, removedCount: 4n }))).toEqual({
      changed: 3n,
      likelyDamaged: 2n,
      vanished: 4n,
      unread: 0n,
    });
  });
});

describe("ScanApplyDialog", () => {
  it("names the Media the record will take from the Job's target name", async () => {
    await open(scan({ mediaId: 0n, addedCount: 7n }), undefined, "Suggested Disk");
    expect(screen.getByText(/^Applying creates Media Suggested Disk and records 7 files/)).toBeInTheDocument();
  });

  it("uses the singular form for one added copy", async () => {
    await open(scan({ mediaId: 0n, addedCount: 1n }), undefined, "Suggested Disk");
    expect(screen.getByText(/^Applying creates Media Suggested Disk and records 1 file as its copy\./)).toBeInTheDocument();
  });

  it("has no choice for a medium without a Library record and applies with nothing chosen", async () => {
    const refresh = await open(scan({ mediaId: 0n, addedCount: 7n, changedCount: 2n, removedCount: 1n }));
    expect(
      screen.getByText(
        "Applying creates Media VOL-5 and records 7 files as its copies. It adds no Library files; use Add existing inventory to Library on the Media page for that.",
      ),
    ).toBeInTheDocument();
    expect(screen.queryByRole("radiogroup")).not.toBeInTheDocument();
    expect(list).not.toHaveBeenCalled();
    expect(applyButton()).toBeEnabled();
    await userEvent.click(applyButton());
    expect(apply).toHaveBeenCalledExactlyOnceWith({
      id: 12n,
      changed: ScanContentChoice.UNSPECIFIED,
      likelyDamaged: ScanContentChoice.UNSPECIFIED,
      vanished: ScanVanishedChoice.UNSPECIFIED,
      unread: ScanUnreadChoice.UNSPECIFIED,
    });
    await waitFor(() => expect(refresh).toHaveBeenCalledOnce());
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  });

  it("explains an immutable Tape and offers no choice even when changes were found", async () => {
    list.mockReturnValue(call({ media: [Media.create({ id: 5n, kind: MediaKind.TAPE, capabilities: { mutable: false } })] }));
    await open(scan({ mediaKind: MediaKind.TAPE, changedCount: 3n, damagedCount: 1n, removedCount: 2n, unchangedCount: 1n }));
    expect(await screen.findByText(/This Media cannot change in place/)).toBeInTheDocument();
    expect(list).toHaveBeenCalledWith({ param: { oneofKind: "ids", ids: { ids: [5n] } } }, { abort: expect.any(AbortSignal) });
    expect(screen.queryByRole("radiogroup")).not.toBeInTheDocument();
    await waitFor(() => expect(applyButton()).toBeEnabled());
    await userEvent.click(applyButton());
    expect(apply).toHaveBeenCalledExactlyOnceWith({
      id: 12n,
      changed: ScanContentChoice.UNSPECIFIED,
      likelyDamaged: ScanContentChoice.UNSPECIFIED,
      vanished: ScanVanishedChoice.UNSPECIFIED,
      unread: ScanUnreadChoice.UNSPECIFIED,
    });
  });

  it("asks once per present kind on a mutable Volume, preselects nothing and sends exactly the chosen values", async () => {
    await open(scan({ changedCount: 5n, damagedCount: 2n, unchangedCount: 4n, removedCount: 1n }));
    await screen.findByText(/Changed content \(3\)/);
    const changed = group(/Changed content \(3\)/);
    const damage = group(/Likely damage.*\(2\)/);
    const vanished = group(/Gone from the Media \(1\)/);
    expect(screen.getAllByRole("radiogroup")).toHaveLength(3);
    expect(screen.queryAllByRole("radio", { checked: true })).toHaveLength(0);
    expect(applyButton()).toBeDisabled();

    await userEvent.click(within(changed).getByRole("radio", { name: /take the current content/ }));
    await userEvent.click(within(damage).getByRole("radio", { name: /mark them damaged/ }));
    expect(applyButton()).toBeDisabled();
    await userEvent.click(within(vanished).getByRole("radio", { name: /mark them missing/ }));
    expect(applyButton()).toBeEnabled();

    await userEvent.click(applyButton());
    expect(apply).toHaveBeenCalledExactlyOnceWith({
      id: 12n,
      changed: ScanContentChoice.TAKE_CURRENT,
      likelyDamaged: ScanContentChoice.MARK_DAMAGED,
      vanished: ScanVanishedChoice.MARK_MISSING,
      unread: ScanUnreadChoice.UNSPECIFIED,
    });
  });

  it("asks only for the kinds the result holds and sends the others unspecified", async () => {
    await open(scan({ changedCount: 2n, removedCount: 3n }));
    await screen.findByText(/Changed content \(2\)/);
    expect(screen.getAllByRole("radiogroup")).toHaveLength(2);
    expect(screen.queryByText(/Likely damage/)).not.toBeInTheDocument();
    await userEvent.click(within(group(/Changed content/)).getByRole("radio", { name: /take the current content/ }));
    await userEvent.click(within(group(/Gone from the Media/)).getByRole("radio", { name: /remove their records/ }));
    await userEvent.click(applyButton());
    expect(apply).toHaveBeenCalledExactlyOnceWith({
      id: 12n,
      changed: ScanContentChoice.TAKE_CURRENT,
      likelyDamaged: ScanContentChoice.UNSPECIFIED,
      vanished: ScanVanishedChoice.REMOVE,
      unread: ScanUnreadChoice.UNSPECIFIED,
    });
  });

  it("asks about unread entries on a recorded immutable Tape, blocks Apply until chosen and sends the choice", async () => {
    list.mockReturnValue(call({ media: [Media.create({ id: 5n, kind: MediaKind.TAPE, capabilities: { mutable: false } })] }));
    await open(scan({ mediaKind: MediaKind.TAPE, incomplete: true, unreadCount: 4n, changedCount: 1n }));
    await screen.findByText(/This Media cannot change in place/);
    const unread = group(/Not read: the read did not reach them \(4\)/);
    expect(screen.getAllByRole("radiogroup")).toHaveLength(1);
    expect(screen.queryAllByRole("radio", { checked: true })).toHaveLength(0);
    expect(applyButton()).toBeDisabled();
    await userEvent.click(within(unread).getByRole("radio", { name: "Mark them unreadable" }));
    expect(applyButton()).toBeEnabled();
    await userEvent.click(applyButton());
    expect(apply).toHaveBeenCalledExactlyOnceWith({
      id: 12n,
      changed: ScanContentChoice.UNSPECIFIED,
      likelyDamaged: ScanContentChoice.UNSPECIFIED,
      vanished: ScanVanishedChoice.UNSPECIFIED,
      unread: ScanUnreadChoice.MARK_UNREADABLE,
    });
  });

  it("asks about unread entries on a mutable Volume next to the other kinds and sends KEEP", async () => {
    await open(scan({ incomplete: true, unreadCount: 2n, removedCount: 1n }));
    await screen.findByText(/Gone from the Media \(1\)/);
    expect(screen.getAllByRole("radiogroup")).toHaveLength(2);
    await userEvent.click(within(group(/Gone from the Media/)).getByRole("radio", { name: /remove their records/ }));
    expect(applyButton()).toBeDisabled();
    await userEvent.click(within(group(/Not read:/)).getByRole("radio", { name: "Keep their records as they are" }));
    await userEvent.click(applyButton());
    expect(apply).toHaveBeenCalledExactlyOnceWith({
      id: 12n,
      changed: ScanContentChoice.UNSPECIFIED,
      likelyDamaged: ScanContentChoice.UNSPECIFIED,
      vanished: ScanVanishedChoice.REMOVE,
      unread: ScanUnreadChoice.KEEP,
    });
  });

  it("does not ask about unread entries without a record", async () => {
    await open(scan({ mediaId: 0n, incomplete: true, unreadCount: 3n }));
    expect(screen.queryByText(/Not read:/)).not.toBeInTheDocument();
    await userEvent.click(applyButton());
    expect(apply).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ unread: ScanUnreadChoice.UNSPECIFIED }));
  });

  it("does not ask about unread entries when the read reached everything", async () => {
    await open(scan({ addedCount: 1n }));
    expect(screen.queryByText(/Not read:/)).not.toBeInTheDocument();
    await waitFor(() => expect(applyButton()).toBeEnabled());
    await userEvent.click(applyButton());
    expect(apply).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ unread: ScanUnreadChoice.UNSPECIFIED }));
  });

  it("applies a mutable Volume's result without a question when nothing changed", async () => {
    await open(scan({ addedCount: 1n }));
    expect(screen.queryByRole("radiogroup")).not.toBeInTheDocument();
    await waitFor(() => expect(applyButton()).toBeEnabled());
  });

  it("keeps the dialog open with the failure and drops the choices on cancel", async () => {
    apply.mockImplementationOnce(() => ({ response: Promise.reject(new Error("Apply offline")) }));
    await open(scan({ changedCount: 1n }));
    await userEvent.click(within(await screen.findByRole("radiogroup")).getByRole("radio", { name: /take the current content/ }));
    await userEvent.click(applyButton());
    expect(await screen.findByText("Apply offline")).toBeInTheDocument();
    expect(applyButton()).toBeEnabled();
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    await userEvent.click(screen.getByRole("button", { name: "Apply result" }));
    expect(await screen.findByRole("radiogroup")).toBeInTheDocument();
    expect(screen.queryAllByRole("radio", { checked: true })).toHaveLength(0);
    expect(applyButton()).toBeDisabled();
  });

  it("shows a record that is missing from the Library and does not apply", async () => {
    list.mockReturnValue(call({ media: [] }));
    await open(scan({ changedCount: 1n }));
    expect(await screen.findByText("The scanned Media is missing from the Library.")).toBeInTheDocument();
    expect(applyButton()).toBeDisabled();
    expect(apply).not.toHaveBeenCalled();
  });
});
