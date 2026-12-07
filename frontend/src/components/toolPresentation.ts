import type { ToolCall } from "./threadChat";
import { safeInline } from "./threadText";

export type MiniDiffLine = {
  kind: "add" | "del" | "ctx";
  text: string;
};

export type ToolDetails = {
  diff?: {
    path?: string;
    lines: MiniDiffLine[];
    truncated: boolean;
  };
  input?: string;
};

export type TurnFileChanges = {
  files: string[];
  additions: number;
  deletions: number;
};

export function mcpColdStartLine(message: string) {
  const match = /Starting ([a-z0-9-]{1,48}) MCP server/.exec(message);
  return match ? `Starting ${match[1]} MCP server…` : "";
}

export type MCPColdStart = { server: string; line: string };

// nextMCPColdStart applies one status event. An event for another Capsule
// leaves the current line alone. This Capsule's own warm or error event,
// which has no cold-start message, clears it.
export function nextMCPColdStart(
  current: MCPColdStart | null,
  event: { capsuleId?: string; name?: string; message?: string },
  capsuleId: string,
): MCPColdStart | null {
  if (event.capsuleId && event.capsuleId !== capsuleId) return current;
  if (!event.capsuleId || !event.name) return null;
  const line = mcpColdStartLine(event.message ?? "");
  return line ? { server: event.name, line } : null;
}

export function mcpToolMatchesServer(toolName: string, server: string) {
  if (!server) return false;
  const name = toolName.toLowerCase();
  const id = server.toLowerCase();
  return (
    name === id ||
    name.startsWith(`mcp__${id}__`) ||
    name.startsWith(`mcp_${id}_`) ||
    name.startsWith(`${id}__`) ||
    name.startsWith(`${id}/`)
  );
}

const MAX_MINI_DIFF_LINES = 60;
const MAX_FORMATTED_INPUT_CHARS = 8_192;

function extractJSON(raw: string): Record<string, unknown> | undefined {
  const trimmed = raw.trim();
  if (!trimmed.includes("{")) return undefined;
  const candidates = [trimmed];
  const newline = trimmed.indexOf("\n");
  if (newline >= 0) {
    const rest = trimmed.slice(newline + 1).trim();
    if (rest.startsWith("{")) candidates.push(rest);
  }
  const brace = trimmed.indexOf("{");
  if (brace > 0) candidates.push(trimmed.slice(brace));
  for (const candidate of candidates) {
    if (!candidate.startsWith("{")) continue;
    try {
      const parsed: unknown = JSON.parse(candidate);
      if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
        return parsed as Record<string, unknown>;
      }
    } catch {
      // Try next candidate.
    }
  }
  return undefined;
}

function pickString(payload: Record<string, unknown>, ...keys: string[]): string | undefined {
  for (const key of keys) {
    const value = payload[key];
    if (typeof value === "string" && value.trim()) return safeInline(value).trim();
  }
  return undefined;
}

function pickRawString(payload: Record<string, unknown>, ...keys: string[]): string | undefined {
  for (const key of keys) {
    const value = payload[key];
    if (typeof value === "string") return value;
  }
  return undefined;
}

