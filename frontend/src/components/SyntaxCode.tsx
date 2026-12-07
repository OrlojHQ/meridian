import { useEffect, useMemo, useRef, useState } from "react";

import { useDarkTheme } from "./ui/theme";

export type HighlightToken = {
  content: string;
  color?: string;
  fontStyle?: number;
};

export type SyntaxHighlighter = {
  codeToTokens: (
    code: string,
    options: { lang: string; theme: string },
  ) => { tokens: HighlightToken[][] };
  loadLanguage: (lang: unknown) => Promise<void>;
};

const languageImporters: Record<string, () => Promise<{ default: unknown }>> = {
  javascript: () => import("@shikijs/langs/javascript"),
  typescript: () => import("@shikijs/langs/typescript"),
  jsx: () => import("@shikijs/langs/jsx"),
  tsx: () => import("@shikijs/langs/tsx"),
  json: () => import("@shikijs/langs/json"),
  yaml: () => import("@shikijs/langs/yaml"),
  markdown: () => import("@shikijs/langs/markdown"),
  html: () => import("@shikijs/langs/html"),
  css: () => import("@shikijs/langs/css"),
  scss: () => import("@shikijs/langs/scss"),
  go: () => import("@shikijs/langs/go"),
  rust: () => import("@shikijs/langs/rust"),
  python: () => import("@shikijs/langs/python"),
  shellscript: () => import("@shikijs/langs/shellscript"),
  sql: () => import("@shikijs/langs/sql"),
  docker: () => import("@shikijs/langs/docker"),
  toml: () => import("@shikijs/langs/toml"),
  xml: () => import("@shikijs/langs/xml"),
};

let highlighterPromise: Promise<SyntaxHighlighter> | undefined;
const loadedLanguages = new Map<string, Promise<void>>();

export async function syntaxHighlighter(lang?: string): Promise<SyntaxHighlighter> {
  highlighterPromise ??= Promise.all([
    import("shiki/core"),
    import("shiki/engine/javascript"),
    import("@shikijs/themes/github-light"),
    import("@shikijs/themes/github-dark"),
  ]).then(async ([
    { createHighlighterCore },
    { createJavaScriptRegexEngine },
    githubLight,
    githubDark,
  ]) => {
    const highlighter = await createHighlighterCore({
      themes: [githubLight.default, githubDark.default],
      langs: [],
      engine: createJavaScriptRegexEngine({ forgiving: true }),
    });
    return highlighter as unknown as SyntaxHighlighter;
  });
  const highlighter = await highlighterPromise;
  if (lang && typeof highlighter.loadLanguage === "function") {
    const importer = languageImporters[lang];
    if (importer) {
      let pending = loadedLanguages.get(lang);
      if (!pending) {
        pending = importer()
          .then((mod) => highlighter.loadLanguage(mod.default))
          .catch((error) => {
            loadedLanguages.delete(lang);
            throw error;
          });
        loadedLanguages.set(lang, pending);
      }
      await pending;
    }
  }
  return highlighter;
}

export function languageForFence(fence?: string): string | undefined {
  if (!fence) return undefined;
  const normalized = fence.trim().toLowerCase();
  const byFence: Record<string, string> = {
    js: "javascript",
    javascript: "javascript",
    mjs: "javascript",
    cjs: "javascript",
    ts: "typescript",
    typescript: "typescript",
    mts: "typescript",
    cts: "typescript",
    jsx: "jsx",
    tsx: "tsx",
    json: "json",
    jsonc: "json",
    yaml: "yaml",
    yml: "yaml",
    md: "markdown",
    markdown: "markdown",
    mdx: "markdown",
    html: "html",
    htm: "html",
    css: "css",
    scss: "scss",
    go: "go",
    golang: "go",
    rs: "rust",
    rust: "rust",
    py: "python",
    python: "python",
    sh: "shellscript",
    bash: "shellscript",
    zsh: "shellscript",
    shell: "shellscript",
    shellscript: "shellscript",
    sql: "sql",
    docker: "docker",
    dockerfile: "docker",
    toml: "toml",
    xml: "xml",
    svg: "xml",
  };
  return byFence[normalized];
}

