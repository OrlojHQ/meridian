import {
  useLayoutEffect,
  useRef,
  useState,
  type CSSProperties,
  type ReactNode,
  type RefObject,
  type TransitionEvent,
} from "react";

import { usePrefersReducedMotion } from "./loading";

// jsdom reports a user agent and never runs CSS transitions. Treating it as
// instant keeps collapsed content unmounted for synchronous assertions.
export function isInstantMotion() {
  return typeof navigator !== "undefined" && /jsdom|happy-dom/i.test(navigator.userAgent);
}

export type SlidingIndicator = {
  style: CSSProperties;
  ready: boolean;
};

type Box = { offset: number; size: number };

function measureBox(container: HTMLElement, active: HTMLElement, axis: "x" | "y"): Box {
  const parent = active.offsetParent;
  const nested = parent instanceof HTMLElement && parent !== container && container.contains(parent);
  if (!nested) {
    return axis === "x"
      ? { offset: active.offsetLeft, size: active.offsetWidth }
      : { offset: active.offsetTop, size: active.offsetHeight };
  }
  const base = container.getBoundingClientRect();
  const box = active.getBoundingClientRect();
  return axis === "x"
    ? { offset: box.left - base.left + container.scrollLeft, size: box.width }
    : { offset: box.top - base.top + container.scrollTop, size: box.height };
}

// Tracks the active tab, row, or step and returns a transform/size style.
// The first measurement paints without a transition so the indicator never
// flies in from the origin. Reduced motion and empty boxes skip the glide.
export function useSlidingIndicator(
  containerRef: RefObject<HTMLElement | null>,
  activeSelector: string,
  deps: readonly unknown[],
  axis: "x" | "y",
): SlidingIndicator {
  const reduced = usePrefersReducedMotion();
  const [box, setBox] = useState<Box | null>(null);
  const [armed, setArmed] = useState(false);
  const depKey = deps.map((item) => String(item)).join("\0");

  useLayoutEffect(() => {
    const container = containerRef.current;
    if (!container) {
      setBox(null);
      return;
    }
    let frame = 0;
    const measure = () => {
      const active = container.querySelector<HTMLElement>(activeSelector);
      if (!active) {
        setBox(null);
        return;
      }
      const next = measureBox(container, active, axis);
      if (next.size <= 0) {
        setBox(null);
        return;
      }
      setBox((current) =>
        current && current.offset === next.offset && current.size === next.size ? current : next,
      );
    };
    measure();
    const observer = typeof ResizeObserver === "undefined" ? undefined : new ResizeObserver(() => {
      cancelAnimationFrame(frame);
      frame = requestAnimationFrame(measure);
    });
    observer?.observe(container);
    const mutations = typeof MutationObserver === "undefined" ? undefined : new MutationObserver(measure);
    mutations?.observe(container, {
      subtree: true,
      attributes: true,
      attributeFilter: ["class", "aria-selected"],
    });
    return () => {
      cancelAnimationFrame(frame);
      observer?.disconnect();
      mutations?.disconnect();
    };
  }, [containerRef, activeSelector, axis, depKey]);

  useLayoutEffect(() => {
    if (box && !armed) setArmed(true);
  }, [armed, box]);

  if (!box) {
    return { style: { opacity: 0, visibility: "hidden" }, ready: false };
  }
  const motion = armed && !reduced && !isInstantMotion();
  const style: CSSProperties = {
    opacity: 1,
    visibility: "visible",
    transition: motion ? undefined : "none",
    ...(axis === "x"
      ? { transform: `translate3d(${box.offset}px, 0, 0)`, width: box.size }
      : { transform: `translate3d(0, ${box.offset}px, 0)`, height: box.size }),
  };
  return { style, ready: true };
}

