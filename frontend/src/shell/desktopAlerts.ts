import { useSyncExternalStore } from "react";

import { desktopBridge, type DesktopBridge } from "./desktop";
import { needsYouNotification } from "./needsYou";

// A successful bridge call means the OS accepted the request, not that the
// user saw a banner. Keep only the latest outcome, scoped to this window.
type AlertStatus = "available" | "sending" | "accepted" | "failed";
let status: AlertStatus = "available";
let request = 0;
const listeners = new Set<() => void>();

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

function publish(next: AlertStatus) {
  status = next;
  for (const listener of listeners) listener();
}

export function useDesktopAlertStatus() {
  return useSyncExternalStore(subscribe, () => status);
}

export async function sendDesktopAlert(bridge: DesktopBridge, count: number) {
  const current = ++request;
  const payload = needsYouNotification(Math.min(999, count));
  publish("sending");
  try {
    await bridge.notify(payload.title, payload.body);
    if (current === request) publish("accepted");
  } catch {
    // Never forward native error text or fall back to a browser notification.
    if (current === request) publish("failed");
  }
}

export async function setDesktopAttention(count: number) {
  try {
    await desktopBridge()?.setAttention(Math.min(999, count));
  } catch {
    // The tray may be unavailable even when notifications work.
  }
}