export function normalizeWorkspacePath(raw: string): string {
  let cleaned = raw.trim().replace(/^file:\/\//i, "");
  cleaned = cleaned.replace(/^\/workspace\//, "").replace(/^\.\//, "");
  return cleaned;
}

// formatToolRowSummary produces a scannable one-line argument summary for an
// expanded ToolRow, keeping unrecognized JSON or plain summaries verbatim.
export function formatToolRowSummary(name: string, summary: string): string {
  const cleanSummary = safeInline(summary).trim();
  if (!cleanSummary) return "";
  const parsed = extractJSON(summary);
  if (!parsed) return cleanSummary;
  const explicit = pickString(parsed, "toolSummary", "description", "title");
  if (explicit) return explicit;
  const lower = name.toLowerCase();
  const file = pickString(parsed, "file_path", "filePath", "path", "target_file", "filename");
  const pattern = pickString(parsed, "pattern", "query", "q", "regex", "glob");
  const command = pickString(parsed, "command", "cmd", "commandLine", "CommandLine");
  const url = pickString(parsed, "url", "uri");
  if (/bash|shell|exec|command|terminal|run/.test(lower) && command) return command;
  if (/grep|search|find|glob|rg/.test(lower) && (pattern || file)) {
    return pattern && file ? `${pattern} · ${normalizeWorkspacePath(file)}` : pattern ?? normalizeWorkspacePath(file!);
  }
  if (file) return normalizeWorkspacePath(file);
  if (command) return command;
  if (pattern) return pattern;
  if (url) return url;
  return cleanSummary;
}

function buildMiniDiffFromStrings(
  oldText: string,
  newText: string,
  path?: string,
): ToolDetails["diff"] {
  const lines: MiniDiffLine[] = [];
  const oldLines = oldText === "" ? [] : oldText.replace(/\r\n/g, "\n").split("\n");
  const newLines = newText === "" ? [] : newText.replace(/\r\n/g, "\n").split("\n");
  let truncated = false;
  const push = (kind: MiniDiffLine["kind"], text: string) => {
    if (lines.length >= MAX_MINI_DIFF_LINES) {
      truncated = true;
      return;
    }
    lines.push({ kind, text });
  };
  for (const line of oldLines) push("del", line);
  for (const line of newLines) push("add", line);
  if (lines.length === 0) return undefined;
  return { path: path ? normalizeWorkspacePath(path) : undefined, lines, truncated };
}

function buildMiniDiffFromPatch(patch: string, path?: string): ToolDetails["diff"] {
  const lines: MiniDiffLine[] = [];
  let truncated = false;
  for (const raw of patch.replace(/\r\n/g, "\n").split("\n")) {
    if (raw.startsWith("+++") || raw.startsWith("---") || raw.startsWith("*** ")) continue;
    let kind: MiniDiffLine["kind"] | undefined;
    let text = raw;
    if (raw.startsWith("+")) {
      kind = "add";
      text = raw.slice(1);
    } else if (raw.startsWith("-")) {
      kind = "del";
      text = raw.slice(1);
    } else if (raw.startsWith("@@")) {
      kind = "ctx";
    }
    if (!kind) continue;
    if (lines.length >= MAX_MINI_DIFF_LINES) {
      truncated = true;
      break;
    }
    lines.push({ kind, text });
  }
  if (lines.length === 0) return undefined;
  return { path: path ? normalizeWorkspacePath(path) : undefined, lines, truncated };
}

export function parseToolDetails(name: string, summary: string): ToolDetails {
  const parsed = extractJSON(summary);
  if (!parsed) return {};
  const file = pickString(parsed, "file_path", "filePath", "path", "target_file", "filename");
  const oldStr = pickRawString(parsed, "old_string", "oldString", "old_str", "target", "Target");
  const newStr = pickRawString(parsed, "new_string", "newString", "new_str", "replacement", "Replacement");
  if (oldStr !== undefined && newStr !== undefined && (oldStr !== "" || newStr !== "")) {
    return { diff: buildMiniDiffFromStrings(oldStr, newStr, file) };
  }
  const patch = pickRawString(parsed, "patch", "diff");
  if (patch && (patch.includes("\n+") || patch.includes("\n-") || patch.startsWith("+") || patch.startsWith("-"))) {
    const diff = buildMiniDiffFromPatch(patch, file);
    if (diff) return { diff };
  }
  if (/bash|shell|exec|command|terminal|run/i.test(name)) {
    const command = pickRawString(parsed, "command", "cmd", "commandLine", "CommandLine");
    if (command && command.trim()) {
      const trimmed = command.trim();
      return {
        input:
          trimmed.length > MAX_FORMATTED_INPUT_CHARS
            ? `${trimmed.slice(0, MAX_FORMATTED_INPUT_CHARS)}…`
            : trimmed,
      };
    }
  }
  const pretty = JSON.stringify(parsed, null, 2);
  if (!pretty || pretty === "{}") return {};
  return {
    input:
      pretty.length > MAX_FORMATTED_INPUT_CHARS
        ? `${pretty.slice(0, MAX_FORMATTED_INPUT_CHARS)}\n…`
        : pretty,
  };
}

const MUTATING_TOOL_RE =
  /(?:^|[._/-])(edit|write|patch|apply_patch|create_file|write_file|edit_file|multiedit|str_replace|replace_file_content|write_to_file|notebookedit)(?:$|[._/-])/i;

function lineCount(value: string): number {
  if (!value) return 0;
  return value.replace(/\r\n/g, "\n").split("\n").length;
}

export function summarizeTurnFileChanges(calls: readonly ToolCall[]): TurnFileChanges | undefined {
  const files = new Set<string>();
  let additions = 0;
  let deletions = 0;
  for (const call of calls) {
    if (!MUTATING_TOOL_RE.test(call.name)) continue;
    const parsed = extractJSON(call.summary);
    if (parsed) {
      const file = pickString(parsed, "file_path", "filePath", "path", "target_file", "filename");
      if (file) files.add(normalizeWorkspacePath(file));
      const oldStr = pickRawString(parsed, "old_string", "oldString", "old_str", "target", "Target");
      const newStr = pickRawString(parsed, "new_string", "newString", "new_str", "replacement", "Replacement");
      if (oldStr !== undefined && newStr !== undefined) {
        deletions += lineCount(oldStr);
        additions += lineCount(newStr);
      } else {
        const content = pickRawString(parsed, "content", "Content", "new_content");
        if (content) additions += lineCount(content);
      }
      const patch = pickRawString(parsed, "patch", "diff");
      if (patch) {
        for (const line of patch.replace(/\r\n/g, "\n").split("\n")) {
          if (line.startsWith("+++") || line.startsWith("---")) continue;
          if (line.startsWith("+")) additions += 1;
          else if (line.startsWith("-")) deletions += 1;
        }
      }
    } else if (call.name.toLowerCase() === "apply_patch" && call.summary.trim()) {
      // Codex fileChange emits "update path\ncreate path" lines.
      for (const rawLine of call.summary.split(/\s+(?=(?:create|update|delete|add|modify)\s+)/i)) {
        const match = /^(?:create|update|delete|add|modify)\s+(.+)$/i.exec(rawLine.trim());
        if (match) files.add(normalizeWorkspacePath(match[1]));
      }
    }
  }
  if (files.size === 0) return undefined;
  return { files: [...files], additions, deletions };
}
