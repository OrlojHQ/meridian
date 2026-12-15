import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { type FormEvent, useMemo, useRef, useState } from "react";

import { api, normalizeAPIError } from "../api/client";
import type { WorkQueue, WorkQueueItem } from "../api/generated/types.gen";
import { queries } from "../api/queries";
import { PlusIcon, SettingsIcon } from "./ui/Icons";
import { useFlipList } from "./ui/motion";

export function workQueueProgressText(queue: WorkQueue): string {
  const { total, done, prOpen, inProgress, queued, failed } = queue.summary;
  if (total === 0) return "No tasks queued";
  const parts = [`${done} of ${total} done`];
  if (prOpen > 0) parts.push(`${prOpen} PR ${prOpen === 1 ? "open" : "open"}`);
  if (inProgress > 0) parts.push(`${inProgress} in progress`);
  if (queued > 0) parts.push(`${queued} queued`);
  if (failed > 0) parts.push(`${failed} failed`);
  return parts.join(" · ");
}

function safeExternalURL(raw?: string): string | undefined {
  if (!raw) return undefined;
  try {
    const parsed = new URL(raw);
    return parsed.protocol === "https:" || parsed.protocol === "http:" ? parsed.toString() : undefined;
  } catch {
    return undefined;
  }
}

function failureReasonLabel(reason?: string): string {
  switch (reason) {
    case "pr_closed":
      return "Pull request closed without merging";
    case "subagent_failed":
      return "Subagent reported failure";
    case "subagent_closed":
      return "Subagent closed before opening a pull request";
    default:
      return reason || "Failed";
  }
}

function AddTaskForm({
  items,
  pending,
  error,
  onSubmit,
  onCancel,
}: {
  items: WorkQueueItem[];
  pending: boolean;
  error: unknown;
  onSubmit: (values: { title: string; prompt: string; issueRef: string; afterItemId: string }) => void;
  onCancel: () => void;
}) {
  const [title, setTitle] = useState("");
  const [prompt, setPrompt] = useState("");
  const [issueRef, setIssueRef] = useState("");
  const [afterItemId, setAfterItemId] = useState("");

  const canSubmit = title.trim().length > 0 && (prompt.trim().length > 0 || issueRef.trim().length > 0) && !pending;

  const handleSubmit = (event: FormEvent) => {
    event.preventDefault();
    if (!canSubmit) return;
    onSubmit({
      title: title.trim(),
      prompt: prompt.trim(),
      issueRef: issueRef.trim(),
      afterItemId,
    });
  };

  return (
    <form className="work-queue-form" onSubmit={handleSubmit} aria-label="Add queued task">
      <label className="work-queue-field">
        <span>Title</span>
        <input
          type="text"
          value={title}
          maxLength={160}
          placeholder="Short title (e.g. PR 1: schema migration)"
          onChange={(event) => setTitle(event.target.value)}
          required
        />
      </label>
      <label className="work-queue-field">
        <span>Prompt</span>
        <textarea
          rows={3}
          value={prompt}
          placeholder="Self-contained coding task for the lead and subagent"
          onChange={(event) => setPrompt(event.target.value)}
        />
      </label>
      <div className="work-queue-form-row">
        <label className="work-queue-field">
          <span>Issue ref (optional)</span>
          <input
            type="text"
            value={issueRef}
            maxLength={256}
            placeholder="#316 or URL"
            onChange={(event) => setIssueRef(event.target.value)}
          />
        </label>
        <label className="work-queue-field">
          <span>After (optional)</span>
          <select value={afterItemId} onChange={(event) => setAfterItemId(event.target.value)}>
            <option value="">None (run when slot opens)</option>
            {items
              .filter((item) => item.state !== "skipped")
              .map((item) => (
                <option key={item.id} value={item.id}>
                  #{item.position + 1} {item.title}
                </option>
              ))}
          </select>
        </label>
      </div>
      {error ? (
        <p className="inline-error" role="alert">
          {normalizeAPIError(error).message}
        </p>
      ) : null}
      <div className="work-queue-form-actions">
        <button type="submit" className="primary-button" disabled={!canSubmit}>
          {pending ? "Adding…" : "Add to queue"}
        </button>
        <button type="button" className="text-button" onClick={onCancel}>
          Cancel
        </button>
      </div>
    </form>
  );
}

