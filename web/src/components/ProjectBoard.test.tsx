// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { Project } from "../api";
import { ProjectBoard } from "./ProjectBoard";
import { drag, flush, installLayout, startDrag } from "../test-utils/dnd";

// Pins the project board's behaviour (flightdeck-115): lifecycle columns,
// domain filter, the paused toggle, card order and content, drag to move,
// the drag overlay, the click guard after a drop, and the error line.

function project(over: Partial<Project> & Pick<Project, "slug" | "status">): Project {
  return {
    id: `id-${over.slug}`,
    name: over.slug.toUpperCase(),
    domain: "work",
    sensitivity: "normal",
    summary: "",
    created_at: "2026-12-01T00:00:00Z",
    updated_at: "2026-12-01T00:00:00Z",
    ...over,
  };
}

const projects: Project[] = [
  project({ slug: "old-idea", status: "idea", updated_at: "2026-12-01T00:00:00Z" }),
  project({ slug: "new-idea", status: "idea", updated_at: "2026-12-10T00:00:00Z", domain: "life" }),
  project({
    slug: "busy",
    name: "Busy Project",
    status: "in_progress",
    summary: "First sentence here. Second sentence is cut.\nAnother line.",
    parent: "umbrella",
    item_counts: { todo: 2, in_progress: 1, blocked: 2, done: 7, wontfix: 1 },
  }),
  project({ slug: "secret", status: "blocked", sensitivity: "private", domain: "life" }),
  project({ slug: "napping", status: "paused" }),
  project({ slug: "napping2", status: "paused", domain: "school" }),
  project({ slug: "finished", status: "done" }),
  project({ slug: "gone", status: "archived" }),
];

function heads(): string[] {
  return Array.from(document.querySelectorAll(".board > .column > .column-head")).map(
    (h) => h.children[0].textContent ?? "",
  );
}

function counts(): string[] {
  return Array.from(document.querySelectorAll(".board > .column > .column-head .count")).map(
    (c) => c.textContent ?? "",
  );
}

function domainSelect(): HTMLSelectElement {
  return document.querySelector(".project-board-bar select") as HTMLSelectElement;
}

function columnByLabel(label: string): HTMLElement {
  const head = screen.getAllByText(label).find((el) => el.parentElement?.classList.contains("column-head"));
  if (!head) throw new Error(`no column ${label}`);
  return head.closest(".column") as HTMLElement;
}

function namesIn(col: HTMLElement): string[] {
  return Array.from(col.querySelectorAll(".card .card-title")).map((e) => e.textContent ?? "");
}

function cardFor(name: string): HTMLElement {
  const title = Array.from(document.querySelectorAll(".column .card-title")).find((e) => e.textContent === name);
  if (!title) throw new Error(`no card ${name}`);
  return title.closest(".card") as HTMLElement;
}

