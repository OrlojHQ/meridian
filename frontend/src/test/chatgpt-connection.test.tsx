import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";
import { api } from "../api/client";
import { ProviderConnections, connectionSupports } from "../components/ProviderConnections";
import { choose } from "./richSelect";

const createdAt = "2026-11-09T00:00:00Z";
const signIn = {
  id: "attempt",
  authorizationUrl: "https://auth.openai.com/api/accounts/authorize?client_id=dynamic_agent_client&state=s",
  redirectUri: "http://127.0.0.1:1455/auth/callback",
  listening: true,
  expiresAt: "2026-11-09T00:10:00Z",
  state: "pending" as const,
};
const chatgpt = { id: "chatgpt", provider: "chatgpt" as const, name: "ChatGPT", account: "dev@example.com", createdAt, resourceVersion: 2, revoked: false };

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

it("signs in with ChatGPT through the daemon and never offers it as a key form", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, chatgptAvailable: true, items: [] });
  const start = vi.spyOn(api, "startChatGPTSignIn").mockResolvedValue(signIn);
  vi.spyOn(api, "chatGPTSignIn")
    .mockResolvedValueOnce(signIn)
    .mockResolvedValue({ ...signIn, state: "completed", connectionId: "chatgpt" });
  show();
  const provider = await screen.findByLabelText("Provider");
  await choose(provider, "ChatGPT plan");
  expect(screen.queryByLabelText(/^API key/)).toBeNull();
  expect(screen.queryByRole("button", { name: "Save connection" })).toBeNull();
  await userEvent.click(screen.getByRole("button", { name: "Continue with ChatGPT" }));
  expect(start).toHaveBeenCalledWith(undefined);
  expect(await screen.findByRole("link", { name: "Open ChatGPT sign-in" })).toHaveAttribute("href", signIn.authorizationUrl);
  expect(screen.getByRole("link", { name: "Open ChatGPT sign-in" })).toHaveFocus();
  expect(screen.getByRole("link", { name: "Open ChatGPT sign-in" })).toHaveAttribute("rel", "noopener noreferrer");
  expect(await screen.findByText(/Signed in to ChatGPT/, {}, { timeout: 4000 })).toBeInTheDocument();
});

it("finishes from a pasted redirect when the daemon cannot catch it", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, chatgptAvailable: true, items: [] });
  vi.spyOn(api, "startChatGPTSignIn").mockResolvedValue({ ...signIn, listening: false });
  vi.spyOn(api, "chatGPTSignIn").mockResolvedValue({ ...signIn, listening: false });
  const complete = vi.spyOn(api, "completeChatGPTSignIn").mockResolvedValue({ ...signIn, state: "completed", connectionId: "chatgpt" });
  show();
  await choose(await screen.findByLabelText("Provider"), "ChatGPT plan");
  await userEvent.click(screen.getByRole("button", { name: "Continue with ChatGPT" }));
  expect(await screen.findByText("meridian harness connect chatgpt")).toBeInTheDocument();
  expect(screen.getByText(/not on the same computer as/)).toBeInTheDocument();
  const address = "http://127.0.0.1:1455/auth/callback?code=c&state=s";
  await userEvent.type(await screen.findByLabelText(/paste the address/), address);
  await userEvent.click(screen.getByRole("button", { name: "Finish sign-in" }));
  await waitFor(() => expect(complete).toHaveBeenCalledWith("attempt", address));
  expect(await screen.findByText(/Signed in to ChatGPT/)).toBeInTheDocument();
});

