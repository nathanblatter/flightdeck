// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from "vitest";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { Item, Project } from "../api";
import { Board } from "./Board";
import { drag, flush, installLayout, startDrag } from "../test-utils/dnd";

// Pins the item board's behaviour (flightdeck-115): columns, card placement
// and order, drag to move, the drag overlay, and the click guard after a drop.

function item(over: Partial<Item> & Pick<Item, "id" | "title">): Item {
  return {
    ref: `fd-${over.id}`,
    project_id: "p1",
    type: "task",
    body: "",
    status: "todo",
    priority: "med",
    position: 0,
    source: "test",
    tags: [],
    created_at: "2026-12-01T00:00:00Z",
    updated_at: "2026-12-01T00:00:00Z",
    version: 1,
    ...over,
  };
}

const project: Project = {
  id: "p1",
  slug: "alpha",
  name: "Alpha",
  status: "in_progress",
  domain: "work",
  sensitivity: "normal",
  summary: "",
  created_at: "2026-12-01T00:00:00Z",
  updated_at: "2026-12-01T00:00:00Z",
};

const items: Item[] = [
  item({ id: "a", title: "Low todo", priority: "low", position: 0 }),
  item({ id: "b", title: "Urgent todo", priority: "urgent", position: 5 }),
  item({ id: "c", title: "Med todo second", priority: "med", position: 2 }),
  item({ id: "d", title: "Med todo first", priority: "med", position: 1 }),
  item({ id: "e", title: "A bug in progress", type: "bug", status: "in_progress", priority: "high" }),
  item({ id: "f", title: "Done thing", status: "done" }),
  item({ id: "g", title: "Wontfix thing", status: "wontfix" }),
];

function columnByLabel(label: string): HTMLElement {
  const head = screen.getAllByText(label).find((el) => el.parentElement?.classList.contains("column-head"));
  if (!head) throw new Error(`no column ${label}`);
  return head.closest(".column") as HTMLElement;
}

function titlesIn(col: HTMLElement): string[] {
  return Array.from(col.querySelectorAll(".card .card-title")).map((e) => e.textContent ?? "");
}

function cardFor(title: string): HTMLElement {
  return screen.getByText(title).closest(".card") as HTMLElement;
}

