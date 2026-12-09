import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useEffectEvent, useId, useReducer, useRef, type KeyboardEvent } from "react";

import { api, normalizeAPIError } from "../api/client";
import type { Thread, WorkerModelSetting } from "../api/generated/types.gen";
import { queries } from "../api/queries";
import { harnessName } from "../shell/capsuleActivity";
import {
  isMeridianProvider,
  splitReportedModelLabel,
  visibleModelLabel,
  type ThreadModelOption,
  type ThreadModels,
  type ThreadOptionSet,
} from "./threadModels";
import { safeInline } from "./threadText";

function ChevronIcon() {
  return (
    <svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.6">
      <path d="m4.5 6.5 3.5 3.5 3.5-3.5" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

function ChevronRightIcon() {
  return (
    <svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.6">
      <path d="m6.5 4.5 3.5 3.5-3.5 3.5" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

function ChevronLeftIcon() {
  return (
    <svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.6">
      <path d="m9.5 4.5-3.5 3.5 3.5 3.5" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

function CheckIcon() {
  return (
    <svg viewBox="0 0 16 16" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="1.8">
      <path d="m3.5 8.5 3 3 6-7" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

type Setting = "model" | "effort";

// Long model lists (OpenCode lists every provider it is configured for) get a
// search field; short ones do not need it.
const SEARCH_THRESHOLD = 8;

// matches keeps options whose label, ID, or description contains every
// whitespace-separated term of the query, ignoring case.
function matches(option: { id: string; label: string; description: string }, query: string) {
  const haystack = `${option.label} ${option.id} ${option.description}`.toLowerCase();
  return query
    .toLowerCase()
    .split(/\s+/)
    .filter(Boolean)
    .every((term) => haystack.includes(term));
}

type Request = { setting: Setting; id: string };

// pendingLabel is the label a requested switch will show, or undefined once
// the harness reports it (or while nothing is pending).
function pendingLabel(set: ThreadOptionSet | undefined, requested: string | undefined) {
  if (!set || requested === undefined || requested === set.current) return undefined;
  return set.options.find((option) => option.id === requested)?.label ?? requested;
}

// "provider · model" always names a provider. "provider/model" groups only
// when another option names the same provider, so a lone label with a slash
// in its own name is shown whole rather than under a made-up group. Providers
// are counted over every reported option, so a search that leaves one match
// does not change how it is shown.
function modelGroups(options: ThreadModelOption[], all: ThreadModelOption[] = options) {
  const splits = options.map((option) => splitReportedModelLabel(option.label));
  const providers = new Map<string, number>();
  for (const option of all) {
    const split = splitReportedModelLabel(option.label);
    if (split) providers.set(split.provider, (providers.get(split.provider) ?? 0) + 1);
  }
  const groups: { title: string; options: ThreadModelOption[] }[] = [];
  options.forEach((option, index) => {
    const split = splits[index];
    let title = "";
    let label = option.label;
    const grouped =
      split &&
      (split.separator === "dot" ||
        isMeridianProvider(split.provider) ||
        (providers.get(split.provider) ?? 0) > 1);
    if (split && grouped) {
      title = isMeridianProvider(split.provider) ? "" : split.provider;
      label = split.name;
    }
    const shown = { ...option, label };
    const current = groups[groups.length - 1];
    if (current && current.title === title) current.options.push(shown);
    else groups.push({ title, options: [shown] });
  });
  return groups;
}

function OptionGroup({
  title,
  set,
  selected,
  onChoose,
}: {
  title: string;
  set: ThreadOptionSet;
  selected: string;
  onChoose: (id: string) => void;
}) {
  return (
    <div role="group" aria-label={title}>
      <p className="slash-group">{title}</p>
      <ul>
        {set.options.map((option) => (
          <li key={option.id}>
            <button
              type="button"
              role="menuitemradio"
              aria-checked={option.id === selected}
              className="composer-model-option"
              onClick={() => onChoose(option.id)}
            >
              <span className="composer-model-option-text">
                <span className="composer-model-option-label">{option.label}</span>
                {option.description && (
                  <span className="composer-model-option-description">{option.description}</span>
                )}
              </span>
              {option.id === selected && <CheckIcon />}
            </button>
          </li>
        ))}
      </ul>
    </div>
  );
}

// Arrow keys move through the open menu. Modifiers keep the search field's
// own caret behavior.
function moveMenuFocus(event: KeyboardEvent<HTMLElement>) {
  if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
  if (event.key !== "ArrowDown" && event.key !== "ArrowUp") return;
  const items = [
    ...event.currentTarget.querySelectorAll<HTMLButtonElement>('[role="menuitemradio"], [role="menuitem"]'),
  ];
  if (items.length === 0) return;
  event.preventDefault();
  const index = items.indexOf(document.activeElement as HTMLButtonElement);
  const next =
    index === -1
      ? event.key === "ArrowDown"
        ? 0
        : items.length - 1
      : index + (event.key === "ArrowDown" ? 1 : -1);
  items[(next + items.length) % items.length]?.focus();
}

// The model picker sits inside the message box. It lists only what the
// session's harness reported: a model button and, when the harness reports
// more than one reasoning-effort level for the current model, a separate
// effort button. Each opens its own menu. Only the model menu scrolls. A
// change applies from the next turn, and the harness reports its models again
// once it has applied it. For lead Threads, the model menu also includes a
type PendingSwitch = {
  id: string;
  refusalSnapshot: string | undefined;
};

type PickerState = {
  open: Setting | null;
  view: "models" | "worker";
  query: string;
  workerQuery: string;
  workerCustomOpen: boolean;
  workerHarnessDraft: string;
  workerCustomInput: string;
  pendingModel?: PendingSwitch;
  pendingEffort?: PendingSwitch;
};

const initialPickerState: PickerState = {
  open: null,
  view: "models",
  query: "",
  workerQuery: "",
  workerCustomOpen: false,
  workerHarnessDraft: "",
  workerCustomInput: "",
};

const resetModelMenuDrafts = {
  query: "",
  workerQuery: "",
  view: "models" as const,
  workerCustomOpen: false,
  workerHarnessDraft: "",
  workerCustomInput: "",
};

type PickerAction =
  | { type: "toggle"; setting: Setting }
  | { type: "close" }
  | { type: "escape" }
  | { type: "setQuery"; value: string }
  | { type: "openWorkerView"; customOpen: boolean; harnessDraft: string }
  | { type: "backToModels" }
  | { type: "chooseWorkerMatch" }
  | { type: "openWorkerCustom" }
  | { type: "setWorkerHarness"; harness: string }
  | { type: "setWorkerQuery"; value: string }
  | { type: "setWorkerCustomInput"; value: string }
  | { type: "requestModel"; id: string; refusalSnapshot: string | undefined }
  | { type: "clearModelRequest" }
  | { type: "requestEffort"; id: string; refusalSnapshot: string | undefined }
  | { type: "clearEffortRequest" }
  | { type: "reconcile"; clearModel: boolean; clearEffort: boolean; closeMenu: boolean };

function pickerReducer(state: PickerState, action: PickerAction): PickerState {
  switch (action.type) {
    case "toggle": {
      const nextOpen = state.open === action.setting ? null : action.setting;
      return nextOpen === "model"
        ? { ...state, open: nextOpen }
        : { ...state, open: nextOpen, ...resetModelMenuDrafts };
    }
    case "close":
      return state.open === null ? state : { ...state, open: null, ...resetModelMenuDrafts };
    case "escape":
      if (state.open === "model" && state.view === "worker") {
        return { ...state, view: "models" };
      }
      return state.open === null ? state : { ...state, open: null, ...resetModelMenuDrafts };
    case "setQuery":
      return { ...state, query: action.value };
    case "openWorkerView":
      return {
        ...state,
        workerCustomOpen: action.customOpen,
        workerHarnessDraft: action.harnessDraft,
        view: "worker",
      };
    case "backToModels":
      return { ...state, view: "models" };
    case "chooseWorkerMatch":
      return { ...state, workerCustomOpen: false, workerHarnessDraft: "" };
    case "openWorkerCustom":
      return { ...state, workerCustomOpen: true };
    case "setWorkerHarness":
      return { ...state, workerHarnessDraft: action.harness, workerQuery: "" };
    case "setWorkerQuery":
      return { ...state, workerQuery: action.value };
    case "setWorkerCustomInput":
      return { ...state, workerCustomInput: action.value };
    case "requestModel":
      return {
        ...state,
        open: null,
        ...resetModelMenuDrafts,
        pendingModel: { id: action.id, refusalSnapshot: action.refusalSnapshot },
      };
    case "clearModelRequest":
      return state.pendingModel === undefined ? state : { ...state, pendingModel: undefined };
    case "requestEffort":
      return {
        ...state,
        open: null,
        ...resetModelMenuDrafts,
        pendingEffort: { id: action.id, refusalSnapshot: action.refusalSnapshot },
      };
    case "clearEffortRequest":
      return state.pendingEffort === undefined ? state : { ...state, pendingEffort: undefined };
    case "reconcile": {
      if (!action.clearModel && !action.clearEffort && !action.closeMenu) return state;
      return {
        ...state,
        ...(action.closeMenu ? { open: null, ...resetModelMenuDrafts } : {}),
        ...(action.clearModel ? { pendingModel: undefined } : {}),
        ...(action.clearEffort ? { pendingEffort: undefined } : {}),
      };
    }
  }
}

// Worker Model row with Match / Custom defaults for new subagents.
export function ThreadModelPicker({
  thread,
  models,
  disabled,
  onSwitched,
  onConflict,
}: {
  thread: Thread;
  models: ThreadModels;
  disabled: boolean;
  onSwitched: () => void;
  onConflict: () => Promise<void>;
}) {
  const queryClient = useQueryClient();
  const grantId = thread.coordinationGrantId ?? "";
  const isLead = Boolean(grantId && !thread.parentThreadId);
  const [state, dispatch] = useReducer(pickerReducer, initialPickerState);
  const { view, query, workerQuery, workerCustomOpen, workerHarnessDraft, workerCustomInput } = state;
  const modelMenuId = useId();
  const effortMenuId = useId();
  const root = useRef<HTMLDivElement>(null);
  const effort = models.effort && models.effort.options.length > 1 ? models.effort : undefined;
  const modelResolved =
    state.pendingModel !== undefined &&
    (models.current === state.pendingModel.id ||
      models.lastModelRefusal !== state.pendingModel.refusalSnapshot);
  const effortResolved =
    state.pendingEffort !== undefined &&
    (effort?.current === state.pendingEffort.id ||
      models.lastEffortRefusal !== state.pendingEffort.refusalSnapshot);
  const openInvalid =
    (state.open === "model" && models.options.length === 0) ||
    (state.open === "effort" && !effort);
  const open: Setting | null = openInvalid ? null : state.open;
  const requestedModel = modelResolved ? undefined : state.pendingModel?.id;
  const requestedEffort = effortResolved ? undefined : state.pendingEffort?.id;

  const grant = useQuery({
    ...queries.coordinationGrant(grantId),
    enabled: isLead,
  });
  const grantOpen = grant.data?.state === "active" || grant.data?.state === "lapsed";
  const workerSetting: WorkerModelSetting = grant.data?.workerModel ?? { mode: "match" };
  const allowedHarnesses =
    grant.data && grant.data.allowedHarnesses.length > 0 ? grant.data.allowedHarnesses : [thread.harness];
  const savedWorkerHarness = workerSetting.harness || thread.harness;
  const activeWorkerHarness =
    workerHarnessDraft && allowedHarnesses.includes(workerHarnessDraft)
      ? workerHarnessDraft
      : allowedHarnesses.includes(savedWorkerHarness)
        ? savedWorkerHarness
        : allowedHarnesses[0] ?? thread.harness;
  const otherHarness = activeWorkerHarness !== thread.harness;
  const workerReported = useQuery({
    ...queries.reportedModels(grant.data?.projectId ?? "", activeWorkerHarness),
    enabled: Boolean(
      isLead &&
        grant.data?.projectId &&
        otherHarness &&
        ((open === "model" && view === "worker") || workerSetting.mode === "custom"),
    ),
  });

  const mutation = useMutation({
    mutationFn: ({ setting, id }: Request) =>
      setting === "model"
        ? api.setThreadModel(thread.id, thread.resourceVersion, id)
        : api.setThreadEffort(thread.id, thread.resourceVersion, id),
    onSuccess: () => onSwitched(),
    onError: async (error, { setting }) => {
      dispatch(setting === "model" ? { type: "clearModelRequest" } : { type: "clearEffortRequest" });
      if (normalizeAPIError(error).code === "conflict") await onConflict();
    },
  });
  const workerMutation = useMutation({
    mutationFn: (next: WorkerModelSetting) => {
      if (!grant.data) throw new Error("Grant is not loaded");
      return api.updateCoordinationGrant(grant.data, { workerModel: next });
    },
    onSuccess: () => {
      dispatch({ type: "setWorkerCustomInput", value: "" });
    },
    onSettled: async () => {
      await queryClient.invalidateQueries({ queryKey: ["coordination-grant", grantId] });
    },
  });
  // Clear fulfilled/refused pending requests and close invalidated menus so
  // stale reducer state cannot reactivate if models or options change later.
  useEffect(() => {
    if (!modelResolved && !effortResolved && !openInvalid) return;
    dispatch({
      type: "reconcile",
      clearModel: modelResolved,
      clearEffort: effortResolved,
      closeMenu: openInvalid,
    });
  }, [modelResolved, effortResolved, openInvalid]);
  const isWorkerSubmenuOpen = useEffectEvent(() => open === "model" && view === "worker");
  useEffect(() => {
    if (!open) return;
    const onPointer = (event: PointerEvent) => {
      if (root.current && !root.current.contains(event.target as Node)) {
        dispatch({ type: "close" });
      }
    };
    const onKey = (event: globalThis.KeyboardEvent) => {
      if (event.key !== "Escape") return;
      if (isWorkerSubmenuOpen()) event.stopPropagation();
      dispatch({ type: "escape" });
    };
    document.addEventListener("pointerdown", onPointer);
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("pointerdown", onPointer);
      document.removeEventListener("keydown", onKey);
    };
  }, [open]);
  if (models.options.length === 0 && !models.current) return null;
  const modelPending = pendingLabel(models, requestedModel);
  const effortPending = pendingLabel(effort, requestedEffort);
  // The button names the model that runs, not the alias that picks it.
  const modelShown = visibleModelLabel(modelPending ?? (models.resolved || models.currentLabel || "Model"));
  // A report with levels but no current still names the level the Thread
  // started with, or the last level chosen. Default is the harness's own
  // level when even that is unknown. Effort is only the last resort.
  const effortShown = effortPending ?? (effort?.currentLabel || (effort ? "Default" : ""));
  const searchable = models.options.length > SEARCH_THRESHOLD;
  const shownModels =
    searchable && query ? models.options.filter((option) => matches(option, query)) : models.options;
  const choose = (setting: Setting, id: string) => {
    const current = setting === "model" ? models.current : effort?.current;
    if (id === current || mutation.isPending) {
      dispatch({ type: "close" });
      return;
    }
    if (setting === "model") {
      dispatch({ type: "requestModel", id, refusalSnapshot: models.lastModelRefusal });
    } else {
      dispatch({ type: "requestEffort", id, refusalSnapshot: models.lastEffortRefusal });
    }
    mutation.mutate({ setting, id });
  };
  const toggle = (setting: Setting) => dispatch({ type: "toggle", setting });
  const modelSwitching = modelPending !== undefined;
  const effortSwitching = effortPending !== undefined;

  const workerOptions: ThreadModelOption[] = otherHarness
    ? (workerReported.data?.models ?? []).map((option) => ({
        id: option.id,
        label: safeInline(option.label).trim() || safeInline(option.id).trim(),
        description: safeInline(option.description ?? "").trim(),
      }))
    : models.options;
  const workerSearchable = workerOptions.length > SEARCH_THRESHOLD;
  const shownWorkerModels =
    workerSearchable && workerQuery
      ? workerOptions.filter((option) => matches(option, workerQuery))
      : workerOptions;

  const savedCustomModelLabel = (() => {
    if (workerSetting.mode !== "custom" || !workerSetting.model) return "";
    const list = savedWorkerHarness === thread.harness ? models.options : workerOptions;
    const match = list.find((option) => option.id === workerSetting.model);
    return visibleModelLabel(match?.label ?? safeInline(workerSetting.model));
  })();
  const workerRowValue =
    workerSetting.mode === "custom" && workerSetting.model
      ? savedWorkerHarness !== thread.harness
        ? `${harnessName(savedWorkerHarness)} · ${savedCustomModelLabel}`
        : savedCustomModelLabel
      : "Match";
  const workerResolvedHint =
    workerSetting.mode === "custom" && workerSetting.model
      ? savedWorkerHarness !== thread.harness
        ? `New workers use ${savedCustomModelLabel} on ${harnessName(savedWorkerHarness)} (the model's default effort)`
        : `New workers use ${savedCustomModelLabel} (the model's default effort)`
      : `New workers use ${modelShown} (the model's default effort), or their harness default if it can't run it`;

  const showWorkerRow = isLead && grantOpen && Boolean(grant.data);
  const isCustomActive = workerSetting.mode === "custom" || workerCustomOpen;

  const chooseWorkerMatch = () => {
    dispatch({ type: "chooseWorkerMatch" });
    if (workerSetting.mode === "match" || workerMutation.isPending) return;
    workerMutation.mutate({ mode: "match" });
  };

  const chooseWorkerCustomModel = (id: string) => {
    const trimmed = id.trim();
    if (!trimmed || workerMutation.isPending) return;
    const next: WorkerModelSetting =
      activeWorkerHarness !== thread.harness
        ? { mode: "custom", harness: activeWorkerHarness, model: trimmed }
        : { mode: "custom", model: trimmed };
    if (
      workerSetting.mode === "custom" &&
      workerSetting.model === next.model &&
      (workerSetting.harness ?? "") === (next.harness ?? "")
    ) {
      return;
    }
    workerMutation.mutate(next);
  };

  return (
    <div className="composer-model" ref={root} onKeyDown={moveMenuFocus}>
      <button
        type="button"
        className="composer-model-button"
        aria-haspopup="menu"
        aria-expanded={open === "model"}
        aria-controls={open === "model" ? modelMenuId : undefined}
        aria-label={`Model: ${modelShown}${modelSwitching ? ", switching" : ""}`}
        title={modelSwitching ? "Switching from the next turn" : "Model for the next turn"}
        disabled={disabled || models.options.length === 0}
        onClick={() => toggle("model")}
      >
        <span className={modelSwitching ? "composer-model-label shimmer" : "composer-model-label"}>
          {modelShown}
        </span>
        <ChevronIcon />
      </button>
      {effort && (
        <button
          type="button"
          className="composer-model-button composer-effort-button"
          aria-haspopup="menu"
          aria-expanded={open === "effort"}
          aria-controls={open === "effort" ? effortMenuId : undefined}
          aria-label={
            effortSwitching
              ? `Reasoning effort: ${effortPending}, switching`
              : effortShown
                ? `Reasoning effort: ${effortShown}`
                : "Reasoning effort"
          }
          title={effortSwitching ? "Switching from the next turn" : "Reasoning effort for the next turn"}
          disabled={disabled}
          onClick={() => toggle("effort")}
        >
          <span className={effortSwitching ? "composer-model-label shimmer" : "composer-model-label"}>
            {effortShown || "Effort"}
          </span>
          <ChevronIcon />
        </button>
      )}
      {open === "model" && (
        <div
          className="composer-model-menu"
          id={modelMenuId}
          role="menu"
          aria-label={view === "worker" ? "Worker Model" : "Models"}
        >
          {view === "models" ? (
            <>
              {searchable && (
                <input
                  className="composer-model-search"
                  type="search"
                  aria-label="Search models"
                  placeholder="Search models"
                  autoComplete="off"
                  spellCheck={false}
                  autoFocus
                  value={query}
                  onChange={(event) => dispatch({ type: "setQuery", value: event.target.value })}
                  onKeyDown={(event) => {
                    // Enter picks the first match, so a few letters and Enter
                    // switch models without the pointer. Always consume Enter so
                    // the surrounding message form does not send.
                    if (event.key !== "Enter") return;
                    event.preventDefault();
                    if (shownModels[0]) choose("model", shownModels[0].id);
                  }}
                />
              )}
              <div className="composer-model-scroll">
                {models.options.length > 0 &&
                  (shownModels.length > 0 ? (
                    modelGroups(shownModels, models.options).map((group) => (
                      <OptionGroup
                        key={group.title || "models"}
                        title={group.title || "Model · applies from the next turn"}
                        set={{ ...models, options: group.options }}
                        selected={requestedModel ?? models.current}
                        onChoose={(id) => choose("model", id)}
                      />
                    ))
                  ) : (
                    <p className="composer-model-empty">No models match “{query}”</p>
                  ))}
              </div>
              {showWorkerRow && (
                <div className="composer-worker-footer">
                  <button
                    type="button"
                    role="menuitem"
                    className="composer-model-option composer-worker-row"
                    aria-haspopup="menu"
                    onClick={() =>
                      dispatch({
                        type: "openWorkerView",
                        customOpen: workerSetting.mode === "custom",
                        harnessDraft: savedWorkerHarness,
                      })
                    }
                  >
                    <span className="composer-model-option-label">Worker Model</span>
                    <span className="composer-worker-value">
                      <span>{workerRowValue}</span>
                      <ChevronRightIcon />
                    </span>
                  </button>
                </div>
              )}
            </>
          ) : (
            <>
              <div className="composer-worker-header">
                <button
                  type="button"
                  className="composer-worker-back"
                  aria-label="Back to models"
                  onClick={() => dispatch({ type: "backToModels" })}
                >
                  <ChevronLeftIcon />
                  <span>Worker Model</span>
                </button>
              </div>
              <div className="composer-worker-modes" role="group" aria-label="Worker Model mode">
                <ul>
                  <li>
                    <button
                      type="button"
                      role="menuitemradio"
                      aria-checked={!isCustomActive}
                      className="composer-model-option"
                      disabled={workerMutation.isPending}
                      onClick={chooseWorkerMatch}
                    >
                      <span className="composer-model-option-text">
                        <span className="composer-model-option-label">Match</span>
                        <span className="composer-model-option-description">
                          Use the same model and effort as the lead
                        </span>
                      </span>
                      {!isCustomActive && <CheckIcon />}
                    </button>
                  </li>
                  <li>
                    <button
                      type="button"
                      role="menuitemradio"
                      aria-checked={isCustomActive}
                      className="composer-model-option"
                      disabled={workerMutation.isPending}
                      onClick={() => dispatch({ type: "openWorkerCustom" })}
                    >
                      <span className="composer-model-option-text">
                        <span className="composer-model-option-label">Custom</span>
                        <span className="composer-model-option-description">
                          Pick a model for new subagents
                        </span>
                      </span>
                      {isCustomActive && <CheckIcon />}
                    </button>
                  </li>
                </ul>
              </div>
              {isCustomActive && (
                <>
                  {allowedHarnesses.length > 1 && (
                    <div className="composer-worker-harnesses" role="group" aria-label="Worker harness">
                      <span className="composer-worker-harnesses-label">Harness</span>
                      <div className="composer-worker-harness-pills">
                        {allowedHarnesses.map((harness) => (
                          <button
                            key={harness}
                            type="button"
                            className={`composer-worker-harness-pill${
                              activeWorkerHarness === harness ? " active" : ""
                            }`}
                            aria-pressed={activeWorkerHarness === harness}
                            onClick={() => dispatch({ type: "setWorkerHarness", harness })}
                          >
                            {harnessName(harness)}
                          </button>
                        ))}
                      </div>
                    </div>
                  )}
                  {workerSearchable && (
                    <input
                      className="composer-model-search"
                      type="search"
                      aria-label="Search worker models"
                      placeholder="Search worker models"
                      autoComplete="off"
                      spellCheck={false}
                      value={workerQuery}
                      onChange={(event) => dispatch({ type: "setWorkerQuery", value: event.target.value })}
                      onKeyDown={(event) => {
                        if (event.key !== "Enter") return;
                        event.preventDefault();
                        if (shownWorkerModels[0]) chooseWorkerCustomModel(shownWorkerModels[0].id);
                      }}
                    />
                  )}
                  <div className="composer-model-scroll">
                    {otherHarness && workerReported.isPending ? (
                      <p className="composer-model-empty">Loading models…</p>
                    ) : workerOptions.length > 0 ? (
                      shownWorkerModels.length > 0 ? (
                        modelGroups(shownWorkerModels, workerOptions).map((group) => (
                          <OptionGroup
                            key={group.title || "worker-models"}
                            title={group.title || `${harnessName(activeWorkerHarness)} models`}
                            set={{
                              current:
                                workerSetting.mode === "custom" && savedWorkerHarness === activeWorkerHarness
                                  ? (workerSetting.model ?? "")
                                  : "",
                              currentLabel: "",
                              options: group.options,
                            }}
                            selected={
                              workerSetting.mode === "custom" && savedWorkerHarness === activeWorkerHarness
                                ? (workerSetting.model ?? "")
                                : ""
                            }
                            onChoose={chooseWorkerCustomModel}
                          />
                        ))
                      ) : (
                        <p className="composer-model-empty">No models match “{workerQuery}”</p>
                      )
                    ) : (
                      <div className="composer-worker-manual">
                        <p className="composer-model-empty">
                          No {harnessName(activeWorkerHarness)} session has reported models in this Project yet.
                        </p>
                        <div className="composer-worker-manual-row">
                          <input
                            type="text"
                            aria-label="Custom worker model ID"
                            placeholder="Model ID"
                            value={workerCustomInput}
                            onChange={(event) => dispatch({ type: "setWorkerCustomInput", value: event.target.value })}
                            onKeyDown={(event) => {
                              if (event.key !== "Enter") return;
                              event.preventDefault();
                              chooseWorkerCustomModel(workerCustomInput);
                            }}
                          />
                          <button
                            type="button"
                            disabled={!workerCustomInput.trim() || workerMutation.isPending}
                            onClick={() => chooseWorkerCustomModel(workerCustomInput)}
                          >
                            Save
                          </button>
                        </div>
                      </div>
                    )}
                  </div>
                </>
              )}
              <p className="composer-worker-hint">{workerResolvedHint}</p>
            </>
          )}
        </div>
      )}
      {open === "effort" && effort && (
        <div
          className="composer-model-menu composer-model-menu-effort"
          id={effortMenuId}
          role="menu"
          aria-label="Reasoning effort"
        >
          <OptionGroup
            title="Reasoning effort · applies from the next turn"
            set={effort}
            selected={requestedEffort ?? effort.current}
            onChoose={(id) => choose("effort", id)}
          />
        </div>
      )}
      {(mutation.isError || workerMutation.isError) && (
        <p role="alert" className="composer-model-error">
          {normalizeAPIError(mutation.isError ? mutation.error : workerMutation.error).message}
        </p>
      )}
    </div>
  );
}