it.each(["failed", "expired"])("replaces a %s ChatGPT attempt with a fresh sign-in", async (reason) => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, chatgptAvailable: true, items: [] });
  const fresh = { ...signIn, id: "fresh", authorizationUrl: "https://example.test/new", listening: reason === "expired" };
  const start = vi.spyOn(api, "startChatGPTSignIn").mockResolvedValueOnce(signIn).mockResolvedValue(fresh);
  let endAttempt!: () => void;
  const poll = vi.spyOn(api, "chatGPTSignIn").mockImplementationOnce(() => new Promise((resolve, reject) => {
    endAttempt = () => reason === "failed"
      ? resolve({ ...signIn, state: "failed", failure: "Sign-in declined" })
      : reject({ error: { code: "not_found", message: "not found" } });
  })).mockResolvedValue(fresh.listening ? { ...fresh, state: "completed" } : fresh);
  const complete = vi.spyOn(api, "completeChatGPTSignIn").mockResolvedValue({ ...fresh, state: "completed" });
  show();
  await choose(await screen.findByLabelText("Provider"), "ChatGPT plan");
  await userEvent.click(screen.getByRole("button", { name: "Continue with ChatGPT" }));
  await userEvent.type(await screen.findByLabelText(/paste its address/), "old-address");
  await act(async () => endAttempt());
  expect(await screen.findByRole("alert")).toHaveTextContent(reason === "failed" ? "Sign-in declined" : "expired");
  expect(screen.queryByRole("link", { name: "Open ChatGPT sign-in" })).toBeNull();
  expect(screen.queryByDisplayValue("old-address")).toBeNull();
  expect(screen.queryByRole("button", { name: "Finish sign-in" })).toBeNull();
  expect(screen.getByRole("button", { name: "Cancel" })).toBeEnabled();
  await userEvent.click(screen.getByRole("button", { name: "Start again" }));
  await waitFor(() => expect(poll).toHaveBeenLastCalledWith("fresh", expect.any(AbortSignal)));
  expect(start).toHaveBeenCalledTimes(2);
  if (!fresh.listening) {
    expect(screen.getByRole("link", { name: "Open ChatGPT sign-in" })).toHaveAttribute("href", fresh.authorizationUrl);
    const field = screen.getByLabelText(/paste the address/);
    expect(field).toHaveValue("");
    await userEvent.type(field, "new-address");
    await userEvent.click(screen.getByRole("button", { name: "Finish sign-in" }));
    expect(complete).toHaveBeenCalledExactlyOnceWith("fresh", "new-address");
  } else {
    expect(complete).not.toHaveBeenCalled();
  }
  expect(await screen.findByText(/Signed in to ChatGPT/)).toBeInTheDocument();
});

it.each(["double click", "same tick"])("starts only one retry on %s and reports a rejected restart", async (timing) => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, chatgptAvailable: true, items: [] });
  let rejectRestart!: () => void;
  const start = vi.spyOn(api, "startChatGPTSignIn").mockResolvedValueOnce(signIn)
    .mockImplementation(() => new Promise((_, reject) => {
      rejectRestart = () => reject({ error: { code: "unavailable", message: "Could not start another attempt" } });
    }));
  vi.spyOn(api, "chatGPTSignIn").mockResolvedValue({ ...signIn, state: "failed", failure: "Old attempt failed" });
  show();
  await choose(await screen.findByLabelText("Provider"), "ChatGPT plan");
  await userEvent.click(screen.getByRole("button", { name: "Continue with ChatGPT" }));
  const restart = await screen.findByRole("button", { name: "Start again" });
  expect(restart).toHaveFocus();
  if (timing === "double click") {
    await userEvent.dblClick(restart);
  } else {
    fireEvent.click(restart);
    fireEvent.click(restart);
  }
  expect(await screen.findByRole("button", { name: "Starting…" })).toBeDisabled();
  expect(screen.queryByRole("button", { name: "Start again" })).toBeNull();
  expect(start).toHaveBeenCalledTimes(2);
  await act(async () => rejectRestart());
  expect(await screen.findByRole("alert")).toHaveTextContent("Could not start another attempt");
  expect(screen.getByRole("button", { name: "Start again" })).toBeEnabled();
  expect(screen.getByRole("button", { name: "Start again" })).toHaveFocus();
});

it("does not steal focus when the user moved on before sign-in started", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, chatgptAvailable: true, items: [] });
  let finish!: () => void;
  vi.spyOn(api, "startChatGPTSignIn").mockImplementation(() => new Promise((resolve) => {
    finish = () => resolve(signIn);
  }));
  vi.spyOn(api, "chatGPTSignIn").mockResolvedValue(signIn);
  show();
  const provider = await screen.findByLabelText("Provider");
  await choose(provider, "ChatGPT plan");
  await userEvent.click(screen.getByRole("button", { name: "Continue with ChatGPT" }));
  provider.focus();
  await act(async () => finish());
  await screen.findByRole("link", { name: "Open ChatGPT sign-in" });
  expect(provider).toHaveFocus();
});

