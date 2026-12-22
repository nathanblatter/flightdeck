// The kanban parts the item board (Board) and the project board (ProjectBoard)
// share: the drag wiring, the droppable column shell and the draggable card
// shell. What differs between the boards (what a card is, how columns are
// filled and sorted, what a drop saves) stays in each board.
import { useRef, useState, type ReactNode } from "react";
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

// useBoardDnd holds one board's drag state. Column ids are statuses: dropping
// a card on a column other than its own calls onMove with that status.
export function useBoardDnd<T, S extends string>({
  find,
  statusOf,
  onMove,
}: {
  // find returns the card's entity for a draggable id (or undefined).
  find: (id: string) => T | undefined;
  statusOf: (entity: T) => S;
  onMove: (entity: T, status: S) => void;
}) {
  const [activeId, setActiveId] = useState<string | null>(null);
  // A real drag ends with pointerup on the card, which the browser follows
  // with a click — swallow that one so dropping a card doesn't open it.
  const justDragged = useRef(false);
  const sensors = useSensors(
    useSensor(PointerSensor, { activationConstraint: { distance: 5 } }),
  );

  function onDragStart(e: DragStartEvent) {
    setActiveId(String(e.active.id));
  }
  function onDragEnd(e: DragEndEvent) {
    setActiveId(null);
    justDragged.current = true;
    setTimeout(() => {
      justDragged.current = false;
    }, 0);
    const overId = e.over?.id;
    if (!overId) return;
    const entity = find(String(e.active.id));
    if (entity && statusOf(entity) !== overId) {
      onMove(entity, overId as S);
    }
  }

  return {
    // The entity being dragged, for the drag overlay.
    active: activeId === null ? undefined : find(activeId),
    // unlessJustDragged wraps a card's open handler with the click guard.
    unlessJustDragged<A extends unknown[]>(open: (...args: A) => void) {
      return (...args: A) => {
        if (!justDragged.current) open(...args);
      };
    },
    contextProps: { sensors, onDragStart, onDragEnd },
  };
}

// KanbanBoard is the drag context, the row of columns and the drag overlay.
// `overlay` is the content of the card that follows the pointer.
export function KanbanBoard({
  dnd,
  overlay,
  children,
}: {
  dnd: ReturnType<typeof useBoardDnd>;
  overlay: ReactNode;
  children: ReactNode;
}) {
  return (
    <DndContext {...dnd.contextProps}>
      <div className="board">{children}</div>
      <DragOverlay>
        {overlay ? <div className="card dragging">{overlay}</div> : null}
      </DragOverlay>
    </DndContext>
  );
}

// KanbanColumn is one droppable column: head with label and count, then the
// cards. Its id is the status a card dropped here moves to.
export function KanbanColumn({
  id,
  label,
  count,
  children,
}: {
  id: string;
  label: string;
  count: number;
  children: ReactNode;
}) {
  const { setNodeRef, isOver } = useDroppable({ id });
  return (
    <div className={`column${isOver ? " over" : ""}`} ref={setNodeRef}>
      <div className="column-head">
        <span>{label}</span>
        <span className="count">{count}</span>
      </div>
      <div className="column-body">{children}</div>
    </div>
  );
}

// DraggableCard is the card shell both boards drag: it follows the pointer
// while dragging and opens on click.
export function DraggableCard({
  id,
  onClick,
  children,
}: {
  id: string;
  onClick: () => void;
  children: ReactNode;
}) {
  const { attributes, listeners, setNodeRef, transform, isDragging } =
    useDraggable({ id });
  const style = transform
    ? {
        transform: `translate3d(${transform.x}px, ${transform.y}px, 0)`,
        zIndex: 50,
      }
    : undefined;
  return (
    <div
      ref={setNodeRef}
      style={style}
      className={`card${isDragging ? " dragging" : ""}`}
      {...listeners}
      {...attributes}
      onClick={onClick}
    >
      {children}
    </div>
  );
}
