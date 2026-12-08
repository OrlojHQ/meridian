import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";

import { api, normalizeAPIError } from "../api/client";
import { queries } from "../api/queries";
import { Badge } from "./ui/Badge";

export function ProjectScreenSettings({ projectId }: { projectId: string }) {
  const queryClient = useQueryClient();
  const capabilities = useQuery(queries.capabilities());
  const screen = useQuery(queries.projectScreen(projectId));

  const save = useMutation({
    mutationFn: (next: { enabled: boolean; egress: "public" | "capsule_only" }) => {
      if (!screen.data) throw new Error("Screen settings are still loading");
      return api.updateProjectScreen(projectId, {
        enabled: next.enabled,
        egress: next.egress,
        expectedResourceVersion: screen.data.resourceVersion,
      });
    },
    onSuccess: (updated) => {
      queryClient.setQueryData(["project-screen", projectId], updated);
      void queryClient.invalidateQueries({ queryKey: ["projects"] });
    },
    // A conflict or failure leaves the cached version stale; refetch either way.
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: ["project-screen", projectId] });
      void queryClient.invalidateQueries({ queryKey: ["capsule-screen"] });
    },
  });

  if (screen.isPending) {
    return (
      <section className="settings-section" aria-label="Browser Screen">
        <h2>Browser Screen</h2>
        <p role="status">Loading browser screen settings…</p>
      </section>
    );
  }
  if (screen.isError) {
    return (
      <section className="settings-section" aria-label="Browser Screen">
        <h2>Browser Screen</h2>
        <p className="launch-hint">
          {normalizeAPIError(screen.error).message}
        </p>
      </section>
    );
  }

  const stationAvailable = capabilities.data?.screen === true;
  const enabled = screen.data.enabled;
  const egress = screen.data.egress;

  return (
    <section className="settings-section" aria-label="Browser Screen">
      <div className="section-header-row">
        <div>
          <h2>
            Browser Screen{" "}
            <Badge>{enabled ? "Enabled" : "Off"}</Badge>
          </h2>
          <p className="launch-hint">
            Give Capsules in this Project an isolated, scale-to-zero Chromium screen with live
            Watch / Take Over streaming and proof-of-work screenshots or WebM clips.
          </p>
        </div>
      </div>

      {!stationAvailable && (
        <p className="launch-hint" role="note">
          This Station is running without <code>--screen-image</code>. Settings saved here will
          activate once a screen image is configured on <code>meridiand</code>.
        </p>
      )}

      <div className="screen-settings-controls">
        <label className="check-label">
          <input
            type="checkbox"
            checked={enabled}
            disabled={save.isPending}
            onChange={(event) =>
              save.mutate({ enabled: event.target.checked, egress })
            }
          />
          <span>Enable ephemeral Browser Screen and <code>meridian-browser</code> MCP tool</span>
        </label>

        <fieldset className="screen-egress-fieldset" disabled={save.isPending || !enabled}>
          <legend>Browser network egress</legend>
          <label className="radio-label">
            <input
              type="radio"
              name={`screen-egress-${projectId}`}
              value="public"
              checked={egress === "public"}
              onChange={() => save.mutate({ enabled, egress: "public" })}
            />
            <span>
              <strong>Public web (SSRF-guarded, default)</strong> — reaches Capsule preview ports
              plus public sites; loopback, LAN, and cloud metadata IPs are blocked.
            </span>
          </label>
          <label className="radio-label">
            <input
              type="radio"
              name={`screen-egress-${projectId}`}
              value="capsule_only"
              checked={egress === "capsule_only"}
              onChange={() => save.mutate({ enabled, egress: "capsule_only" })}
            />
            <span>
              <strong>Capsule preview only</strong> — strictly offline except for the Capsule&apos;s
              own discovered preview ports.
            </span>
          </label>
        </fieldset>
      </div>

      {save.isError && (
        <p className="inline-error" role="alert">
          {normalizeAPIError(save.error).message}
        </p>
      )}
    </section>
  );
}