it.each(["resume", "cancel"])("isolates the pasted address across a transient status error: %s", async (action) => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, chatgptAvailable: true, items: [] });
  const fresh = { ...signIn, id: "fresh" };
  vi.spyOn(api, "startChatGPTSignIn").mockResolvedValueOnce(signIn).mockResolvedValue(fresh);
  let disconnect!: () => void;
  vi.spyOn(api, "chatGPTSignIn").mockImplementationOnce(() => new Promise((_, reject) => {
    disconnect = () => reject(new TypeError("network"));
  })).mockResolvedValue(action === "cancel" ? fresh : signIn);
  const complete = vi.spyOn(api, "completeChatGPTSignIn").mockResolvedValue({ ...signIn, state: "completed" });
  show();
  await choose(await screen.findByLabelText("Provider"), "ChatGPT plan");
  await userEvent.click(screen.getByRole("button", { name: "Continue with ChatGPT" }));
  await userEvent.type(await screen.findByLabelText(/paste its address/), "draft-address");
  await act(async () => disconnect());
  expect(await screen.findByRole("alert")).toHaveTextContent(/keep checking/);
  expect(screen.queryByRole("button", { name: "Finish sign-in" })).toBeNull();
  if (action === "cancel") {
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await userEvent.click(screen.getByRole("button", { name: "Continue with ChatGPT" }));
    expect(await screen.findByLabelText(/paste its address/)).toHaveValue("");
    expect(complete).not.toHaveBeenCalled();
    return;
  }
  expect(await screen.findByLabelText(/paste its address/, {}, { timeout: 4000 })).toHaveValue("draft-address");
  expect(complete).not.toHaveBeenCalled();
  await userEvent.click(screen.getByRole("button", { name: "Finish sign-in" }));
  expect(complete).toHaveBeenCalledExactlyOnceWith(signIn.id, "draft-address");
  expect(await screen.findByText(/Signed in to ChatGPT/)).toBeInTheDocument();
  expect(screen.queryByDisplayValue("draft-address")).toBeNull();
});

it("rechecks a rejected exchange before offering another paste and cancels a spent attempt", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, chatgptAvailable: true, items: [] });
  const start = vi.spyOn(api, "startChatGPTSignIn").mockResolvedValue(signIn);
  vi.spyOn(api, "chatGPTSignIn").mockResolvedValueOnce(signIn)
    .mockResolvedValue({ ...signIn, state: "failed", failure: "Code rejected" });
  vi.spyOn(api, "completeChatGPTSignIn").mockRejectedValue({ error: { code: "invalid", message: "Exchange failed" } });
  show();
  await choose(await screen.findByLabelText("Provider"), "ChatGPT plan");
  await userEvent.click(screen.getByRole("button", { name: "Continue with ChatGPT" }));
  await userEvent.type(await screen.findByLabelText(/paste its address/), "old-address");
  await userEvent.click(screen.getByRole("button", { name: "Finish sign-in" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("Code rejected");
  expect(screen.queryByRole("button", { name: "Finish sign-in" })).toBeNull();
  await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(screen.getByRole("button", { name: "Continue with ChatGPT" })).toBeEnabled();
  expect(start).toHaveBeenCalledOnce();
});

it("reports a disconnected status check and resumes the same attempt when reachable", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({ enabled: true, chatgptAvailable: true, items: [] });
  const start = vi.spyOn(api, "startChatGPTSignIn").mockResolvedValue(signIn);
  vi.spyOn(api, "chatGPTSignIn").mockRejectedValueOnce(new TypeError("network"))
    .mockResolvedValue({ ...signIn, state: "completed" });
  show();
  await choose(await screen.findByLabelText("Provider"), "ChatGPT plan");
  await userEvent.click(screen.getByRole("button", { name: "Continue with ChatGPT" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(/keep checking/);
  expect(screen.queryByRole("button", { name: "Finish sign-in" })).toBeNull();
  expect(await screen.findByText(/Signed in to ChatGPT/, {}, { timeout: 4000 })).toBeInTheDocument();
  expect(start).toHaveBeenCalledOnce();
});

it("asks an expired ChatGPT connection to sign in again", async () => {
  vi.spyOn(api, "providerConnections").mockResolvedValue({
    enabled: true,
    chatgptAvailable: true,
    items: [{ ...chatgpt, needsSignIn: true }, { ...chatgpt, id: "old", revoked: true, revocationUnconfirmed: true }],
  });
  const start = vi.spyOn(api, "startChatGPTSignIn").mockResolvedValue(signIn);
  vi.spyOn(api, "chatGPTSignIn").mockResolvedValue(signIn);
  show();
  expect(await screen.findByText(/Sign-in expired/)).toBeInTheDocument();
  expect(screen.getByText(/OpenAI did not confirm the sign-out/)).toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: "Sign in again" }));
  await waitFor(() => expect(start).toHaveBeenCalledWith("chatgpt"));
  expect(start).toHaveBeenCalledTimes(1);
  expect(await screen.findByText("meridian harness connect chatgpt")).toBeInTheDocument();
});

it("pairs ChatGPT plan connections only with Codex", () => {
  expect(connectionSupports("codex", chatgpt)).toBe(true);
  for (const harness of ["claude", "opencode", "pi", "dsh", "custom"]) {
    expect(connectionSupports(harness, chatgpt)).toBe(false);
  }
});
