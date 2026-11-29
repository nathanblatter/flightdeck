import { useMemo, useRef, useState } from "react";
import {
  DndContext,
  DragOverlay,
  PointerSensor,
  useDraggable,
  useDroppable,
  useSensor,
  useSensors,
  type DragEndEvent,
  type DragStartEvent,
} from "@dnd-kit/core";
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

function ProjectCard({
  project,
  onOpen,
}: {
  project: Project;
  onOpen: (slug: string) => void;
}) {
  const { attributes, listeners, setNodeRef, transform, isDragging } = useDraggable({
    id: project.slug,
  });
  const style = transform
    ? { transform: `translate3d(${transform.x}px, ${transform.y}px, 0)`, zIndex: 50 }
    : undefined;
  return (
    <div
      ref={setNodeRef}
      style={style}
      className={`card${isDragging ? " dragging" : ""}`}
      {...listeners}
      {...attributes}
      onClick={() => onOpen(project.slug)}
    >
      <ProjectCardBody project={project} />
    </div>
  );
}

function ProjectColumn({
  id,
  label,
  projects,
  onOpen,
}: {
  id: ProjectStatus;
  label: string;
  projects: Project[];
  onOpen: (slug: string) => void;
}) {
  const { setNodeRef, isOver } = useDroppable({ id });
  return (
    <div className={`column${isOver ? " over" : ""}`} ref={setNodeRef}>
      <div className="column-head">
        <span>{label}</span>
        <span className="count">{projects.length}</span>
      </div>
      <div className="column-body">
        {projects.map((p) => (
          <ProjectCard key={p.slug} project={p} onOpen={onOpen} />
        ))}
      </div>
    </div>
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
  const [activeSlug, setActiveSlug] = useState<string | null>(null);
  // A drag ends with a click on the card; swallow it so a drop doesn't open
  // the drawer (same guard as the item board).
  const justDragged = useRef(false);
  const sensors = useSensors(
    useSensor(PointerSensor, { activationConstraint: { distance: 5 } }),
  );

  const move = useMutation({
    mutationFn: ({ slug, status }: { slug: string; status: ProjectStatus }) =>
      api.patchProject(slug, { status }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["projects"] });
      qc.invalidateQueries({ queryKey: ["context"] });
      qc.invalidateQueries({ queryKey: ["activity"] });
    },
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

  const activeProject = projects.find((p) => p.slug === activeSlug);

  function onDragStart(e: DragStartEvent) {
    setActiveSlug(String(e.active.id));
  }
  function onDragEnd(e: DragEndEvent) {
    setActiveSlug(null);
    justDragged.current = true;
    setTimeout(() => {
      justDragged.current = false;
    }, 0);
    const overId = e.over?.id;
    if (!overId) return;
    const project = projects.find((p) => p.slug === e.active.id);
    if (project && project.status !== overId) {
      move.mutate({ slug: project.slug, status: overId as ProjectStatus });
    }
  }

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
      <DndContext sensors={sensors} onDragStart={onDragStart} onDragEnd={onDragEnd}>
        <div className="board">
          {columns.map((c) => (
            <ProjectColumn
              key={c.id}
              id={c.id}
              label={c.label}
              projects={byColumn.get(c.id) ?? []}
              onOpen={(slug) => {
                if (!justDragged.current) onOpenProject(slug);
              }}
            />
          ))}
        </div>
        <DragOverlay>
          {activeProject ? (
            <div className="card dragging">
              <ProjectCardBody project={activeProject} />
            </div>
          ) : null}
        </DragOverlay>
      </DndContext>
    </div>
  );
}
