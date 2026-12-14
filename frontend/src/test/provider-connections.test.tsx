import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";
import { api } from "../api/client";
import type { ProviderConnection } from "../api/generated/types.gen";
import { ProviderConnections, connectionKind, connectionStatus, defaultConnectionOptions, preferredConnectionId } from "../components/ProviderConnections";
import { choose } from "./richSelect";

const createdAt = "2026-11-09T00:00:00Z";
const connection = (patch: Partial<ProviderConnection> & Pick<ProviderConnection, "id" | "provider" | "name">): ProviderConnection => ({
  createdAt,
  resourceVersion: 1,
  revoked: false,
  ...patch,
});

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

it("lists each connection with its mark, what it is, and its status", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({
    enabled: true,
    items: [
      connection({ id: "claude", provider: "anthropic", name: "Claude", credentialKind: "oauth" }),
      connection({ id: "vllm", provider: "openai-compatible", name: "Home vLLM", baseUrl: "https://models.example.com", defaultModel: "qwen" }),
      connection({ id: "old", provider: "openai", name: "Old key", revoked: true }),
    ],
  });
  show();
  const list = await screen.findByRole("list", { name: "Saved connections" });
  const [claude, vllm, old] = within(list).getAllByRole("listitem");

  expect(claude.querySelector(".provider-mark-claude img")).not.toBeNull();
  expect(claude).toHaveTextContent("Claude account");
  expect(within(claude).getByText("Signed in")).toHaveClass("connection-status", "ok");
  expect(within(claude).getByRole("button", { name: "Clear login" })).toBeInTheDocument();

  expect(vllm.querySelector(".provider-mark-endpoint svg")).not.toBeNull();
  expect(vllm).toHaveTextContent("OpenAI-compatible endpoint · https://models.example.com");
  expect(vllm).toHaveTextContent("qwen");
  expect(within(vllm).getByText("Saved")).toBeInTheDocument();

  expect(old.querySelector(".provider-mark-openai svg")).not.toBeNull();
  expect(within(old).getByText("Revoked")).toHaveClass("connection-status", "muted");
  expect(within(old).getByRole("button", { name: "Remove" })).toBeInTheDocument();
  expect(within(old).queryByRole("button", { name: "Revoke" })).toBeNull();
});

it("clears a connection editor only after revoking that connection succeeds", async () => {
  const item = connection({ id: "one", provider: "openai", name: "Work" });
  const revoked = { ...item, resourceVersion: 2, revoked: true };
  vi.spyOn(api, "providerConnections").mockResolvedValueOnce({ enabled: true, items: [item] })
    .mockResolvedValue({ enabled: true, items: [revoked] });
  vi.spyOn(api, "saveProviderConnection").mockRejectedValueOnce(new TypeError("offline")).mockResolvedValue(revoked);
  show();
  await userEvent.click(await screen.findByRole("button", { name: "Reconnect" }));
  await userEvent.type(screen.getByLabelText("API key"), "draft");
  await userEvent.click(screen.getByRole("button", { name: "Revoke" }));
  await screen.findByRole("alert");
  expect(screen.getByLabelText("API key")).toHaveValue("draft");
  await userEvent.click(screen.getByRole("button", { name: "Revoke" }));
  await screen.findByText("Revoked");
  await waitFor(() => expect(screen.queryByRole("heading", { name: "Update Work" })).toBeNull());
  expect(screen.getByLabelText("API key")).toHaveValue("");
  expect(screen.getByLabelText("Provider")).toBeEnabled();
});

it("keeps another connection's draft when a revoke finishes", async () => {
  const work = connection({ id: "one", provider: "openai", name: "Work" });
  const other = connection({ id: "two", provider: "openai", name: "Other" });
  const revoked = { ...work, resourceVersion: 2, revoked: true };
  vi.spyOn(api, "providerConnections").mockResolvedValueOnce({ enabled: true, items: [work, other] })
    .mockResolvedValue({ enabled: true, items: [revoked, other] });
  let finish!: () => void;
  vi.spyOn(api, "saveProviderConnection").mockImplementation(() => new Promise((resolve) => {
    finish = () => resolve(revoked);
  }));
  show();
  const [first, second] = await screen.findAllByRole("listitem");
  await userEvent.click(within(first).getByRole("button", { name: "Reconnect" }));
  await userEvent.click(within(first).getByRole("button", { name: "Revoke" }));
  await userEvent.click(within(second).getByRole("button", { name: "Reconnect" }));
  await userEvent.type(screen.getByLabelText("API key"), "other-draft");
  await act(async () => finish());
  await screen.findByText("Revoked");
  expect(screen.getByRole("heading", { name: "Update Other" })).toBeInTheDocument();
  expect(screen.getByLabelText("API key")).toHaveValue("other-draft");
});