// FLIP: snapshot positions before a keyed reorder, then invert and play back
// to identity. Zero-size jsdom rects and reduced motion leave styles untouched.
export function useFlipList(
  containerRef: RefObject<HTMLElement | null>,
  itemSelector: string,
  keyAttr: string,
  signature: string,
  duration = 300,
) {
  const reduced = usePrefersReducedMotion();
  // Read the previous layout during render, before React commits the new
  // order. The effect then inverts the elements that actually moved.
  const before = useRef<Map<string, DOMRect> | null>(null);
  const container = containerRef.current;
  if (container && !reduced && !isInstantMotion()) {
    const snap = new Map<string, DOMRect>();
    for (const node of container.querySelectorAll<HTMLElement>(itemSelector)) {
      const key = node.getAttribute(keyAttr);
      if (!key) continue;
      snap.set(key, node.getBoundingClientRect());
    }
    before.current = snap;
  }

  useLayoutEffect(() => {
    const root = containerRef.current;
    const origin = before.current;
    if (!root || !origin || reduced || isInstantMotion()) return;
    const nodes = Array.from(root.querySelectorAll<HTMLElement>(itemSelector));

    const cleanups: Array<() => void> = [];
    for (const node of nodes) {
      if (node.classList.contains("is-leaving")) continue;
      const key = node.getAttribute(keyAttr);
      if (!key) continue;
      const start = origin.get(key);
      if (!start) continue;
      const destination = node.getBoundingClientRect();
      if (start.width === 0 && start.height === 0 && destination.width === 0 && destination.height === 0) {
        continue;
      }
      const dx = start.left - destination.left;
      const dy = start.top - destination.top;
      if (Math.abs(dx) <= 1 && Math.abs(dy) <= 1) continue;
      node.style.transition = "none";
      node.style.transform = `translate(${dx}px, ${dy}px)`;
      const undo = () => {
        node.style.transition = "";
        node.style.transform = "";
      };
      let frame = 0;
      frame = requestAnimationFrame(() => {
        node.style.transition = `transform ${duration}ms var(--ease-out)`;
        node.style.transform = "translate(0, 0)";
        node.addEventListener("transitionend", undo, { once: true });
      });
      cleanups.push(() => {
        cancelAnimationFrame(frame);
        node.removeEventListener("transitionend", undo);
        undo();
      });
    }
    return () => {
      for (const cleanup of cleanups) cleanup();
    };
  }, [containerRef, duration, itemSelector, keyAttr, reduced, signature]);
}

// Keeps a closing panel mounted until its width/opacity transition ends so
// open and close can animate. Reduced motion and jsdom drop it immediately.
export function usePresence(open: boolean) {
  const reduced = usePrefersReducedMotion();
  const instant = reduced || isInstantMotion();
  const [present, setPresent] = useState(open);
  const [shown, setShown] = useState(open);
  const openRef = useRef(open);

  useLayoutEffect(() => {
    const changed = openRef.current !== open;
    openRef.current = open;
    if (open) {
      setPresent(true);
      if (!changed || instant) {
        setShown(true);
        return;
      }
      setShown(false);
      const frame = requestAnimationFrame(() => setShown(true));
      return () => cancelAnimationFrame(frame);
    }
    if (!changed) return;
    setShown(false);
    if (instant) setPresent(false);
  }, [instant, open]);

  return {
    present: open || present,
    shown,
    onTransitionEnd: (event: { target: EventTarget | null; currentTarget: EventTarget | null; propertyName: string }) => {
      if (event.target !== event.currentTarget) return;
      if (!open && (event.propertyName === "width" || event.propertyName === "opacity" || event.propertyName === "transform")) {
        setPresent(false);
      }
    },
  };
}

// Grid-row disclosure. Collapsed children stay unmounted once the close
// transition ends (immediately under reduced motion or jsdom) so lazy
// fetches and aria-controls targets do not linger.
export function SmoothDisclosure({
  open,
  children,
  id,
  className,
  onCollapsed,
}: {
  open: boolean;
  children: ReactNode;
  id?: string;
  className?: string;
  onCollapsed?: () => void;
}) {
  const reduced = usePrefersReducedMotion();
  const instant = reduced || isInstantMotion();
  const [mounted, setMounted] = useState(open);
  const [shown, setShown] = useState(open);
  const onCollapsedRef = useRef(onCollapsed);
  const opened = useRef(open);
  onCollapsedRef.current = onCollapsed;

  useLayoutEffect(() => {
    if (open) {
      opened.current = true;
      setMounted(true);
      if (instant) {
        setShown(true);
        return;
      }
      const frame = requestAnimationFrame(() => setShown(true));
      return () => cancelAnimationFrame(frame);
    }
    setShown(false);
    if (!opened.current) return;
    if (instant) {
      setMounted(false);
      onCollapsedRef.current?.();
    }
  }, [instant, open]);

  if (!open && !mounted) return null;

  const finish = (event: TransitionEvent<HTMLDivElement>) => {
    if (event.target !== event.currentTarget || open) return;
    if (event.propertyName !== "grid-template-rows" && event.propertyName !== "opacity") return;
    setMounted(false);
    onCollapsedRef.current?.();
  };

  return (
    <div
      id={id}
      className={`ui-collapse${shown && open ? " is-open" : ""}${className ? ` ${className}` : ""}`}
      onTransitionEnd={finish}
    >
      <div className="ui-collapse-inner">{children}</div>
    </div>
  );
}
