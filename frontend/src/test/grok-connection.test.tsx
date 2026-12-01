import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";
import { api } from "../api/client";
import { ProviderConnections, connectionKind, connectionStatus, connectionSupports } from "../components/ProviderConnections";
import { choose } from "./richSelect";

const createdAt = "2026-11-30T12:00:00Z";
const expiresAt = "2026-11-30T12:15:00Z";
const verificationUri = "https://auth.x.ai/device";
const verificationUriComplete = "https://auth.x.ai/device?user_code=GRK-7777";

const grokConnection = {
  id: "grok-1",
  provider: "grok" as const,
  name: "Grok",
  account: "dev@example.com",
  createdAt,
  resourceVersion: 1,
  revoked: false,
};

function show() {
  return render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
      <ProviderConnections />
    </QueryClientProvider>,
  );
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

it("starts device-code Sign in with Grok, shows verification link and user code, and completes without a key form", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, grokAvailable: true, items: [] });
  const start = vi.spyOn(api, "startGrokSignIn").mockResolvedValue({
    id: "g-attempt",
    verificationUri,
    verificationUriComplete,
    userCode: "GRK-7777",
    expiresAt,
    state: "pending",
  });
  vi.spyOn(api, "grokSignIn").mockResolvedValue({
    id: "g-attempt",
    verificationUri,
    verificationUriComplete,
    userCode: "GRK-7777",
    expiresAt,
    state: "completed",
    connectionId: "grok-1",
    account: "dev@example.com",
  });

  show();
  await choose(await screen.findByLabelText("Provider"), "Grok account");
  expect(screen.queryByLabelText(/^API key/)).toBeNull();
  expect(screen.queryByLabelText("Connection name")).toBeNull();

  await userEvent.click(screen.getByRole("button", { name: "Continue with Grok" }));
  expect(start).toHaveBeenCalledWith(undefined);

  expect(await screen.findByText(/Signed in as/)).toHaveTextContent("Signed in as dev@example.com");
});

it("shows the verification link and code while pending and lets the user cancel", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, grokAvailable: true, items: [] });
  vi.spyOn(api, "startGrokSignIn").mockResolvedValue({
    id: "g-pending",
    verificationUri,
    verificationUriComplete,
    userCode: "GRK-7777",
    expiresAt,
    state: "pending",
  });
  vi.spyOn(api, "grokSignIn").mockResolvedValue({
    id: "g-pending",
    verificationUri,
    verificationUriComplete,
    userCode: "GRK-7777",
    expiresAt,
    state: "pending",
  });
  const cancel = vi.spyOn(api, "cancelGrokSignIn").mockResolvedValue(undefined);

  show();
  await choose(await screen.findByLabelText("Provider"), "Grok account");
  await userEvent.click(screen.getByRole("button", { name: "Continue with Grok" }));

  const link = await screen.findByRole("link", { name: "Open Grok sign-in" });
  expect(link).toHaveAttribute("href", verificationUriComplete);
  expect(link).toHaveAttribute("rel", "noopener noreferrer");
  expect(screen.getByText("GRK-7777")).toBeInTheDocument();

  await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(cancel).toHaveBeenCalledWith("g-pending");
});

it("pairs Grok account connections only with Grok Build and renders account labels and unconfirmed revocation note", async () => {
  expect(connectionSupports("grok", grokConnection)).toBe(true);
  expect(connectionSupports("codex", grokConnection)).toBe(false);
  expect(connectionSupports("claude", grokConnection)).toBe(false);
  expect(connectionKind(grokConnection)).toBe("Grok account · dev@example.com");
  expect(connectionStatus(grokConnection)).toEqual({ label: "Signed in", tone: "ok" });

  vi.spyOn(api, "providerConnections").mockResolvedValue({
    enabled: true,
    grokAvailable: true,
    items: [{ ...grokConnection, revoked: true, revocationUnconfirmed: true }],
  });
  show();
  expect(await screen.findByText(/Grok did not confirm the sign-out/)).toBeInTheDocument();
  expect(screen.getByRole("link", { name: "your xAI account settings" })).toHaveAttribute("href", "https://accounts.x.ai");
  expect(document.querySelector(".provider-mark-grok svg path")).not.toBeNull();
});
