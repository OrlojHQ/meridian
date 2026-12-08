import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState, type FormEvent } from "react";

import { api, normalizeAPIError } from "../api/client";
import type { CreateProjectServiceRequest, ProjectService, ServicePreset } from "../api/generated/types.gen";
import { queries } from "../api/queries";
import { Badge } from "./ui/Badge";

const PRESET_CARDS: Array<{
  preset: Exclude<ServicePreset, "custom">;
  label: string;
  image: string;
  port: number;
  envPreview: string[];
}> = [
  {
    preset: "postgres",
    label: "+ Add Postgres",
    image: "postgres:16-alpine",
    port: 5432,
    envPreview: ["DATABASE_URL", "PGHOST", "PGPORT", "PGUSER", "PGPASSWORD", "PGDATABASE"],
  },
  {
    preset: "redis",
    label: "+ Add Redis",
    image: "redis:7-alpine",
    port: 6379,
    envPreview: ["REDIS_URL", "REDIS_HOST", "REDIS_PORT"],
  },
  {
    preset: "minio",
    label: "+ Add MinIO",
    image: "minio/minio",
    port: 9000,
    envPreview: ["S3_ENDPOINT", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"],
  },
];

function shortDigest(resolved: string): string {
  const idx = resolved.indexOf("@sha256:");
  if (idx < 0) return resolved;
  return `${resolved.slice(0, idx)}@sha256:${resolved.slice(idx + 8, idx + 20)}…`;
}

export function ProjectServices({ projectId }: { projectId: string }) {
  const services = useQuery(queries.projectServices(projectId));
  const cache = useQueryClient();
  const [error, setError] = useState("");
  const [showCustom, setShowCustom] = useState(false);
  const [customName, setCustomName] = useState("");
  const [customImage, setCustomImage] = useState("");
  const [customPort, setCustomPort] = useState("8080");
  const [customMem, setCustomMem] = useState("512");
  const [customEnvUrl, setCustomEnvUrl] = useState("");
  const [editingSqlId, setEditingSqlId] = useState<string | null>(null);
  const [sqlDraft, setSqlDraft] = useState("");

  const invalidate = () => cache.invalidateQueries({ queryKey: ["project-services", projectId] });

  const create = useMutation({
    mutationFn: (body: CreateProjectServiceRequest) => api.createProjectService(projectId, body),
    onSuccess: () => {
      setError("");
      setShowCustom(false);
      setCustomName("");
      setCustomImage("");
      setCustomPort("8080");
      setCustomMem("512");
      setCustomEnvUrl("");
      void invalidate();
    },
    onError: (cause) => setError(normalizeAPIError(cause).message),
  });

  const update = useMutation({
    mutationFn: ({ service, enabled, initSql }: { service: ProjectService; enabled?: boolean; initSql?: string }) =>
      api.updateProjectService(projectId, service.id, {
        ...(enabled === undefined ? {} : { enabled }),
        ...(initSql === undefined ? {} : { initSql }),
        expectedResourceVersion: service.resourceVersion,
      }),
    onSuccess: () => {
      setError("");
      setEditingSqlId(null);
      void invalidate();
    },
    onError: (cause) => setError(normalizeAPIError(cause).message),
  });

  const remove = useMutation({
    mutationFn: (service: ProjectService) =>
      api.deleteProjectService(projectId, service.id, service.resourceVersion),
    onSuccess: () => {
      setError("");
      void invalidate();
    },
    onError: (cause) => setError(normalizeAPIError(cause).message),
  });

  function submitCustom(event: FormEvent) {
    event.preventDefault();
    const portNum = Number.parseInt(customPort, 10);
    const memNum = Number.parseInt(customMem, 10);
    if (!customName.trim() || !customImage.trim()) {
      setError("Name and image reference are required.");
      return;
    }
    if (!Number.isFinite(portNum) || portNum < 1024 || portNum > 65535 || portNum === 7777 || portNum === 7778) {
      setError("Port must be between 1024 and 65535 and cannot be 7777 or 7778.");
      return;
    }
    const capsuleEnv: Record<string, string> = {};
    if (customEnvUrl.trim()) {
      const separator = customEnvUrl.indexOf("=");
      const key = separator < 0 ? "" : customEnvUrl.slice(0, separator).trim();
      if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(key)) {
        setError("Capsule env template must be KEY=VALUE, for example MY_SVC_URL=http://<host>:<port>.");
        return;
      }
      capsuleEnv[key] = customEnvUrl.slice(separator + 1).trim();
    }
    create.mutate({
      preset: "custom",
      name: customName.trim().toLowerCase(),
      image: customImage.trim(),
      port: portNum,
      memoryMb: Number.isFinite(memNum) ? memNum : 512,
      ...(Object.keys(capsuleEnv).length > 0 ? { capsuleEnv } : {}),
    });
  }

  const items = services.data?.items ?? [];
  const existingNames = new Set(items.map((item) => item.name));

  return (
    <section className="project-services" aria-label="Companion services">
      <h3>Companion services</h3>
      <p>
        Ephemeral backing services boot alongside each Capsule with zero Docker socket and tear down automatically
        when paused or deleted.
      </p>
      <div className="service-preset-actions" style={{ display: "flex", flexWrap: "wrap", gap: "0.5rem", marginBottom: "0.75rem" }}>
        {PRESET_CARDS.map((card) => (
          <button
            key={card.preset}
            type="button"
            disabled={create.isPending || existingNames.has(card.preset)}
            onClick={() => create.mutate({ preset: card.preset })}
          >
            {card.label}
          </button>
        ))}
        <button
          type="button"
          disabled={create.isPending}
          onClick={() => setShowCustom((open) => !open)}
        >
          + Custom image
        </button>
      </div>

      {error && (
        <p className="inline-error" role="alert">
          {error}
        </p>
      )}

      {showCustom && (
        <form onSubmit={submitCustom} className="custom-service-form" style={{ display: "grid", gap: "0.5rem", marginBottom: "0.75rem", padding: "0.75rem", border: "1px solid var(--border, #333)", borderRadius: "6px" }}>
          <label>
            Service name
            <input
              type="text"
              value={customName}
              placeholder="mailpit"
              onChange={(event) => setCustomName(event.target.value)}
              required
            />
          </label>
          <label>
            Image reference (auto-pinned to digest)
            <input
              type="text"
              value={customImage}
              placeholder="axllent/mailpit:v1.20"
              onChange={(event) => setCustomImage(event.target.value)}
              required
            />
          </label>
          <div style={{ display: "flex", gap: "0.5rem" }}>
            <label>
              TCP port
              <input
                type="number"
                min={1024}
                max={65535}
                value={customPort}
                onChange={(event) => setCustomPort(event.target.value)}
                required
              />
            </label>
            <label>
              Memory (MiB)
              <input
                type="number"
                min={64}
                max={2048}
                value={customMem}
                onChange={(event) => setCustomMem(event.target.value)}
              />
            </label>
          </div>
          <label>
            Optional Capsule env template
            <input
              type="text"
              value={customEnvUrl}
              placeholder="MY_SVC_URL=http://<host>:<port>"
              onChange={(event) => setCustomEnvUrl(event.target.value)}
            />
          </label>
          <div style={{ display: "flex", gap: "0.5rem" }}>
            <button type="submit" className="primary-button" disabled={create.isPending}>
              {create.isPending ? "Pinning image…" : "Add custom service"}
            </button>
            <button type="button" onClick={() => setShowCustom(false)}>
              Cancel
            </button>
          </div>
        </form>
      )}

      {services.isPending ? (
        <p role="status">Loading services…</p>
      ) : services.isError ? (
        <p className="inline-error" role="alert">
          {normalizeAPIError(services.error).message}
        </p>
      ) : items.length === 0 ? (
        <p className="muted-copy">No companion services configured for this Project yet.</p>
      ) : (
        <ul className="project-services-list" style={{ listStyle: "none", padding: 0, display: "grid", gap: "0.5rem" }}>
          {items.map((service) => (
            <li
              key={service.id}
              style={{ padding: "0.75rem", border: "1px solid var(--border, #333)", borderRadius: "6px" }}
            >
              <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center", gap: "0.5rem" }}>
                <div>
                  <strong>{service.name}</strong>{" "}
                  <Badge>{service.preset}</Badge>{" "}
                  <span className="mono">:{service.port}</span> · {service.memoryMb} MiB
                </div>
                <div style={{ display: "flex", gap: "0.5rem", alignItems: "center" }}>
                  <label className="checkbox-label">
                    <input
                      type="checkbox"
                      checked={service.enabled}
                      disabled={update.isPending}
                      onChange={(event) => update.mutate({ service, enabled: event.target.checked })}
                    />
                    Enabled
                  </label>
                  {service.preset === "postgres" && (
                    <button
                      type="button"
                      onClick={() => {
                        setEditingSqlId(editingSqlId === service.id ? null : service.id);
                        setSqlDraft(service.initSql ?? "");
                      }}
                    >
                      Init SQL
                    </button>
                  )}
                  <button
                    type="button"
                    className="danger"
                    disabled={remove.isPending}
                    onClick={() => remove.mutate(service)}
                  >
                    Remove
                  </button>
                </div>
              </div>
              <div className="mono" style={{ fontSize: "0.85em", opacity: 0.8, marginTop: "0.25rem" }}>
                {shortDigest(service.resolvedImage)}
              </div>
              {(service.injectedEnvVars?.length ?? 0) > 0 && (
                <div style={{ marginTop: "0.35rem", display: "flex", flexWrap: "wrap", gap: "0.25rem" }}>
                  {service.injectedEnvVars!.map((envName) => (
                    <code key={envName}>{envName}</code>
                  ))}
                </div>
              )}
              {editingSqlId === service.id && (
                <div style={{ marginTop: "0.5rem", display: "grid", gap: "0.35rem" }}>
                  <label>
                    Postgres init SQL (runs once on fresh container start)
                    <textarea
                      rows={4}
                      value={sqlDraft}
                      onChange={(event) => setSqlDraft(event.target.value)}
                      placeholder="CREATE EXTENSION IF NOT EXISTS pgcrypto;"
                    />
                  </label>
                  <div style={{ display: "flex", gap: "0.5rem" }}>
                    <button
                      type="button"
                      className="primary-button"
                      disabled={update.isPending}
                      onClick={() => update.mutate({ service, initSql: sqlDraft })}
                    >
                      Save SQL
                    </button>
                    <button type="button" onClick={() => setEditingSqlId(null)}>
                      Cancel
                    </button>
                  </div>
                </div>
              )}
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}

export function CapsuleServicesList({
  capsuleId,
  ready = false,
}: {
  capsuleId: string;
  ready?: boolean;
}) {
  const services = useQuery(queries.capsuleServices(capsuleId));
  const cache = useQueryClient();
  const [error, setError] = useState("");
  const reset = useMutation({
    mutationFn: (name: string) => api.resetCapsuleService(capsuleId, name),
    onSuccess: () => setError(""),
    onError: (cause) => setError(normalizeAPIError(cause).message),
    // A failed reset records the service as failed; show that state too.
    onSettled: () => cache.invalidateQueries({ queryKey: ["capsule-services", capsuleId] }),
  });
  const items = services.data?.items ?? [];
  if (services.isError) {
    return (
      <section className="capsule-services" aria-label="Companion services">
        <h3>Companion services</h3>
        <p className="inline-error" role="alert">
          {normalizeAPIError(services.error).message}
        </p>
      </section>
    );
  }
  if (items.length === 0) return null;
  return (
    <section className="capsule-services" aria-label="Companion services">
      <h3>Companion services</h3>
      {!ready && <p className="muted-copy">Services can be reset while the Capsule is Ready.</p>}
      {error && (
        <p className="inline-error" role="alert">
          {error}
        </p>
      )}
      <ul className="context-resource-list">
        {items.map((svc) => (
          <li key={svc.name} style={{ display: "flex", justifyContent: "space-between", alignItems: "center", gap: "0.5rem" }}>
            <div>
              <strong>{svc.name}</strong>{" "}
              <Badge>{svc.state}</Badge>{" "}
              <span className="mono">:{svc.port}</span>
              {svc.failureMessage && (
                <p className="inline-error" style={{ margin: "0.2rem 0 0" }}>
                  {svc.failureMessage}
                </p>
              )}
            </div>
            <button
              type="button"
              disabled={!ready || reset.isPending}
              onClick={() => reset.mutate(svc.name)}
            >
              {reset.isPending && reset.variables === svc.name ? "Resetting…" : "Reset"}
            </button>
          </li>
        ))}
      </ul>
    </section>
  );
}
