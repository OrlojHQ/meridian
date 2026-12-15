import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useId, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { Link } from "react-router-dom";

import { api, normalizeAPIError } from "../api/client";
import type { Capsule, ChecksSummary, RemoteCiCheck } from "../api/generated/types.gen";
import { checkBanner, safeHttpsUrl } from "../shell/checks";
import { usePrefersReducedMotion } from "./ui/loading";

type PillTone = "passed" | "failing" | "working" | "warning" | "idle";

type PillSummary = {
  tone: PillTone;
  label: string;
  count?: string;
};

type CheckItemState = "failed" | "pending" | "passed" | "neutral";

function remoteCheckState(conclusion: string): CheckItemState {
  if (conclusion === "pending") return "pending";
  if (conclusion === "success") return "passed";
  if (conclusion === "skipped" || conclusion === "neutral") return "neutral";
  return "failed";
}

function checkStateOrder(state: CheckItemState): number {
  switch (state) {
    case "failed":
      return 0;
    case "pending":
      return 1;
    case "passed":
      return 2;
    case "neutral":
      return 3;
  }
}

function summarizeRemoteChecks(checks: RemoteCiCheck[]): string {
  let failed = 0;
  let pending = 0;
  let passed = 0;
  for (const item of checks) {
    const state = remoteCheckState(item.conclusion);
    if (state === "failed") failed += 1;
    else if (state === "pending") pending += 1;
    else passed += 1;
  }
  const parts: string[] = [];
  if (failed > 0) parts.push(`${failed} failed`);
  if (pending > 0) parts.push(`${pending} waiting`);
  if (passed > 0) parts.push(`${passed} passed`);
  return parts.join(" · ");
}

function describePill(checks: ChecksSummary | undefined, tree?: string): PillSummary {
  const localStale = Boolean(checks?.configured && checks.phase && tree && checks.tree && checks.tree !== tree);
  const localPhase = localStale ? "stale" : checks?.phase;
  const ci = checks?.remoteCI;
  const ciTotal = (ci?.passed ?? 0) + (ci?.failed ?? 0) + (ci?.pending ?? 0);
  const localTotal = (checks?.passed ?? 0) + (checks?.failed ?? 0);

  if (ci?.state === "failing") {
    if (ci.reworkSent && (ci.attempt ?? 1) < (ci.maxAttempts ?? 1)) {
      return {
        tone: "working",
        label: "Fixing CI",
        count: ciTotal > 0 ? `${ci.failed ?? 0}/${ciTotal}` : undefined,
      };
    }
    return {
      tone: "failing",
      label: "CI failing",
      count: ci.failed && ciTotal > 0 ? `${ci.failed}/${ciTotal}` : undefined,
    };
  }
  if (localPhase === "failing" || localPhase === "error") {
    return {
      tone: "failing",
      label: localPhase === "error" ? "Checks error" : "Checks failing",
      count: checks?.failed && localTotal > 0 ? `${checks.failed}/${localTotal}` : undefined,
    };
  }
  if (localPhase === "reworking") {
    return { tone: "working", label: "Reworking" };
  }
  if (localPhase === "running" || localPhase === "queued") {
    return { tone: "working", label: "Running checks" };
  }
  if (ci?.state === "waiting") {
    return {
      tone: "working",
      label: "Waiting on CI",
      count: ciTotal > 0 ? `${ci.passed ?? 0}/${ciTotal}` : undefined,
    };
  }
  if (ci?.state === "connect") {
    return { tone: "warning", label: "Connect GitHub" };
  }
  if (ci?.state === "reconnect") {
    return { tone: "warning", label: "Reconnect GitHub" };
  }
  if (ci?.state === "unreadable") {
    return { tone: "warning", label: "CI unreadable" };
  }
  if (localPhase === "stale") {
    return { tone: "warning", label: "Checks stale" };
  }
  if (ci?.state === "passed") {
    return {
      tone: "passed",
      label: "CI passed",
      count: ciTotal > 0 ? `${ci.passed ?? ciTotal}/${ciTotal}` : undefined,
    };
  }
  if (localPhase === "passed") {
    return {
      tone: "passed",
      label: "Checks passed",
      count: localTotal > 0 ? `${checks?.passed ?? localTotal}/${localTotal}` : undefined,
    };
  }
  if (ci?.state === "absent") {
    return { tone: "idle", label: "No CI" };
  }
  return { tone: "idle", label: "Checks" };
}

