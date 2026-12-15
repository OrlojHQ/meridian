import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useLayoutEffect, useState, type RefCallback } from "react";
import { useLocation, useNavigationType } from "react-router-dom";

import { api, normalizeAPIError } from "../api/client";
import type { Capsule, CapsuleStartupPhase } from "../api/generated/types.gen";
import { ActivityDot, ProgressBar } from "./ui/loading";
import { CapsuleOutline } from "./ui/CapsuleOutline";
import { HarnessMark } from "./ui/HarnessMark";
import { CheckIcon, ThreadIcon, WarningIcon } from "./ui/Icons";
import { harnessName } from "../shell/capsuleActivity";
import { RepositoryAccessNotice } from "./RepositoryAccess";
import {
  canRetryStartup,
  isRepositoryAccessFailure,
  isStarting,
  phaseLabels,
  preparationLabels,
  pullSummary,
  repositoryAccessCopy,
} from "./startup";

const failureTitles: Record<string, string> = {
  registry_unreachable: "Registry unreachable",
  auth_required: "Authentication required",
  image_not_found: "Image not found",
  repository_access: "Couldn't access repository",
  runtime_gone: "Runtime gone",
};

function stepState(
  phase: CapsuleStartupPhase,
  current: CapsuleStartupPhase,
  failed: boolean,
): "done" | "active" | "upcoming" | "failed" {
  const order = ["pulling_image", "creating_capsule", "starting_services", "starting_harness", "connecting"];
  const phaseIndex = order.indexOf(phase);
  const currentIndex = order.indexOf(current);
  if (failed && phase === current) return "failed";
  if (phaseIndex < currentIndex) return "done";
  if (phase === current) return "active";
  return "upcoming";
}

const READY_HOLD_MS = 1_200;
const READY_FADE_MS = 600;

// The graphic moves from the workspace to the empty conversation as the
// Thread loads. Give both mounts one deadline, even mid-fade, and remove it
// independently of animation events (reduced motion, hidden tabs, early send).
function useReadyReceipt(id?: string) {
  const [receipt, setReceipt] = useState<{ id: string; ref: RefCallback<HTMLElement> }>();
  useLayoutEffect(() => {
    if (!id) {
      setReceipt(undefined);
      return;
    }
    const fadeAt = performance.now() + READY_HOLD_MS;
    setReceipt({
      id,
      ref(node) {
        node?.style.setProperty("--ready-delay", `${fadeAt - performance.now()}ms`);
        node?.style.setProperty("--ready-fade", `${READY_FADE_MS}ms`);
      },
    });
    const timer = window.setTimeout(() => setReceipt(undefined), READY_HOLD_MS + READY_FADE_MS);
    return () => window.clearTimeout(timer);
  }, [id]);
  return receipt?.id === id ? receipt?.ref : undefined;
}

// The daemon clears the startup plan once the Capsule is ready. Retain just
// the plan we actually saw for this attempt, never the prior Capsule's plan
// or a fabricated five-step default. POP includes reload and history replay.
export function useCapsuleLaunch(capsule?: Capsule) {
  const { state } = useLocation();
  const pushed = useNavigationType() === "PUSH";
  const launch = pushed && capsule && state?.launch?.id === capsule.id ? state.launch : undefined;
  const [seen, setSeen] = useState<{
    id: string;
    state: Capsule["state"];
    phases?: CapsuleStartupPhase[];
    started: boolean;
  }>();
  const previous = seen?.id === capsule?.id ? seen : undefined;
  if (capsule) {
    const retry = previous?.state === "Failed" && isStarting(capsule);
    const phases = capsule.startup?.phases ?? (retry || capsule.state === "Failed" ? undefined : previous?.phases);
    if (previous?.state !== capsule.state || previous.phases !== phases) {
      const localStart = previous
        ? previous.state === "Failed" || (previous.started && (isStarting(previous) || capsule.state === "Ready"))
        : Boolean(launch);
      setSeen({
        id: capsule.id,
        state: capsule.state,
        phases,
        started: localStart && (isStarting(capsule) || capsule.state === "Ready"),
      });
    }
  } else if (seen) {
    setSeen(undefined);
  }
  const completed = previous?.started && capsule?.state === "Ready";
  const readyRef = useReadyReceipt(completed ? capsule.id : undefined);
  return {
    harness: typeof launch?.harness === "string" ? launch.harness : undefined,
    draw: previous?.started && capsule && isStarting(capsule),
    phases: previous?.phases,
    completed: completed && capsule.desiredState === "Ready",
    ready: Boolean(readyRef) && capsule?.desiredState === "Ready",
    readyRef,
  };
}

type StartupPresentation = {
  harness?: string;
  project?: string;
  branch?: string;
  draw?: boolean;
  phases?: CapsuleStartupPhase[];
  readyRef?: RefCallback<HTMLElement>;
};

