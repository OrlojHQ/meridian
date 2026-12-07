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
    vi.spyOn(api, "projectMcpServers").mockResolvedValue({ items: [] });
    const put = vi.spyOn(api, "putProjectMcpServers").mockResolvedValue({ items: [{ serverId: server.id }] });
    renderWith(<ProjectMCPServers projectId="project-1" />);
    expect(await screen.findByRole("checkbox", { name: "mail" })).toBeInTheDocument();
    await userEvent.click(screen.getByRole("checkbox", { name: "mail" }));
    expect(put).toHaveBeenCalledWith("project-1", [{ serverId: "mcp_mail" }]);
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
