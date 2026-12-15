import { useEffect, useState } from "react";

import { CopyIcon } from "./Icons";

// Copies a short value, such as a path or a command, and says whether it
// worked. Clipboard access can be refused on plain-HTTP remote pages, so the
// value must also stay visible for manual selection.
export function CopyButton({ text, label }: { text: string; label: string }) {
  const [state, setState] = useState<"idle" | "copied" | "failed">("idle");
  useEffect(() => {
    if (state !== "copied") return;
    const timer = window.setTimeout(() => setState("idle"), 1600);
    return () => window.clearTimeout(timer);
  }, [state]);
  async function copy() {
    try {
      await navigator.clipboard.writeText(text);
      setState("copied");
    } catch {
      setState("failed");
    }
  }
  return (
    <>
      <button
        type="button"
        className={`copy-button${state === "copied" ? " is-copied" : ""}`}
        onClick={() => void copy()}
        aria-label={`${label}: ${text}`}
      >
        <span className="copy-button-icons" aria-hidden="true">
          <CopyIcon className="copy-button-glyph copy-button-copy" />
          <svg className="copy-button-glyph copy-button-check" viewBox="0 0 16 16" fill="none">
            <path
              pathLength="1"
              d="m3.2 8.2 3 3.1 6.6-7"
              stroke="currentColor"
              strokeWidth="1.7"
              strokeLinecap="round"
              strokeLinejoin="round"
            />
          </svg>
        </span>
        {state === "copied" ? "Copied" : "Copy"}
      </button>
      {state === "copied" && (
        <span className="sr-only" role="status">
          Copied
        </span>
      )}
      {state === "failed" && (
        <span className="copy-button-status" role="status">
          The browser did not allow clipboard access. Select the text instead.
        </span>
      )}
    </>
  );
}
