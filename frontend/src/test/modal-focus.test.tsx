import { useRef } from "react";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";

import { Dialog } from "../components/ui/Dialog";
import { useInert } from "../components/ui/focus";

afterEach(cleanup);

function Layers({ mobile = false, first = false, second = false }) {
  const aside = useRef<HTMLElement>(null);
  useInert(aside, mobile);
  return (
    <>
      <aside ref={aside}>Sidebar</aside>
      <div inert>Hidden</div>
      <button>Opener</button>
      {first && <Dialog labelledBy="first" title="First" closeLabel="Close first" onClose={vi.fn()}>One</Dialog>}
      {second && <Dialog labelledBy="second" title="Second" closeLabel="Close second" onClose={vi.fn()}>Two</Dialog>}
    </>
  );
}

it("keeps independent inert claims and the original opener across out-of-order cleanup", () => {
  const view = render(<Layers mobile />);
  const sidebar = screen.getByText("Sidebar");
  const opener = screen.getByText("Opener");
  opener.focus();
  view.rerender(<Layers mobile first />);
  view.rerender(<Layers first />);
  expect(sidebar).toHaveAttribute("inert");
  view.rerender(<Layers first second />);
  view.rerender(<Layers second />);
  expect(screen.getByLabelText("Close second")).toHaveFocus();
  expect(sidebar).toHaveAttribute("inert");
  expect(opener).toHaveAttribute("inert");
  view.rerender(<Layers />);
  expect(sidebar).not.toHaveAttribute("inert");
  expect(screen.getByText("Hidden")).toHaveAttribute("inert");
  expect(opener).toHaveFocus();
  view.rerender(<Layers first />);
  view.rerender(<Layers mobile first />);
  view.rerender(<Layers mobile />);
  expect(sidebar).toHaveAttribute("inert");
});

it("handles body Escape after a failed submit but not while busy", () => {
  const close = vi.fn();
  const form = (busy: boolean) => (
    <Dialog labelledBy="form" title="Form" closeLabel="Dismiss" onClose={close} busy={busy}>
      <button disabled={busy}>Submit</button>
    </Dialog>
  );
  const view = render(form(true));
  fireEvent.keyDown(document.body, { key: "Escape" });
  expect(close).not.toHaveBeenCalled();
  view.rerender(form(false));
  screen.getByRole("dialog").blur();
  expect(document.body).toHaveFocus();
  fireEvent.keyDown(document.body, { key: "Tab" });
  expect(screen.getByLabelText("Dismiss")).toHaveFocus();
  screen.getByLabelText("Dismiss").blur();
  fireEvent.keyDown(document.body, { key: "Escape" });
  expect(close).toHaveBeenCalledTimes(1);
});
