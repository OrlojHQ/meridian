import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { api, normalizeAPIError } from "../api/client";
import type { CapsuleService, ProjectService } from "../api/generated/types.gen";
import { CapsuleServicesList, ProjectServices } from "./ProjectServices";

function renderWithQuery(ui: React.ReactElement) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return render(<QueryClientProvider client={client}>{ui}</QueryClientProvider>);
}

const pgService: ProjectService = {
  id: "psvc-1",
  projectId: "proj-1",
  name: "postgres",
  preset: "postgres",
  image: "postgres:16-alpine",
  resolvedImage: "postgres@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
  port: 5432,
  memoryMb: 512,
  enabled: true,
  injectedEnvVars: ["DATABASE_URL", "PGHOST", "PGPORT", "PGUSER", "PGPASSWORD", "PGDATABASE"],
  resourceVersion: 1,
  createdAt: "2026-12-07T12:00:00Z",
  updatedAt: "2026-12-07T12:00:00Z",
};

describe("ProjectServices", () => {
  afterEach(() => {
    cleanup();
  });
  beforeEach(() => {
    vi.restoreAllMocks();
  });

  it("creates a Postgres preset service and displays injected env vars", async () => {
    const listSpy = vi
      .spyOn(api, "projectServices")
      .mockResolvedValueOnce({ items: [] })
      .mockResolvedValue({ items: [pgService] });
    const createSpy = vi.spyOn(api, "createProjectService").mockResolvedValue(pgService);

    renderWithQuery(<ProjectServices projectId="proj-1" />);
    const addPg = await screen.findByRole("button", { name: "+ Add Postgres" });
    await userEvent.click(addPg);

    expect(createSpy).toHaveBeenCalledWith("proj-1", { preset: "postgres" });
    await waitFor(() => expect(listSpy).toHaveBeenCalledTimes(2));
    expect(await screen.findByText("DATABASE_URL")).toBeInTheDocument();
  });

  it("rejects reserved capsuled port 7777 in custom service form", async () => {
    vi.spyOn(api, "projectServices").mockResolvedValue({ items: [] });
    const createSpy = vi.spyOn(api, "createProjectService");

    renderWithQuery(<ProjectServices projectId="proj-1" />);
    await userEvent.click(await screen.findByRole("button", { name: "+ Custom image" }));
    await userEvent.type(screen.getByLabelText("Service name"), "mailpit");
    await userEvent.type(screen.getByLabelText("Image reference (auto-pinned to digest)"), "axllent/mailpit:v1.20");
    const portInput = screen.getByLabelText("TCP port");
    await userEvent.clear(portInput);
    await userEvent.type(portInput, "7777");
    await userEvent.click(screen.getByRole("button", { name: "Add custom service" }));

    expect(await screen.findByRole("alert")).toHaveTextContent(/7777/);
    expect(createSpy).not.toHaveBeenCalled();
  });

  it("refuses a malformed Capsule env template instead of dropping it", async () => {
    vi.spyOn(api, "projectServices").mockResolvedValue({ items: [] });
    const createSpy = vi.spyOn(api, "createProjectService");

    renderWithQuery(<ProjectServices projectId="proj-1" />);
    await userEvent.click(await screen.findByRole("button", { name: "+ Custom image" }));
    await userEvent.type(screen.getByLabelText("Service name"), "mailpit");
    await userEvent.type(screen.getByLabelText("Image reference (auto-pinned to digest)"), "axllent/mailpit:v1.20");
    await userEvent.type(screen.getByLabelText("Optional Capsule env template"), "MAIL_URL");
    await userEvent.click(screen.getByRole("button", { name: "Add custom service" }));

    expect(await screen.findByRole("alert")).toHaveTextContent(/KEY=VALUE/);
    expect(createSpy).not.toHaveBeenCalled();
  });

  it("shows a failed service list instead of an empty one", async () => {
    vi.spyOn(api, "projectServices").mockRejectedValue(
      normalizeAPIError({ error: { code: "unavailable", message: "Station unavailable" } }),
    );

    renderWithQuery(<ProjectServices projectId="proj-1" />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Station unavailable");
    expect(screen.queryByText(/No companion services configured/)).not.toBeInTheDocument();
  });

  it("clears init SQL with an empty string", async () => {
    vi.spyOn(api, "projectServices").mockResolvedValue({ items: [{ ...pgService, initSql: "SELECT 1;" }] });
    const updateSpy = vi.spyOn(api, "updateProjectService").mockResolvedValue(pgService);

    renderWithQuery(<ProjectServices projectId="proj-1" />);
    await userEvent.click(await screen.findByRole("button", { name: "Init SQL" }));
    await userEvent.clear(screen.getByLabelText(/Postgres init SQL/));
    await userEvent.click(screen.getByRole("button", { name: "Save SQL" }));

    expect(updateSpy).toHaveBeenCalledWith("proj-1", "psvc-1", { initSql: "", expectedResourceVersion: 1 });
  });
});

describe("CapsuleServicesList", () => {
  afterEach(() => {
    cleanup();
  });
  beforeEach(() => {
    vi.restoreAllMocks();
  });

  it("renders live companion service badges and triggers Reset", async () => {
    const capSvc: CapsuleService = {
      capsuleId: "cap-1",
      name: "postgres",
      preset: "postgres",
      resolvedImage: pgService.resolvedImage,
      port: 5432,
      memoryMb: 512,
      state: "ready",
      injectedEnvVars: ["DATABASE_URL"],
      createdAt: "2026-12-07T12:00:00Z",
      updatedAt: "2026-12-07T12:00:00Z",
    };
    vi.spyOn(api, "capsuleServices").mockResolvedValue({ items: [capSvc] });
    const resetSpy = vi.spyOn(api, "resetCapsuleService").mockResolvedValue(capSvc);

    renderWithQuery(<CapsuleServicesList capsuleId="cap-1" ready />);
    expect(await screen.findByText("postgres")).toBeInTheDocument();
    expect(screen.getByText("ready")).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Reset" }));
    expect(resetSpy).toHaveBeenCalledWith("cap-1", "postgres");
  });

  it("disables Reset while the Capsule is not Ready", async () => {
    const capSvc: CapsuleService = {
      capsuleId: "cap-1",
      name: "redis",
      preset: "redis",
      resolvedImage: pgService.resolvedImage,
      port: 6379,
      memoryMb: 256,
      state: "stopped",
      createdAt: "2026-12-07T12:00:00Z",
      updatedAt: "2026-12-07T12:00:00Z",
    };
    vi.spyOn(api, "capsuleServices").mockResolvedValue({ items: [capSvc] });

    renderWithQuery(<CapsuleServicesList capsuleId="cap-1" />);
    expect(await screen.findByText("redis")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Reset" })).toBeDisabled();
  });
});
