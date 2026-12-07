import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import type { Capsule } from "../api/generated/types.gen";
import { CapsuleGitHubAccessNotice } from "../components/CapsuleGitHubAccessNotice";

const capsule: Capsule = {
  id: "capsule-1",
  projectId: "project-1",
  timelineId: "timeline-1",
  name: "lead",
  state: "Ready",
  desiredState: "Ready",
  restoreComplete: true,
  createdAt: "2026-12-07T00:48:00Z",
  updatedAt: "2026-12-07T00:48:00Z",
  resourceVersion: 2,
};

afterEach(cleanup);

describe("CapsuleGitHubAccessNotice", () => {
  it("renders nothing while the refresh works", () => {
    const { container } = render(<CapsuleGitHubAccessNotice capsule={capsule} />);
    expect(container).toBeEmptyDOMElement();
  });

  it("says GitHub access expired", () => {
    render(
      <CapsuleGitHubAccessNotice
        capsule={{
          ...capsule,
          githubAccess: { state: "expired", since: "2026-12-07T02:20:56Z", expiresAt: "2026-12-07T02:30:56Z" },
        }}
      />,
    );
    expect(screen.getByRole("alert")).toHaveTextContent("GitHub access expired in this Capsule.");
  });

  it("says a refresh is failing while the token still works", () => {
    render(
      <CapsuleGitHubAccessNotice
        capsule={{
          ...capsule,
          githubAccess: { state: "refresh_failing", since: "2026-12-07T02:20:56Z", expiresAt: "2026-12-07T02:30:56Z" },
        }}
      />,
    );
    expect(screen.getByRole("status")).toHaveTextContent("could not refresh this Capsule");
    expect(screen.getByRole("status")).toHaveTextContent("The current token works until");
  });
});
