import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";

import { api } from "../api/client";
import type { McpServer } from "../api/generated/types.gen";
import { MCPServers } from "../components/MCPServers";
import { ProjectMCPServers } from "../components/ProjectMCPServers";
import { filterSettings, settingsRegistry } from "../settings/registry";
import { mcpColdStartLine, mcpToolMatchesServer, nextMCPColdStart } from "../components/toolPresentation";

const server: McpServer = {
  id: "mcp_mail",
  name: "mail",
  image: "ghcr.io/example/mcp-mail:1",
  resolvedImage: "ghcr.io/example/mcp-mail@sha256:" + "ab".repeat(32),
  command: [],
  args: [],
  idleTimeoutSeconds: 300,
  envKeys: ["TOKEN"],
  filePaths: ["/secrets/token"],
  tools: [{ name: "send", description: "send" }, { name: "list", description: "list" }],
  toolPolicies: { send: "hidden", list: "ask" },
  projects: ["project-1"],
  status: "sleeping",
  oauthStatus: "disconnected",
  resourceVersion: 1,
  createdAt: "2026-12-07T00:00:00Z",
  updatedAt: "2026-12-07T00:00:00Z",
};

function renderWith(node: React.ReactNode) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  return render(<QueryClientProvider client={client}><MemoryRouter>{node}</MemoryRouter></QueryClientProvider>);
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("MCP servers", () => {
  it("lists servers without secret values and updates a tool policy", async () => {
    vi.spyOn(api, "mcpServers").mockResolvedValue({ items: [server] });
    const update = vi.spyOn(api, "updateMcpServer").mockResolvedValue({ ...server, toolPolicies: { ...server.toolPolicies, send: "ask" } });
    renderWith(<MCPServers />);
    expect(await screen.findByText("mail")).toBeInTheDocument();
    expect(screen.queryByDisplayValue(/super-secret/)).toBeNull();
    expect(screen.getByText(/TOKEN/)).toBeTruthy();
    await userEvent.click(screen.getByRole("button", { name: "Policies" }));
    await userEvent.selectOptions(screen.getByLabelText("send policy"), "ask");
    expect(update).toHaveBeenCalledWith("mcp_mail", expect.objectContaining({
      toolPolicies: { send: "ask", list: "ask" },
    }));
    const body = JSON.stringify(update.mock.calls[0][1]);
    expect(body).not.toContain("super-secret");
  });

  it("authorizes a server for a project", async () => {
    vi.spyOn(api, "mcpServers").mockResolvedValue({ items: [server] });
    vi.spyOn(api, "project").mockResolvedValue({ id: "project-1", resourceVersion: 3, lazyNpxMcp: false } as never);
    vi.spyOn(api, "projectMcpServers").mockResolvedValue({ items: [] });
    const lazy = vi.spyOn(api, "setProjectLazyNpx").mockResolvedValue({ id: "project-1", resourceVersion: 4, lazyNpxMcp: true } as never);
    const put = vi.spyOn(api, "putProjectMcpServers").mockResolvedValue({ items: [{ serverId: server.id }] });
    renderWith(<ProjectMCPServers projectId="project-1" />);
    expect(await screen.findByRole("checkbox", { name: "mail" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("checkbox", { name: "mail" }));
    expect(put).toHaveBeenCalledWith("project-1", [{ serverId: "mcp_mail" }]);
    await userEvent.click(screen.getByRole("checkbox", { name: "Lazy local npx servers" }));
    expect(lazy).toHaveBeenCalledWith("project-1", true, 3);
  });

  it("refreshes the project list when lazy npx changes", async () => {
    vi.spyOn(api, "mcpServers").mockResolvedValue({ items: [] });
    vi.spyOn(api, "project").mockResolvedValue({ id: "project-1", resourceVersion: 3, lazyNpxMcp: false } as never);
    vi.spyOn(api, "projectMcpServers").mockResolvedValue({ items: [] });
    vi.spyOn(api, "setProjectLazyNpx").mockResolvedValue({ id: "project-1", resourceVersion: 4, lazyNpxMcp: true } as never);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
    const invalidate = vi.spyOn(client, "invalidateQueries");
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter><ProjectMCPServers projectId="project-1" /></MemoryRouter>
      </QueryClientProvider>,
    );
    await userEvent.click(await screen.findByRole("checkbox", { name: "Lazy local npx servers" }));
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ["project", "project-1"] });
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ["projects"] });
  });

  it("is searchable from settings and formats cold-start progress", () => {
    expect(filterSettings("ephemeral").map((item) => item.id)).toContain("mcp-servers");
    expect(settingsRegistry.some((item) => item.section === "mcp")).toBe(true);
    expect(mcpColdStartLine('{"message":"Starting mail MCP server…"}')).toBe("Starting mail MCP server…");
    expect(mcpColdStartLine("Starting mail MCP server…")).toBe("Starting mail MCP server…");
    expect(mcpToolMatchesServer("mcp__mail__list", "mail")).toBe(true);
    expect(mcpToolMatchesServer("Bash", "mail")).toBe(false);
    const current = { server: "mail", line: "Starting mail MCP server…" };
    expect(nextMCPColdStart(current, { capsuleId: "other", name: "mail", message: "Starting files MCP server…" }, "capsule-1")).toBe(current);
    expect(nextMCPColdStart(current, { capsuleId: "capsule-1", name: "mail", message: "warm" }, "capsule-1")).toBeNull();
  });

  it("connects OAuth without sending a token and shows reconnect", async () => {
    vi.spyOn(api, "mcpServers").mockResolvedValue({ items: [{ ...server, oauthStatus: "needs_reconnect" }] });
    const begin = vi.spyOn(api, "beginMcpOAuth").mockResolvedValue({
      loginId: "oauth_1", authorizeUrl: "https://idp.example/authorize?state=abc", expiresAt: "2026-12-07T00:10:00Z", manual: false,
    });
    renderWith(<MCPServers />);
    expect(await screen.findByText("Reconnect needed")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "OAuth" }));
    await userEvent.type(screen.getByLabelText("mail authorize url"), "https://idp.example/authorize");
    await userEvent.type(screen.getByLabelText("mail token url"), "https://idp.example/token");
    await userEvent.type(screen.getByLabelText("mail client id"), "public-client");
    await userEvent.type(screen.getByLabelText("mail inject target"), "MCP_TOKEN");
    await userEvent.click(screen.getByRole("button", { name: "Connect OAuth" }));
    expect(begin).toHaveBeenCalledWith("mcp_mail", expect.objectContaining({
      clientId: "public-client", mode: "env", target: "MCP_TOKEN",
    }));
    const body = JSON.stringify(begin.mock.calls[0][1]);
    expect(body).not.toContain("access-token");
    expect(body).not.toContain("refresh-token");
    const link = await screen.findByRole("link", { name: "https://idp.example/authorize?state=abc" });
    expect(link).toHaveAttribute("target", "_blank");
    expect(link).toHaveAttribute("rel", "noopener noreferrer");
  });

  it("shows an OAuth connect error and keeps the form", async () => {
    vi.spyOn(api, "mcpServers").mockResolvedValue({ items: [server] });
    vi.spyOn(api, "beginMcpOAuth").mockRejectedValue({ error: { message: "idp unreachable", code: "upstream" } });
    renderWith(<MCPServers />);
    await userEvent.click(await screen.findByRole("button", { name: "OAuth" }));
    await userEvent.type(screen.getByLabelText("mail authorize url"), "https://idp.example/authorize");
    await userEvent.type(screen.getByLabelText("mail token url"), "https://idp.example/token");
    await userEvent.type(screen.getByLabelText("mail client id"), "public-client");
    await userEvent.type(screen.getByLabelText("mail inject target"), "MCP_TOKEN");
    await userEvent.click(screen.getByRole("button", { name: "Connect OAuth" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("idp unreachable");
    expect(screen.getByLabelText("mail oauth code")).toBeInTheDocument();
  });

  it("replaces every typed env secret and can cancel an edit", async () => {
    vi.spyOn(api, "mcpServers").mockResolvedValue({ items: [server] });
    const update = vi.spyOn(api, "updateMcpServer").mockResolvedValue(server);
    renderWith(<MCPServers />);
    await userEvent.click(await screen.findByRole("button", { name: "Edit" }));
    await userEvent.click(screen.getByRole("button", { name: "Revoke saved env secrets" }));
    await userEvent.click(screen.getByRole("button", { name: "Add env secret" }));
    await userEvent.type(screen.getByLabelText("env name 1"), "TOKEN");
    await userEvent.type(screen.getByLabelText("env value 1"), "one");
    await userEvent.type(screen.getByLabelText("env name 2"), "OTHER");
    await userEvent.type(screen.getByLabelText("env value 2"), "two");
    await userEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(update).toHaveBeenCalledWith("mcp_mail", expect.objectContaining({
      replaceEnv: true,
      env: { TOKEN: "one", OTHER: "two" },
    }));
    await userEvent.click(screen.getByRole("button", { name: "Edit" }));
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("button", { name: "Cancel" })).toBeNull();
  });
});
