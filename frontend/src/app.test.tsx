import { screen, within } from "@testing-library/react";
import { render } from "@/state/test-render";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, useLocation } from "react-router";
import { describe, expect, it, vi } from "vitest";

vi.mock("@/pages/archive", () => ({
  ArchiveBrowser: () => <div>Archive creation page</div>,
}));
vi.mock("@/pages/restore", () => ({ RestoreBrowser: () => <div>Restore creation page</div> }));
vi.mock("@/pages/scan", () => ({ ScanBrowser: () => <div>Scan creation page</div> }));
vi.mock("@/pages/locations", () => ({ LocationsBrowser: () => <div>Locations page</div> }));
vi.mock("@/pages/file", () => ({ FileBrowser: () => <div>Library files page</div> }));
vi.mock("@/pages/media", () => ({ MediaBrowser: () => <div>Library media page</div> }));
vi.mock("@/pages/media-series", () => ({ MediaSeriesBrowser: () => <div>Media series page</div> }));
vi.mock("@/pages/jobs", () => ({ JobsBrowser: () => <div>Jobs page</div> }));
vi.mock("@/pages/settings-general", () => ({ GeneralSettingsBrowser: () => <div>General settings page</div> }));
vi.mock("@/pages/settings", () => ({ SettingsBrowser: () => <div>Settings page</div> }));
vi.mock("@/pages/settings-preview", () => ({ PreviewSettingsBrowser: () => <div>Preview settings page</div> }));

import App from "@/app";

const CurrentRoute = () => {
  const location = useLocation();
  return <output aria-label="Current route">{location.pathname + location.search}</output>;
};

describe("Job creation navigation", () => {
  it.each(["All", "Jobs"])("returns from Job details using the already-selected %s navigation link", async (name) => {
    render(
      <MemoryRouter initialEntries={[{ pathname: "/jobs/42", state: { returnTo: "/jobs?kind=1&location=8" } }]}>
        <App />
        <CurrentRoute />
      </MemoryRouter>,
    );
    await screen.findByText("Jobs page");
    const tab = screen.getByRole("tab", { name });
    expect(tab).toHaveAttribute("aria-selected", "true");
    expect(tab).toHaveAttribute("href", "/jobs?kind=1&location=8");
    await userEvent.click(tab);
    expect(screen.getByLabelText("Current route")).toHaveTextContent(/^\/jobs\?kind=1&location=8$/);
  });

  it("offers one Scan entry for all scanning, comparison and Preview stages", async () => {
    render(
      <MemoryRouter initialEntries={["/scan"]}>
        <App />
      </MemoryRouter>,
    );
    expect(await screen.findByText("Scan creation page")).toBeInTheDocument();
    for (const name of ["Archive", "Restore", "Scan"]) expect(screen.getByRole("tab", { name })).toBeInTheDocument();
    for (const name of ["Preview", "Analyze", "Sync"]) expect(screen.queryByRole("tab", { name })).not.toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Jobs" })).toHaveAttribute("aria-selected", "true");
  });

  it("uses a stable Settings destination with page tabs instead of a sidebar dropdown", async () => {
    render(
      <MemoryRouter initialEntries={["/file"]}>
        <App />
      </MemoryRouter>,
    );
    await userEvent.click(screen.getByRole("tab", { name: "Settings" }));
    expect(await screen.findByText("General settings page")).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Settings" })).toHaveAttribute("aria-selected", "true");
    expect(screen.queryByRole("button", { name: "Settings" })).not.toBeInTheDocument();
    expect(within(screen.getByRole("navigation", { name: "Settings views" })).getByRole("tab", { name: "General" })).toHaveAttribute("aria-selected", "true");
    await userEvent.click(within(screen.getByRole("navigation", { name: "Settings views" })).getByRole("tab", { name: "Locations" }));
    expect(await screen.findByText("Locations page")).toBeInTheDocument();
    await userEvent.click(within(screen.getByRole("navigation", { name: "Settings views" })).getByRole("tab", { name: "Library" }));
    expect(await screen.findByText("Settings page")).toBeInTheDocument();
    expect(within(screen.getByRole("navigation", { name: "Settings views" })).getByRole("tab", { name: "Library" })).toHaveAttribute("aria-selected", "true");
    await userEvent.click(within(screen.getByRole("navigation", { name: "Settings views" })).getByRole("tab", { name: "Preview" }));
    expect(await screen.findByText("Preview settings page")).toBeInTheDocument();
    expect(within(screen.getByRole("navigation", { name: "Settings views" })).getByRole("tab", { name: "Preview" })).toHaveAttribute("aria-selected", "true");
    await userEvent.click(within(screen.getByRole("tablist", { name: "YATM modules" })).getByRole("tab", { name: "Library" }));
    expect(await screen.findByText("Library files page")).toBeInTheDocument();
  });
});

it("returns from a Location detail through the already-selected Locations tab", async () => {
  render(
    <MemoryRouter initialEntries={["/settings/locations/42"]}>
      <App />
      <CurrentRoute />
    </MemoryRouter>,
  );
  await screen.findByText("Locations page");
  const tab = screen.getByRole("tab", { name: "Locations" });
  expect(tab).toHaveAttribute("aria-selected", "true");
  await userEvent.click(tab);
  expect(screen.getByLabelText("Current route")).toHaveTextContent(/^\/settings\/locations$/);
});

it("reaches the Media series beside Media and returns from one series to the list", async () => {
  render(
    <MemoryRouter initialEntries={["/media"]}>
      <App />
      <CurrentRoute />
    </MemoryRouter>,
  );
  expect(await screen.findByText("Library media page")).toBeInTheDocument();
  const views = within(screen.getByRole("navigation", { name: "Library views" }));
  expect(views.getByRole("tab", { name: "Media" })).toHaveAttribute("aria-selected", "true");
  await userEvent.click(views.getByRole("tab", { name: "Media series" }));
  expect(await screen.findByText("Media series page")).toBeInTheDocument();
  expect(screen.getByLabelText("Current route")).toHaveTextContent(/^\/media\/series$/);
  await userEvent.click(views.getByRole("tab", { name: "Files" }));
  expect(await screen.findByText("Library files page")).toBeInTheDocument();
});

it("keeps the Media series tab selected on one series", async () => {
  render(
    <MemoryRouter initialEntries={["/media/series/5"]}>
      <App />
      <CurrentRoute />
    </MemoryRouter>,
  );
  await screen.findByText("Media series page");
  const tab = screen.getByRole("tab", { name: "Media series" });
  expect(tab).toHaveAttribute("aria-selected", "true");
  await userEvent.click(tab);
  expect(screen.getByLabelText("Current route")).toHaveTextContent(/^\/media\/series$/);
});
