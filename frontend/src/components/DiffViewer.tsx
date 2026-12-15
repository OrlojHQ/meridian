import { Fragment, type KeyboardEvent, type ReactNode, useEffect, useId, useMemo, useRef, useState } from "react";

import {
  diffStats,
  parseUnifiedDiff,
  type DiffFile,
  type DiffLine,
  type DiffStats,
} from "./diffParser";
import { AddCommentForm, ReviewCommentCard } from "./ReviewComments";
import { ChevronIcon } from "./ui/Icons";
import { usePrefersReducedMotion } from "./ui/loading";
import { SmoothDisclosure } from "./ui/motion";
import {
  anchorLabel,
  commentsByRow,
  MAX_REVIEW_COMMENTS,
  reviewAnchor,
  type ReviewCommentsController,
} from "./reviewBatch";
import {
  type HighlightToken,
  languageForPath,
  syntaxHighlighter,
  SyntaxTokenLine,
} from "./SyntaxCode";
import { useDarkTheme } from "./ui/theme";

export { diffStats, parseUnifiedDiff, type DiffFile, type DiffLine, type DiffStats };

function moveCommentFocus(
  event: KeyboardEvent<HTMLButtonElement>,
  lines: number[],
  lineIndex: number,
  buttonId: (index: number) => string,
) {
  if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
  let target: number | undefined;
  switch (event.key) {
    case "ArrowUp":
      target = lines[lines.indexOf(lineIndex) - 1];
      break;
    case "ArrowDown":
      target = lines[lines.indexOf(lineIndex) + 1];
      break;
    case "Home":
      target = lines[0];
      break;
    case "End":
      target = lines.at(-1);
      break;
    default:
      return;
  }
  event.preventDefault();
  if (target !== undefined) {
    const button = document.getElementById(buttonId(target));
    button?.focus();
    button?.scrollIntoView?.({ block: "nearest", inline: "nearest" });
  }
}

function CommentSlot({ open, children }: { open: boolean; children: ReactNode }) {
  const held = useRef(children);
  if (open) held.current = children;
  return <SmoothDisclosure open={open}>{open ? children : held.current}</SmoothDisclosure>;
}

