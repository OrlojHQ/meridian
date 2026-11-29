import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

vi.mock("shiki/core", () => ({
  createHighlighterCore: async () => ({
    codeToTokens: (code: string) => ({
      tokens: code.split("\n").map((line) => [
        { content: line, color: "#005cc5" },
      ]),
    }),
  }),
}));

vi.mock("shiki/engine/javascript", () => ({
  createJavaScriptRegexEngine: () => ({}),
}));

import {
  CodeViewer,
  languageForFence,
  languageForPath,
} from "../components/SyntaxCode";
import { ThreadMarkdown } from "../components/ThreadMarkdown";

afterEach(cleanup);

describe("workspace source viewer", () => {
  it("detects supported filenames and extensions", () => {
    expect(languageForPath("frontend/src/App.tsx")).toBe("tsx");
    expect(languageForPath("images/capsule/Dockerfile")).toBe("docker");
    expect(languageForPath("Makefile")).toBe("shellscript");
    expect(languageForPath("LICENSE")).toBeUndefined();
  });

  it("renders highlighted, numbered source without interpreting hostile markup", async () => {
    const source = `const safe = true;\n<script>steal()</script>`;
    const { container } = render(
      <CodeViewer content={source} path="src/example.ts" />,
    );

    expect(screen.getByLabelText("Contents of src/example.ts")).toHaveTextContent(
      "<script>steal()</script>",
    );
    expect(container.querySelector("script")).toBeNull();
    expect(container.querySelectorAll(".code-row")).toHaveLength(2);
    expect(container.querySelectorAll(".code-gutter")[1]).toHaveTextContent("2");
    await waitFor(() =>
      expect(container.querySelectorAll(".syntax-token")).toHaveLength(2),
    );
  });

  it("falls back to plain text for unsupported files", () => {
    const { container } = render(
      <CodeViewer content="Copyright Meridian" path="LICENSE" />,
    );

    expect(screen.getByText("Plain text")).toBeInTheDocument();
    expect(container.querySelector(".syntax-token")).toBeNull();
  });
});

describe("markdown code blocks", () => {
  it("maps common markdown fence languages to Shiki grammars", () => {
    expect(languageForFence("yaml")).toBe("yaml");
    expect(languageForFence("yml")).toBe("yaml");
    expect(languageForFence("bash")).toBe("shellscript");
    expect(languageForFence("golang")).toBe("go");
    expect(languageForFence("unknown-lang")).toBeUndefined();
  });

  it("highlights fenced code with language header, wrap toggle, and copy button", async () => {
    const user = userEvent.setup();
    const writeText = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue(undefined);
    const { container } = render(
      <ThreadMarkdown
        text={"```yaml\nmodels:\n  - id: demo\n  - bad: <script>alert(1)</script>\n```"}
      />,
    );

    expect(screen.getByText("yaml")).toBeInTheDocument();
    expect(container.querySelector("script")).toBeNull();
    await waitFor(() =>
      expect(container.querySelectorAll(".syntax-token").length).toBeGreaterThanOrEqual(3),
    );

    const wrap = screen.getByRole("button", { name: "Wrap lines" });
    expect(wrap).toHaveAttribute("aria-pressed", "false");
    await user.click(wrap);
    expect(screen.getByRole("button", { name: "Disable line wrap" })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    expect(container.querySelector(".markdown-code")).toHaveClass("is-wrapped");

    await user.click(screen.getByRole("button", { name: "Copy code" }));
    expect(writeText).toHaveBeenCalledWith(
      "models:\n  - id: demo\n  - bad: <script>alert(1)</script>",
    );
    expect(await screen.findByRole("button", { name: "Copied" })).toBeInTheDocument();
  });
});
