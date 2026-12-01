import { cleanup, render } from "@testing-library/react";
import { afterEach, expect, it } from "vitest";

import { HarnessMark } from "../components/ui/HarnessMark";

afterEach(cleanup);

it("draws published harness marks and falls back to a monogram", () => {
  const claude = render(<HarnessMark harness="claude" />).container.firstElementChild;
  expect(claude).toHaveAttribute("title", "Claude Code");
  expect(claude?.querySelector("svg path")).not.toBeNull();

  const codex = render(<HarnessMark harness="codex" />).container.firstElementChild;
  expect(codex).toHaveAttribute("title", "Codex");
  expect(codex?.querySelector("svg")).toHaveAttribute("viewBox", "0 0 716 716");

  const dsh = render(<HarnessMark harness="dsh" />).container.firstElementChild;
  expect(dsh).toHaveAttribute("title", "DeepSeek Harness");
  expect(dsh).toHaveClass("harness-mark-dsh");
  expect(dsh?.querySelector("svg path")).not.toBeNull();

  const agy = render(<HarnessMark harness="agy" />).container.firstElementChild;
  expect(agy).toHaveAttribute("title", "Antigravity");
  expect(agy).toHaveClass("harness-mark-agy");
  expect(agy?.querySelector("img.harness-logo")).not.toBeNull();
  expect(agy?.querySelector("svg")).toBeNull();

  const grok = render(<HarnessMark harness="grok" />).container.firstElementChild;
  expect(grok).toHaveAttribute("title", "Grok Build");
  expect(grok).toHaveClass("harness-mark-grok");
  expect(grok?.querySelector("svg")).toHaveAttribute("viewBox", "0 -1 34 34");
  expect(grok?.querySelector("svg path")).not.toBeNull();

  const unknown = render(<HarnessMark harness="mock" />).container.firstElementChild;
  expect(unknown).toHaveClass("harness-mark-other");
  expect(unknown).toHaveTextContent("Mo");
  expect(unknown?.querySelector("svg")).toBeNull();

  const custom = render(<HarnessMark harness="aider" />).container.firstElementChild;
  expect(custom).toHaveClass("harness-mark-other");
  expect(custom).toHaveTextContent("Ai");
});
