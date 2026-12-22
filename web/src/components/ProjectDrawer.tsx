import { useEffect, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  api,
  PROJECT_DOMAINS,
  type Project,
  type ProjectDomain,
  type ProjectSensitivity,
  type ProjectStatus,
} from "../api";
import {
  chipLabel,
  projectColor,
  projectTreeOrder,
  PROJECT_STATUS_CHOICES,
  relativeTime,
  TYPE_GLYPH,
} from "../lib";
import { ProjectSharing } from "./Sharing";

export function ProjectDrawer({
  slug,
  projects,
  onOpenProject,
  onClose,
}: {
  slug: string;
  projects: Project[];
  onOpenProject: (slug: string) => void;
  onClose: () => void;
}) {
  const qc = useQueryClient();
  const { data, isLoading } = useQuery({
    queryKey: ["context", slug],
    queryFn: () => api.projectContext(slug),
  });

  const [summary, setSummary] = useState("");
  const [dirty, setDirty] = useState(false);
  useEffect(() => {
    if (data) {
      setSummary(data.project.summary);
      setDirty(false);
    }
  }, [data]);

  const save = useMutation({
    mutationFn: () => api.patchProject(slug, { summary }),
    onSuccess: () => {
      setDirty(false);
      qc.invalidateQueries({ queryKey: ["context", slug] });
      qc.invalidateQueries({ queryKey: ["projects"] });
    },
  });

  // The same mutation moves the project through its lifecycle (the Status
  // picker) and archives or restores it. Deletion is two deliberate steps. Archiving is reversible and hides the
  // project from orient reads and pickers; purging is the hard delete and is
  // only offered once archived, behind a type-the-slug confirmation.
  const [confirmSlug, setConfirmSlug] = useState("");
  // Status, parent and deletion can each change what other project views
  // list, so they refresh every context and the project list. Each stays its
  // own mutation so its pending and error state stay its own.
  const refreshProjectViews = () => {
    qc.invalidateQueries({ queryKey: ["context"] });
    qc.invalidateQueries({ queryKey: ["projects"] });
  };
  const archive = useMutation({
    mutationFn: (status: ProjectStatus) => api.patchProject(slug, { status }),
    onSuccess: refreshProjectViews,
  });
  const purge = useMutation({
    mutationFn: () => api.deleteProject(slug),
    onSuccess: () => {
      refreshProjectViews();
      onClose();
    },
  });

  // "" clears the parent (back to root); the server rejects cycles with a 400.
  const setParent = useMutation({
    mutationFn: (parent: string) => api.patchProject(slug, { parent }),
    onSuccess: refreshProjectViews,
  });

  // domain / sensitivity save on change; the server validates the values.
  const setTags = useMutation({
    mutationFn: (body: { domain?: ProjectDomain; sensitivity?: ProjectSensitivity }) =>
      api.patchProject(slug, body),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["context", slug] });
      qc.invalidateQueries({ queryKey: ["projects"] });
    },
  });

  // A project can't be its own parent, and nesting under a descendant would
  // cycle — filter both out so the picker only offers legal parents.
  const descendants = new Set<string>([slug]);
  let grew = true;
  while (grew) {
    grew = false;
    for (const p of projects) {
      if (p.parent && descendants.has(p.parent) && !descendants.has(p.slug)) {
        descendants.add(p.slug);
        grew = true;
      }
    }
  }
  const parentChoices = projectTreeOrder(
    projects.filter((p) => !descendants.has(p.slug)),
  );

  return (
    <div className="drawer-backdrop" onClick={onClose}>
      <aside className="drawer" onClick={(e) => e.stopPropagation()}>
        {isLoading || !data ? (
          <div className="muted pad">Loading…</div>
        ) : (
          <>
            <header className="drawer-head">
              {data.project.parent && (
                <button
                  className="project-chip"
                  style={{ background: projectColor(data.project.parent) }}
                  title="Open parent project"
                  onClick={() => onOpenProject(data.project.parent!)}
                >
                  {data.project.parent} ›
                </button>
              )}
              <span
                className="project-chip"
                style={{ background: projectColor(data.project.slug) }}
                title={data.project.sensitivity === "private" ? "Private: hidden from cross-project agent views" : undefined}
              >
                {chipLabel(data.project)}
              </span>
              <h2>{data.project.name}</h2>
              <span className="tag" title="Domain">
                {data.project.domain}
              </span>
              <button className="icon-btn" onClick={onClose}>
                ✕
              </button>
            </header>

            {data.project.status !== "archived" && (
              <section>
                <label className="field-label">Status</label>
                <select
                  value={data.project.status}
                  disabled={archive.isPending}
                  onChange={(e) => archive.mutate(e.target.value as ProjectStatus)}
                >
                  {PROJECT_STATUS_CHOICES.map((c) => (
                    <option key={c.id} value={c.id}>
                      {c.label}
                    </option>
                  ))}
                </select>
                <p className="muted sm">
                  Idea and backlog projects are tracked but not being worked: agents
                  leave them out of the global context and the agenda.
                </p>
                {archive.isError && (
                  <span className="muted sm">{(archive.error as Error).message}</span>
                )}
              </section>
            )}

            <section>
              <label className="field-label">Parent project</label>
              <select
                value={data.project.parent ?? ""}
                disabled={setParent.isPending}
                onChange={(e) => setParent.mutate(e.target.value)}
              >
                <option value="">None (root)</option>
                {parentChoices.map(({ project: p, depth }) => (
                  <option key={p.slug} value={p.slug}>
                    {" ".repeat(depth)}
                    {depth > 0 && "└ "}
                    {p.name}
                  </option>
                ))}
              </select>
              {setParent.isError && (
                <span className="muted sm">
                  {(setParent.error as Error).message}
                </span>
              )}
            </section>

            <section>
              <label className="field-label">Domain &amp; sensitivity</label>
              <div className="drawer-actions">
                <select
                  value={data.project.domain}
                  disabled={setTags.isPending}
                  onChange={(e) => setTags.mutate({ domain: e.target.value as ProjectDomain })}
                >
                  {PROJECT_DOMAINS.map((d) => (
                    <option key={d} value={d}>
                      {d}
                    </option>
                  ))}
                </select>
                <select
                  value={data.project.sensitivity}
                  disabled={setTags.isPending}
                  onChange={(e) =>
                    setTags.mutate({ sensitivity: e.target.value as ProjectSensitivity })
                  }
                >
                  <option value="normal">normal</option>
                  <option value="private">🔒 private</option>
                </select>
              </div>
              <p className="muted sm">
                Private projects are left out of get_global_context, list_projects and
                search unless an agent names the slug.
              </p>
              {setTags.isError && (
                <span className="muted sm">{(setTags.error as Error).message}</span>
              )}
            </section>

            {data.children && data.children.length > 0 && (
              <section>
                <h3 className="section-title">
                  Sub-projects <span className="muted">({data.children.length})</span>
                </h3>
                <div className="chip-row">
                  {data.children.map((c) => (
                    <button
                      key={c.slug}
                      className="project-chip"
                      style={{ background: projectColor(c.slug) }}
                      title={c.summary || c.name}
                      onClick={() => onOpenProject(c.slug)}
                    >
                      {c.sensitivity === "private" ? "🔒 " : ""}
                      {c.name}
                    </button>
                  ))}
                </div>
              </section>
            )}

            <section>
              <label className="field-label">
                Current state
                <span className="muted sm">
                  {" "}
                  · updated {relativeTime(data.summary_updated_at)}
                  {data.activities_since_summary >= 10 &&
                    ` · ${data.activities_since_summary} activities since — may be stale`}
                </span>
              </label>
              <textarea
                className="summary-edit"
                value={summary}
                onChange={(e) => {
                  setSummary(e.target.value);
                  setDirty(true);
                }}
              />
              <div className="drawer-actions">
                <button
                  className="btn primary"
                  disabled={!dirty || save.isPending}
                  onClick={() => save.mutate()}
                >
                  {save.isPending ? "Saving…" : "Save summary"}
                </button>
              </div>
            </section>

            {data.nudges && data.nudges.length > 0 && (
              <section>
                <h3 className="section-title">Nudges</h3>
                <ul className="drawer-list">
                  {data.nudges.map((n, i) => (
                    <li key={i} className="nudge">
                      ⚠ {n}
                    </li>
                  ))}
                </ul>
              </section>
            )}

            <section>
              <h3 className="section-title">
                Open items <span className="muted">({data.open_items.length})</span>
              </h3>
              <ul className="drawer-list">
                {data.open_items.map((it) => (
                  <li key={it.id}>
                    <span className="glyph">{TYPE_GLYPH[it.type] ?? "◆"}</span>
                    <span className="mono muted nowrap">{it.ref}</span>
                    <span className="ellipsis">{it.title}</span>
                    <span className="muted nowrap">{it.status}</span>
                  </li>
                ))}
                {data.open_items.length === 0 && (
                  <li className="muted">Nothing open 🎉</li>
                )}
              </ul>
            </section>

            {data.reference && data.reference.length > 0 && (
              <section>
                <h3 className="section-title">
                  Reference <span className="muted">({data.reference.length})</span>
                </h3>
                <ul className="drawer-list">
                  {data.reference.map((r) => (
                    <li key={r.ref} className="col">
                      <span>
                        <span className="glyph">{TYPE_GLYPH.reference}</span>
                        <span className="mono muted nowrap">{r.ref}</span>{" "}
                        <span>{r.title}</span>
                      </span>
                      {r.body && <span className="muted sm">{r.body}</span>}
                    </li>
                  ))}
                </ul>
              </section>
            )}

            <section>
              <h3 className="section-title">Recent activity</h3>
              <ul className="drawer-list">
                {data.recent_activity.map((a) => (
                  <li key={a.id} className="col">
                    <span>{a.body}</span>
                    <span className="muted sm">
                      {a.actor} · {relativeTime(a.created_at)}
                    </span>
                  </li>
                ))}
                {data.recent_activity.length === 0 && (
                  <li className="muted">No activity logged.</li>
                )}
              </ul>
            </section>

            <ProjectSharing slug={slug} projectId={data.project.id} />

            <section className="danger-zone">
              <h3 className="section-title">Danger zone</h3>
              {data.project.status !== "archived" ? (
                <>
                  <p className="muted sm">
                    Archiving hides this project from orient reads and pickers.
                    Nothing is deleted and you can restore it at any time.
                  </p>
                  <div className="drawer-actions">
                    <button
                      className="btn"
                      disabled={archive.isPending}
                      onClick={() => archive.mutate("archived")}
                    >
                      {archive.isPending ? "Archiving…" : "Archive project"}
                    </button>
                  </div>
                </>
              ) : (
                <>
                  <p className="muted sm">
                    This project is archived. Restore it, or permanently delete
                    it and its {data.counts ? Object.values(data.counts).reduce((a, b) => a + b, 0) : 0} item(s)
                    plus all activity history. Deleting cannot be undone.
                  </p>
                  <div className="drawer-actions">
                    <button
                      className="btn"
                      disabled={archive.isPending}
                      onClick={() => archive.mutate("in_progress")}
                    >
                      {archive.isPending ? "Restoring…" : "Restore to in progress"}
                    </button>
                  </div>
                  <label className="sm">
                    Type <code>{slug}</code> to confirm permanent deletion
                    <input
                      value={confirmSlug}
                      onChange={(e) => setConfirmSlug(e.target.value)}
                      placeholder={slug}
                    />
                  </label>
                  <div className="drawer-actions">
                    <button
                      className="btn danger"
                      disabled={confirmSlug !== slug || purge.isPending}
                      onClick={() => purge.mutate()}
                    >
                      {purge.isPending ? "Deleting…" : "Delete permanently"}
                    </button>
                  </div>
                  {purge.isError && (
                    <p className="sm error">{(purge.error as Error).message}</p>
                  )}
                </>
              )}
            </section>
          </>
        )}
      </aside>
    </div>
  );
}
