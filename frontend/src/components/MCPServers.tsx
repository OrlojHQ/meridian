import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useState } from "react";

import { api } from "../api/client";
import { streamMcpServerEvents } from "../api/generated/sdk.gen";
import type { McpServer, McpServerWrite } from "../api/generated/types.gen";
import { streamFetch } from "../api/streamFetch";

export function useMcpServers() {
  return useQuery({
    queryKey: ["mcp-servers"],
    queryFn: ({ signal }) => api.mcpServers(signal),
  });
}

export function useMcpStatusStream() {
  const cache = useQueryClient();
  useEffect(() => {
    const controller = new AbortController();
    let stopped = false;
    const follow = async () => {
      try {
        const result = await streamMcpServerEvents({
          signal: controller.signal,
          fetch: streamFetch(controller.signal),
        });
        for await (const _event of result.stream) {
          if (stopped) return;
          void cache.invalidateQueries({ queryKey: ["mcp-servers"] });
        }
      } catch {
        // The gateway is optional. The list still loads.
      }
    };
    void follow();
    return () => {
      stopped = true;
      controller.abort();
    };
  }, [cache]);
}

function shortDigest(image: string) {
  const marker = "@sha256:";
  const at = image.indexOf(marker);
  if (at < 0) return image;
  return `@sha256:${image.slice(at + marker.length, at + marker.length + 12)}…`;
}

function statusLabel(server: McpServer) {
  if (server.status === "starting") return "Starting…";
  if (server.status === "error") return "Error";
  if (server.status === "warm") {
    if (!server.expiresAt) return "Warm";
    const left = Math.max(0, new Date(server.expiresAt).getTime() - Date.now());
    const minutes = Math.floor(left / 60000);
    const seconds = Math.floor((left % 60000) / 1000);
    return `Warm · stops in ${minutes}m ${seconds}s`;
  }
  return "Sleeping (0 running)";
}

