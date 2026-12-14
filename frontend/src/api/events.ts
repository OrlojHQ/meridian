import { api } from "./client";
import { streamRunEvents } from "./generated/sdk.gen";
import type { RunEvent } from "./generated/types.gen";
import { streamFetch } from "./streamFetch";

export type StreamStatus = "connecting" | "live" | "reconnecting" | "closed";

export const runEventLimit = 200;

function isRunEvent(value: unknown): value is RunEvent {
  if (typeof value !== "object" || value === null) return false;
  const event = value as Partial<RunEvent>;
  return (
    Number.isSafeInteger(event.sequence) &&
    typeof event.type === "string" &&
    typeof event.timestamp === "string"
  );
}

function pause(ms: number, signal: AbortSignal) {
  return new Promise<void>((resolve) => {
    const timer = setTimeout(done, ms);
    function done() {
      clearTimeout(timer);
      signal.removeEventListener("abort", done);
      resolve();
    }
    signal.addEventListener("abort", done, { once: true });
  });
}

// SSE and forward pages are both ordered. Use one reader at a time so that
// the high-water mark also deduplicates overlapping replays. Sequences are
// global to the store, not contiguous within a Run.
export async function followRunEvents(
  runId: string,
  after: number,
  signal: AbortSignal,
  onBatch: (events: RunEvent[]) => void,
  onStatus: (status: StreamStatus) => void,
  terminal: boolean,
): Promise<void> {
  let cursor = after;
  let pending: RunEvent[] = [];
  let timer: ReturnType<typeof setTimeout> | undefined;
  function flush() {
    clearTimeout(timer);
    timer = undefined;
    if (pending.length && !signal.aborted) onBatch(pending);
    pending = [];
  }
  function append(value: unknown) {
    if (!isRunEvent(value) || value.sequence <= cursor) return;
    cursor = value.sequence;
    pending.push(value);
    if (pending.length === runEventLimit) flush();
    else timer ??= setTimeout(flush, 50);
  }

  async function drain() {
    while (!signal.aborted) {
      const page = await api.events(runId, cursor, signal);
      if (signal.aborted) return;
      const before = cursor;
      for (const event of page.items) append(event);
      flush();
      if (!page.more) return;
      if (cursor === before) throw new Error("Run event replay did not advance.");
    }
  }

  if (signal.aborted) return;
  if (terminal) {
    await drain();
    if (!signal.aborted) onStatus("closed");
    return;
  }

  const request = streamFetch(signal);
  let delay = 500;
  onStatus("connecting");
  while (!signal.aborted) {
    const start = cursor;
    try {
      const result = await streamRunEvents({
        path: { runId },
        query: { after: cursor },
        signal,
        // The SDK opens the connection lazily when iteration starts.
        fetch: async (input, init) => {
          const response = await request(input, init);
          if (response.ok && response.body && !signal.aborted) onStatus("live");
          return response;
        },
        sseMaxRetryAttempts: 1,
      });
      for await (const value of result.stream) {
        if (signal.aborted) break;
        append(value);
      }
    } catch {
      // A thrown failure and an early EOF both need forward replay.
    } finally {
      flush();
    }
    if (signal.aborted) return;
    onStatus("reconnecting");
    if (cursor > start) delay = 500;
    await pause(delay, signal);
    delay = Math.min(delay * 2, 5_000);
    try {
      await drain();
    } catch {
      // Retry SSE from the last successful page even if polling failed.
    }
  }
}