describe("Board (items)", () => {
  const fetchMock = vi.fn();
  let qc: QueryClient;
  let restoreLayout: () => void;
  let onOpenItem: Mock<(item: Item) => void>;
  let onOpenProject: Mock<(slug: string) => void>;

  beforeEach(() => {
    fetchMock.mockReset();
    fetchMock.mockImplementation(async () => new Response(JSON.stringify({}), { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);
    localStorage.setItem("flightdeck_api_key", "k");
    qc = new QueryClient({ defaultOptions: { mutations: { retry: false } } });
    restoreLayout = installLayout();
    onOpenItem = vi.fn();
    onOpenProject = vi.fn();
    render(
      <QueryClientProvider client={qc}>
        <Board
          items={items}
          projects={new Map([[project.id, project]])}
          onOpenItem={onOpenItem}
          onOpenProject={onOpenProject}
        />
      </QueryClientProvider>,
    );
  });

  afterEach(async () => {
    // Let dnd-kit drop the click blocker it leaves on the document for 50ms
    // after a drag, so it cannot swallow the next test's first click.
    await flush(100);
    cleanup();
    restoreLayout();
    vi.unstubAllGlobals();
  });

  it("renders the five item columns in order with a head and a count", () => {
    const heads = Array.from(document.querySelectorAll(".board > .column > .column-head"));
    expect(heads.map((h) => h.children[0].textContent)).toEqual([
      "Backlog",
      "To do",
      "In progress",
      "Blocked",
      "Done",
    ]);
    expect(heads.map((h) => h.querySelector(".count")?.textContent)).toEqual(["0", "4", "1", "0", "1"]);
    expect(document.querySelectorAll(".board > .column > .column-body")).toHaveLength(5);
  });

  it("puts cards in their status column, sorted by priority then position, and leaves wontfix off", () => {
    expect(titlesIn(columnByLabel("To do"))).toEqual([
      "Urgent todo",
      "Med todo first",
      "Med todo second",
      "Low todo",
    ]);
    expect(titlesIn(columnByLabel("In progress"))).toEqual(["A bug in progress"]);
    expect(titlesIn(columnByLabel("Done"))).toEqual(["Done thing"]);
    expect(screen.queryByText("Wontfix thing")).toBeNull();
  });

  it("renders the item card: glyph, ref, priority dot and project chip", () => {
    const card = cardFor("A bug in progress");
    expect(card.querySelector(".glyph")?.textContent).toBe("🐞");
    expect(card.querySelector(".card-ref")?.textContent).toBe("fd-e");
    expect((card.querySelector(".prio-dot") as HTMLElement).style.background).toBe("rgb(234, 88, 12)");
    const chip = within(card).getByText("alpha");
    fireEvent.click(chip);
    expect(onOpenProject).toHaveBeenCalledWith("alpha");
    expect(onOpenItem).not.toHaveBeenCalled();
  });

  it("opens an item on click", () => {
    fireEvent.click(cardFor("Done thing"));
    expect(onOpenItem).toHaveBeenCalledWith(items[5]);
  });

  it("marks the dragged card and shows the slim overlay while dragging", async () => {
    const card = cardFor("A bug in progress");
    const d = await startDrag(card);
    expect(card.className).toBe("card dragging");
    const overlays = Array.from(document.querySelectorAll(".card.dragging")).filter((el) => !el.closest(".column"));
    expect(overlays).toHaveLength(1);
    const overlay = overlays[0];
    expect(overlay.querySelector(".glyph")?.textContent).toBe("🐞");
    expect(overlay.querySelector(".card-title")?.textContent).toBe("A bug in progress");
    expect(overlay.querySelector(".prio-dot")).not.toBeNull();
    // The overlay is the slim card: no meta row.
    expect(overlay.querySelector(".card-meta")).toBeNull();
    await d.drop(columnByLabel("In progress"));
    await flush();
    expect(Array.from(document.querySelectorAll(".card.dragging"))).toHaveLength(0);
  });

  it("dropping on another column PATCHes the item status and refreshes items and activity", async () => {
    const spy = vi.spyOn(qc, "invalidateQueries");
    await drag(cardFor("Low todo"), columnByLabel("Blocked"));
    await flush();
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/items/a");
    expect(init.method).toBe("PATCH");
    expect(JSON.parse(init.body)).toEqual({ status: "blocked" });
    expect(spy.mock.calls.map((c) => c[0])).toEqual([{ queryKey: ["items"] }, { queryKey: ["activity"] }]);
  });

  it("a refused move (409) shows the server's reason and the card snaps back", async () => {
    const reason =
      'cannot mark fd-a done: 1 of 1 acceptance criteria unmet: "CI green". Tick each one done in acceptance_criteria (the same update may also set status=done), or set status=wontfix if it will not be done.';
    fetchMock.mockImplementationOnce(
      async () => new Response(JSON.stringify({ error: reason }), { status: 409 }),
    );
    const spy = vi.spyOn(qc, "invalidateQueries");
    await drag(cardFor("Low todo"), columnByLabel("Done"));
    await flush();
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(JSON.parse(fetchMock.mock.calls[0][1].body)).toEqual({ status: "done" });
    // The card is back in its own column; nothing was refetched.
    expect(titlesIn(columnByLabel("To do"))).toContain("Low todo");
    expect(titlesIn(columnByLabel("Done"))).toEqual(["Done thing"]);
    expect(spy).not.toHaveBeenCalled();
    expect(document.querySelectorAll(".card.dragging")).toHaveLength(0);
    // The reason is on screen, naming the card and the column.
    const alert = screen.getByRole("alert");
    expect(alert.textContent).toContain(`fd-a was not moved to Done: ${reason}`);
    // Dismiss clears it; a later successful move shows no error. (Wait out
    // dnd-kit's 50ms post-drop click blocker first, as a person would.)
    await flush(100);
    fireEvent.click(within(alert).getByRole("button", { name: "Dismiss" }));
    await flush();
    expect(screen.queryByRole("alert")).toBeNull();
    await drag(cardFor("Low todo"), columnByLabel("Blocked"));
    await flush();
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("a new move clears the previous refusal", async () => {
    fetchMock.mockImplementationOnce(
      async () => new Response(JSON.stringify({ error: "nope" }), { status: 409 }),
    );
    await drag(cardFor("Low todo"), columnByLabel("Done"));
    await flush();
    expect(screen.getByRole("alert").textContent).toContain("nope");
    await drag(cardFor("Low todo"), columnByLabel("Blocked"));
    await flush();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("highlights the column under the dragged card", async () => {
    const d = await startDrag(cardFor("Low todo"));
    await d.hover(columnByLabel("Blocked"));
    expect(columnByLabel("Blocked").className).toBe("column over");
    expect(document.querySelectorAll(".column.over")).toHaveLength(1);
    await d.drop(columnByLabel("Blocked"));
    await flush();
    expect(document.querySelectorAll(".column.over")).toHaveLength(0);
  });

  it("dropping on the card's own column does nothing", async () => {
    const d = await startDrag(cardFor("Low todo"));
    await d.hover(columnByLabel("To do"));
    expect(columnByLabel("To do").className).toBe("column over");
    await d.drop(columnByLabel("To do"));
    await flush();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("swallows the click that follows a drop, then clicks open again", async () => {
    const card = cardFor("Done thing");
    const d = await startDrag(card);
    await d.drop(columnByLabel("Done"));
    fireEvent.click(card);
    expect(onOpenItem).not.toHaveBeenCalled();
    // Two things stop this click: dnd-kit's own document click blocker (50ms
    // after a drop) and the board's justDragged guard (same tick). Only the
    // user-visible result is pinned here; the guard alone is not observable
    // while dnd-kit's blocker is in place. After that a click opens again.
    await flush(100);
    fireEvent.click(card);
    expect(onOpenItem).toHaveBeenCalledTimes(1);
  });
});
