import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";

import { api, normalizeAPIError } from "../api/client";
import type { CapsuleMediaArtifact } from "../api/generated/types.gen";
import { queries } from "../api/queries";
import { safeInline } from "./threadText";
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

// mediaContentURL returns an item's content URL only when it is this
// Station's own endpoint for that item, so a tampered list cannot point an
// <img>, <video>, or download link anywhere else.
export function mediaContentURL(capsuleId: string, item: CapsuleMediaArtifact): string | null {
  try {
    const base = new URL(api.baseUrl);
    const target = new URL(item.contentUrl, base);
    const expected = `/capsules/${encodeURIComponent(capsuleId)}/media/${encodeURIComponent(item.id)}`;
    if (target.origin !== base.origin || target.pathname !== expected || target.search !== "" || target.hash !== "") {
      return null;
    }
    return target.toString();
  } catch {
    return null;
  }
}

type GalleryItem = CapsuleMediaArtifact & { src: string; safeCaption: string; safeUrlPath: string };

export function ProofOfWorkGallery({
  capsuleId,
  compact = false,
  collapsible = false,
  live = false,
}: {
  capsuleId: string;
  compact?: boolean;
  collapsible?: boolean;
  live?: boolean;
}) {
  const queryClient = useQueryClient();
  const media = useQuery(queries.capsuleMedia(capsuleId, live));
  const [expanded, setExpanded] = useState(!collapsible);
  const [lightbox, setLightbox] = useState<GalleryItem | null>(null);
  const [copiedId, setCopiedId] = useState<string | null>(null);
  const opener = useRef<HTMLElement | null>(null);
  const closeButton = useRef<HTMLButtonElement | null>(null);

  const remove = useMutation({
    mutationFn: (mediaId: string) => api.deleteCapsuleMedia(capsuleId, mediaId),
    onSuccess: (_data, mediaId) => {
      if (lightbox?.id === mediaId) setLightbox(null);
      void queryClient.invalidateQueries({ queryKey: ["capsule-media", capsuleId] });
    },
  });

  const closeLightbox = () => {
    setLightbox(null);
    opener.current?.focus();
    opener.current = null;
  };

  useEffect(() => {
    if (!lightbox) return;
    closeButton.current?.focus();
    const onKey = (event: KeyboardEvent) => {
      if (event.key !== "Escape") return;
      // The lightbox owns Escape while open; outer panes must not also close.
      event.stopPropagation();
      event.preventDefault();
      setLightbox(null);
      opener.current?.focus();
      opener.current = null;
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, [lightbox]);

  if (media.isPending || media.isError) return null;
  const items: GalleryItem[] = media.data.items.flatMap((item) => {
    const src = mediaContentURL(capsuleId, item);
    if (!src) return [];
    return [{ ...item, src, safeCaption: safeInline(item.caption ?? ""), safeUrlPath: safeInline(item.urlPath ?? "") }];
  });
  if (items.length === 0) return null;

  const copySummary = async (item: GalleryItem) => {
    const label = [
      item.kind === "recording" ? "Recording" : "Screenshot",
      item.safeCaption || item.safeUrlPath || item.id,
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
                      src={item.src}
                      controls
                      preload="metadata"
                      playsInline
                      className="pow-video"
                      aria-label={item.safeCaption || "Recorded proof-of-work clip"}
                    />
                  ) : (
                    <button
                      type="button"
                      className="pow-thumb-button"
                      onClick={(event) => {
                        opener.current = event.currentTarget;
                        setLightbox(item);
                      }}
                      aria-label={`Inspect screenshot ${item.safeCaption || item.id}`}
                    >
                      <img
                        src={item.src}
                        alt={item.safeCaption || `Screenshot ${item.safeUrlPath || item.id}`}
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
                  {item.safeCaption && <p className="pow-caption">{item.safeCaption}</p>}
                  {item.safeUrlPath && <p className="pow-path mono">{item.safeUrlPath}</p>}
                  <div className="pow-card-actions">
                    <button
                      type="button"
                      className="text-button"
                      onClick={() => void copySummary(item)}
                    >
                      {copiedId === item.id ? "Copied" : "Copy"}
                    </button>
                    <a className="text-button" href={item.src} download={downloadName}>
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
          aria-label={lightbox.safeCaption || "Screenshot preview"}
          onClick={closeLightbox}
        >
          <div className="pow-lightbox-content" onClick={(e) => e.stopPropagation()}>
            <div className="pow-lightbox-header">
              <span>
                <strong>{lightbox.safeCaption || "Screenshot"}</strong>
                {lightbox.safeUrlPath ? <span className="mono"> · {lightbox.safeUrlPath}</span> : null}
              </span>
              <button ref={closeButton} type="button" className="text-button" onClick={closeLightbox}>
                Close
              </button>
            </div>
            <img
              src={lightbox.src}
              alt={lightbox.safeCaption || "Full-size screenshot"}
              className="pow-lightbox-image"
            />
          </div>
        </div>
      )}
    </section>
  );
}
