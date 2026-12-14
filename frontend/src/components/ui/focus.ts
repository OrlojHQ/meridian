import { useLayoutEffect, useRef, useState, type KeyboardEvent } from "react";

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

// Capture the opener before React runs any child autoFocus. Each layer owns
// only its siblings, so closing an inner dialog doesn't unlock the workspace.
export function useModalFocus() {
  const ref = useRef<HTMLElement>(null);
  const [opener] = useState(() => document.activeElement);
  useLayoutEffect(() => {
    const modal = ref.current;
    if (!modal) return;
    // A palette command can unmount its opener in this same commit.
    const previous = opener?.isConnected ? opener : document.activeElement;
    const siblings: HTMLElement[] = [];
    for (let layer = modal.parentElement; layer?.parentElement; layer = layer.parentElement) {
      for (const node of layer.parentElement.children) {
        if (node instanceof HTMLElement && node !== layer && !node.inert) siblings.push(node);
      }
      if (layer.parentElement === document.body || layer.parentElement.matches('[aria-modal="true"]')) break;
    }
    for (const node of siblings) node.inert = true;
    if (!modal.contains(document.activeElement)) (controls(modal)[0] ?? modal).focus();
    return () => {
      for (const node of siblings) node.inert = false;
      const closedDrawer = previous?.closest("#activity-sidebar[inert]");
      const target = closedDrawer
        ? document.querySelector<HTMLElement>('[aria-controls="activity-sidebar"]')
        : previous;
      if (target instanceof HTMLElement && target.isConnected && target !== document.body &&
          !modal.contains(target) &&
          !target.closest("[inert]") && target.checkVisibility?.({ visibilityProperty: true }) !== false) {
        target.focus();
      } else document.getElementById("content")?.focus();
    };
  }, [opener]);
  return ref;
}