export function MCPServers({ embedded = false }: { embedded?: boolean }) {
  const servers = useMcpServers();
  useMcpStatusStream();
  const cache = useQueryClient();
  const [editing, setEditing] = useState<McpServer | null>(null);
  const [name, setName] = useState("");
  const [image, setImage] = useState("");
  const [idle, setIdle] = useState("300");
  const [envKey, setEnvKey] = useState("");
  const [envValue, setEnvValue] = useState("");
  const [filePath, setFilePath] = useState("");
  const [fileValue, setFileValue] = useState("");
  const [openTools, setOpenTools] = useState<string | null>(null);
  const items = servers.data?.items ?? [];
  const save = useMutation({
    mutationFn: (body: { id?: string; write: McpServerWrite }) =>
      body.id ? api.updateMcpServer(body.id, body.write) : api.createMcpServer(body.write),
    onSuccess: () => {
      setEditing(null);
      setName("");
      setImage("");
      setEnvKey("");
      setEnvValue("");
      setFilePath("");
      setFileValue("");
      return cache.invalidateQueries({ queryKey: ["mcp-servers"] });
    },
  });
  const remove = useMutation({
    mutationFn: (server: McpServer) => api.deleteMcpServer(server.id, server.resourceVersion),
    onSuccess: () => cache.invalidateQueries({ queryKey: ["mcp-servers"] }),
  });
  const probe = useMutation({
    mutationFn: (server: McpServer & { refresh?: boolean }) =>
      api.probeMcpServer(server.id, server.resourceVersion, Boolean(server.refresh)),
    onSuccess: () => cache.invalidateQueries({ queryKey: ["mcp-servers"] }),
  });
  const stop = useMutation({
    mutationFn: (server: McpServer) => api.stopMcpServer(server.id),
    onSuccess: () => cache.invalidateQueries({ queryKey: ["mcp-servers"] }),
  });
  const setPolicy = useMutation({
    mutationFn: (server: McpServer & { tool: string; policy: "allow" | "ask" | "hidden" }) =>
      api.updateMcpServer(server.id, {
        expectedResourceVersion: server.resourceVersion,
        toolPolicies: { ...server.toolPolicies, [server.tool]: server.policy },
        idleTimeoutSeconds: server.idleTimeoutSeconds,
      }),
    onSuccess: () => cache.invalidateQueries({ queryKey: ["mcp-servers"] }),
  });

  const submit = () => {
    const env = envKey && envValue ? { [envKey]: envValue } : undefined;
    const files = filePath && fileValue ? { [filePath]: fileValue } : undefined;
    const write: McpServerWrite = {
      name: editing ? undefined : name,
      image,
      idleTimeoutSeconds: Number(idle),
      ...(env ? { env, replaceEnv: true } : {}),
      ...(files ? { files, replaceFiles: true } : {}),
      ...(editing ? { expectedResourceVersion: editing.resourceVersion } : {}),
    };
    save.mutate({ id: editing?.id, write });
  };

  return (
    <section className={embedded ? "settings-embedded mcp-servers" : "panel mcp-servers"} id="mcp-servers">
      <h2>MCP Servers</h2>
      <p>Station MCP servers scale to zero. Credentials stay on the Station and never enter a Capsule.</p>
      {items.length > 0 && (
        <ul className="connection-list" aria-label="MCP servers">
          {items.map((server) => (
            <li key={server.id} className="connection-row">
              <div className="connection-main">
                <div className="connection-title">
                  <strong>{server.name}</strong>
                  <span className={`connection-status ${server.status}`}>{statusLabel(server)}</span>
                </div>
                <p>
                  {server.image}{" "}
                  <button type="button" title={server.resolvedImage} onClick={() => void navigator.clipboard.writeText(server.resolvedImage)}>
                    {shortDigest(server.resolvedImage)}
                  </button>
                </p>
                <p>
                  {server.tools.length} tools · env {server.envKeys.join(", ") || "none"} · files {server.filePaths.join(", ") || "none"}
                  {server.projects.length > 0 ? ` · projects ${server.projects.join(", ")}` : ""}
                </p>
                <div className="connection-actions">
                  <button type="button" onClick={() => { setEditing(server); setName(server.name); setImage(server.image); setIdle(String(server.idleTimeoutSeconds)); }}>Edit</button>
                  <button type="button" onClick={() => probe.mutate(server)}>Refresh tools</button>
                  <button type="button" onClick={() => probe.mutate({ ...server, refresh: true })}>Re-resolve image</button>
                  {server.status === "warm" && <button type="button" onClick={() => stop.mutate(server)}>Stop now</button>}
                  <button type="button" onClick={() => setOpenTools(openTools === server.id ? null : server.id)}>Policies</button>
                  <button type="button" onClick={() => remove.mutate(server)}>Delete</button>
                </div>
                {openTools === server.id && (
                  <ul aria-label={`${server.name} tool policies`}>
                    {server.tools.map((tool) => (
                      <li key={tool.name}>
                        {tool.name}
                        <select
                          aria-label={`${tool.name} policy`}
                          value={server.toolPolicies[tool.name] ?? "ask"}
                          onChange={(event) => setPolicy.mutate({ ...server, tool: tool.name, policy: event.target.value as "allow" | "ask" | "hidden" })}
                        >
                          <option value="allow">Allow</option>
                          <option value="ask">Ask before running</option>
                          <option value="hidden">Hidden</option>
                        </select>
                      </li>
                    ))}
                  </ul>
                )}
              </div>
            </li>
          ))}
        </ul>
      )}
      <form className="connection-form" onSubmit={(event) => { event.preventDefault(); submit(); }}>
        <h3>{editing ? `Edit ${editing.name}` : "Add a server"}</h3>
        {!editing && <label>Name<input value={name} onChange={(event) => setName(event.target.value)} required pattern="[a-z0-9-]{1,48}" /></label>}
        <label>Image<input value={image} onChange={(event) => setImage(event.target.value)} required placeholder="ghcr.io/example/mcp:1.2.0" /></label>
        {save.isPending && <p role="status">Resolving image…</p>}
        <label>Idle timeout seconds<input value={idle} onChange={(event) => setIdle(event.target.value)} inputMode="numeric" /></label>
        <label>Env secret name<input value={envKey} onChange={(event) => setEnvKey(event.target.value)} autoComplete="off" /></label>
        <label>Env secret value<input type="password" value={envValue} onChange={(event) => setEnvValue(event.target.value)} autoComplete="off" /></label>
        <label>Mount path<input value={filePath} onChange={(event) => setFilePath(event.target.value)} placeholder="/secrets/token" /></label>
        <label>File secret<input type="password" value={fileValue} onChange={(event) => setFileValue(event.target.value)} autoComplete="off" /></label>
        <button type="submit">{editing ? "Save" : "Add"}</button>
        {save.isError && <p role="alert">{(save.error as Error).message}</p>}
      </form>
    </section>
  );
}

export function WarmMCPSummary() {
  const servers = useMcpServers();
  const cache = useQueryClient();
  const warm = useMemo(() => (servers.data?.items ?? []).filter((server) => server.status === "warm" || server.status === "starting"), [servers.data]);
  const stopAll = useMutation({
    mutationFn: () => api.stopAllMcpServers(),
    onSuccess: () => cache.invalidateQueries({ queryKey: ["mcp-servers"] }),
  });
  return (
    <div className="mcp-warm-summary">
      <p>{warm.length === 0 ? "No MCP servers are running." : `${warm.length} MCP ${warm.length === 1 ? "server is" : "servers are"} warm.`}</p>
      <button type="button" onClick={() => stopAll.mutate()} disabled={warm.length === 0}>Stop all</button>
    </div>
  );
}
