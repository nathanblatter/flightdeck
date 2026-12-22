import { useMemo, useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api, PROJECT_DOMAINS, type Project, type ProjectDomain, type ProjectStatus } from "../api";
import {
  chipLabel,
  firstSentence,
  openItemCount,
  PAUSED_COLUMN,
  PROJECT_COLUMNS,
  projectColor,
  relativeTime,
} from "../lib";
import { DraggableCard, KanbanBoard, KanbanColumn, useBoardDnd } from "./Kanban";

function ProjectCardBody({ project }: { project: Project }) {
  const open = openItemCount(project.item_counts);
  const blocked = project.item_counts?.blocked ?? 0;
  const summary = firstSentence(project.summary);
  return (
    <>
      <div className="card-top">
        <span className="card-title project-card-name">{project.name}</span>
      </div>
      {summary && <div className="project-card-summary muted sm">{summary}</div>}
      <div className="card-meta">
        <span
          className="project-chip"
          style={{ background: projectColor(project.slug) }}
          title={project.sensitivity === "private" ? "Private project" : undefined}
        >
          {chipLabel(project)}
        </span>
        <span className="tag" title="Domain">
          {project.domain}
        </span>
        {project.parent && (
          <span className="tag" title="Parent project">
            ‹ {project.parent}
          </span>
        )}
        <span className="muted sm" title="Open items">
          {open} open
        </span>
        {blocked > 0 && (
          <span className="blocked-badge" title="Items in the blocked column">
            ⛔ {blocked} blocked
          </span>
        )}
        <span className="muted sm" title={new Date(project.updated_at).toLocaleString()}>
          {relativeTime(project.updated_at)}
        </span>
      </div>
    </>
  );
}

// ProjectBoard is the kanban of projects themselves: one column per lifecycle
// status, drag a card to move the project. Paused projects are off the board
// unless asked for; archived ones never appear (the project picker reaches
// them).
export function ProjectBoard({
  projects,
  onOpenProject,
}: {
  projects: Project[];
  onOpenProject: (slug: string) => void;
}) {
  const qc = useQueryClient();
  const [domain, setDomain] = useState<ProjectDomain | "">("");
  const [showPaused, setShowPaused] = useState(false);

  const move = useMutation({
    mutationFn: ({ slug, status }: { slug: string; status: ProjectStatus }) =>
      api.patchProject(slug, { status }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["projects"] });
      qc.invalidateQueries({ queryKey: ["context"] });
      qc.invalidateQueries({ queryKey: ["activity"] });
    },
  });

  // Drags look projects up in the full list, not only the visible ones.
  const dnd = useBoardDnd<Project, ProjectStatus>({
    find: (slug) => projects.find((p) => p.slug === slug),
    statusOf: (p) => p.status,
    onMove: (p, status) => move.mutate({ slug: p.slug, status }),
  });

  const columns = showPaused
    ? [...PROJECT_COLUMNS.slice(0, 4), PAUSED_COLUMN, PROJECT_COLUMNS[4]]
    : PROJECT_COLUMNS;
  const visible = useMemo(
    () => projects.filter((p) => !domain || p.domain === domain),
    [projects, domain],
  );
  const pausedCount = visible.filter((p) => p.status === "paused").length;
  const byColumn = useMemo(() => {
    const map = new Map<ProjectStatus, Project[]>();
    for (const p of visible) {
      const list = map.get(p.status) ?? [];
      list.push(p);
      map.set(p.status, list);
    }
    // Most recently touched first within a column.
    for (const list of map.values())
      list.sort((a, b) => b.updated_at.localeCompare(a.updated_at));
    return map;
  }, [visible]);

  const activeProject = dnd.active;
  const openProject = dnd.unlessJustDragged(onOpenProject);

  return (
    <div className="project-board">
      <div className="project-board-bar">
        <select
          value={domain}
          title="Domain"
          onChange={(e) => setDomain(e.target.value as ProjectDomain | "")}
        >
          <option value="">All domains</option>
          {PROJECT_DOMAINS.map((d) => (
            <option key={d} value={d}>
              {d}
            </option>
          ))}
        </select>
        <label className="muted sm check">
          <input
            type="checkbox"
            checked={showPaused}
            onChange={(e) => setShowPaused(e.target.checked)}
          />
          Show paused ({pausedCount})
        </label>
        {move.isError && (
          <span className="sm error">{(move.error as Error).message}</span>
        )}
      </div>
      <KanbanBoard
        dnd={dnd}
        overlay={activeProject ? <ProjectCardBody project={activeProject} /> : null}
      >
        {columns.map((c) => {
          const list = byColumn.get(c.id) ?? [];
          return (
            <KanbanColumn key={c.id} id={c.id} label={c.label} count={list.length}>
              {list.map((p) => (
                <DraggableCard key={p.slug} id={p.slug} onClick={() => openProject(p.slug)}>
                  <ProjectCardBody project={p} />
                </DraggableCard>
              ))}
            </KanbanColumn>
          );
        })}
      </KanbanBoard>
    </div>
  );
}
