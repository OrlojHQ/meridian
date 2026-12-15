import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";
import { api } from "../api/client";
import { ProviderConnections, connectionKind, connectionStatus, connectionSupports } from "../components/ProviderConnections";
import { choose } from "./richSelect";

const createdAt = "2026-12-01T12:00:00Z";
const expiresAt = "2026-12-01T12:10:00Z";
const authorizationUrl = "https://cursor.com/loginDeepControl?challenge=test&uuid=uuid-1&mode=login&redirectTarget=cli";

const cursorOAuthConnection = {
  id: "cursor-1",
  provider: "cursor" as const,
  name: "Cursor",
  account: "dev@example.com",
  credentialKind: "oauth" as const,
  createdAt,
  resourceVersion: 1,
  revoked: false,
};

const cursorKeyConnection = {
  id: "cursor-2",
  provider: "cursor" as const,
  name: "Cursor Key",
  account: "ultra@example.com",
  credentialKind: "api_key" as const,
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

it("starts standalone Sign in with Cursor, reassures against unification, and completes without a key form", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, cursorAvailable: true, items: [] });
  const start = vi.spyOn(api, "startCursorSignIn").mockResolvedValue({
    id: "c-attempt",
    authorizationUrl,
    expiresAt,
    state: "pending",
  });
  vi.spyOn(api, "cursorSignIn").mockResolvedValue({
    id: "c-attempt",
    authorizationUrl,
    expiresAt,
    state: "completed",
    connectionId: "cursor-1",
    account: "dev@example.com",
  });

  show();
  await choose(await screen.findByLabelText("Provider"), "Cursor");
  expect(screen.queryByLabelText(/^Cursor API key/)).toBeNull();
  expect(screen.queryByLabelText("Connection name")).toBeNull();
  expect(screen.getByText(/Stays separate from xAI \/ Grok/)).toBeInTheDocument();

  await userEvent.click(screen.getByRole("button", { name: "Continue with Cursor" }));
  expect(start).toHaveBeenCalledWith(undefined);

  expect(await screen.findByText(/Signed in as/)).toHaveTextContent("Signed in as dev@example.com");
});

it("shows the Cursor sign-in link while pending and lets the user cancel", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, cursorAvailable: true, items: [] });
  vi.spyOn(api, "startCursorSignIn").mockResolvedValue({
    id: "c-pending",
    authorizationUrl,
    expiresAt,
    state: "pending",
  });
  vi.spyOn(api, "cursorSignIn").mockResolvedValue({
    id: "c-pending",
    authorizationUrl,
    expiresAt,
    state: "pending",
  });
  const cancel = vi.spyOn(api, "cancelCursorSignIn").mockResolvedValue(undefined);

  show();
  await choose(await screen.findByLabelText("Provider"), "Cursor");
  await userEvent.click(screen.getByRole("button", { name: "Continue with Cursor" }));

  const link = await screen.findByRole("link", { name: "Open Cursor sign-in" });
  expect(link).toHaveFocus();
  expect(link).toHaveAttribute("href", authorizationUrl);
  expect(link).toHaveAttribute("rel", "noopener noreferrer");
  expect(screen.getByText(/Waiting for Cursor sign-in/)).toBeInTheDocument();

  await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(cancel).toHaveBeenCalledWith("c-pending");
  await screen.findByRole("button", { name: "Continue with Cursor" });
  expect(screen.getByLabelText("Provider")).toHaveFocus();
});

it("offers a Cursor API key fallback that saves without browser sign-in", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, cursorAvailable: true, items: [] });
  const save = vi.spyOn(api, "saveProviderConnection").mockResolvedValue(cursorKeyConnection);

  show();
  await choose(await screen.findByLabelText("Provider"), "Cursor");
  await userEvent.click(screen.getByRole("button", { name: "Use a Cursor API key instead" }));

  await userEvent.type(screen.getByLabelText("Connection name"), "Work Cursor");
  await userEvent.type(screen.getByLabelText("Cursor API key"), "key_test_secret_123");
  await userEvent.click(screen.getByRole("button", { name: "Save Cursor API key" }));

  expect(save).toHaveBeenCalledWith(
    {
      name: "Work Cursor",
      provider: "cursor",
      apiKey: "key_test_secret_123",
      expectedResourceVersion: 0,
    },
    undefined,
  );
});

it("pairs Cursor connections only with Grok Build and renders account/key labels, mark, and reauthorize", async () => {
  expect(connectionSupports("grok", cursorOAuthConnection)).toBe(true);
  expect(connectionSupports("grok", cursorKeyConnection)).toBe(true);
  expect(connectionSupports("codex", cursorOAuthConnection)).toBe(false);
  expect(connectionSupports("claude", cursorOAuthConnection)).toBe(false);
  expect(connectionSupports("agy", cursorOAuthConnection)).toBe(false);

  expect(connectionKind(cursorOAuthConnection)).toBe("Cursor account · dev@example.com");
  expect(connectionKind(cursorKeyConnection)).toBe("Cursor API key · ultra@example.com");
  expect(connectionStatus(cursorOAuthConnection)).toEqual({ label: "Signed in", tone: "ok" });
  expect(connectionStatus(cursorKeyConnection)).toEqual({ label: "Saved", tone: "ok" });
  expect(connectionStatus({ ...cursorOAuthConnection, needsSignIn: true })).toEqual({ label: "Sign-in expired", tone: "warn" });

  vi.spyOn(api, "providerConnections").mockResolvedValue({
    enabled: true,
    cursorAvailable: true,
    items: [cursorOAuthConnection],
  });
  const start = vi.spyOn(api, "startCursorSignIn").mockResolvedValue({
    id: "c-reauth",
    authorizationUrl,
    expiresAt,
    state: "pending",
  });
  vi.spyOn(api, "cursorSignIn").mockResolvedValue({
    id: "c-reauth",
    authorizationUrl,
    expiresAt,
    state: "pending",
  });

  show();
  expect(await screen.findByText("Cursor account · dev@example.com")).toBeInTheDocument();
  expect(document.querySelector(".provider-mark-cursor svg path")).not.toBeNull();
  expect(screen.getByRole("button", { name: "Sign out" })).toBeInTheDocument();

  await userEvent.click(screen.getByRole("button", { name: "Sign in again" }));
  expect(start).toHaveBeenCalledWith("cursor-1");
  expect(await screen.findByRole("link", { name: "Open Cursor sign-in" })).toHaveAttribute("href", authorizationUrl);
});
