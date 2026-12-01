import type { ThreadBlock } from "../api/generated/types.gen";
import { safeInline } from "./threadText";

const MAX_MODELS = 128;
const MAX_EFFORTS = 16;
const MAX_ID = 256;

export type ThreadModelOption = { id: string; label: string; description: string };

export type ThreadModelSwitch = {
  id: string;
  kind: "model" | "effort";
  label: string;
  createdAt?: string;
  refused?: boolean;
};

// A reported label may carry a provider prefix as "provider · model" or
// "provider/model". The gateway id Meridian writes is not a provider the
// operator chose, so that prefix is hidden. Other providers stay, as the
// group title and on the selected-model button. Search still uses the
// reported label.
export type ReportedModelLabel = { provider: string; name: string; separator: "dot" | "slash" };

// A slash is a provider separator only at the start of the label. One inside
// brackets, or with a space beside it, belongs to the model's own name, as in
// "Model X (4bit/8bit)" or "Fast / cheap".
function providerSlash(label: string) {
  const slash = label.indexOf("/");
  if (slash <= 0 || slash === label.length - 1) return -1;
  if (/[([{]/.test(label.slice(0, slash))) return -1;
  if (/\s/.test(label[slash - 1] ?? "") || /\s/.test(label[slash + 1] ?? "")) return -1;
  return slash;
}

export function splitReportedModelLabel(label: string): ReportedModelLabel | undefined {
  const dot = label.indexOf(" · ");
  const slash = providerSlash(label);
  if (dot > 0 && (slash < 0 || dot < slash)) {
    const name = label.slice(dot + " · ".length);
    return name ? { provider: label.slice(0, dot), name, separator: "dot" } : undefined;
  }
  if (slash > 0) {
    return { provider: label.slice(0, slash), name: label.slice(slash + 1), separator: "slash" };
  }
  return undefined;
}

export function isMeridianProvider(provider: string) {
  return provider.toLowerCase() === "meridian";
}

export function visibleModelLabel(label: string) {
  const split = splitReportedModelLabel(label);
  if (!split || !isMeridianProvider(split.provider)) return label;
  return split.name;
}

export type ThreadOptionSet = {
  current: string;
  // currentLabel is the matching option's label, or the raw ID when the
  // harness runs a model it does not list.
  currentLabel: string;
  options: ThreadModelOption[];
};

export type ThreadModels = ThreadOptionSet & {
  // resolved names the model the current option runs, such as "Opus 5.5"
  // behind a "default" alias, when the harness reports it; otherwise empty.
  resolved: string;
  // images is true when the harness accepts image content.
  images: boolean;
  // effort is the current model's reasoning effort levels, when the harness
  // reports any. An empty current means the harness did not say which; the
  // composer then uses the level the Thread started with or the last level
  // the operator chose.
  effort?: ThreadOptionSet;
  // Block IDs of the latest model/effort switch refusals, so the composer
  // clears a pending switch instead of staying stuck shimmering.
  lastModelRefusal?: string;
  lastEffortRefusal?: string;
};

// Canonical effort scale. A level the current model does not offer is
// clamped along it.
const EFFORT_RANK = ["off", "minimal", "low", "medium", "high", "xhigh", "max"];

// clampEffortID keeps want when this model offers it. Otherwise it is the
// highest offered level that does not exceed want, or the lowest offered
// level when want sits below all of them.
export function clampEffortID(ids: string[], want: string): string {
  if (!want) return "";
  if (ids.includes(want)) return want;
  const wantRank = EFFORT_RANK.indexOf(want);
  const ranked = ids
    .map((id) => ({ id, rank: EFFORT_RANK.indexOf(id) }))
    .filter((item) => item.rank >= 0);
  if (wantRank < 0 || ranked.length === 0) return ids[0] ?? "";
  const below = ranked.filter((item) => item.rank <= wantRank);
  if (below.length > 0) {
    return below.reduce((best, item) => (item.rank > best.rank ? item : best)).id;
  }
  return ranked.reduce((best, item) => (item.rank < best.rank ? item : best)).id;
}

const clean = (value: string | undefined, limit: number) => {
  const text = safeInline(value ?? "").trim();
  return text.length > limit ? `${text.slice(0, limit - 1)}…` : text;
};

// The adapter reports the full list whenever it changes, so the latest report
// wins. Sessions whose harness reports no models have none, and the composer
// shows no picker. The daemon validates the list; the UI repeats the bounds
// because it is harness output rendered verbatim.
function optionSet(
  raw: { current?: string; options?: { id: string; label: string; description?: string }[] },
  limit: number,
): ThreadOptionSet {
  const seen = new Set<string>();
  const options: ThreadModelOption[] = [];
  for (const option of raw.options ?? []) {
    if (options.length >= limit) break;
    if (!option.id || option.id.length > MAX_ID || seen.has(option.id)) continue;
    seen.add(option.id);
    options.push({
      id: option.id,
      label: clean(option.label, 128) || clean(option.id, 128),
      description: clean(option.description, 512),
    });
  }
  const current = (raw.current ?? "").slice(0, MAX_ID);
  const match = options.find((option) => option.id === current);
  return { current, currentLabel: match?.label ?? clean(current, 128), options };
}

// rememberedEffort is the level the Thread was started with, or the last
// level the operator chose, when the latest report does not name one. A
// refused change does not count. A report with a single level is not a
// choice the composer showed.
function rememberedEffort(blocks: ThreadBlock[], latestIndex: number): string {
  let known = "";
  let pending = "";
  for (let index = 0; index < blocks.length; index += 1) {
    const event = blocks[index].event;
    if (!event) continue;
    if (event.type === "set_effort" && event.effort) {
      pending = event.effort.slice(0, MAX_ID);
      continue;
    }
    if (event.type === "error" && event.code === "effort_unavailable") {
      pending = "";
      continue;
    }
    if (index === latestIndex || event.type !== "models" || !event.models?.effort?.current) continue;
    if ((event.models.effort.options?.length ?? 0) <= 1) continue;
    known = event.models.effort.current.slice(0, MAX_ID);
    pending = "";
  }
  return pending || known;
}

export function latestThreadModels(blocks: ThreadBlock[]): ThreadModels | undefined {
  let latestIndex = -1;
  for (let index = blocks.length - 1; index >= 0; index -= 1) {
    const event = blocks[index].event;
    if (event?.type === "models" && event.models) {
      latestIndex = index;
      break;
    }
  }
  if (latestIndex < 0) return undefined;
  const event = blocks[latestIndex].event;
  if (!event?.models) return undefined;
  const models: ThreadModels = {
    ...optionSet(event.models, MAX_MODELS),
    resolved: clean(event.models.resolved, 128),
    images: event.models.images === true,
  };
  for (let index = blocks.length - 1; index >= 0; index -= 1) {
    const entry = blocks[index];
    if (entry.event?.type !== "error") continue;
    if (!models.lastModelRefusal && entry.event.code === "model_unavailable") {
      models.lastModelRefusal = entry.id;
    } else if (!models.lastEffortRefusal && entry.event.code === "effort_unavailable") {
      models.lastEffortRefusal = entry.id;
    }
    if (models.lastModelRefusal && models.lastEffortRefusal) break;
  }
  if (event.models.effort) {
    const effort = optionSet(event.models.effort, MAX_EFFORTS);
    // One level is not a choice.
    if (effort.options.length > 1) {
      if (!effort.current) {
        const known = rememberedEffort(blocks, latestIndex);
        const id = clampEffortID(
          effort.options.map((option) => option.id),
          known,
        );
        const match = effort.options.find((option) => option.id === id);
        if (match) {
          effort.current = id;
          effort.currentLabel = match.label;
        }
      }
      models.effort = effort;
    }
  }
  return models;
}

// threadModelSwitches collects the operator's model and effort switches from
// the transcript in order, resolving each ID against the labels reported by
// the harness up to that point.
export function threadModelSwitches(blocks: ThreadBlock[]): ThreadModelSwitch[] {
  const modelLabels = new Map<string, string>();
  const effortLabels = new Map<string, string>();
  const switches: ThreadModelSwitch[] = [];
  let pendingModel: ThreadModelSwitch | undefined;
  let pendingEffort: ThreadModelSwitch | undefined;

  for (const block of blocks) {
    const event = block.event;
    if (!event) continue;
    switch (event.type) {
      case "models":
        for (const option of event.models?.options ?? []) {
          if (!option.id || option.id.length > MAX_ID) continue;
          modelLabels.set(option.id, clean(option.label, 128) || clean(option.id, 128));
        }
        for (const option of event.models?.effort?.options ?? []) {
          if (!option.id || option.id.length > MAX_ID) continue;
          effortLabels.set(option.id, clean(option.label, 128) || clean(option.id, 128));
        }
        pendingModel = undefined;
        if (event.models?.effort?.current) pendingEffort = undefined;
        break;
      case "set_model": {
        const id = (event.model ?? "").slice(0, MAX_ID);
        const label = visibleModelLabel(modelLabels.get(id) || clean(id, 128));
        if (!label) break;
        const entry: ThreadModelSwitch = {
          id: block.id,
          kind: "model",
          label,
          createdAt: block.createdAt,
        };
        switches.push(entry);
        pendingModel = entry;
        break;
      }
      case "set_effort": {
        const id = (event.effort ?? "").slice(0, MAX_ID);
        const label = effortLabels.get(id) || clean(id, 128);
        if (!label) break;
        const entry: ThreadModelSwitch = {
          id: block.id,
          kind: "effort",
          label,
          createdAt: block.createdAt,
        };
        switches.push(entry);
        pendingEffort = entry;
        break;
      }
      case "error":
        if (event.code === "model_unavailable" && pendingModel) {
          pendingModel.refused = true;
          pendingModel = undefined;
        } else if (event.code === "effort_unavailable" && pendingEffort) {
          pendingEffort.refused = true;
          pendingEffort = undefined;
        }
        break;
    }
  }
  return switches;
}