export function DiffViewer({
  content,
  truncated = false,
  review,
}: {
  content: string;
  truncated?: boolean;
  review?: ReviewCommentsController;
}) {
  const files = useMemo(() => parseUnifiedDiff(content), [content]);
  const idPrefix = useId();
  const [wrap, setWrap] = useState(false);
  const [activeLines, setActiveLines] = useState<Record<number, number>>({});
  // Moving focus should not rebuild every review anchor and excerpt on each keystroke.
  const reviewable = !!review;
  const gutters = useMemo(
    () => files.map((file) => {
      const lines: number[] = [];
      const labels = file.lines.map((_, index) => {
        const anchor = reviewable && reviewAnchor(file, index);
        if (!anchor) return;
        lines.push(index);
        return anchorLabel(anchor);
      });
      return { lines, labels };
    }),
    [files, reviewable],
  );
  const tabStops = gutters.map(({ lines, labels }, i) =>
    labels[activeLines[i]] ? activeLines[i] : lines[0],
  );
  const [draft, setDraft] = useState<{ fileIndex: number; lineIndex: number }>();
  const placement = useMemo(
    () => (review ? commentsByRow(files, review.comments).rows : undefined),
    [files, review],
  );
  const addButtonId = (fileIndex: number, lineIndex: number) =>
    `${idPrefix}-comment-${fileIndex}-${lineIndex}`;
  const closeDraft = () => {
    if (draft) document.getElementById(addButtonId(draft.fileIndex, draft.lineIndex))?.focus();
    setDraft(undefined);
  };
  const full = (review?.comments.length ?? 0) >= MAX_REVIEW_COMMENTS;
  const reduced = usePrefersReducedMotion();
  const seenComments = useRef<Set<string> | null>(null);
  const commentFlashTimers = useRef<Set<number>>(new Set());
  const [flashingComments, setFlashingComments] = useState<ReadonlySet<string>>(() => new Set());
  const commentIds = review?.comments.map((comment) => comment.id) ?? [];
  const freshComments = new Set<string>(flashingComments);
  if (seenComments.current === null) seenComments.current = new Set(commentIds);
  else if (!reduced) {
    for (const id of commentIds) {
      if (!seenComments.current.has(id)) freshComments.add(id);
    }
  }
  const commentKey = commentIds.join("|");
  useEffect(() => {
    const activeTimers = commentFlashTimers.current;
    return () => {
      for (const id of activeTimers) window.clearTimeout(id);
      activeTimers.clear();
    };
  }, []);
  useEffect(() => {
    const seen = seenComments.current;
    if (!seen || commentKey === "") return;
    const added: string[] = [];
    for (const id of commentKey.split("|")) {
      if (!seen.has(id)) {
        seen.add(id);
        added.push(id);
      }
    }
    if (added.length === 0 || reduced) return;
    setFlashingComments((current) => {
      const next = new Set(current);
      for (const id of added) next.add(id);
      return next;
    });
    const timer = window.setTimeout(() => {
      commentFlashTimers.current.delete(timer);
      setFlashingComments((current) => {
        const next = new Set(current);
        for (const id of added) next.delete(id);
        return next.size === current.size ? current : next;
      });
    }, 700);
    commentFlashTimers.current.add(timer);
  }, [commentKey, reduced]);
  const dark = useDarkTheme();
  const [tokens, setTokens] = useState<Record<string, HighlightToken[]>>({});

  useEffect(() => {
    let active = true;
    setTokens({});
    const theme = dark ? "github-dark" : "github-light";
    const highlightFiles = async () => {
      for (let fileIndex = 0; fileIndex < files.length; fileIndex += 1) {
        if (!active) return;
        const file = files[fileIndex];
        const language = languageForPath(file.path);
        if (!language || file.binary || file.lines.length > 2_000) continue;
        try {
          const highlighter = await syntaxHighlighter(language);
          if (!active) return;
          const oldRows = file.lines
            .map((line, lineIndex) => ({ line, lineIndex }))
            .filter(
              ({ line }) =>
                line.kind === "context" || line.kind === "deletion",
            );
          const newRows = file.lines
            .map((line, lineIndex) => ({ line, lineIndex }))
            .filter(
              ({ line }) =>
                line.kind === "context" || line.kind === "addition",
            );
          const oldTokens = highlighter.codeToTokens(
            oldRows.map(({ line }) => line.text).join("\n"),
            { lang: language, theme },
          ).tokens;
          const newTokens = highlighter.codeToTokens(
            newRows.map(({ line }) => line.text).join("\n"),
            { lang: language, theme },
          ).tokens;
          const fileTokens: Record<string, HighlightToken[]> = {};
          oldRows.forEach(({ lineIndex }, tokenIndex) => {
            fileTokens[`${fileIndex}:${lineIndex}:old`] =
              oldTokens[tokenIndex] ?? [];
          });
          newRows.forEach(({ lineIndex }, tokenIndex) => {
            fileTokens[`${fileIndex}:${lineIndex}:new`] =
              newTokens[tokenIndex] ?? [];
          });
          if (active) {
            setTokens((previous) => ({ ...previous, ...fileTokens }));
          }
          if (fileIndex < files.length - 1) {
            await new Promise<void>((resolve) => window.setTimeout(resolve, 0));
          }
        } catch {
          // Plain-text diff rendering remains available if highlighting fails.
        }
      }
    };
    void highlightFiles();
    return () => {
      active = false;
    };
  }, [dark, files]);

  if (!content) {
    return <div className="tool-empty">No uncommitted changes.</div>;
  }

  return (
    <div
      className={`github-diff${review ? " reviewable" : ""}`}
      aria-label="Unified diff"
    >
      {truncated && (
        <p className="warning" role="alert">
          Diff truncated by the server response limit.
        </p>
      )}
      {files.length > 0 && (
        <div className="diff-controls">
          <button type="button" aria-pressed={wrap} onClick={() => setWrap(!wrap)}>
            Wrap lines
          </button>
          {!full && gutters.some(({ lines }) => lines.length > 0) && (
            <span id={`${idPrefix}-help`}>
              On a comment button, use Up and Down to choose a line, then Enter to comment.
            </span>
          )}
        </div>
      )}
      {files.map((file, fileIndex) => (
        <details
          className="diff-file"
          key={`${file.path}-${fileIndex}`}
          open
          onToggle={(event) => {
            const body = event.currentTarget.querySelector<HTMLElement>(".diff-file-body");
            body?.toggleAttribute("inert", !event.currentTarget.open);
          }}
        >
          <summary id={`${idPrefix}-file-${fileIndex}`} className="diff-file-header">
            <span className="diff-file-icon" aria-hidden="true">
              <ChevronIcon className="diff-file-chevron" />
            </span>
            <strong>{file.path}</strong>
            {file.oldPath !== file.newPath &&
              file.oldPath !== "/dev/null" &&
              file.newPath !== "/dev/null" && (
                <small>{file.oldPath} → {file.newPath}</small>
              )}
            <span className="diff-file-stats" aria-label={`${file.additions} additions and ${file.deletions} deletions`}>
              <i className="additions">+{file.additions}</i>
              <i className="deletions">−{file.deletions}</i>
            </span>
          </summary>
          <div className="diff-file-body">
          <div className="diff-file-body-inner">
          <button
            type="button"
            className="diff-skip"
            aria-label={`Skip file: ${file.path}`}
            onClick={() => document.getElementById(`${idPrefix}-file-${fileIndex + 1}`)?.focus()}
          >
            Skip file
          </button>
          <div
            className={`diff-rows${wrap ? " wrapped" : ""}`}
            role="table"
            aria-label={`Changes in ${file.path}`}
            aria-describedby={!full && gutters[fileIndex].lines.length ? `${idPrefix}-help` : undefined}
            tabIndex={0}
          >
            {file.lines.map((line, lineIndex) => {
              const reviewCell = review && <span className="diff-comment-cell" />;
              if (line.kind === "hunk") {
                return (
                  <div className="diff-row hunk" role="row" key={lineIndex}>
                    {reviewCell}
                    <span className="diff-gutter" />
                    <span className="diff-gutter" />
                    <span className="diff-marker">@@</span>
                    <code>{line.text}</code>
                  </div>
                );
              }
              if (line.kind === "metadata") {
                return (
                  <div className="diff-row metadata" role="row" key={lineIndex}>
                    {reviewCell}
                    <span className="diff-gutter" />
                    <span className="diff-gutter" />
                    <span className="diff-marker" />
                    <code>{line.text}</code>
                  </div>
                );
              }
              const tokenSide = line.kind === "deletion" ? "old" : "new";
              const label = gutters[fileIndex].labels[lineIndex];
              const drafting =
                draft?.fileIndex === fileIndex && draft.lineIndex === lineIndex;
              const comments = placement?.get(`${fileIndex}:${lineIndex}`) ?? [];
              return (
                <Fragment key={lineIndex}>
                  <div className={`diff-row ${line.kind}`} role="row">
                    {review && (
                      <span className="diff-comment-cell">
                        {label && (
                          <button
                            type="button"
                            id={addButtonId(fileIndex, lineIndex)}
                            className="diff-comment-add"
                            aria-label={`Comment on ${label}`}
                            aria-describedby={`${idPrefix}-code-${fileIndex}-${lineIndex}`}
                            tabIndex={lineIndex === tabStops[fileIndex] ? 0 : -1}
                            onFocus={() => {
                              if (lineIndex !== tabStops[fileIndex]) {
                                setActiveLines((previous) => ({ ...previous, [fileIndex]: lineIndex }));
                              }
                            }}
                            onKeyDown={(event) => moveCommentFocus(
                              event,
                              gutters[fileIndex].lines,
                              lineIndex,
                              (index) => addButtonId(fileIndex, index),
                            )}
                            title={full ? "The review is full" : "Add a review comment"}
                            aria-expanded={drafting}
                            disabled={full}
                            onClick={() => setDraft({ fileIndex, lineIndex })}
                          >
                            +
                          </button>
                        )}
                      </span>
                    )}
                    <span className="diff-gutter" aria-label={line.oldLine ? `Old line ${line.oldLine}` : undefined}>
                      {line.oldLine}
                    </span>
                    <span className="diff-gutter" aria-label={line.newLine ? `New line ${line.newLine}` : undefined}>
                      {line.newLine}
                    </span>
                    <span className="diff-marker" aria-hidden="true">
                      {line.kind === "addition"
                        ? "+"
                        : line.kind === "deletion"
                          ? "−"
                          : " "}
                    </span>
                    <code id={`${idPrefix}-code-${fileIndex}-${lineIndex}`}>
                      <SyntaxTokenLine
                        tokens={tokens[`${fileIndex}:${lineIndex}:${tokenSide}`]}
                        fallback={line.text}
                      />
                    </code>
                  </div>
                  {review && (comments.length > 0 || drafting) && (
                    <div className="diff-comment-row" role="row">
                      <div className="diff-comment-thread" role="cell">
                        {comments.map((comment) => (
                          <ReviewCommentCard
                            key={comment.id}
                            comment={comment}
                            review={review}
                            fresh={freshComments.has(comment.id)}
                          />
                        ))}
                        <CommentSlot open={drafting}>
                          {drafting && (
                            <AddCommentForm
                              file={file}
                              lineIndex={lineIndex}
                              onCancel={closeDraft}
                              onAdd={(value, body) => {
                                review.add(value, body);
                                closeDraft();
                              }}
                            />
                          )}
                        </CommentSlot>
                      </div>
                    </div>
                  )}
                </Fragment>
              );
            })}
          </div>
          </div>
          </div>
        </details>
      ))}
      {files.length > 0 && (
        <div id={`${idPrefix}-file-${files.length}`} className="diff-end" tabIndex={-1}>
          End of diff
        </div>
      )}
    </div>
  );
}
