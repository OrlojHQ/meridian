import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useState } from "react";

import { api, normalizeAPIError } from "../api/client";
import { streamMcpServerEvents } from "../api/generated/sdk.gen";
import type { McpServer, McpServerWrite } from "../api/generated/types.gen";
import { queries } from "../api/queries";
import { streamFetch } from "../api/streamFetch";

type SecretRow = { key: string; value: string };

const emptyRow = (): SecretRow => ({ key: "", value: "" });

export function useMcpServers() {
  return useQuery(queries.mcpServers());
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

function oauthLabel(server: McpServer) {
  if (server.oauthStatus === "needs_reconnect") return "Reconnect needed";
  if (server.oauthStatus === "connected") return `OAuth connected${server.oauthInjection ? ` · ${server.oauthInjection}` : ""}`;
  return "OAuth disconnected";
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
  const [envRows, setEnvRows] = useState<SecretRow[]>([emptyRow()]);
  const [fileRows, setFileRows] = useState<SecretRow[]>([emptyRow()]);
  const [revokeEnv, setRevokeEnv] = useState(false);
  const [revokeFiles, setRevokeFiles] = useState(false);
  const [formError, setFormError] = useState("");
  const [openTools, setOpenTools] = useState<string | null>(null);
  const [oauthFor, setOauthFor] = useState<string | null>(null);
  const [authorizeUrl, setAuthorizeUrl] = useState("");
  const [tokenUrl, setTokenUrl] = useState("");
  const [clientId, setClientId] = useState("");
  const [scopes, setScopes] = useState("");
  const [injectMode, setInjectMode] = useState<"env" | "file">("env");
  const [injectTarget, setInjectTarget] = useState("");
  const [oauthCode, setOauthCode] = useState("");
  const [oauthLogin, setOauthLogin] = useState("");
  const [oauthLink, setOauthLink] = useState("");
  const resetForm = () => {
    setEditing(null);
    setName("");
    setImage("");
    setIdle("300");
    setEnvRows([emptyRow()]);
    setFileRows([emptyRow()]);
    setRevokeEnv(false);
    setRevokeFiles(false);
    setFormError("");
  };
  const items = servers.data?.items ?? [];
  const save = useMutation({
    mutationFn: (body: { id?: string; write: McpServerWrite }) =>
      body.id ? api.updateMcpServer(body.id, body.write) : api.createMcpServer(body.write),
    onSuccess: () => {
      resetForm();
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
  const connectOAuth = useMutation({
    mutationFn: (server: McpServer) => api.beginMcpOAuth(server.id, {
      authorizeUrl, tokenUrl, clientId, scopes: scopes || undefined,
      mode: injectMode, target: injectTarget, expectedResourceVersion: server.resourceVersion,
    }),
    onSuccess: (started) => {
      setOauthLogin(started.loginId);
      setOauthLink(started.authorizeUrl);
    },
  });
  const finishOAuth = useMutation({
    mutationFn: (server: McpServer) => api.completeMcpOAuth(server.id, oauthLogin, oauthCode),
    onSuccess: () => {
      setOauthCode("");
      setOauthLink("");
      return cache.invalidateQueries({ queryKey: ["mcp-servers"] });
    },
  });
  const disconnectOAuth = useMutation({
    mutationFn: (server: McpServer) => api.disconnectMcpOAuth(server.id, server.resourceVersion),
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

  const filled = (rows: SecretRow[]) => {
    const out: Record<string, string> = {};
    for (const row of rows) {
      if (row.key && row.value) out[row.key] = row.value;
    }
    return out;
  };
  const submit = () => {
    const env = filled(envRows);
    const files = filled(fileRows);
    const savedEnv = editing?.envKeys.length ?? 0;
    const savedFiles = editing?.filePaths.length ?? 0;
    if ((savedEnv > 0 && !revokeEnv && Object.keys(env).length > 0) || (savedFiles > 0 && !revokeFiles && Object.keys(files).length > 0)) {
      setFormError("Revoke the saved secrets before replacing them.");
      return;
    }
    setFormError("");
    const replaceEnv = revokeEnv || (!editing && Object.keys(env).length > 0) || (savedEnv === 0 && Object.keys(env).length > 0);
    const replaceFiles = revokeFiles || (!editing && Object.keys(files).length > 0) || (savedFiles === 0 && Object.keys(files).length > 0);
    const write: McpServerWrite = {
      name: editing ? undefined : name,
      image,
      idleTimeoutSeconds: Number(idle),
      ...(replaceEnv ? { env, replaceEnv: true } : {}),
      ...(replaceFiles ? { files, replaceFiles: true } : {}),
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
                <p>{oauthLabel(server)}</p>
                <div className="connection-actions">
                  <button type="button" onClick={() => setOauthFor(oauthFor === server.id ? null : server.id)}>OAuth</button>
                  {server.oauthStatus !== "disconnected" && (
                    <button type="button" onClick={() => disconnectOAuth.mutate(server)}>Disconnect OAuth</button>
                  )}
                  <button type="button" onClick={() => { setEditing(server); setName(server.name); setImage(server.image); setIdle(String(server.idleTimeoutSeconds)); }}>Edit</button>
                  <button type="button" onClick={() => probe.mutate(server)}>Refresh tools</button>
                  <button type="button" onClick={() => probe.mutate({ ...server, refresh: true })}>Re-resolve image</button>
                  {server.status === "warm" && <button type="button" onClick={() => stop.mutate(server)}>Stop now</button>}
                  <button type="button" onClick={() => setOpenTools(openTools === server.id ? null : server.id)}>Policies</button>
                  <button type="button" onClick={() => remove.mutate(server)}>Delete</button>
                </div>
                {oauthFor === server.id && (
                  <form onSubmit={(event) => { event.preventDefault(); connectOAuth.mutate(server); }}>
                    <label>Authorize URL<input aria-label={`${server.name} authorize url`} value={authorizeUrl} onChange={(event) => setAuthorizeUrl(event.target.value)} /></label>
                    <label>Token URL<input aria-label={`${server.name} token url`} value={tokenUrl} onChange={(event) => setTokenUrl(event.target.value)} /></label>
                    <label>Client id<input aria-label={`${server.name} client id`} value={clientId} onChange={(event) => setClientId(event.target.value)} /></label>
                    <label>Scopes<input aria-label={`${server.name} scopes`} value={scopes} onChange={(event) => setScopes(event.target.value)} /></label>
                    <label>Inject
                      <select aria-label={`${server.name} inject mode`} value={injectMode} onChange={(event) => setInjectMode(event.target.value as "env" | "file")}>
                        <option value="env">Env</option>
                        <option value="file">File</option>
                      </select>
                    </label>
                    <label>Target<input aria-label={`${server.name} inject target`} value={injectTarget} onChange={(event) => setInjectTarget(event.target.value)} /></label>
                    <button type="submit">Connect OAuth</button>
                    {connectOAuth.isError && <p role="alert">{normalizeAPIError(connectOAuth.error).message}</p>}
                    {finishOAuth.isError && <p role="alert">{normalizeAPIError(finishOAuth.error).message}</p>}
                    {oauthLink && <p>Open <a href={oauthLink} target="_blank" rel="noopener noreferrer">{oauthLink}</a></p>}
                    <label>Code<input aria-label={`${server.name} oauth code`} type="password" value={oauthCode} autoComplete="off" onChange={(event) => setOauthCode(event.target.value)} /></label>
                    <button type="button" onClick={() => finishOAuth.mutate(server)}>Finish OAuth</button>
                  </form>
                )}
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
        <fieldset>
          <legend>Env secrets</legend>
          {editing && editing.envKeys.length > 0 && (
            <p>
              Saved: {editing.envKeys.join(", ")}
              <button type="button" onClick={() => setRevokeEnv(true)}>Revoke saved env secrets</button>
              {revokeEnv && <span> Will replace saved env secrets on save.</span>}
            </p>
          )}
          {envRows.map((row, index) => (
            <div key={index}>
              <label>Env secret name<input aria-label={`env name ${index + 1}`} value={row.key} autoComplete="off" onChange={(event) => setEnvRows(envRows.map((item, i) => i === index ? { ...item, key: event.target.value } : item))} /></label>
              <label>Env secret value<input aria-label={`env value ${index + 1}`} type="password" value={row.value} autoComplete="off" onChange={(event) => setEnvRows(envRows.map((item, i) => i === index ? { ...item, value: event.target.value } : item))} /></label>
            </div>
          ))}
          <button type="button" onClick={() => setEnvRows([...envRows, emptyRow()])}>Add env secret</button>
        </fieldset>
        <fieldset>
          <legend>File secrets</legend>
          {editing && editing.filePaths.length > 0 && (
            <p>
              Saved: {editing.filePaths.join(", ")}
              <button type="button" onClick={() => setRevokeFiles(true)}>Revoke saved file secrets</button>
              {revokeFiles && <span> Will replace saved file secrets on save.</span>}
            </p>
          )}
          {fileRows.map((row, index) => (
            <div key={index}>
              <label>Mount path<input aria-label={`file path ${index + 1}`} value={row.key} placeholder="/secrets/token" onChange={(event) => setFileRows(fileRows.map((item, i) => i === index ? { ...item, key: event.target.value } : item))} /></label>
              <label>File secret<input aria-label={`file value ${index + 1}`} type="password" value={row.value} autoComplete="off" onChange={(event) => setFileRows(fileRows.map((item, i) => i === index ? { ...item, value: event.target.value } : item))} /></label>
            </div>
          ))}
          <button type="button" onClick={() => setFileRows([...fileRows, emptyRow()])}>Add file secret</button>
        </fieldset>
        <button type="submit">{editing ? "Save" : "Add"}</button>
        {editing && <button type="button" onClick={resetForm}>Cancel</button>}
        {formError && <p role="alert">{formError}</p>}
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
