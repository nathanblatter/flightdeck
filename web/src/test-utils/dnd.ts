// Test helpers for the kanban boards: a fake layout so dnd-kit's collision
// detection works under jsdom, and a pointer drag driven through real DOM
// events (no dnd-kit mocks), so the boards are exercised the way a browser
// exercises them.
import { act, fireEvent } from "@testing-library/react";

const COL_W = 300;
const CARD_H = 100;

function indexAmong(el: Element, selector: string, scope: Element | null): number {
  if (!scope) return 0;
  return Array.from(scope.querySelectorAll(selector)).indexOf(el);
}

// installLayout lays every `.column` out side by side (300px apart, 2000px
// tall) and stacks each column's `.card`s inside it. Everything else, the drag
// overlay card measures where dnd-kit's wrapper puts it, and anything else
// as an empty rect at the origin.
export function installLayout(): () => void {
  const original = Element.prototype.getBoundingClientRect;
  Element.prototype.getBoundingClientRect = function (this: Element) {
    let x = 0;
    let y = 0;
    let width = 0;
    let height = 0;
    if (this.classList.contains("column")) {
      x = indexAmong(this, ".column", this.parentElement) * COL_W;
      width = COL_W - 20;
      height = 2000;
    } else if (this.classList.contains("card") && this.closest(".column")) {
      const col = this.closest(".column")!;
      x = indexAmong(col, ".column", col.parentElement) * COL_W + 10;
      y = 50 + indexAmong(this, ".card", col) * CARD_H;
      width = COL_W - 40;
      height = CARD_H - 20;
    } else if (this.parentElement?.style.position === "fixed") {
      // The overlay card. dnd-kit's DragOverlay wrapper places itself over the
      // active card with inline top/left/width/height and measures its first
      // child for collisions, so the child takes the wrapper's box.
      const s = this.parentElement.style;
      x = parseFloat(s.left) || 0;
      y = parseFloat(s.top) || 0;
      width = parseFloat(s.width) || 0;
      height = parseFloat(s.height) || 0;
    }
    return {
      x,
      y,
      left: x,
      top: y,
      width,
      height,
      right: x + width,
      bottom: y + height,
      toJSON: () => ({}),
    } as DOMRect;
  };
  return () => {
    Element.prototype.getBoundingClientRect = original;
  };
}

function center(el: Element) {
  const r = el.getBoundingClientRect();
  return { clientX: r.left + r.width / 2, clientY: r.top + r.height / 2 };
}

async function flush(ms = 0) {
  await act(async () => {
    await new Promise((r) => setTimeout(r, ms));
  });
}

// startDrag presses the pointer on a card and moves it past the 5px
// activation distance, so the drag has started (overlay showing) when it
// resolves. Call drop() to release it over a column.
export async function startDrag(card: Element) {
  const from = center(card);
  fireEvent.pointerDown(card, { ...from, isPrimary: true, button: 0, pointerId: 1 });
  fireEvent.pointerMove(document, { clientX: from.clientX + 10, clientY: from.clientY, pointerId: 1 });
  await flush();
  return {
    // hover moves the dragged card over `column` without releasing it.
    async hover(column: Element) {
      fireEvent.pointerMove(document, { ...center(column), pointerId: 1 });
      await flush();
    },
    // drop moves over `column` and releases. The pointerup is not followed by
    // a flush, so a click fired straight after it lands in the same tick the
    // browser would deliver it in.
    async drop(column: Element) {
      const to = center(column);
      fireEvent.pointerMove(document, { ...to, pointerId: 1 });
      await flush();
      fireEvent.pointerUp(document, { ...to, pointerId: 1 });
    },
  };
}

export async function drag(card: Element, column: Element) {
  const d = await startDrag(card);
  await d.drop(column);
  await flush();
}

export { flush };