it("asks before removing a revoked connection", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({
    enabled: true,
    items: [connection({ id: "old", provider: "openai", name: "Old key", revoked: true })],
  });
  const remove = vi.spyOn(api, "deleteProviderConnection").mockResolvedValue(undefined);
  show();
  const row = await screen.findByRole("listitem");
  await userEvent.click(within(row).getByRole("button", { name: "Remove" }));
  expect(remove).not.toHaveBeenCalled();
  expect(within(row).getByRole("group", { name: "Remove Old key" })).toBeInTheDocument();
  await userEvent.click(within(row).getByRole("button", { name: "Keep" }));
  expect(remove).not.toHaveBeenCalled();
  await userEvent.click(within(row).getByRole("button", { name: "Remove" }));
  await userEvent.click(within(row).getByRole("button", { name: "Remove" }));
  expect(remove).toHaveBeenCalledTimes(1);
  expect(remove).toHaveBeenCalledWith("old");
});

it("shows each provider's mark in the provider picker and titles the form", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, items: [] });
  show();
  expect(await screen.findByRole("heading", { name: "Add a connection" })).toBeInTheDocument();
  const provider = screen.getByLabelText("Provider");
  expect(provider).toHaveAccessibleName("Provider OpenAI");
  expect(provider.querySelector(".provider-mark-openai")).not.toBeNull();
  await userEvent.click(provider);
  const claude = screen.getByRole("option", { name: "Claude" });
  expect(claude.querySelector(".provider-mark-claude")).not.toBeNull();
  expect(claude).toHaveAccessibleDescription("Claude account, API key, or setup token");
  expect(screen.getByRole("option", { name: "OpenAI" })).toHaveAttribute("aria-selected", "true");
  await userEvent.click(claude);
  expect(screen.queryByRole("listbox")).toBeNull();
  expect(provider.querySelector(".provider-mark-claude")).not.toBeNull();
  expect(provider).toHaveFocus();
});

it("picks a provider from the keyboard", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, items: [] });
  show();
  const provider = await screen.findByLabelText("Provider");
  provider.focus();
  await userEvent.keyboard("{ArrowDown}");
  expect(screen.getByRole("listbox")).toBeInTheDocument();
  await userEvent.keyboard("{ArrowDown}{Enter}");
  expect(provider).toHaveTextContent("Claude");
  await userEvent.keyboard("{ArrowDown}{Escape}");
  expect(screen.queryByRole("listbox")).toBeNull();
  expect(provider).toHaveTextContent("Claude");
});

it("describes connections in words", () => {
  expect(connectionKind(connection({ id: "a", provider: "anthropic", name: "a" }))).toBe("Anthropic API key");
  expect(connectionKind(connection({ id: "c", provider: "chatgpt", name: "c", account: "dev@example.com" }))).toBe("ChatGPT plan · dev@example.com");
  expect(connectionStatus(connection({ id: "c", provider: "chatgpt", name: "c", needsSignIn: true }))).toEqual({ label: "Sign-in expired", tone: "warn" });
  expect(connectionStatus(connection({ id: "o", provider: "openai", name: "o" }))).toEqual({ label: "Saved", tone: "ok" });
});

