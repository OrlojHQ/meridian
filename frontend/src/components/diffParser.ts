type DiffLineKind =
  | "addition"
  | "deletion"
  | "context"
  | "hunk"
  | "metadata";

export type DiffLine = {
  kind: DiffLineKind;
  text: string;
  oldLine?: number;
  newLine?: number;
};

export type DiffFile = {
  oldPath: string;
  newPath: string;
  path: string;
  additions: number;
  deletions: number;
  binary: boolean;
  lines: DiffLine[];
};

function displayPath(value: string) {
  if (value === "/dev/null") return value;
  return value.replace(/^[ab]\//, "");
}

function unquotePath(value: string) {
  if (value.startsWith('"') && value.endsWith('"')) {
    try {
      return JSON.parse(value) as string;
    } catch {
      return value.slice(1, -1);
    }
  }
  return value;
}

export function parseUnifiedDiff(content: string): DiffFile[] {
  const files: DiffFile[] = [];
  let current: DiffFile | undefined;
  let oldLine = 0;
  let newLine = 0;
  let inHunk = false;

  const ensureFile = () => {
    if (current) return current;
    current = {
      oldPath: "changes",
      newPath: "changes",
      path: "changes",
      additions: 0,
      deletions: 0,
      binary: false,
      lines: [],
    };
    files.push(current);
    return current;
  };

  for (const rawLine of content.replaceAll("\r\n", "\n").split("\n")) {
    if (rawLine.startsWith("diff --git ")) {
      const match = rawLine.match(/^diff --git (".+?"|\S+) (".+?"|\S+)$/);
      const oldPath = unquotePath(match?.[1] ?? "a/unknown");
      const newPath = unquotePath(match?.[2] ?? "b/unknown");
      current = {
        oldPath: displayPath(oldPath),
        newPath: displayPath(newPath),
        path: displayPath(newPath === "/dev/null" ? oldPath : newPath),
        additions: 0,
        deletions: 0,
        binary: false,
        lines: [],
      };
      files.push(current);
      inHunk = false;
      continue;
    }

    const file = ensureFile();
    const hunk = rawLine.match(
      /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@(.*)$/,
    );
    if (hunk) {
      oldLine = Number(hunk[1]);
      newLine = Number(hunk[2]);
      inHunk = true;
      file.lines.push({ kind: "hunk", text: rawLine });
      continue;
    }

    if (!inHunk && rawLine.startsWith("--- ")) {
      file.oldPath = displayPath(unquotePath(rawLine.slice(4).split("\t", 1)[0]));
      continue;
    }
    if (!inHunk && rawLine.startsWith("+++ ")) {
      file.newPath = displayPath(unquotePath(rawLine.slice(4).split("\t", 1)[0]));
      file.path = file.newPath === "/dev/null" ? file.oldPath : file.newPath;
      continue;
    }
    if (/^(Binary files .* differ|GIT binary patch)/.test(rawLine)) {
      file.binary = true;
      file.lines.push({ kind: "metadata", text: rawLine });
      inHunk = false;
      continue;
    }

    if (inHunk && rawLine.startsWith("+")) {
      file.lines.push({
        kind: "addition",
        text: rawLine.slice(1),
        newLine,
      });
      file.additions += 1;
      newLine += 1;
      continue;
    }
    if (inHunk && rawLine.startsWith("-")) {
      file.lines.push({
        kind: "deletion",
        text: rawLine.slice(1),
        oldLine,
      });
      file.deletions += 1;
      oldLine += 1;
      continue;
    }
    if (inHunk && rawLine.startsWith(" ")) {
      file.lines.push({
        kind: "context",
        text: rawLine.slice(1),
        oldLine,
        newLine,
      });
      oldLine += 1;
      newLine += 1;
      continue;
    }
    if (rawLine === "\\ No newline at end of file") {
      file.lines.push({ kind: "metadata", text: rawLine });
      continue;
    }
    if (
      /^(index |old mode |new mode |new file mode |deleted file mode )/.test(
        rawLine,
      )
    ) {
      continue;
    }
    if (rawLine) {
      file.lines.push({ kind: "metadata", text: rawLine });
    }
  }

  return files.filter(
    (file) => file.lines.length > 0 || file.additions > 0 || file.deletions > 0,
  );
}

export type DiffStats = {
  files: number;
  additions: number;
  deletions: number;
};

export function diffStats(files: DiffFile[]): DiffStats {
  return files.reduce(
    (total, file) => ({
      files: total.files + 1,
      additions: total.additions + file.additions,
      deletions: total.deletions + file.deletions,
    }),
    { files: 0, additions: 0, deletions: 0 },
  );
}