function EditTaskForm({
  item,
  items,
  pending,
  error,
  onSave,
  onCancel,
}: {
  item: WorkQueueItem;
  items: WorkQueueItem[];
  pending: boolean;
  error: unknown;
  onSave: (values: { title: string; prompt: string; issueRef: string; afterItemId: string }) => void;
  onCancel: () => void;
}) {
  const [title, setTitle] = useState(item.title);
  const [prompt, setPrompt] = useState(item.prompt);
  const [issueRef, setIssueRef] = useState(item.issueRef ?? "");
  const [afterItemId, setAfterItemId] = useState(item.afterItemId ?? "");
  const canSave = title.trim().length > 0 && (prompt.trim().length > 0 || issueRef.trim().length > 0) && !pending;

  const handleSubmit = (event: FormEvent) => {
    event.preventDefault();
    if (!canSave) return;
    onSave({
      title: title.trim(),
      prompt: prompt.trim(),
      issueRef: issueRef.trim(),
      afterItemId,
    });
  };

  return (
    <form className="work-queue-edit-form" onSubmit={handleSubmit} aria-label={`Edit ${item.title}`}>
      <input
        type="text"
        value={title}
        maxLength={160}
        aria-label="Task title"
        onChange={(event) => setTitle(event.target.value)}
        required
      />
      <textarea
        rows={3}
        value={prompt}
        aria-label="Task prompt"
        onChange={(event) => setPrompt(event.target.value)}
      />
      <div className="work-queue-form-row">
        <input
          type="text"
          value={issueRef}
          maxLength={256}
          placeholder="Issue ref"
          aria-label="Issue reference"
          onChange={(event) => setIssueRef(event.target.value)}
        />
        <select
          value={afterItemId}
          aria-label="After task"
          onChange={(event) => setAfterItemId(event.target.value)}
        >
          <option value="">No dependency</option>
          {items
            .filter((other) => other.id !== item.id && other.state !== "skipped")
            .map((other) => (
              <option key={other.id} value={other.id}>
                #{other.position + 1} {other.title}
              </option>
            ))}
        </select>
      </div>
      {error ? (
        <p className="inline-error" role="alert">
          {normalizeAPIError(error).message}
        </p>
      ) : null}
      <div className="work-queue-form-actions">
        <button type="submit" className="primary-button" disabled={!canSave}>
          {pending ? "Saving…" : "Save"}
        </button>
        <button type="button" className="text-button" onClick={onCancel}>
          Cancel
        </button>
      </div>
    </form>
  );
}

function QueueGroup({
  title,
  count,
  defaultOpen,
  children,
}: {
  title: string;
  count: number;
  defaultOpen: boolean;
  children: React.ReactNode;
}) {
  const [open, setOpen] = useState(defaultOpen);
  if (count === 0) return null;
  return (
    <section className="work-queue-group" aria-label={title}>
      <button
        type="button"
        className="work-queue-group-toggle"
        aria-expanded={open}
        onClick={() => setOpen((value) => !value)}
      >
        <span className="work-queue-caret" aria-hidden="true">
          {open ? "▾" : "▸"}
        </span>
        <span className="work-queue-group-title">{title}</span>
        <span className="work-queue-group-count">{count}</span>
      </button>
      {open && <ul className="work-queue-list">{children}</ul>}
    </section>
  );
}

