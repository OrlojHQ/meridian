import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";

import { api, normalizeAPIError } from "../api/client";
import type { CapsuleMediaArtifact } from "../api/generated/types.gen";
import { queries } from "../api/queries";
import { Badge } from "./ui/Badge";

function formatDuration(durationMs?: number) {
  if (!durationMs || durationMs <= 0) return "";
  const totalSec = Math.max(1, Math.round(durationMs / 1000));
  const m = Math.floor(totalSec / 60);
  const s = totalSec % 60;
  return `${m}:${String(s).padStart(2, "0")}`;
}

function formatBytes(size: number) {
  if (size < 1024) return `${size} B`;
  if (size < 1024 * 1024) return `${(size / 1024).toFixed(1)} KB`;
  return `${(size / (1024 * 1024)).toFixed(1)} MB`;
}

function formatTime(iso: string) {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
}

export function ProofOfWorkGallery({
  capsuleId,
  compact = false,
  collapsible = false,
}: {
  capsuleId: string;
  compact?: boolean;
  collapsible?: boolean;
}) {
  const queryClient = useQueryClient();
  const media = useQuery(queries.capsuleMedia(capsuleId));
  const [expanded, setExpanded] = useState(!collapsible);
  const [lightbox, setLightbox] = useState<CapsuleMediaArtifact | null>(null);
  const [copiedId, setCopiedId] = useState<string | null>(null);

  const remove = useMutation({
    mutationFn: (mediaId: string) => api.deleteCapsuleMedia(capsuleId, mediaId),
    onSuccess: (_data, mediaId) => {
      if (lightbox?.id === mediaId) setLightbox(null);
      void queryClient.invalidateQueries({ queryKey: ["capsule-media", capsuleId] });
    },
  });

  useEffect(() => {
    if (!lightbox) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.key === "Escape") setLightbox(null);
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [lightbox]);

  if (media.isPending || media.isError) return null;
  const items = media.data.items;
  if (items.length === 0) return null;

  const copySummary = async (item: CapsuleMediaArtifact) => {
    const label = [
      item.kind === "recording" ? "Recording" : "Screenshot",
      item.caption || item.urlPath || item.id,
      item.durationMs ? `(${formatDuration(item.durationMs)})` : "",
    ]
      .filter(Boolean)
      .join(" — ");
    try {
      await navigator.clipboard.writeText(label);
      setCopiedId(item.id);
      window.setTimeout(() => setCopiedId((prev) => (prev === item.id ? null : prev)), 1500);
    } catch {
      // Clipboard may be unavailable in non-secure contexts.
    }
  };

  return (
    <section
      className={`pow-gallery${compact ? " pow-gallery-compact" : ""}`}
      aria-label="Proof-of-work captures"
    >
      <div className="pow-gallery-header">
        <strong>
          Proof of work <Badge>{items.length}</Badge>
        </strong>
        {collapsible && (
          <button
            type="button"
            className="text-button"
            aria-expanded={expanded}
            onClick={() => setExpanded((v) => !v)}
          >
            {expanded ? "Hide" : "Show"}
          </button>
        )}
      </div>

      {remove.isError && (
        <p className="inline-error" role="alert">
          {normalizeAPIError(remove.error).message}
        </p>
      )}

      {expanded && (
        <ul className="pow-gallery-grid">
          {items.map((item) => {
            const ext =
              item.mediaType === "video/webm"
                ? "webm"
                : item.mediaType === "image/webp"
                  ? "webp"
                  : "png";
            const downloadName = `${item.id}.${ext}`;
            return (
              <li key={item.id} className="pow-card">
                <div className="pow-card-media">
                  {item.kind === "recording" ? (
                    <video
                      src={item.contentUrl}
                      controls
                      preload="metadata"
                      playsInline
                      className="pow-video"
                      aria-label={item.caption || "Recorded proof-of-work clip"}
                    />
                  ) : (
                    <button
                      type="button"
                      className="pow-thumb-button"
                      onClick={() => setLightbox(item)}
                      aria-label={`Inspect screenshot ${item.caption || item.id}`}
                    >
                      <img
                        src={item.contentUrl}
                        alt={item.caption || `Screenshot ${item.urlPath || item.id}`}
                        loading="lazy"
                        className="pow-thumb"
                      />
                    </button>
                  )}
                </div>

                <div className="pow-card-meta">
                  <div className="pow-card-badges">
                    <Badge>{item.createdBy === "agent" ? "Agent" : "You"}</Badge>
                    {item.kind === "recording" && item.durationMs ? (
                      <span className="pow-duration">{formatDuration(item.durationMs)}</span>
                    ) : null}
                    <span className="pow-time">{formatTime(item.createdAt)}</span>
                    <span className="pow-size">{formatBytes(item.sizeBytes)}</span>
                  </div>
                  {item.caption && <p className="pow-caption">{item.caption}</p>}
                  {item.urlPath && <p className="pow-path mono">{item.urlPath}</p>}
                  <div className="pow-card-actions">
                    <button
                      type="button"
                      className="text-button"
                      onClick={() => void copySummary(item)}
                    >
                      {copiedId === item.id ? "Copied" : "Copy"}
                    </button>
                    <a
                      className="text-button"
                      href={item.contentUrl}
                      download={downloadName}
                    >
                      Download
                    </a>
                    <button
                      type="button"
                      className="text-button danger"
                      disabled={remove.isPending}
                      onClick={() => remove.mutate(item.id)}
                    >
                      Delete
                    </button>
                  </div>
                </div>
              </li>
            );
          })}
        </ul>
      )}

      {lightbox && (
        <div
          className="pow-lightbox-backdrop"
          role="dialog"
          aria-modal="true"
          aria-label={lightbox.caption || "Screenshot preview"}
          onClick={() => setLightbox(null)}
        >
          <div className="pow-lightbox-content" onClick={(e) => e.stopPropagation()}>
            <div className="pow-lightbox-header">
              <span>
                <strong>{lightbox.caption || "Screenshot"}</strong>
                {lightbox.urlPath ? <span className="mono"> · {lightbox.urlPath}</span> : null}
              </span>
              <button
                type="button"
                className="text-button"
                onClick={() => setLightbox(null)}
              >
                Close
              </button>
            </div>
            <img
              src={lightbox.contentUrl}
              alt={lightbox.caption || "Full-size screenshot"}
              className="pow-lightbox-image"
            />
          </div>
        </div>
      )}
    </section>
  );
}
