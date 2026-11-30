// Lets a reader open a Mermaid diagram in a dialog that fills the window, to pan and zoom it,
// since the page shrinks a wide diagram to fit its column and its labels with it.
// astro-mermaid renders each pre.mermaid in the browser, and again when the theme changes;
// the button sits beside the pre, in a wrapper, so that rendering never removes it.
// The dialog shows a copy of the rendered SVG in a div.mermaid, which vamos.css styles as it does the page's diagrams
// and which astro-mermaid, looking only for pre.mermaid, leaves alone.

const MIN_SCALE = 0.1;
const MAX_SCALE = 8;
const STEP = 1.25;

let view: { dialog: HTMLDialogElement; viewport: HTMLElement; canvas: HTMLElement } | undefined;
let x = 0;
let y = 0;
let scale = 1;
let size = { width: 0, height: 0 };

for (const pre of document.querySelectorAll<HTMLPreElement>(".sl-markdown-content pre.mermaid")) {
  // The fundamentals page's artifact grid holds small diagrams at their natural size; they need no zoom.
  if (pre.closest(".artifact-grid")) continue;
  const wrapper = document.createElement("div");
  wrapper.className = "vamos-diagram";
  pre.replaceWith(wrapper);
  const button = document.createElement("button");
  button.type = "button";
  button.className = "vamos-diagram-expand";
  button.setAttribute("aria-label", "Expand diagram");
  button.title = "Expand diagram";
  button.innerHTML = icon("M4 9V4h5M15 4h5v5M20 15v5h-5M9 20H4v-5");
  button.addEventListener("click", () => open(pre));
  // The button is the way in for a keyboard; a click anywhere on the diagram also opens it,
  // unless the click follows a link in the diagram or ends a drag that selected some of its text.
  pre.addEventListener("click", (event) => {
    if ((event.target as Element).closest("a")) return;
    if (!document.getSelection()?.isCollapsed) return;
    open(pre);
  });
  wrapper.append(pre, button);
}

// The design system's control icon: 16px, with round caps and a stroke that renders 1.5px wide.
function icon(path: string): string {
  return `<svg viewBox="0 0 24 24" width="16" height="16" aria-hidden="true" fill="none" stroke="currentColor"
    stroke-width="2.25" stroke-linecap="round" stroke-linejoin="round"><path d="${path}"/></svg>`;
}

function open(pre: HTMLPreElement) {
  const source = pre.querySelector("svg");
  if (!source) return;
  view ??= createView();
  const svg = source.cloneNode(true) as SVGSVGElement;
  const box = source.viewBox.baseVal;
  size = box && box.width ? { width: box.width, height: box.height } : source.getBoundingClientRect();
  svg.setAttribute("width", String(size.width));
  svg.setAttribute("height", String(size.height));
  svg.style.maxWidth = "none";
  view.canvas.replaceChildren(svg);
  view.dialog.showModal();
  fit();
}