export function WorkQueuePane({ threadId }: { threadId: string }) {
  const queryClient = useQueryClient();
  const queueQuery = useQuery(queries.workQueue(threadId));
  const [adding, setAdding] = useState(false);
  const [showSettings, setShowSettings] = useState(false);
  const [editingId, setEditingId] = useState<string | null>(null);
  const [expandedId, setExpandedId] = useState<string | null>(null);

  const invalidate = () =>
    Promise.all([
      queryClient.invalidateQueries({ queryKey: ["work-queue", threadId] }),
      queryClient.invalidateQueries({ queryKey: ["board"] }),
    ]);

  const updateQueue = useMutation({
    mutationFn: (body: { maxConcurrent?: number; failurePauseThreshold?: number; paused?: boolean }) => {
      if (!queueQuery.data) throw new Error("Queue is not loaded");
      return api.updateWorkQueue(threadId, {
        ...body,
        expectedResourceVersion: queueQuery.data.resourceVersion,
      });
    },
    onSuccess: (next) => {
      queryClient.setQueryData(["work-queue", threadId], next);
      void invalidate();
    },
  });

  const addItem = useMutation({
    mutationFn: (values: { title: string; prompt: string; issueRef: string; afterItemId: string }) =>
      api.addWorkQueueItem(threadId, {
        title: values.title,
        ...(values.prompt ? { prompt: values.prompt } : {}),
        ...(values.issueRef ? { issueRef: values.issueRef } : {}),
        ...(values.afterItemId ? { afterItemId: values.afterItemId } : {}),
      }),
    onSuccess: () => {
      setAdding(false);
      void invalidate();
    },
  });

  const updateItem = useMutation({
    mutationFn: ({
      item,
      patch,
    }: {
      item: WorkQueueItem;
      patch: {
        title?: string;
        prompt?: string;
        issueRef?: string;
        afterItemId?: string;
        state?: WorkQueueItem["state"];
      };
    }) =>
      api.updateWorkQueueItem(threadId, item.id, {
        ...patch,
        expectedResourceVersion: item.resourceVersion,
      }),
    onSuccess: () => {
      setEditingId(null);
      void invalidate();
    },
  });

  const reorder = useMutation({
    mutationFn: (itemIds: string[]) => {
      if (!queueQuery.data) throw new Error("Queue is not loaded");
      return api.reorderWorkQueue(threadId, {
        itemIds,
        expectedResourceVersion: queueQuery.data.resourceVersion,
      });
    },
    onSuccess: (next) => {
      queryClient.setQueryData(["work-queue", threadId], next);
      void invalidate();
    },
  });

  const items = queueQuery.data?.items ?? [];
  const queueRef = useRef<HTMLDivElement>(null);
  useFlipList(
    queueRef,
    "[data-queue-id]",
    "data-queue-id",
    items.map((item) => `${item.id}:${item.state}`).join("|"),
    280,
  );
  const byId = useMemo(() => new Map(items.map((item) => [item.id, item])), [items]);
  const activeItems = useMemo(
    () => items.filter((item) => item.state === "in_progress" || item.state === "pr_open"),
    [items],
  );
  const queuedItems = useMemo(() => items.filter((item) => item.state === "queued"), [items]);
  const failedItems = useMemo(() => items.filter((item) => item.state === "failed"), [items]);
  const doneItems = useMemo(() => items.filter((item) => item.state === "done"), [items]);
  const skippedItems = useMemo(() => items.filter((item) => item.state === "skipped"), [items]);

  const moveItem = (itemId: string, delta: -1 | 1) => {
    const ids = items.map((item) => item.id);
    const index = ids.indexOf(itemId);
    const nextIndex = index + delta;
    if (index < 0 || nextIndex < 0 || nextIndex >= ids.length) return;
    [ids[index], ids[nextIndex]] = [ids[nextIndex], ids[index]];
    reorder.mutate(ids);
  };

  if (queueQuery.isPending) {
    return <p className="tool-loading" role="status">Loading work queue…</p>;
  }
  if (queueQuery.isError) {
    return (
      <p className="inline-error" role="alert">
        {normalizeAPIError(queueQuery.error).message}
      </p>
    );
  }

  const queue = queueQuery.data;
  const pausedByFailures = queue.paused && queue.pauseReason === "failure_threshold";
  const mutationError = updateQueue.error || updateItem.error || reorder.error;

  const renderItem = (item: WorkQueueItem) => {
    const afterItem = item.afterItemId ? byId.get(item.afterItemId) : undefined;
    const prUrl = safeExternalURL(item.pullUrl);
    const isEditing = editingId === item.id;
    const isExpanded = expandedId === item.id;
    const index = items.findIndex((entry) => entry.id === item.id);
    const isQueued = item.state === "queued";
    const isActive = item.state === "in_progress" || item.state === "pr_open";
    const isRetryable = item.state === "failed" || item.state === "skipped";

    return (
      <li key={item.id} className={`work-queue-item state-${item.state}`} data-queue-id={item.id}>
        {isEditing ? (
          <EditTaskForm
            item={item}
            items={items}
            pending={updateItem.isPending}
            error={updateItem.error}
            onSave={(values) =>
              updateItem.mutate({
                item,
                patch: {
                  title: values.title,
                  prompt: values.prompt,
                  issueRef: values.issueRef,
                  afterItemId: values.afterItemId,
                },
              })
            }
            onCancel={() => setEditingId(null)}
          />
        ) : (
          <>
            <div className="work-queue-item-head">
              <button
                type="button"
                className="work-queue-item-title"
                aria-expanded={isExpanded}
                onClick={() => setExpandedId(isExpanded ? null : item.id)}
              >
                <span className={`work-queue-dot state-${item.state}`} aria-hidden="true" />
                <span className="work-queue-item-label">{item.title}</span>
              </button>
              <div className="work-queue-item-badges">
                {item.pullNumber ? (
                  prUrl ? (
                    <a
                      className="work-queue-pr-link"
                      href={prUrl}
                      target="_blank"
                      rel="noreferrer"
                    >
                      PR #{item.pullNumber}
                    </a>
                  ) : (
                    <span className="work-queue-badge">PR #{item.pullNumber}</span>
                  )
                ) : null}
                {item.issueRef ? <span className="work-queue-badge">{item.issueRef}</span> : null}
                {item.createdBy === "lead" ? (
                  <span className="work-queue-badge origin-lead" title="Added by lead agent">
                    lead
                  </span>
                ) : null}
              </div>
            </div>
            {(afterItem || item.state === "failed") && (
              <div className="work-queue-item-meta">
                {afterItem ? (
                  <span className="work-queue-after">
                    After #{afterItem.position + 1} {afterItem.title}
                  </span>
                ) : null}
                {item.state === "failed" ? (
                  <span className="work-queue-failure">{failureReasonLabel(item.failureReason)}</span>
                ) : null}
              </div>
            )}
            {isExpanded && item.prompt ? (
              <p className="work-queue-item-prompt">{item.prompt}</p>
            ) : null}
            <div className="work-queue-item-actions">
              {isQueued && (
                <>
                  <button
                    type="button"
                    className="text-button"
                    aria-label={`Move ${item.title} up`}
                    disabled={index <= 0 || reorder.isPending}
                    onClick={() => moveItem(item.id, -1)}
                  >
                    ↑
                  </button>
                  <button
                    type="button"
                    className="text-button"
                    aria-label={`Move ${item.title} down`}
                    disabled={index >= items.length - 1 || reorder.isPending}
                    onClick={() => moveItem(item.id, 1)}
                  >
                    ↓
                  </button>
                  <button
                    type="button"
                    className="text-button"
                    onClick={() => setEditingId(item.id)}
                  >
                    Edit
                  </button>
                </>
              )}
              {isActive && (
                <button
                  type="button"
                  className="text-button"
                  disabled={updateItem.isPending}
                  onClick={() => updateItem.mutate({ item, patch: { state: "done" } })}
                >
                  Mark done
                </button>
              )}
              {(isQueued || isActive) && (
                <button
                  type="button"
                  className="text-button"
                  disabled={updateItem.isPending}
                  onClick={() => updateItem.mutate({ item, patch: { state: "skipped" } })}
                >
                  Skip
                </button>
              )}
              {isRetryable && (
                <button
                  type="button"
                  className="text-button"
                  disabled={updateItem.isPending}
                  onClick={() => updateItem.mutate({ item, patch: { state: "queued" } })}
                >
                  Retry
                </button>
              )}
            </div>
          </>
        )}
      </li>
    );
  };

  return (
    <div className="tool-pane-content work-queue-pane">
      <div className="work-queue-header">
        <div className="work-queue-status-row">
          <span
            className={`work-queue-state-pill ${
              pausedByFailures ? "state-warning" : queue.paused ? "state-paused" : "state-active"
            }`}
          >
            {pausedByFailures ? "Paused · failures" : queue.paused ? "Paused" : "Active"}
          </span>
          <span className="work-queue-limits">
            Up to {queue.effectiveMaxConcurrent} at once
          </span>
        </div>
        <div className="work-queue-controls">
          <button
            type="button"
            className="text-button"
            disabled={updateQueue.isPending}
            onClick={() => updateQueue.mutate({ paused: !queue.paused })}
          >
            {queue.paused ? "Resume" : "Pause"}
          </button>
          <button
            type="button"
            className="text-button"
            aria-expanded={adding}
            onClick={() => setAdding((value) => !value)}
          >
            <PlusIcon className="work-queue-btn-icon" />
            Add task
          </button>
          <button
            type="button"
            className="text-button"
            aria-label="Queue settings"
            aria-expanded={showSettings}
            onClick={() => setShowSettings((value) => !value)}
          >
            <SettingsIcon className="work-queue-btn-icon" />
          </button>
        </div>
      </div>

      <p className="work-queue-summary">{workQueueProgressText(queue)}</p>

      {pausedByFailures && (
        <div className="work-queue-alert" role="status">
          Paused after {queue.consecutiveFailures} consecutive{" "}
          {queue.consecutiveFailures === 1 ? "failure" : "failures"}. Fix or retry failed tasks, then click{" "}
          <strong>Resume</strong>.
        </div>
      )}

      {showSettings && (
        <div className="work-queue-settings" aria-label="Work queue settings">
          <label className="work-queue-setting">
            <span>Max concurrent</span>
            <select
              aria-label="Max concurrent"
              value={queue.maxConcurrent}
              disabled={updateQueue.isPending}
              onChange={(event) => updateQueue.mutate({ maxConcurrent: Number(event.target.value) })}
            >
              {[1, 2, 3, 4, 5, 6, 7, 8].map((n) => (
                <option key={n} value={n}>
                  {n}
                </option>
              ))}
            </select>
          </label>
          <label className="work-queue-setting">
            <span>Pause after failures</span>
            <select
              aria-label="Pause after failures"
              value={queue.failurePauseThreshold}
              disabled={updateQueue.isPending}
              onChange={(event) =>
                updateQueue.mutate({ failurePauseThreshold: Number(event.target.value) })
              }
            >
              {[1, 2, 3, 4, 5, 6, 7, 8, 9, 10].map((n) => (
                <option key={n} value={n}>
                  {n}
                </option>
              ))}
            </select>
          </label>
        </div>
      )}

      {adding && (
        <AddTaskForm
          items={items}
          pending={addItem.isPending}
          error={addItem.error}
          onSubmit={(values) => addItem.mutate(values)}
          onCancel={() => setAdding(false)}
        />
      )}

      {mutationError ? (
        <p className="inline-error" role="alert">
          {normalizeAPIError(mutationError).message}
        </p>
      ) : null}

      {items.length === 0 && !adding ? (
        <p className="tool-empty">
          No queued tasks yet. Click <strong>Add task</strong> or ask the lead in chat to break work into
          smaller sequential PRs and add them to the queue.
        </p>
      ) : (
        <div className="work-queue-groups" ref={queueRef}>
          <QueueGroup title="Active" count={activeItems.length} defaultOpen>
            {activeItems.map(renderItem)}
          </QueueGroup>
          <QueueGroup title="Queued" count={queuedItems.length} defaultOpen>
            {queuedItems.map(renderItem)}
          </QueueGroup>
          <QueueGroup title="Failed" count={failedItems.length} defaultOpen>
            {failedItems.map(renderItem)}
          </QueueGroup>
          <QueueGroup title="Done" count={doneItems.length} defaultOpen={doneItems.length <= 5}>
            {doneItems.map(renderItem)}
          </QueueGroup>
          <QueueGroup title="Skipped" count={skippedItems.length} defaultOpen={false}>
            {skippedItems.map(renderItem)}
          </QueueGroup>
        </div>
      )}
    </div>
  );
}