function useCheckMotion(tone: PillTone) {
  const reduced = usePrefersReducedMotion();
  const previous = useRef<PillTone | null>(null);
  const [motion, setMotion] = useState<"" | "is-just-passed" | "is-just-failed">("");
  useEffect(() => {
    const prior = previous.current;
    previous.current = tone;
    if (!prior || prior === tone || reduced) return;
    const next =
      prior === "working" && tone === "passed"
        ? "is-just-passed"
        : prior === "working" && tone === "failing"
          ? "is-just-failed"
          : "";
    if (!next) {
      setMotion("");
      return;
    }
    setMotion(next);
    const timer = window.setTimeout(() => setMotion(""), next === "is-just-passed" ? 520 : 220);
    return () => window.clearTimeout(timer);
  }, [reduced, tone]);
  return motion;
}

function StatusGlyph({ tone, draw = false }: { tone: PillTone | CheckItemState; draw?: boolean }) {
  switch (tone) {
    case "passed":
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className={`check-glyph check-glyph-passed${draw ? " is-drawing" : ""}`}>
          <circle cx="8" cy="8" r="6.25" fill="none" stroke="currentColor" strokeWidth="1.4" />
          <path className="check-tick" pathLength="1" d="m5.3 8.1 1.8 1.8 3.6-3.7" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round" />
        </svg>
      );
    case "failing":
    case "failed":
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className="check-glyph check-glyph-failed">
          <circle cx="8" cy="8" r="6.25" fill="none" stroke="currentColor" strokeWidth="1.4" />
          <path d="m5.8 5.8 4.4 4.4m0-4.4-4.4 4.4" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
        </svg>
      );
    case "working":
    case "pending":
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className="check-glyph check-glyph-working">
          <circle cx="8" cy="8" r="6.25" fill="none" stroke="currentColor" strokeWidth="1.4" strokeDasharray="10 6" />
        </svg>
      );
    case "warning":
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className="check-glyph check-glyph-warning">
          <path d="M8 2.4 14 13H2L8 2.4Z" fill="none" stroke="currentColor" strokeWidth="1.35" strokeLinejoin="round" />
          <path d="M8 6.4v2.9M8 11.2v.01" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
        </svg>
      );
    default:
      return (
        <svg viewBox="0 0 16 16" aria-hidden="true" className="check-glyph check-glyph-neutral">
          <circle cx="8" cy="8" r="6.25" fill="none" stroke="currentColor" strokeWidth="1.4" />
          <path d="M5.5 8h5" fill="none" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" />
        </svg>
      );
  }
}

function segmentCounts(
  remoteItems: { conclusion: string }[],
  local?: { results: { timedOut: boolean; exitCode?: number }[] },
) {
  let passed = 0;
  let pending = 0;
  let failed = 0;
  for (const item of remoteItems) {
    const state = remoteCheckState(item.conclusion);
    if (state === "passed") passed += 1;
    else if (state === "pending") pending += 1;
    else if (state === "failed") failed += 1;
  }
  for (const result of local?.results ?? []) {
    if (result.timedOut || result.exitCode !== 0) failed += 1;
    else passed += 1;
  }
  return { passed, pending, failed };
}

