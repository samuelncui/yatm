import { screen } from "@testing-library/react";
import { render } from "@/state/test-render";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, useLocation } from "react-router";
import { describe, expect, it } from "vitest";
import { JobKind } from "@/entity";
import { JobFilters, jobFilterFromParams } from "./job-filters";

function FilterPage() {
  const location = useLocation();
  return (
    <>
      <JobFilters />
      <output aria-label="Query">{location.search}</output>
    </>
  );
}

describe("Jobs filters", () => {
  it("filters by Job type only and clears it with All types", async () => {
    render(
      <MemoryRouter initialEntries={["/jobs"]}>
        <FilterPage />
      </MemoryRouter>,
    );
    expect(screen.queryByRole("combobox", { name: "Resource" })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("combobox", { name: "Job type" }));
    await userEvent.click(await screen.findByRole("option", { name: "Archive" }));
    expect(screen.getByLabelText("Query")).toHaveTextContent(`?kind=${JobKind.ARCHIVE}`);
    await userEvent.click(screen.getByRole("combobox", { name: "Job type" }));
    await userEvent.click(await screen.findByRole("option", { name: "All types" }));
    expect(screen.getByLabelText("Query")).toBeEmptyDOMElement();
  });

  it("ignores invalid kinds and retired resource parameters", () => {
    expect(jobFilterFromParams(new URLSearchParams("kind=99&location=4&media=7"))).toEqual({});
    expect(jobFilterFromParams(new URLSearchParams(`kind=${JobKind.SCAN}&location=4`))).toEqual({ kind: JobKind.SCAN });
  });
});