export function languageForPath(path: string): string | undefined {
  const name = path.toLowerCase().split("/").at(-1) ?? "";
  if (name === "dockerfile" || name.startsWith("dockerfile.")) return "docker";
  if (name === "makefile") return "shellscript";
  const extension = name.split(".").at(-1);
  const byExtension: Record<string, string> = {
    js: "javascript",
    mjs: "javascript",
    cjs: "javascript",
    ts: "typescript",
    mts: "typescript",
    cts: "typescript",
    jsx: "jsx",
    tsx: "tsx",
    json: "json",
    yaml: "yaml",
    yml: "yaml",
    md: "markdown",
    mdx: "markdown",
    html: "html",
    htm: "html",
    css: "css",
    scss: "scss",
    go: "go",
    rs: "rust",
    py: "python",
    sh: "shellscript",
    bash: "shellscript",
    zsh: "shellscript",
    sql: "sql",
    toml: "toml",
    xml: "xml",
    svg: "xml",
  };
  return extension ? byExtension[extension] : undefined;
}

export function SyntaxTokenLine({
  tokens,
  fallback,
}: {
  tokens?: HighlightToken[];
  fallback: string;
}) {
  if (!tokens) return <>{fallback || " "}</>;
  return (
    <>
      {tokens.map((token, index) => (
        <span
          // Token positions are stable for a single highlighted source line.
          key={`${index}-${token.content}`}
          className={[
            "syntax-token",
            token.fontStyle && token.fontStyle & 1 ? "italic" : "",
            token.fontStyle && token.fontStyle & 2 ? "bold" : "",
            token.fontStyle && token.fontStyle & 4 ? "underline" : "",
          ].filter(Boolean).join(" ")}
          data-color={token.color?.toLowerCase()}
        >
          {token.content}
        </span>
      ))}
    </>
  );
}

export function CodeViewer({
  content,
  path,
  highlightLine,
  maxHighlightedLines = 2_000,
}: {
  content: string;
  path: string;
  highlightLine?: number;
  maxHighlightedLines?: number;
}) {
  const lines = useMemo(
    () => content.replaceAll("\r\n", "\n").split("\n"),
    [content],
  );
  const language = languageForPath(path);
  const dark = useDarkTheme();
  const [tokens, setTokens] = useState<HighlightToken[][]>();
  const highlightedRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (highlightLine && highlightedRef.current) {
      highlightedRef.current.scrollIntoView?.({ block: "center" });
    }
  }, [highlightLine, path]);

  useEffect(() => {
    let active = true;
    setTokens(undefined);
    if (!language || lines.length > maxHighlightedLines) return;
    void syntaxHighlighter(language)
      .then((highlighter) => {
        const highlighted = highlighter.codeToTokens(content, {
          lang: language,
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
  }, [content, dark, language, lines.length, maxHighlightedLines]);

  return (
    <div className="code-viewer" aria-label={`Contents of ${path}`}>
      <header className="code-viewer-header">
        <strong>{path}</strong>
        <small>
          {language ?? "Plain text"}
          {language && lines.length > maxHighlightedLines
            ? " · highlighting skipped for large file"
            : ""}
        </small>
      </header>
      <div className="code-rows" role="table" aria-label={`Source of ${path}`}>
        {lines.map((line, index) => {
          const lineNumber = index + 1;
          const isHighlighted = highlightLine === lineNumber;
          return (
            <div
              className={`code-row${isHighlighted ? " is-highlighted" : ""}`}
              role="row"
              key={index}
              ref={isHighlighted ? highlightedRef : undefined}
            >
              <span className="code-gutter" aria-hidden="true">
                {lineNumber}
              </span>
              <code>
                <SyntaxTokenLine tokens={tokens?.[index]} fallback={line} />
              </code>
            </div>
          );
        })}
      </div>
    </div>
  );
}
