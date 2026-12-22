import type { Item, Project } from "../api";
import { PRIORITY_COLOR, TYPE_GLYPH, chipLabel, formatDue, isOverdue, projectColor } from "../lib";
import { DraggableCard } from "./Kanban";

export function Card({
  item,
  project,
  onOpenProject,
  onOpenItem,
}: {
  item: Item;
  project?: Project;
  onOpenProject: (slug: string) => void;
  onOpenItem: (item: Item) => void;
}) {
  return (
    <DraggableCard id={item.id} onClick={() => onOpenItem(item)}>
      <div className="card-top">
        <span className="glyph" title={item.type}>
          {TYPE_GLYPH[item.type] ?? "◆"}
        </span>
        <span className="card-title">{item.title}</span>
        <span
          className="prio-dot"
          title={item.priority}
          style={{ background: PRIORITY_COLOR[item.priority] }}
        />
      </div>
      <div className="card-meta">
        <span className="card-ref" title="item ref">{item.ref}</span>
        {project && (
          <button
            className="project-chip"
            style={{ background: projectColor(project.slug) }}
            onClick={(e) => {
              e.stopPropagation();
              onOpenProject(project.slug);
            }}
            title={`Open ${project.name}${project.sensitivity === "private" ? " (private)" : ""}`}
          >
            {chipLabel(project)}
          </button>
        )}
        {item.blocked && (
          <span
            className="blocked-badge"
            title={`Blocked by: ${(item.blocked_by ?? []).join(", ")}`}
          >
            ⛔ blocked
          </span>
        )}
        {item.due_at && (
          <span
            className={`due-badge${
              isOverdue(item.due_at) && item.status !== "done" && item.status !== "wontfix"
                ? " overdue"
                : ""
            }`}
            title={new Date(item.due_at).toLocaleString()}
          >
            {formatDue(item.due_at)}
          </span>
        )}
        {item.recur && (
          <span className="recur-badge" title={`Recurs: ${item.recur}`}>
            ↻ {item.recur}
          </span>
        )}
        {item.assignee && <span className="assignee">@{item.assignee}</span>}
        {item.tags.map((t) => (
          <span key={t} className="tag">
            #{t}
          </span>
        ))}
      </div>
    </DraggableCard>
  );
}