it("uses a profile default when several connections can serve the harness", () => {
  const cursor = connection({ id: "cursor", provider: "cursor", name: "Cursor", credentialKind: "oauth" });
  const key = connection({ id: "key", provider: "cursor", name: "Cursor key" });
  const expired = connection({ id: "old", provider: "cursor", name: "Old", needsSignIn: true });
  const available = [cursor, key, expired];
  // A Project grant wins over the profile default.
  expect(preferredConnectionId(undefined, true, "cursor", available, "key")).toBe("cursor");
  expect(preferredConnectionId(undefined, true, "old", available, "key")).toBe("old");
  expect(preferredConnectionId(undefined, true, "missing", [key])).toBe("missing");
  // The default is used when it can still serve a turn.
  expect(preferredConnectionId(undefined, true, "", available, "key")).toBe("key");
  expect(preferredConnectionId(undefined, true, "", available, "cursor")).toBe("cursor");
  // An expired default is not a connection, and neither is an unknown id.
  expect(preferredConnectionId(undefined, true, "", available, "old")).toBe("");
  expect(preferredConnectionId(undefined, true, "", available, "missing")).toBe("");
  // One usable connection is still selected with no default and no grant.
  expect(preferredConnectionId(undefined, true, "", [key, expired])).toBe("key");
  // An explicit choice and an unloaded grant are unchanged.
  expect(preferredConnectionId("key", true, "cursor", available, "cursor")).toBe("key");
  expect(preferredConnectionId(undefined, false, "", available, "key")).toBe("");
});

it("offers default connections with what each one is", () => {
  const options = defaultConnectionOptions([
    connection({ id: "a", provider: "openai", name: "Work" }),
    connection({ id: "c", provider: "chatgpt", name: "Plan", account: "dev@example.com", needsSignIn: true }),
  ]);
  expect(options.map(({ value, label, description }) => ({ value, label, description }))).toEqual([
    { value: "", label: "No default connection", description: undefined },
    { value: "a", label: "Work", description: "OpenAI API key" },
    { value: "c", label: "Plan", description: "ChatGPT plan · dev@example.com · Sign-in expired" },
  ]);
  expect(options[0].icon).toBeUndefined();
  expect(options[1].icon).toBeDefined();
});

it("forgets endpoint settings and ignores a late catalog after switching providers twice", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, items: [], privateHttpAllowed: true });
  let respond!: () => void;
  vi.spyOn(api, "listEndpointModels").mockImplementation(() => new Promise((resolve) => {
    respond = () => resolve({ models: [{ id: "old", name: "Old model" }] });
  }));
  show();
  const provider = await screen.findByLabelText("Provider");
  await choose(provider, "OpenAI-compatible endpoint");
  await userEvent.type(screen.getByLabelText("Connection name"), "Old endpoint");
  await userEvent.type(screen.getByLabelText("Base URL"), "https://models.test");
  await userEvent.type(screen.getByLabelText("API key (optional)"), "example");
  await userEvent.click(screen.getByLabelText(/Use plain HTTP/));
  await userEvent.click(screen.getByRole("button", { name: "Load models" }));
  await choose(provider, "Anthropic-compatible endpoint");
  expect(screen.getByLabelText("Connection name")).toHaveValue("");
  expect(screen.getByLabelText("Base URL")).toHaveValue("");
  expect(screen.getByLabelText("API key (optional)")).toHaveValue("");
  expect(screen.getByLabelText(/Use plain HTTP/)).not.toBeChecked();
  await userEvent.type(screen.getByLabelText("Default model"), "another");
  await choose(provider, "OpenAI-compatible endpoint");
  await act(async () => respond());
  expect(screen.queryByLabelText("Default model")).toBeNull();
  await userEvent.type(screen.getByLabelText("Base URL"), "https://new.test");
  expect(screen.getByRole("button", { name: "Save connection" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "Load models" })).toBeEnabled();
});

it("discards a blocked Claude popup, pasted code and late poll result on provider change", async () => {
  const list = vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, items: [] });
  vi.spyOn(window, "open").mockReturnValue(null);
  vi.spyOn(api, "beginClaudeLogin").mockResolvedValue({
    loginId: "old", authorizeUrl: "https://example.test/old", expiresAt: createdAt, manual: false,
  });
  let finishPoll!: () => void;
  const poll = vi.spyOn(api, "getClaudeLogin").mockImplementation(() => new Promise((resolve) => {
    finishPoll = () => resolve({ status: "complete" });
  }));
  show();
  const provider = await screen.findByLabelText("Provider");
  await choose(provider, "Claude");
  expect(screen.queryByLabelText("Connection name")).toBeNull();
  await userEvent.click(screen.getByRole("button", { name: "Sign in with Claude" }));
  await userEvent.click(await screen.findByRole("button", { name: "Enter the code from Claude" }));
  await userEvent.type(screen.getByLabelText("Authorization code"), "old-code");
  expect(screen.getByRole("link", { name: "Continue to Claude" })).toBeInTheDocument();
  await choose(provider, "OpenAI");
  expect(screen.getByLabelText("API key")).toHaveValue("");
  await choose(provider, "Claude");
  expect(screen.queryByRole("link", { name: "Continue to Claude" })).toBeNull();
  expect(screen.queryByLabelText("Authorization code")).toBeNull();
  await act(async () => finishPoll());
  expect(screen.queryByText(/Signed in/)).toBeNull();
  expect(poll).toHaveBeenCalledTimes(1);
  expect(list).toHaveBeenCalledTimes(1);
});