function CaretGlyph({ open }: { open: boolean }) {
  return (
    <svg
      viewBox="0 0 16 16"
      aria-hidden="true"
      className={`capsule-checks-caret${open ? " open" : ""}`}
      fill="none"
      stroke="currentColor"
      strokeWidth="1.6"
    >
      <path d="m4.5 6.25 3.5 3.5 3.5-3.5" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

export function CapsuleChecks({ capsule, tree }: { capsule: Capsule; tree?: string }) {
  const checks = capsule.checks;
  const ci = checks?.remoteCI;
  const client = useQueryClient();
  const [open, setOpen] = useState(false);
  const popoverId = useId();
  const rootRef = useRef<HTMLDivElement>(null);
  const buttonRef = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    if (!open) return;
    const onMouseDown = (event: MouseEvent) => {
      if (!rootRef.current?.contains(event.target as Node)) setOpen(false);
    };
    window.addEventListener("mousedown", onMouseDown);
    return () => window.removeEventListener("mousedown", onMouseDown);
  }, [open]);

  const runs = useQuery({
    queryKey: ["check-runs", capsule.id],
    queryFn: ({ signal }) => api.checkRuns(capsule.id, signal),
    enabled: open && Boolean(checks?.configured),
    refetchInterval:
      open && (checks?.phase === "queued" || checks?.phase === "running" || checks?.phase === "reworking")
        ? 2000
        : false,
  });
  const remote = useQuery({
    queryKey: ["remote-ci", capsule.id],
    queryFn: ({ signal }) => api.remoteCI(capsule.id, signal),
    enabled: open && Boolean(ci),
    refetchInterval: open && ci?.state === "waiting" ? 5000 : false,
  });
  const run = useMutation({
    mutationFn: () => api.createCheckRun(capsule.id),
    onSuccess: async () => {
      await client.invalidateQueries({ queryKey: ["check-runs", capsule.id] });
      await client.invalidateQueries({ queryKey: ["capsule", capsule.id] });
    },
  });
  const auto = useMutation({
    mutationFn: (enabled: boolean) => api.setCheckAutoRework(capsule.id, { enabled }),
    onMutate: async (enabled) => {
      const key = ["capsule", capsule.id];
      await client.cancelQueries({ queryKey: key });
      const previous = client.getQueryData<Capsule>(key);
      if (previous?.checks) {
        client.setQueryData<Capsule>(key, {
          ...previous,
          checks: {
            ...previous.checks,
            autoRework: enabled ? (previous.checks.stopped ? true : previous.checks.autoRework) : false,
            stopped: !enabled,
          },
        });
      }
      return { previous };
    },
    onError: (_error, _enabled, context) => {
      if (context?.previous) {
        client.setQueryData(["capsule", capsule.id], context.previous);
      }
    },
    onSuccess: () => {
      void client.invalidateQueries({ queryKey: ["capsule", capsule.id] });
    },
  });

  const sortedCiChecks = useMemo(() => {
    const items = remote.data?.checks ?? [];
    return [...items].sort(
      (a, b) => checkStateOrder(remoteCheckState(a.conclusion)) - checkStateOrder(remoteCheckState(b.conclusion)),
    );
  }, [remote.data?.checks]);

  const pill = describePill(checks, tree);
  const motion = useCheckMotion(pill.tone);

  if (!checks?.configured && !ci) return null;

  const latest = runs.data?.items[0];
  const banner = checkBanner(checks, tree);

  const segments = segmentCounts(sortedCiChecks, latest);

  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.key === "Escape" && open) {
      event.stopPropagation();
      setOpen(false);
      buttonRef.current?.focus();
    }
  };

  return (
    <div className="capsule-checks-menu" ref={rootRef} onKeyDown={onKeyDown}>
      <button
        ref={buttonRef}
        type="button"
        className={`capsule-checks-trigger tone-${pill.tone}${motion ? ` ${motion}` : ""}`}
        aria-expanded={open}
        aria-haspopup="dialog"
        aria-controls={open ? popoverId : undefined}
        title={banner ?? pill.label}
        onClick={() => setOpen((current) => !current)}
      >
        <StatusGlyph tone={pill.tone} draw={motion === "is-just-passed"} />
        <span className="capsule-checks-trigger-label">{pill.label}</span>
        {pill.count && <span className="capsule-checks-count">{pill.count}</span>}
        <CaretGlyph open={open} />
      </button>
      {open && (
        <section
          id={popoverId}
          className="capsule-checks-popover"
          role="dialog"
          aria-label="Checks"
        >
          <header className="capsule-checks-popover-head">
            <div className="capsule-checks-popover-title">
              <h2>Checks</h2>
              {banner && (
                <p className={`check-banner check-banner-${pill.tone}`}>{banner}</p>
              )}
            </div>
            {checks?.configured && (
              <div className="check-actions">
                <button
                  type="button"
                  className="secondary compact"
                  onClick={() => run.mutate()}
                  disabled={run.isPending || checks.phase === "running" || checks.phase === "queued"}
                >
                  {run.isPending ? "Starting…" : "Run checks"}
                </button>
                {checks.autoRework ? (
                  <button
                    type="button"
                    className="secondary compact"
                    onClick={() => auto.mutate(false)}
                    disabled={auto.isPending}
                  >
                    Stop auto-fix
                  </button>
                ) : (
                  <button
                    type="button"
                    className="secondary compact"
                    onClick={() => auto.mutate(true)}
                    disabled={auto.isPending}
                  >
                    Turn auto-fix back on
                  </button>
                )}
              </div>
            )}
          </header>

          <div className="capsule-checks-body">
            {segments.passed + segments.pending + segments.failed > 0 && (
              <div className="capsule-checks-rail" aria-hidden="true">
                <span className="is-passed" style={{ flexGrow: segments.passed }} />
                <span className="is-pending" style={{ flexGrow: segments.pending }} />
                <span className="is-failed" style={{ flexGrow: segments.failed }} />
              </div>
            )}
            {checks?.stopped && (
              <p className="capsule-checks-note">
                Auto-fix is off for this Capsule. Checks still run, and you see the result.
              </p>
            )}
            {ci?.state === "connect" && (
              <p className="capsule-checks-note">
                <Link to="/ui/settings/account#github" onClick={() => setOpen(false)}>
                  Connect GitHub
                </Link>{" "}
                to read CI. Local checks still run.
              </p>
            )}
            {ci?.state === "reconnect" && (
              <p className="capsule-checks-note">
                <Link to="/ui/settings/account#github" onClick={() => setOpen(false)}>
                  Reconnect GitHub
                </Link>
              </p>
            )}
            {ci?.state === "unreadable" && (
              <p className="capsule-checks-note">{ci.label}</p>
            )}

            {ci && remote.isPending && sortedCiChecks.length === 0 && (
              <p className="capsule-checks-loading">Loading checks…</p>
            )}

            {sortedCiChecks.length > 0 && (
              <div className="capsule-checks-group">
                <div className="capsule-checks-group-head">
                  <h3>GitHub CI</h3>
                  <span>{summarizeRemoteChecks(sortedCiChecks)}</span>
                </div>
                <ol className="check-results">
                  {sortedCiChecks.map((item) => {
                    const state = remoteCheckState(item.conclusion);
                    const url = safeHttpsUrl(item.url);
                    const stateWord =
                      state === "pending"
                        ? "Waiting"
                        : state === "failed"
                          ? "Failed"
                          : state === "neutral"
                            ? item.conclusion === "skipped"
                              ? "Skipped"
                              : "Neutral"
                            : "Passed";
                    return (
                      <li key={`${item.source}-${item.name}`} className={`check-result ${state}`}>
                        <div className="check-result-row">
                          <StatusGlyph tone={state} />
                          <span className="check-result-name" title={item.name}>
                            {item.name}
                          </span>
                          <span className={state === "passed" ? "sr-only" : "check-result-status"}>
                            {stateWord}
                          </span>
                          {url && (
                            <a
                              className="check-result-link"
                              href={url}
                              target="_blank"
                              rel="noreferrer noopener"
                              aria-label={`Open ${item.name}`}
                            >
                              Open
                            </a>
                          )}
                        </div>
                        {state === "failed" && item.output && (
                          <details className="check-result-output">
                            <summary>Output</summary>
                            <pre>{item.output}</pre>
                          </details>
                        )}
                      </li>
                    );
                  })}
                </ol>
              </div>
            )}

            {latest && (
              <div className="capsule-checks-group">
                <div className="capsule-checks-group-head">
                  <h3>Local checks</h3>
                  {latest.attempt && latest.maxAttempts ? (
                    <span>
                      attempt {latest.attempt} of {latest.maxAttempts}
                    </span>
                  ) : null}
                </div>
                <ol className="check-results">
                  {latest.results.map((result) => {
                    const failed = result.timedOut || result.exitCode !== 0;
                    const state: CheckItemState = failed ? "failed" : "passed";
                    return (
                      <li key={result.name} className={`check-result ${state}`}>
                        <div className="check-result-row">
                          <StatusGlyph tone={state} />
                          <span className="check-result-name" title={result.name}>
                            {result.name}
                          </span>
                          <span className={failed ? "check-result-status" : "sr-only"}>
                            {failed ? "Failed" : "Passed"}
                          </span>
                        </div>
                        <div className="check-result-meta">
                          <code>{result.argv.join(" ")}</code>
                          <span>
                            {result.timedOut
                              ? "timed out"
                              : result.exitCode !== undefined
                                ? `exit ${result.exitCode}`
                                : ""}
                            {" · "}
                            {Math.max(1, Math.round(result.durationMs / 1000))}s
                          </span>
                        </div>
                        {failed && result.output && (
                          <details className="check-result-output">
                            <summary>Output</summary>
                            <pre>{result.output}</pre>
                          </details>
                        )}
                      </li>
                    );
                  })}
                </ol>
              </div>
            )}

            {(run.isError || auto.isError || runs.isError || remote.isError) && (
              <p className="capsule-checks-error" role="alert">
                {normalizeAPIError(run.error ?? auto.error ?? runs.error ?? remote.error).message}
              </p>
            )}
          </div>
        </section>
      )}
    </div>
  );
}
