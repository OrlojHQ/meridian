import {
  Children,
  isValidElement,
  memo,
  type ReactElement,
  type ReactNode,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import Markdown, { type Components } from "react-markdown";
import remarkGfm from "remark-gfm";

import {
  type HighlightToken,
  languageForFence,
  syntaxHighlighter,
  SyntaxTokenLine,
} from "./SyntaxCode";
import { CheckIcon, CopyIcon, WrapIcon } from "./ui/Icons";
import { useDarkTheme } from "./ui/theme";

const SAFE_PROTOCOLS = new Set(["http:", "https:", "mailto:"]);
const MAX_HIGHLIGHTED_LINES = 400;
const MAX_HIGHLIGHTED_CHARS = 32_768;

// Agent output is hostile: only absolute web and mail links survive, so a
// transcript cannot link into this origin's API or run script URLs.
export function safeLinkTarget(url: unknown): string | undefined {
  if (typeof url !== "string") return undefined;
  try {
    const parsed = new URL(url.trim());
    return SAFE_PROTOCOLS.has(parsed.protocol) ? parsed.href : undefined;
  } catch {
    return undefined;
  }
}

function SafeLink({ href, children }: { href?: string; children?: ReactNode }) {
  const target = safeLinkTarget(href);
  if (!target) return <span className="markdown-unsafe-link">{children}</span>;
  return (
    <a href={target} target="_blank" rel="noopener noreferrer nofollow" referrerPolicy="no-referrer">
      {children}
    </a>
  );
}

function codeText(value: ReactNode): string {
  if (typeof value === "string") return value;
  if (typeof value === "number") return String(value);
  if (Array.isArray(value)) return value.map(codeText).join("");
  if (isValidElement<{ children?: ReactNode }>(value)) return codeText(value.props.children);
  return "";
}

function fenceInfo(children: ReactNode) {
  const only = Children.count(children) === 1 ? Children.only(children) : undefined;
  if (isValidElement<{ className?: string; children?: ReactNode }>(only)) {
    const className = typeof only.props.className === "string" ? only.props.className : undefined;
    const match = className ? /(?:^|\s)language-([a-z0-9_+-]+)/i.exec(className) : null;
    const raw = codeText(only.props.children).replace(/\r\n/g, "\n").replace(/\n$/, "");
    return {
      fence: match?.[1]?.toLowerCase(),
      className,
      code: raw,
    };
  }
  return {
    fence: undefined,
    className: undefined,
    code: codeText(children).replace(/\r\n/g, "\n").replace(/\n$/, ""),
  };
}

function MarkdownCodeBlock({ children }: { children?: ReactNode }) {
  const { fence, className, code } = useMemo(() => fenceInfo(children), [children]);
  const lines = useMemo(() => code.split("\n"), [code]);
  const grammar = languageForFence(fence);
  const dark = useDarkTheme();
  const [tokens, setTokens] = useState<HighlightToken[][]>();
  const [wrapped, setWrapped] = useState(false);
  const [copied, setCopied] = useState(false);
  const copiedTimer = useRef<number | undefined>(undefined);

  useEffect(() => {
    let active = true;
    setTokens(undefined);
    if (!grammar || lines.length > MAX_HIGHLIGHTED_LINES || code.length > MAX_HIGHLIGHTED_CHARS) {
      return;
    }
    void syntaxHighlighter()
      .then((highlighter) => {
        const highlighted = highlighter.codeToTokens(code, {
          lang: grammar,
          theme: dark ? "github-dark" : "github-light",
        }).tokens;
        if (active) setTokens(highlighted);
      })
      .catch(() => {
        // Plain-text rendering remains available if highlighting fails.
      });
    return () => {
      active = false;
    };
  }, [code, dark, grammar, lines.length]);

  useEffect(() => {
    return () => {
      if (copiedTimer.current !== undefined) window.clearTimeout(copiedTimer.current);
    };
  }, []);

  const copy = () => {
    const markCopied = () => {
      setCopied(true);
      if (copiedTimer.current !== undefined) window.clearTimeout(copiedTimer.current);
      copiedTimer.current = window.setTimeout(() => setCopied(false), 1500);
    };
    if (navigator.clipboard?.writeText) {
      void navigator.clipboard.writeText(code).then(markCopied, () => undefined);
    }
  };

  return (
    <div className={`markdown-code${wrapped ? " is-wrapped" : ""}`}>
      <div className="markdown-code-header">
        <span className="markdown-code-lang">{fence ?? "text"}</span>
        <div className="markdown-code-actions">
          <button
            type="button"
            className="markdown-code-action"
            aria-label={wrapped ? "Disable line wrap" : "Wrap lines"}
            aria-pressed={wrapped}
            title={wrapped ? "Disable line wrap" : "Wrap lines"}
            onClick={() => setWrapped((value) => !value)}
          >
            <WrapIcon />
          </button>
          <button
            type="button"
            className="markdown-code-action"
            aria-label={copied ? "Copied" : "Copy code"}
            title={copied ? "Copied" : "Copy code"}
            onClick={copy}
          >
            {copied ? <CheckIcon /> : <CopyIcon />}
          </button>
        </div>
      </div>
      <pre>
        <code className={className}>
          {tokens
            ? lines.map((line, index) => (
                <span key={index} className="markdown-code-line">
                  <SyntaxTokenLine tokens={tokens[index]} fallback={line} />
                  {index < lines.length - 1 ? "\n" : ""}
                </span>
              ))
            : code}
        </code>
      </pre>
    </div>
  );
}

const components: Components = {
  a: ({ href, children }) => <SafeLink href={href}>{children}</SafeLink>,
  // Remote images are never fetched: an image URL can carry exfiltrated data
  // the moment it loads, without any click.
  img: ({ src, alt }) => (
    <SafeLink href={typeof src === "string" ? src : undefined}>
      {alt ? `Image: ${alt}` : "Image"}
    </SafeLink>
  ),
  pre: ({ children }) => <MarkdownCodeBlock>{children as ReactElement}</MarkdownCodeBlock>,
  table: ({ children }) => (
    <div className="markdown-table">
      <table>{children}</table>
    </div>
  ),
};

const remarkPlugins = [remarkGfm];

// Raw HTML in the source is rendered as literal text; react-markdown builds
// React elements and never injects markup.
export const ThreadMarkdown = memo(function ThreadMarkdown({ text }: { text: string }) {
  return (
    <div className="markdown">
      <Markdown
        remarkPlugins={remarkPlugins}
        components={components}
        urlTransform={(url) => safeLinkTarget(url)}
      >
        {text}
      </Markdown>
    </div>
  );
});