it("keeps Claude browser, API key and setup token inputs mutually exclusive", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, items: [] });
  const popup = { close: vi.fn(), location: { href: "" } } as unknown as Window;
  vi.spyOn(window, "open").mockReturnValue(popup);
  vi.spyOn(api, "beginClaudeLogin").mockResolvedValue({
    loginId: "manual", authorizeUrl: "https://example.test/manual", expiresAt: createdAt, manual: true,
  });
  show();
  await choose(await screen.findByLabelText("Provider"), "Claude");
  await userEvent.click(screen.getByRole("button", { name: "Sign in with Claude" }));
  await userEvent.type(await screen.findByLabelText("Authorization code"), "example");
  await userEvent.click(screen.getByRole("button", { name: /Use an API key/ }));
  expect(popup.close).toHaveBeenCalledOnce();
  expect(screen.queryByRole("button", { name: "Sign in with Claude" })).toBeNull();
  expect(screen.queryByLabelText("Authorization code")).toBeNull();
  await userEvent.type(screen.getByLabelText("Connection name"), "Key name");
  await userEvent.type(screen.getByLabelText("API key", { selector: "[type=password]" }), "example");
  await userEvent.click(screen.getByRole("radio", { name: "Setup token" }));
  expect(screen.getByLabelText("Setup token", { selector: "[type=password]" })).toHaveValue("");
  await userEvent.click(screen.getByRole("button", { name: "Back to browser sign-in" }));
  expect(screen.queryByLabelText("Connection name")).toBeNull();
  expect(screen.queryByLabelText("Authorization code")).toBeNull();
  expect(screen.getByRole("button", { name: "Sign in with Claude" })).toBeEnabled();
});

it("lets the user finish manual Claude sign-in with an authorization code", async () => {
  const user = userEvent.setup();
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, items: [] });
  vi.spyOn(window, "open").mockReturnValue(null);
  const begin = vi.spyOn(api, "beginClaudeLogin").mockResolvedValue({
    loginId: "login-manual",
    authorizeUrl: "https://claude.ai/oauth/authorize?code=true&state=state-1",
    expiresAt: createdAt,
    manual: true,
  });
  const poll = vi.spyOn(api, "getClaudeLogin").mockResolvedValue({ status: "pending" });
  const finish = vi.spyOn(api, "finishClaudeLogin").mockResolvedValue({ status: "complete", connectionId: "claude-1" });

  show();
  await user.click(await screen.findByLabelText("Provider"));
  await user.click(screen.getByRole("option", { name: "Claude" }));
  await user.click(screen.getByRole("button", { name: "Sign in with Claude" }));

  await waitFor(() => expect(begin).toHaveBeenCalledWith({}));
  expect(screen.getByRole("link", { name: "Continue to Claude" })).toHaveAttribute(
    "href",
    "https://claude.ai/oauth/authorize?code=true&state=state-1",
  );
  expect(poll).not.toHaveBeenCalled();

  const finishButton = screen.getByRole("button", { name: "Finish sign-in" });
  expect(finishButton).toBeDisabled();
  expect(screen.getByRole("button", { name: "Sign in with Claude" })).toBeEnabled();

  await user.type(screen.getByLabelText("Authorization code"), "auth-code#state-1");
  expect(finishButton).toBeEnabled();
  await user.click(finishButton);

  await waitFor(() => expect(finish).toHaveBeenCalledWith("login-manual", "auth-code#state-1"));
  expect(screen.getByRole("status")).toHaveTextContent("Signed in. Meridian stored the login encrypted and will not show it.");
  expect(screen.queryByLabelText("Authorization code")).toBeNull();
  expect(document.body.textContent).not.toContain("auth-code");
});