describe("ProjectBoard", () => {
  const fetchMock = vi.fn();
  let qc: QueryClient;
  let restoreLayout: () => void;
  let onOpenProject: Mock<(slug: string) => void>;

  beforeEach(() => {
    fetchMock.mockReset();
    fetchMock.mockImplementation(async () => new Response(JSON.stringify({}), { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);
    qc = new QueryClient({ defaultOptions: { mutations: { retry: false } } });
    restoreLayout = installLayout();
    onOpenProject = vi.fn();
    render(
      <QueryClientProvider client={qc}>
        <ProjectBoard projects={projects} onOpenProject={onOpenProject} />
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

  it("renders the five lifecycle columns with a head and a count; paused and archived are off", () => {
    expect(heads()).toEqual(["Idea", "Backlog", "In progress", "Blocked", "Done"]);
    expect(counts()).toEqual(["2", "0", "1", "1", "1"]);
    expect(document.querySelectorAll(".board > .column > .column-body")).toHaveLength(5);
    expect(screen.queryByText("NAPPING")).toBeNull();
    expect(screen.queryByText("GONE")).toBeNull();
  });

  it("orders cards in a column by most recently updated first", () => {
    expect(namesIn(columnByLabel("Idea"))).toEqual(["NEW-IDEA", "OLD-IDEA"]);
  });

  it("shows paused projects in a column before Done when asked, with the count on the toggle", () => {
    const toggle = screen.getByLabelText("Show paused (2)");
    fireEvent.click(toggle);
    expect(heads()).toEqual(["Idea", "Backlog", "In progress", "Blocked", "Paused", "Done"]);
    expect(namesIn(columnByLabel("Paused"))).toEqual(["NAPPING", "NAPPING2"]);
    expect(screen.queryByText("GONE")).toBeNull();
  });

  it("filters by domain, and the paused count follows the filter", () => {
    fireEvent.change(domainSelect(), { target: { value: "life" } });
    expect(counts()).toEqual(["1", "0", "0", "1", "0"]);
    expect(namesIn(columnByLabel("Idea"))).toEqual(["NEW-IDEA"]);
    expect(screen.getByLabelText("Show paused (0)")).toBeTruthy();
    fireEvent.change(domainSelect(), { target: { value: "school" } });
    expect(screen.getByLabelText("Show paused (1)")).toBeTruthy();
    const options = Array.from(domainSelect().querySelectorAll("option")).map((o) => o.textContent);
    expect(options).toEqual(["All domains", "life", "school", "work"]);
  });

  it("renders the project card: name, first summary sentence, chip, domain, parent, open and blocked counts", () => {
    const card = cardFor("Busy Project");
    expect(card.querySelector(".project-card-summary")?.textContent).toBe("First sentence here.");
    expect(card.querySelector(".project-chip")?.textContent).toBe("busy");
    const tags = Array.from(card.querySelectorAll(".tag")).map((t) => t.textContent);
    expect(tags).toEqual(["work", "‹ umbrella"]);
    expect(card.textContent).toContain("5 open");
    expect(card.querySelector(".blocked-badge")?.textContent).toBe("⛔ 2 blocked");
    const secret = cardFor("SECRET");
    expect(secret.querySelector(".project-chip")?.textContent).toBe("🔒 secret");
    expect(secret.querySelector(".project-chip")?.getAttribute("title")).toBe("Private project");
    expect(secret.querySelector(".blocked-badge")).toBeNull();
    expect(secret.querySelector(".project-card-summary")).toBeNull();
  });

  it("opens a project on click", () => {
    fireEvent.click(cardFor("FINISHED"));
    expect(onOpenProject).toHaveBeenCalledWith("finished");
  });

  it("marks the dragged card and shows the full card body in the overlay while dragging", async () => {
    const card = cardFor("Busy Project");
    const d = await startDrag(card);
    expect(card.className).toBe("card dragging");
    const overlays = Array.from(document.querySelectorAll(".card.dragging")).filter((el) => !el.closest(".column"));
    expect(overlays).toHaveLength(1);
    const overlay = overlays[0];
    expect(overlay.querySelector(".card-title")?.textContent).toBe("Busy Project");
    expect(overlay.querySelector(".project-card-summary")?.textContent).toBe("First sentence here.");
    expect(overlay.querySelector(".card-meta")).not.toBeNull();
    await d.hover(columnByLabel("Done"));
    expect(columnByLabel("Done").className).toBe("column over");
    await d.drop(columnByLabel("Done"));
    await flush();
    expect(document.querySelectorAll(".card.dragging")).toHaveLength(0);
    expect(document.querySelectorAll(".column.over")).toHaveLength(0);
  });

  it("dropping on another column PATCHes the project status and refreshes projects, context and activity", async () => {
    const spy = vi.spyOn(qc, "invalidateQueries");
    await drag(cardFor("OLD-IDEA"), columnByLabel("Backlog"));
    await flush();
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/projects/old-idea");
    expect(init.method).toBe("PATCH");
    expect(JSON.parse(init.body)).toEqual({ status: "backlog" });
    expect(spy.mock.calls.map((c) => c[0])).toEqual([
      { queryKey: ["projects"] },
      { queryKey: ["context"] },
      { queryKey: ["activity"] },
    ]);
  });

  it("can drop into the paused column once it is shown", async () => {
    fireEvent.click(screen.getByLabelText("Show paused (2)"));
    await drag(cardFor("FINISHED"), columnByLabel("Paused"));
    await flush();
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/projects/finished");
    expect(JSON.parse(init.body)).toEqual({ status: "paused" });
  });

  it("dropping on the card's own column does nothing", async () => {
    const d = await startDrag(cardFor("FINISHED"));
    await d.hover(columnByLabel("Done"));
    expect(columnByLabel("Done").className).toBe("column over");
    await d.drop(columnByLabel("Done"));
    await flush();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("shows the server's error when a move fails", async () => {
    fetchMock.mockImplementation(async () => new Response(JSON.stringify({ error: "nope" }), { status: 409 }));
    await drag(cardFor("OLD-IDEA"), columnByLabel("Backlog"));
    await flush();
    await flush();
    expect(document.querySelector(".project-board-bar .error")?.textContent).toBe("nope");
  });

  it("swallows the click that follows a drop, then clicks open again", async () => {
    const card = cardFor("FINISHED");
    const d = await startDrag(card);
    await d.drop(columnByLabel("Done"));
    fireEvent.click(card);
    expect(onOpenProject).not.toHaveBeenCalled();
    // Two things stop this click: dnd-kit's own document click blocker (50ms
    // after a drop) and the board's justDragged guard (same tick). Only the
    // user-visible result is pinned here; the guard alone is not observable
    // while dnd-kit's blocker is in place. After that a click opens again.
    await flush(100);
    fireEvent.click(card);
    expect(onOpenProject).toHaveBeenCalledTimes(1);
  });
});
