import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";

import { api } from "../api/client";
import { queries } from "../api/queries";
import { useMcpServers } from "./MCPServers";

export function ProjectMCPServers({ projectId }: { projectId: string }) {
  const servers = useMcpServers();
  const bindings = useQuery(queries.projectMcpServers(projectId));
  const project = useQuery({
    queryKey: ["project", projectId],
    queryFn: ({ signal }) => api.project(projectId, signal),
  });
  const cache = useQueryClient();
  const lazy = useMutation({
    mutationFn: (enabled: boolean) => api.setProjectLazyNpx(projectId, enabled, project.data?.resourceVersion ?? 0),
    onSuccess: () => {
      void cache.invalidateQueries({ queryKey: ["project", projectId] });
      void cache.invalidateQueries({ queryKey: ["projects"] });
    },
  });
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
      <label>
        <input
          type="checkbox"
          checked={Boolean(project.data?.lazyNpxMcp)}
          onChange={(event) => lazy.mutate(event.target.checked)}
        />
        Lazy local npx servers
      </label>
      <p>Imported npx servers without credentials answer tool lists from a cache and start on the first call.</p>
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