it("drops the spent Claude code form when finishing fails", async () => {
  const user = userEvent.setup();
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, items: [] });
  vi.spyOn(window, "open").mockReturnValue(null);
  const begin = vi.spyOn(api, "beginClaudeLogin").mockResolvedValue({
    loginId: "login-manual",
    authorizeUrl: "https://claude.ai/oauth/authorize?code=true&state=state-1",
    expiresAt: createdAt,
    manual: true,
  });
  const reason = "invalid input: Claude rejected the code (invalid_grant); a code works once and expires within minutes, so start the sign-in again";
  vi.spyOn(api, "finishClaudeLogin").mockRejectedValue({ error: { code: "invalid", message: reason } });

  show();
  await user.click(await screen.findByLabelText("Provider"));
  await user.click(screen.getByRole("option", { name: "Claude" }));
  await user.click(screen.getByRole("button", { name: "Sign in with Claude" }));
  await waitFor(() => expect(begin).toHaveBeenCalledTimes(1));

  await user.type(screen.getByLabelText("Authorization code"), "auth-code#state-1");
  await user.click(screen.getByRole("button", { name: "Finish sign-in" }));

  await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("invalid_grant"));
  expect(screen.queryByLabelText("Authorization code")).toBeNull();
  expect(screen.queryByRole("link", { name: "Continue to Claude" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Sign in with Claude" }));
  await waitFor(() => expect(begin).toHaveBeenCalledTimes(2));
});

it("lets the user enter a Claude authorization code while loopback sign-in is waiting", async () => {
  const user = userEvent.setup();
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, items: [] });
  const popup = { closed: false, close: vi.fn(), location: { href: "" } } as unknown as Window;
  vi.spyOn(window, "open").mockReturnValue(popup);
  vi.spyOn(api, "beginClaudeLogin").mockResolvedValue({
    loginId: "login-loopback",
    authorizeUrl: "https://claude.ai/oauth/authorize?state=state-2",
    expiresAt: createdAt,
    manual: false,
  });
  vi.spyOn(api, "getClaudeLogin").mockResolvedValue({ status: "pending" });
  const finish = vi.spyOn(api, "finishClaudeLogin").mockResolvedValue({ status: "complete", connectionId: "claude-2" });

  show();
  await user.click(await screen.findByLabelText("Provider"));
  await user.click(screen.getByRole("option", { name: "Claude" }));
  await user.click(screen.getByRole("button", { name: "Sign in with Claude" }));

  await user.click(await screen.findByRole("button", { name: "Enter the code from Claude" }));
  await user.type(screen.getByLabelText("Authorization code"), "fallback-code#state-2");
  const finishButton = screen.getByRole("button", { name: "Finish sign-in" });
  expect(finishButton).toBeEnabled();
  await user.click(finishButton);

  await waitFor(() => expect(finish).toHaveBeenCalledWith("login-loopback", "fallback-code#state-2"));
  expect(popup.close).toHaveBeenCalled();
  expect(screen.getByRole("status")).toHaveTextContent("Signed in. Meridian stored the login encrypted and will not show it.");
});

it("shows the Claude code input when clicking Sign in again from a saved connection", async () => {
  const user = userEvent.setup();
  vi.spyOn(api, "providerConnections").mockResolvedValue({
    enabled: true,
    items: [connection({ id: "claude-1", provider: "anthropic", name: "Claude", credentialKind: "oauth" })],
  });
  vi.spyOn(window, "open").mockReturnValue(null);
  const begin = vi.spyOn(api, "beginClaudeLogin").mockResolvedValue({
    loginId: "login-reauth",
    authorizeUrl: "https://claude.ai/oauth/authorize?code=true&state=state-3",
    expiresAt: createdAt,
    manual: true,
  });
  const finish = vi.spyOn(api, "finishClaudeLogin").mockResolvedValue({ status: "complete", connectionId: "claude-1" });

  show();
  await user.click(await screen.findByRole("button", { name: "Sign in again" }));

  await waitFor(() => expect(begin).toHaveBeenCalledWith({ connectionId: "claude-1" }));
  await user.type(await screen.findByLabelText("Authorization code"), "reauth-code#state-3");
  await user.keyboard("{Enter}");

  await waitFor(() => expect(finish).toHaveBeenCalledWith("login-reauth", "reauth-code#state-3"));
  expect(screen.getByRole("status")).toHaveTextContent("Signed in. Meridian stored the login encrypted and will not show it.");
});