export function CapsuleStartup({ capsule, presentation }: { capsule: Capsule; presentation?: StartupPresentation }) {
  const client = useQueryClient();
  const startup = capsule.startup;
  const failed = capsule.state === "Failed";
  const ready = capsule.state === "Ready";
  const access = isRepositoryAccessFailure(capsule);
  const retryable = canRetryStartup(capsule);
  const retry = useMutation({
    mutationFn: () => api.lifecycle("retry", capsule.id, capsule.resourceVersion),
    onSuccess: async (next) => {
      client.setQueryData(["capsule", capsule.id], next);
      void client.invalidateQueries({ queryKey: ["board"] });
      await client.invalidateQueries({ queryKey: ["capsule", capsule.id] });
      await client.invalidateQueries({ queryKey: ["project-thread-intent"] });
    },
  });
  const phases = startup?.phases ?? presentation?.phases ?? [];
  const current = startup?.phase;
  const passed = capsule.state === "Preparing";
  const preparationLabel =
    passed && capsule.preparation && capsule.preparation.stage !== "ready"
      ? preparationLabels[capsule.preparation.stage]
      : undefined;
  const activeLabel = ready ? "Capsule ready"
    : preparationLabel ?? (passed ? "Preparing environment" : current ? phaseLabels[current] : "Starting");
  const pull = capsule.state === "Creating" && current === "pulling_image" ? startup?.pull : undefined;
  const summary = pull ? pullSummary(pull.currentBytes, pull.totalBytes) : activeLabel;
  const title = failed
    ? (access
      ? "Couldn't access repository"
      : capsule.failureCode
        ? failureTitles[capsule.failureCode] ?? "Startup failed"
        : "Startup failed")
    : activeLabel;

  const harness = capsule.harness ?? presentation?.harness;
  const repository = [presentation?.project, presentation?.branch].filter(Boolean).join(" / ");
  return (
    <section
      ref={ready ? presentation?.readyRef : undefined}
      className={`startup-tracker${presentation ? " startup-hero" : ""}${failed ? " is-failed" : ready ? " is-ready" : ""}`}
      data-launch={presentation?.draw}
      aria-busy={failed || ready ? undefined : true}
      aria-label="Capsule startup"
    >
      {presentation && (
        <div className="startup-emblem" data-draw={presentation.draw && !failed} aria-hidden="true">
          <CapsuleOutline />
          {harness ? <HarnessMark harness={harness} size="lg" /> : <ThreadIcon />}
          {ready && <CheckIcon className="startup-seal" />}
          {failed && <WarningIcon className="startup-seal" />}
        </div>
      )}
      {!failed && <p className="sr-only" aria-live="polite">{summary}</p>}
      <div className="startup-heading">
        <h2 key={title}>{title}</h2>
        {presentation && failed && !capsule.harness && (
          <span>The Thread couldn’t start because Capsule preparation failed.</span>
        )}
        {presentation && <span className="startup-context">{[harnessName(harness), repository].filter(Boolean).join(" · ")}</span>}
        {pull && <span className="startup-bytes">{summary}</span>}
      </div>
      {phases.length > 0 && <ol className="startup-steps">
        {phases.map((phase) => {
          const state = ready || passed ? "done" : current
            ? stepState(phase, current, failed)
            : "upcoming";
          return (
            <li key={phase} className={`startup-step is-${state}`} aria-current={state === "active" ? "step" : undefined}>
              {state === "done" ? (
                <span className="load-check" aria-hidden="true">✓</span>
              ) : (
                <ActivityDot tone={state === "upcoming" ? "upcoming" : state} />
              )}
              <span>{phaseLabels[phase]}</span>
            </li>
          );
        })}
        {preparationLabel && (
          <li className="startup-step is-active">
            <ActivityDot />
            <span>{preparationLabel}</span>
          </li>
        )}
      </ol>}
      {pull && (
        <ProgressBar
          label={summary}
          value={pull.totalBytes ? pull.currentBytes : undefined}
          max={pull.totalBytes}
        />
      )}
      {!pull && !failed && !ready && <ProgressBar label={activeLabel} />}
      {failed && access && (
        <RepositoryAccessNotice message={repositoryAccessCopy(capsule.failure)} capsule={capsule} />
      )}
      {failed && !access && (
        <p className="startup-reason" role="alert">
          {capsule.failure || title}
          {capsule.failureCode === "image_not_found" && (
            <>
              {" "}{current === "pulling_image"
                ? "Check the registry and tag for "
                : "Build or load "}
              {capsule.imageReference ? <code>{capsule.imageReference}</code> : "the Capsule image"}
              {current === "pulling_image" ? "" : " on the Station"}
              {retryable ? ", then retry." : "."}
            </>
          )}
        </p>
      )}
      {retryable && (
        <p className="startup-actions">
          <button type="button" disabled={retry.isPending} onClick={() => retry.mutate()}>
            {retry.isPending ? "Retrying…" : "Retry"}
          </button>
        </p>
      )}
      {retry.isError && <p role="alert">{normalizeAPIError(retry.error).message}</p>}
    </section>
  );
}
