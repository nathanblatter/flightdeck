import { useMemo } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import type { Item, ItemStatus, Project } from "../api";
import { api } from "../api";
import { COLUMNS, PRIORITY_RANK, TYPE_GLYPH, PRIORITY_COLOR } from "../lib";
import { Card } from "./Card";
import { KanbanBoard, KanbanColumn, useBoardDnd } from "./Kanban";

// Board is the kanban of items: one column per item status (wontfix is off
// the board), cards sorted by priority then position, drag a card to move it.
export function Board({
  items,
  projects,
  onOpenProject,
  onOpenItem,
}: {
  items: Item[];
  projects: Map<string, Project>;
  onOpenProject: (slug: string) => void;
  onOpenItem: (item: Item) => void;
}) {
  const qc = useQueryClient();

  // A drop is not applied locally: the card stays in its column until the
  // PATCH succeeds and the items refetch. So a refused move (for example done
  // while an acceptance criterion is unmet, a 409) leaves the card where it
  // was, and the server's reason is shown above the board.
  const move = useMutation({
    mutationFn: ({ id, status }: { id: string; status: ItemStatus; ref: string }) =>
      api.patchItem(id, { status }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["items"] });
      qc.invalidateQueries({ queryKey: ["activity"] });
    },
  });

  const dnd = useBoardDnd<Item, ItemStatus>({
    find: (id) => items.find((i) => i.id === id),
    statusOf: (it) => it.status,
    onMove: (it, status) => move.mutate({ id: it.id, status, ref: it.ref }),
  });

  const byColumn = useMemo(() => {
    const map = new Map<ItemStatus, Item[]>();
    for (const c of COLUMNS) map.set(c.id, []);
    for (const it of items) {
      const bucket = map.get(it.status as ItemStatus);
      if (bucket) bucket.push(it);
    }
    for (const list of map.values())
      list.sort(
        (a, b) =>
          PRIORITY_RANK[a.priority] - PRIORITY_RANK[b.priority] ||
          a.position - b.position,
      );
    return map;
  }, [items]);

  const activeItem = dnd.active;
  const openItem = dnd.unlessJustDragged(onOpenItem);

  return (
    <div className="item-board">
      {move.isError && move.variables && (
        <div className="board-error sm" role="alert">
          <span className="error">
            {move.variables.ref} was not moved to{" "}
            {COLUMNS.find((c) => c.id === move.variables.status)?.label ?? move.variables.status}:{" "}
            {(move.error as Error).message}
          </span>
          <button className="btn ghost" onClick={() => move.reset()} aria-label="Dismiss">
            ×
          </button>
        </div>
      )}
      <KanbanBoard
      dnd={dnd}
      overlay={
        activeItem ? (
          <div className="card-top">
            <span className="glyph">{TYPE_GLYPH[activeItem.type] ?? "◆"}</span>
            <span className="card-title">{activeItem.title}</span>
            <span
              className="prio-dot"
              style={{ background: PRIORITY_COLOR[activeItem.priority] }}
            />
          </div>
        ) : null
      }
    >
      {COLUMNS.map((c) => {
        const list = byColumn.get(c.id) ?? [];
        return (
          <KanbanColumn key={c.id} id={c.id} label={c.label} count={list.length}>
            {list.map((it) => (
              <Card
                key={it.id}
                item={it}
                project={projects.get(it.project_id)}
                onOpenProject={onOpenProject}
                onOpenItem={openItem}
              />
            ))}
          </KanbanColumn>
        );
      })}
      </KanbanBoard>
    </div>
  );
}
