import { useEffect, useRef } from "react";

import { desktopBridge } from "./desktop";
import { sendDesktopAlert, setDesktopAttention } from "./desktopAlerts";
import {
  applyNeedsYouFavicon,
  attentionItems,
  DOCUMENT_TITLE,
  incomingNeedsYou,
  needsYouDocumentTitle,
  postNeedsYouNotification,
  shouldPostNeedsYouNotification,
} from "./needsYou";
import type { WorkingSetItem } from "./useWorkingSet";

export function useNeedsYouAlerts({
  items,
  ready,
  page,
}: {
  items: WorkingSetItem[];
  ready: boolean;
  /** Static navigation labels only; never a Capsule name or transcript. */
  page?: string;
}) {
  const count = attentionItems(items).length;

  useEffect(() => {
    document.title = needsYouDocumentTitle(count) + (page ? ` — ${page}` : "");
  }, [count, page]);

  useEffect(() => {
    applyNeedsYouFavicon(count);
    void setDesktopAttention(count);
  }, [count]);

  useEffect(
    () => () => {
      document.title = DOCUMENT_TITLE;
      applyNeedsYouFavicon(0);
      void setDesktopAttention(0);
    },
    [],
  );

  const previous = useRef<Set<string> | undefined>(undefined);
  useEffect(() => {
    if (!ready) return;
    const current = new Set(attentionItems(items).map((item) => item.capsule.id));
    const prior = previous.current;
    previous.current = current;
    if (!prior) return;
    // A selected Capsule isn't being watched when its window is in the
    // background. Record arrivals before checking focus so revisiting the
    // window never replays old alerts.
    const unfocused = document.hidden || !document.hasFocus();
    if (!unfocused) return;
    const incoming = incomingNeedsYou(prior, current);
    if (incoming.length === 0) return;
    const bridge = desktopBridge();
    if (bridge) {
      void sendDesktopAlert(bridge, current.size);
      return;
    }
    const permission =
      typeof Notification === "undefined" ? "denied" : Notification.permission;
    if (
      !shouldPostNeedsYouNotification({
        hidden: unfocused,
        permission,
        incoming,
      })
    ) {
      return;
    }
    try {
      postNeedsYouNotification(current.size);
    } catch {
      // Some browsers expose Notification but disallow its constructor.
    }
  }, [items, ready]);
}
