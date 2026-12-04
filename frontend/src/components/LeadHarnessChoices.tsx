import { useEffect, useState } from "react";

import type { HarnessImage } from "../api/generated/types.gen";
import { packMayRunStructured } from "../api/harnessPacks";
import { harnessName } from "../shell/capsuleActivity";

// Structured harnesses on a Project allowlist that can run a subagent.
// A pack the catalog has not classified yet stays eligible, matching the
// daemon: only a catalog entry that rejects structured sessions is left out.
export function structuredSubagentHarnesses(
  packs: readonly HarnessImage[],
  catalog: readonly HarnessImage[],
): string[] {
  return packs.filter((item) => packMayRunStructured(item, catalog)).map((item) => item.name);
}

// The allowlist to send when the operator unticked a harness. Undefined
// leaves the field off the request so the daemon applies the same default:
// every structured harness on the Project allowlist.
export function narrowedHarnessAllowlist(
  names: readonly string[],
  leadHarness: string,
  excluded: readonly string[],
): string[] | undefined {
  if (names.length < 2) return undefined;
  const allowed = names.filter((name) => name === leadHarness || !excluded.includes(name));
  if (allowed.length >= names.length) return undefined;
  if (leadHarness && !allowed.includes(leadHarness)) return [leadHarness, ...allowed];
  return allowed;
}

export function useExcludedHarnesses(names: readonly string[], leadHarness: string) {
  const [excluded, setExcluded] = useState<string[]>([]);
  const key = names.join("\0");
  useEffect(() => {
    setExcluded([]);
  }, [key, leadHarness]);
  return [excluded, setExcluded] as const;
}

export function LeadHarnessChoices({
  names,
  leadHarness,
  excluded,
  disabled,
  onExcludedChange,
}: {
  names: readonly string[];
  leadHarness: string;
  excluded: readonly string[];
  disabled?: boolean;
  onExcludedChange: (excluded: string[]) => void;
}) {
  if (names.length < 2) return null;
  return (
    <fieldset className="subagents-harnesses">
      <legend>Allowed harnesses</legend>
      <div className="subagents-harness-list">
        {names.map((harness) => {
          const locked = harness === leadHarness;
          const checked = locked || !excluded.includes(harness);
          return (
            <label
              key={harness}
              className="subagents-harness-option"
              title={locked ? "New workers use this harness by default" : undefined}
            >
              <input
                type="checkbox"
                checked={checked}
                disabled={disabled || locked}
                onChange={(event) => {
                  const next = event.currentTarget.checked
                    ? excluded.filter((item) => item !== harness)
                    : [...excluded, harness];
                  onExcludedChange(next);
                }}
              />
              <span>{harnessName(harness)}</span>
            </label>
          );
        })}
      </div>
      <p className="muted-copy">
        Subagents may use every harness left checked. Untick one to keep it off this lead.
      </p>
    </fieldset>
  );
}
