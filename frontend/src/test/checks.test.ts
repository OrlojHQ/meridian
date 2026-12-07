import { describe, expect, it } from "vitest";

import type { ChecksSummary } from "../api/generated/types.gen";
import {
  checkBanner,
  describeChecks,
  pullRequestNumberFromUrl,
  safeHttpsUrl,
} from "../shell/checks";

const base: ChecksSummary = {
  configured: true,
  autoRework: true,
  maxAttempts: 3,
  attempt: 1,
};

describe("check presentation", () => {
  it("keeps an in-progress retry out of needs-you", () => {
    expect(describeChecks({ ...base, phase: "reworking", attempt: 1 }, false)).toEqual({
      group: "working",
      label: "Reworking · attempt 2 of 3",
    });
    expect(describeChecks({ ...base, phase: "running", attempt: 1 }, false)?.group).toBe("working");
  });

  it("treats passing checks as finished and failures with exhausted budget as attention", () => {
    expect(describeChecks({ ...base, phase: "passed", attempt: 2 }, false)).toEqual({
      group: "finished",
      label: "Checks passed",
    });
    expect(describeChecks({ ...base, phase: "failing", attempt: 3 }, false)).toEqual({
      group: "attention",
      label: "Checks failing (3/3)",
    });
    expect(describeChecks({ ...base, phase: "passed" }, true)).toBeUndefined();
  });

  it("shows GitHub CI beside local checks without sticking CI passed in needs-you", () => {
    const waiting: ChecksSummary = {
      ...base,
      phase: "passed",
      remoteCI: { state: "waiting", label: "Waiting on CI" },
    };
    expect(describeChecks(waiting, false)?.label).toBe("Waiting on CI");
    expect(checkBanner(waiting)).toBe("Checks passed on this tree · Waiting on CI");

    const passed: ChecksSummary = {
      ...base,
      phase: "passed",
      remoteCI: { state: "passed", label: "CI passed", pullState: "open" },
    };
    expect(describeChecks(passed, false)).toEqual({
      group: "finished",
      label: "CI passed",
    });

    const merged: ChecksSummary = {
      configured: false,
      autoRework: false,
      remoteCI: { state: "passed", label: "CI passed", pullState: "merged" },
    };
    expect(describeChecks(merged, false)).toBeUndefined();

    const localFailWithRemotePass: ChecksSummary = {
      ...base,
      phase: "failing",
      attempt: 3,
      remoteCI: { state: "passed", label: "CI passed", pullState: "open" },
    };
    expect(describeChecks(localFailWithRemotePass, false)).toEqual({
      group: "attention",
      label: "Checks failing (3/3)",
    });

    const connect: ChecksSummary = {
      ...base,
      phase: "passed",
      remoteCI: { state: "connect", label: "Connect GitHub to read CI" },
    };
    expect(describeChecks(connect, false)).toEqual({
      group: "attention",
      label: "Connect GitHub to read CI",
    });
    const failing: ChecksSummary = {
      ...base,
      phase: "passed",
      remoteCI: {
        state: "failing",
        label: "CI failing (3/3). Review the fix before it can be pushed.",
        attempt: 3,
        maxAttempts: 3,
      },
    };
    expect(describeChecks(failing, false)?.group).toBe("attention");
    expect(describeChecks({
      ...base,
      remoteCI: { state: "reconnect", label: "Can't read CI: Reconnect GitHub" },
    }, false)?.label).toBe("Can't read CI: Reconnect GitHub");
  });

  it("parses safe https pull request URLs", () => {
    expect(safeHttpsUrl("https://github.com/OrlojHQ/meridian/pull/358")).toBe(
      "https://github.com/OrlojHQ/meridian/pull/358",
    );
    expect(safeHttpsUrl("javascript:alert(1)")).toBeUndefined();
    expect(pullRequestNumberFromUrl("https://github.com/OrlojHQ/meridian/pull/358")).toBe(358);
    expect(pullRequestNumberFromUrl("https://github.com/OrlojHQ/meridian/pull/358/checks")).toBe(358);
    expect(pullRequestNumberFromUrl("https://github.com/OrlojHQ/meridian/issues/358")).toBeUndefined();
  });

  it("marks a result stale when the tree no longer matches", () => {
    expect(checkBanner({ ...base, phase: "passed", tree: "abc" }, "def")).toBe(
      "Checks are out of date for this tree",
    );
    expect(checkBanner({ ...base, phase: "passed", tree: "abc" }, "abc")).toBe(
      "Checks passed on this tree",
    );
    expect(checkBanner({ ...base, phase: "failing", attempt: 3 }, "abc")).toBe(
      "Checks failing (3/3 attempts)",
    );
    expect(checkBanner({ ...base, phase: "reworking", attempt: 1 }, "abc")).toBe(
      "Reworking · attempt 2 of 3",
    );
  });
});
