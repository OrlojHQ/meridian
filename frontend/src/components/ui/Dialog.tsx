import type { ReactNode } from "react";

import { CloseIcon } from "./Icons";
import { containTab, useModalFocus } from "./focus";

export function Dialog({
  labelledBy,
  eyebrow,
  title,
  closeLabel,
  onClose,
  busy = false,
  className,
  children,
}: {
  labelledBy: string;
  eyebrow?: string;
  title: string;
  closeLabel: string;
  onClose: () => void;
  busy?: boolean;
  className?: string;
  children: ReactNode;
}) {
  const dialog = useModalFocus(() => { if (!busy) onClose(); });
  return (
    <div
      className="dialog-backdrop"
      onMouseDown={() => {
        if (!busy) onClose();
      }}
    >
      <section
        ref={dialog}
        tabIndex={-1}
        onKeyDown={containTab}
        className={["launch-dialog", "ui-dialog", className].filter(Boolean).join(" ")}
        role="dialog"
        aria-modal="true"
        aria-labelledby={labelledBy}
        onMouseDown={(event) => event.stopPropagation()}
      >
        <header className="dialog-header">
          <div>
            {eyebrow ? <p className="eyebrow">{eyebrow}</p> : null}
            <h1 id={labelledBy}>{title}</h1>
          </div>
          <button
            type="button"
            className="icon-button"
            aria-label={closeLabel}
            disabled={busy}
            onClick={onClose}
          >
            <CloseIcon />
          </button>
        </header>
        <div className="dialog-body">{children}</div>
      </section>
    </div>
  );
}
