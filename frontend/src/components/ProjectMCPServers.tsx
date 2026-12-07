import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";

import { api } from "../api/client";
import { useMcpServers } from "./MCPServers";

export function ProjectMCPServers({ projectId }: { projectId: string }) {
  const servers = useMcpServers();
  const bindings = useQuery({
    queryKey: ["project-mcp-servers", projectId],
    queryFn: ({ signal }) => api.projectMcpServers(projectId, signal),
  });
  const cache = useQueryClient();
  const save = useMutation({
    mutationFn: (serverIds: string[]) =>
      api.putProjectMcpServers(projectId, serverIds.map((serverId) => ({ serverId }))),
    onSuccess: () => cache.invalidateQueries({ queryKey: ["project-mcp-servers", projectId] }),
  });
  const selected = new Set((bindings.data?.items ?? []).map((item) => item.serverId));
  const items = servers.data?.items ?? [];
  const toggle = (id: string) => {
    const next = new Set(selected);
    if (next.has(id)) next.delete(id);
    else next.add(id);
    save.mutate([...next]);
  };
  return (
    <section className="project-mcp-servers" aria-label="Project MCP servers">
      <h3>MCP servers</h3>
      <p>Applies to future Capsules.</p>
      {items.length === 0 ? <p>No Station MCP servers yet.</p> : (
        <ul>
          {items.map((server) => (
            <li key={server.id}>
              <label>
                <input type="checkbox" checked={selected.has(server.id)} onChange={() => toggle(server.id)} />
                {server.name}
              </label>
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}