function createView() {
  const dialog = document.createElement("dialog");
  dialog.className = "vamos-diagram-dialog";
  dialog.setAttribute("aria-label", "Diagram");
  dialog.innerHTML = `
    <div class="vamos-diagram-toolbar">
      <button type="button" data-action="out" aria-label="Zoom out" title="Zoom out (−)">${icon("M5 12h14")}</button>
      <button type="button" data-action="fit" aria-label="Fit to window" title="Fit to window (0)">${icon(
        "M4 9V4h5M15 4h5v5M20 15v5h-5M9 20H4v-5M9 9h6v6H9z",
      )}</button>
      <button type="button" data-action="in" aria-label="Zoom in" title="Zoom in (+)">${icon("M5 12h14M12 5v14")}</button>
      <button type="button" data-action="close" aria-label="Close" title="Close (Esc)">${icon("M6 6l12 12M18 6L6 18")}</button>
    </div>
    <div class="vamos-diagram-viewport"><div class="mermaid vamos-diagram-canvas"></div></div>`;
  document.body.append(dialog);
  const viewport = dialog.querySelector<HTMLElement>(".vamos-diagram-viewport")!;
  const canvas = dialog.querySelector<HTMLElement>(".vamos-diagram-canvas")!;

  dialog.querySelector(".vamos-diagram-toolbar")!.addEventListener("click", (event) => {
    const action = (event.target as Element).closest("button")?.dataset.action;
    if (action === "in") zoomAtCenter(STEP);
    else if (action === "out") zoomAtCenter(1 / STEP);
    else if (action === "fit") fit();
    else if (action === "close") dialog.close();
  });
  dialog.addEventListener("keydown", (event) => {
    if (event.ctrlKey || event.metaKey || event.altKey) return;
    const pan = 60;
    const keys: Record<string, () => void> = {
      "+": () => zoomAtCenter(STEP),
      "=": () => zoomAtCenter(STEP),
      "-": () => zoomAtCenter(1 / STEP),
      "0": fit,
      ArrowLeft: () => moveBy(pan, 0),
      ArrowRight: () => moveBy(-pan, 0),
      ArrowUp: () => moveBy(0, pan),
      ArrowDown: () => moveBy(0, -pan),
    };
    const handle = keys[event.key];
    if (!handle) return;
    event.preventDefault();
    handle();
  });

  viewport.addEventListener(
    "wheel",
    (event) => {
      event.preventDefault();
      // A trackpad pinch arrives as a wheel event with ctrlKey and small deltas; scale both alike.
      const delta = event.deltaMode === WheelEvent.DOM_DELTA_LINE ? event.deltaY * 16 : event.deltaY;
      const rect = viewport.getBoundingClientRect();
      zoomAt(Math.exp(-delta * (event.ctrlKey ? 0.01 : 0.002)), event.clientX - rect.left, event.clientY - rect.top);
    },
    { passive: false },
  );

  // One pointer pans; two pinch, zooming about their midpoint as they move together.
  const pointers = new Map<number, { x: number; y: number }>();
  viewport.addEventListener("pointerdown", (event) => {
    viewport.setPointerCapture(event.pointerId);
    pointers.set(event.pointerId, { x: event.clientX, y: event.clientY });
    viewport.classList.add("vamos-diagram-dragging");
  });
  viewport.addEventListener("pointermove", (event) => {
    const last = pointers.get(event.pointerId);
    if (!last) return;
    const before = gesture(pointers);
    pointers.set(event.pointerId, { x: event.clientX, y: event.clientY });
    const after = gesture(pointers);
    const rect = viewport.getBoundingClientRect();
    if (before.distance && after.distance) {
      zoomAt(after.distance / before.distance, after.x - rect.left, after.y - rect.top);
    }
    moveBy(after.x - before.x, after.y - before.y);
  });
  const release = (event: PointerEvent) => {
    pointers.delete(event.pointerId);
    if (!pointers.size) viewport.classList.remove("vamos-diagram-dragging");
  };
  viewport.addEventListener("pointerup", release);
  viewport.addEventListener("pointercancel", release);
  viewport.addEventListener("lostpointercapture", release);
  // Closing while a pointer is down, by Esc or a second finger on the close button, sends no pointerup to the viewport.
  dialog.addEventListener("close", () => {
    canvas.replaceChildren();
    pointers.clear();
    viewport.classList.remove("vamos-diagram-dragging");
  });

  return { dialog, viewport, canvas };
}

/** Returns the midpoint of the pointers and, for two or more, the distance between the first two. */
function gesture(pointers: Map<number, { x: number; y: number }>) {
  const points = [...pointers.values()];
  const x = points.reduce((sum, p) => sum + p.x, 0) / points.length;
  const y = points.reduce((sum, p) => sum + p.y, 0) / points.length;
  const distance = points.length > 1 ? Math.hypot(points[0].x - points[1].x, points[0].y - points[1].y) : 0;
  return { x, y, distance };
}

/**
 * Scales the diagram to fit the window, centered, without enlarging it past twice its natural size.
 * It keeps clear of the toolbar above and of an equal margin below.
 */
function fit() {
  const { clientWidth, clientHeight } = view!.viewport;
  const margin = { x: 16, y: 56 };
  const width = clientWidth - 2 * margin.x;
  const height = clientHeight - 2 * margin.y;
  scale = Math.max(MIN_SCALE, Math.min(width / size.width, height / size.height, 2));
  x = (clientWidth - size.width * scale) / 2;
  y = (clientHeight - size.height * scale) / 2;
  apply();
}

/** Multiplies the scale by `factor`, keeping the point at (px, py) of the viewport still. */
function zoomAt(factor: number, px: number, py: number) {
  const next = Math.min(MAX_SCALE, Math.max(MIN_SCALE, scale * factor));
  x = px - ((px - x) * next) / scale;
  y = py - ((py - y) * next) / scale;
  scale = next;
  apply();
}

function zoomAtCenter(factor: number) {
  const { clientWidth, clientHeight } = view!.viewport;
  zoomAt(factor, clientWidth / 2, clientHeight / 2);
}

function moveBy(dx: number, dy: number) {
  x += dx;
  y += dy;
  apply();
}

function apply() {
  view!.canvas.style.transform = `translate(${x}px, ${y}px) scale(${scale})`;
}
