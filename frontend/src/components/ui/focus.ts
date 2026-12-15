import { useEffectEvent, useLayoutEffect, useRef, useState, type KeyboardEvent, type RefObject } from "react";

// Use the actual controls, including disabled and dynamically inserted ones,
// rather than keeping a second list of tab IDs in sync with the UI.
export function moveTab(event: KeyboardEvent<HTMLElement>) {
  if (event.altKey || event.ctrlKey || event.metaKey || !(event.target instanceof HTMLElement)) return;
  const tabs = Array.from(event.currentTarget.querySelectorAll<HTMLElement>('[role="tab"]:not(:disabled)'));
  const index = tabs.indexOf(event.target);
  if (index < 0) return;
  let next: number;
  switch (event.key) {
    case "ArrowRight": next = (index + 1) % tabs.length; break;
    case "ArrowLeft": next = (index + tabs.length - 1) % tabs.length; break;
    case "Home": next = 0; break;
    case "End": next = tabs.length - 1; break;
    default: return;
  }
  event.preventDefault();
  tabs[next].focus();
  tabs[next].click();
}

function controls(root: HTMLElement) {
  return Array.from(root.querySelectorAll<HTMLElement>(
    'a[href], button, input, textarea, select, summary, [tabindex], [contenteditable="true"]',
  )).filter((node) => node.tabIndex >= 0 && !node.matches(":disabled") &&
    !node.closest("[inert], [hidden]") && node.checkVisibility?.({ visibilityProperty: true }) !== false);
}

export function containTab(event: KeyboardEvent<HTMLElement>) {
  if (event.key !== "Tab" || event.defaultPrevented) return;
  const root = event.currentTarget;
  const list = controls(root);
  const first = list[0] ?? root;
  const last = list.at(-1) ?? root;
  if (event.target === root || event.target === (event.shiftKey ? first : last)) {
    event.preventDefault();
    (event.shiftKey ? last : first).focus();
  }
}

// A breakpoint, drawer and several dialogs can all hide the same surface.
// Release only our own claim, even when React unmounts layers out of order.
const locks = new WeakMap<HTMLElement, number>();
function holdInert(node: HTMLElement) {
  const count = locks.get(node) ?? 0;
  if (!count && node.hasAttribute("inert")) return () => {};
  locks.set(node, count + 1);
  node.setAttribute("inert", "");
  return () => {
    const remaining = (locks.get(node) ?? 1) - 1;
    if (remaining) locks.set(node, remaining);
    else {
      locks.delete(node);
      node.removeAttribute("inert");
    }
  };
}

export function useInert(ref: RefObject<HTMLElement | null>, hidden: boolean) {
  useLayoutEffect(() => {
    if (hidden && ref.current) return holdInert(ref.current);
  }, [ref, hidden]);
}

export function topModal(exclude?: HTMLElement) {
  return Array.from(document.querySelectorAll<HTMLElement>('[aria-modal="true"]'))
    .reverse().find((node) => node !== exclude && !node.closest("[inert]"));
}

// Capture the whole return path before child autoFocus or palette teardown:
// the command that opens a dialog can remove its own trigger in this commit.
const returnPaths = new WeakMap<HTMLElement, HTMLElement[]>();
function returnPath() {
  const opener = document.activeElement;
  if (!(opener instanceof HTMLElement) || opener === document.body) return [];
  const parent = opener.closest<HTMLElement>('[aria-modal="true"]');
  return [opener, ...(parent ? returnPaths.get(parent) ?? [] : [])];
}

export function useModalFocus(onDismiss: () => void) {
  const ref = useRef<HTMLElement>(null);
  const [targets] = useState(returnPath);
  const dismiss = useEffectEvent(onDismiss);
  useLayoutEffect(() => {
    const modal = ref.current;
    if (!modal) return;
    returnPaths.set(modal, targets);
    const release: (() => void)[] = [];
    for (let layer = modal.parentElement; layer?.parentElement; layer = layer.parentElement) {
      for (const node of layer.parentElement.children) {
        if (node instanceof HTMLElement && node !== layer) release.push(holdInert(node));
      }
      if (layer.parentElement === document.body) break;
    }
    const focusInside = () => (controls(modal)[0] ?? modal).focus();
    if (topModal() === modal && !modal.contains(document.activeElement)) focusInside();
    // A selected option can disappear or a submitting button become disabled,
    // leaving body as the target. Let inner pickers handle Escape first.
    const onKey = (event: globalThis.KeyboardEvent) => {
      if (event.defaultPrevented || event.isComposing || (event.key !== "Escape" && event.key !== "Tab")) return;
      if (topModal() !== modal) return;
      if (event.key === "Escape") {
        event.preventDefault();
        dismiss();
      } else if (document.activeElement === document.body) {
        event.preventDefault();
        focusInside();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => {
      window.removeEventListener("keydown", onKey);
      returnPaths.delete(modal);
      const active = topModal() === modal;
      for (const unlock of release) unlock();
      if (!active) return;
      for (const opener of targets) {
        const target = opener.closest("#activity-sidebar[inert]")
          ? document.querySelector<HTMLElement>('[aria-controls="activity-sidebar"]')
          : opener;
        if (target?.isConnected && !target.closest("[inert]") && !modal.contains(target)) {
          target.focus();
          if (document.activeElement === target) return;
        }
      }
      const parent = topModal(modal);
      (parent ? controls(parent)[0] ?? parent : document.getElementById("content"))?.focus();
    };
  }, [targets]);
  return ref;
}
