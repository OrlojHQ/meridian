import { readFileSync } from "node:fs";
import { fireEvent, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";

// These standalone Tauri assets live outside Vite's frontend root.
const directory = (import.meta as ImportMeta & { dirname: string }).dirname;
const pickerCss = readFileSync(`${directory}/../../../desktop/ui/picker.css`, "utf8");
const runPicker = new Function(readFileSync(`${directory}/../../../desktop/ui/picker.js`, "utf8"));

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((yes, no) => {
    resolve = yes;
    reject = no;
  });
  return { promise, resolve, reject };
}

const local = { id: "local", name: "Local", local: true };
const stations = [
  local,
  ...Array.from({ length: 8 }, (_, i) => ({
    id: `https://s${i}.test`,
    host: `s${i}.test`,
    name: `Station ${i}`,
    current: i === 1,
  })),
];

async function picker(view: object) {
  const status = deferred<{ id: string; online: boolean }[]>();
  const connect = vi.fn<(args: object) => Promise<void>>().mockResolvedValue(undefined);
  const remove = vi.fn<(args: object) => Promise<void>>().mockResolvedValue(undefined);
  const rename = vi.fn<(args: object) => Promise<void>>().mockResolvedValue(undefined);
  vi.stubGlobal("__TAURI_INTERNALS__", {
    invoke(command: string, args: object) {
      switch (command) {
        case "gateway_state": return Promise.resolve(structuredClone(view));
        case "gateway_status": return status.promise;
        case "gateway_connect": return connect(args);
        case "gateway_remove": return remove(args);
        case "gateway_rename": return rename(args);
        default: throw new Error(`Unexpected command: ${command}`);
      }
    },
  });
  const style = document.createElement("style");
  style.textContent = pickerCss;
  const app = document.createElement("main");
  app.id = "app";
  document.body.append(style, app);
  runPicker();
  await screen.findByRole("heading", { name: "Meridian" });
  return { user: userEvent.setup(), status, connect, remove, rename };
}

afterEach(() => {
  document.body.replaceChildren();
  vi.unstubAllGlobals();
});

it("keeps the remote draft, focus and live feedback through a late probe, Enter, failure and retry", async () => {
  const { user, status, connect } = await picker({ firstRun: true, stations: [local] });
  await user.click(screen.getByRole("button", { name: /Connect to a remote Station/ }));
  const address = screen.getByRole("textbox", { name: "Address" });
  const name = screen.getByRole("textbox", { name: /Name/ });
  const feedback = screen.getByRole("status");
  expect(address).toHaveFocus();
  await user.type(name, " Lab ");
  await user.type(address, "lab.test:808");
  status.resolve([{ id: "local", online: true }]);
  await status.promise;
  expect(address).toHaveFocus();
  expect(address).toHaveValue("lab.test:808");
  expect(name).toHaveValue(" Lab ");

  const pending = deferred<void>();
  connect.mockReturnValueOnce(pending.promise);
  await user.keyboard("{Enter}");
  expect(connect).toHaveBeenCalledExactlyOnceWith({ mode: "remote", name: "Lab", url: "lab.test:808" });
  expect(feedback).toHaveTextContent("Opening the Station");
  expect(screen.getByRole("button", { name: "Connect" })).toBeDisabled();
  pending.reject(new Error("Check the port"));
  expect(await screen.findByRole("alert")).toBe(feedback);
  expect(feedback).toHaveTextContent("Check the port");
  expect(address).toHaveFocus();
  expect(name).toHaveValue(" Lab ");
  await user.keyboard("0{Enter}");
  expect(connect).toHaveBeenCalledTimes(2);
  expect(connect).toHaveBeenLastCalledWith({ mode: "remote", name: "Lab", url: "lab.test:8080" });
  expect(screen.queryByRole("alert")).toBeNull();
});

it("keeps local startup progress and errors visible when the probe finishes last", async () => {
  const { user, status, connect } = await picker({ firstRun: true, stations: [local] });
  const start = screen.getByRole("button", { name: "Get started" });
  const pending = deferred<void>();
  connect.mockReturnValueOnce(pending.promise);
  await user.click(start);
  expect(screen.getByRole("status")).toHaveTextContent("Connecting to the local Station");
  expect(start).toBeDisabled();
  pending.reject("Unable to start");
  const alert = await screen.findByRole("alert");
  status.resolve([]);
  await status.promise;
  expect(alert).toHaveTextContent("Unable to start");
  expect(start).toHaveFocus();
  expect(start).toBeEnabled();
});

it("locks the Add sheet, replaces ten failures in place and returns focus on Escape", async () => {
  const { user, connect, status } = await picker({ stations });
  const trigger = screen.getByRole("button", { name: "+ Add a Station" });
  await user.click(trigger);
  const dialog = screen.getByRole("dialog", { name: "Add a Station" });
  const sheet = within(dialog);
  const address = sheet.getByRole("textbox", { name: "Address" });
  const save = sheet.getByRole("button", { name: "Add Station" });
  expect(address).toHaveFocus();
  await user.type(address, "north.test:8080");
  const pending = deferred<void>();
  connect.mockReturnValueOnce(pending.promise);
  await user.keyboard("{Enter}");
  await user.tripleClick(save);
  fireEvent.submit(dialog);
  await user.keyboard("{Escape}");
  status.resolve([{ id: "local", online: true }]);
  await status.promise;
  expect(connect).toHaveBeenCalledExactlyOnceWith({ mode: "remote", name: null, url: "north.test:8080" });
  expect(sheet.getByRole("status")).toHaveTextContent("Opening the Station");
  expect(save).toBeDisabled();
  const feedback = sheet.getByRole("status");
  Object.defineProperty(feedback, "scrollHeight", { configurable: true, value: 220 });
  pending.reject("Failure 1");
  const alert = await sheet.findByRole("alert");
  expect(alert).toHaveTextContent("Scroll for details");
  expect(alert.tabIndex).toBe(0);
  Object.defineProperty(feedback, "scrollHeight", { configurable: true, value: 0 });
  for (let i = 2; i <= 10; i++) {
    connect.mockRejectedValueOnce(`Failure ${i}`);
    await user.click(save);
    expect(sheet.getByRole("alert")).toBe(alert);
    expect(alert).toHaveTextContent(`Failure ${i}`);
    expect(alert).not.toHaveTextContent("Scroll for details");
  }
  expect(connect).toHaveBeenCalledTimes(10);
  expect(address).toHaveValue("north.test:8080");
  expect(save).toBeEnabled();
  expect(dialog.querySelectorAll(".hint")).toHaveLength(1);
  expect(getComputedStyle(dialog.querySelector(".fields")!).overflow).toBe("auto");
  expect(getComputedStyle(alert).overflow).toBe("auto");
  await user.keyboard("{Escape}");
  expect(dialog).not.toBeInTheDocument();
  expect(trigger).toHaveFocus();
});

it("focuses the native Add shortcut and dismisses via Cancel or the backdrop", async () => {
  const { user } = await picker({ stations, addSheet: true });
  expect(screen.getByRole("textbox", { name: "Address" })).toHaveFocus();
  await user.click(screen.getByRole("button", { name: "Cancel" }));
  const trigger = screen.getByRole("button", { name: "+ Add a Station" });
  expect(trigger).toHaveFocus();
  await user.click(trigger);
  await user.click(screen.getByRole("dialog").parentElement!);
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(trigger).toHaveFocus();
});

function stationAction(station: string, action: string) {
  const item = screen.getByRole("radio", { name: station }).closest("li")!;
  return within(item).getByRole("button", { name: action });
}

it("makes Remove modal, starts on Cancel, wraps Tab both ways and restores the trigger on Escape", async () => {
  const { user, remove } = await picker({ stations });
  const trigger = stationAction("Station 7", "Remove");
  await user.click(trigger);
  const dialog = screen.getByRole("dialog", { name: "Remove Station" });
  const cancel = within(dialog).getByRole("button", { name: "Cancel" });
  const confirm = within(dialog).getByRole("button", { name: "Remove" });
  const stage = document.querySelector<HTMLElement>(".picker-list")!;
  expect(stage.inert).toBe(true);
  expect(dialog).toHaveAttribute("aria-modal", "true");
  expect(dialog).toHaveAccessibleDescription(/Remove Station 7\?/);
  expect(cancel).toHaveFocus();
  await user.tab({ shift: true });
  expect(confirm).toHaveFocus();
  await user.tab();
  expect(cancel).toHaveFocus();
  await user.click(dialog.parentElement!);
  await user.keyboard("{Escape}");
  expect(dialog).not.toBeInTheDocument();
  expect(stage.inert).toBe(false);
  expect(trigger).toHaveFocus();
  expect(remove).not.toHaveBeenCalled();
});

it("cancels Remove without replacing the triggering row or discarding an unsaved edit", async () => {
  const { user, remove } = await picker({ stations });
  await user.click(stationAction("Station 0", "Rename"));
  const input = screen.getByRole("textbox", { name: "Station name" });
  await user.type(input, " draft");
  const trigger = stationAction("Station 0", "Remove");
  await user.click(trigger);
  await user.click(screen.getByRole("button", { name: "Cancel" }));
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(trigger).toHaveFocus();
  expect(input).toHaveValue("Station 0 draft");
  expect(remove).not.toHaveBeenCalled();
});

it("keeps a pending removal locked through repeated activation, Escape, Cancel and a late probe", async () => {
  const view = { stations };
  const { user, remove, status } = await picker(view);
  const pending = deferred<void>();
  remove.mockReturnValue(pending.promise);
  await user.click(stationAction("Station 1", "Remove"));
  const dialog = screen.getByRole("dialog");
  const confirm = within(dialog).getByRole("button", { name: "Remove" });
  const cancel = within(dialog).getByRole("button", { name: "Cancel" });
  await user.dblClick(confirm);
  status.resolve([{ id: "https://s1.test", online: false }]);
  await status.promise;
  expect(document.querySelector(".dot.offline")).toBeInTheDocument();
  expect(remove).toHaveBeenCalledExactlyOnceWith({ id: "https://s1.test" });
  expect(confirm).toBeDisabled();
  expect(cancel).toBeDisabled();
  expect(dialog).toHaveAttribute("aria-busy", "true");
  await user.keyboard("{Escape}{Tab}");
  await user.click(cancel);
  expect(dialog).toHaveFocus();
  view.stations = stations.filter((station) => station.id !== "https://s1.test");
  pending.resolve();
  expect(await screen.findByRole("button", { name: "Open Local" })).toBeEnabled();
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(screen.queryByRole("radio", { name: "Station 1" })).toBeNull();
  expect(screen.getByRole("radio", { name: "Local" })).toHaveFocus();
});

it("reports a rejected removal, restores focus to the same trigger and allows retry", async () => {
  const { user, remove } = await picker({ stations });
  remove.mockRejectedValueOnce("Station is in use");
  const trigger = stationAction("Station 0", "Remove");
  await user.click(trigger);
  await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Remove" }));
  expect(screen.getByRole("alert")).toHaveTextContent("Station is in use");
  expect(trigger).toHaveFocus();
  expect(trigger).toBeEnabled();
  await user.keyboard("{Enter}");
  expect(screen.getByRole("button", { name: "Cancel" })).toHaveFocus();
  expect(screen.queryByText("Station is in use")).toBeNull();
  await user.keyboard("{Escape}");
});

it("locks pending Rename against a second save or Remove, retaining the draft on probe and failure", async () => {
  const { user, rename, status } = await picker({ stations });
  const pending = deferred<void>();
  rename.mockReturnValue(pending.promise);
  await user.click(stationAction("Station 0", "Rename"));
  const input = screen.getByRole("textbox", { name: "Station name" });
  const trigger = stationAction("Station 0", "Remove");
  await user.type(input, " draft{Enter}");
  expect(screen.getByRole("status")).toHaveFocus();
  status.resolve([{ id: "https://s0.test", online: true }]);
  await status.promise;
  expect(document.querySelector(".dot.online")).toBeInTheDocument();
  await user.click(screen.getByRole("button", { name: "Save" }));
  expect(rename).toHaveBeenCalledExactlyOnceWith({ id: "https://s0.test", name: "Station 0 draft" });
  expect(trigger).toBeDisabled();
  await user.click(trigger);
  expect(screen.queryByRole("dialog")).toBeNull();
  pending.reject("Name not available");
  expect(await screen.findByRole("alert")).toHaveTextContent("Name not available");
  expect(input).toHaveFocus();
  expect(input).toHaveValue("Station 0 draft");
  expect(trigger).toBeEnabled();
});

it("returns to the renamed row without changing the selected Station", async () => {
  const view = { stations };
  const { user, rename } = await picker(view);
  await user.click(stationAction("Station 0", "Rename"));
  await user.type(screen.getByRole("textbox", { name: "Station name" }), " draft");
  view.stations = stations.map((station) =>
    station.name === "Station 0" ? { ...station, name: "Station 0 draft" } : station,
  );
  await user.click(screen.getByRole("button", { name: "Save" }));
  expect(rename).toHaveBeenCalledOnce();
  expect(stationAction("Station 0 draft", "Rename")).toHaveFocus();
  expect(screen.getByRole("radio", { name: "Station 1" })).toBeChecked();
});

it("updates availability during Open without unlocking the picker or replacing its message", async () => {
  const { user, connect, status } = await picker({ stations });
  const pending = deferred<void>();
  connect.mockReturnValueOnce(pending.promise);
  const open = screen.getByRole("button", { name: "Open Station 1" });
  const feedback = screen.getByRole("status");
  await user.click(open);
  status.resolve([{ id: "https://s1.test", online: true }]);
  await status.promise;
  expect(screen.getByRole("radio", { name: "Station 1" })).toHaveAccessibleDescription("s1.test Online");
  expect(feedback).toHaveTextContent("Opening the Station");
  expect(open).toBeDisabled();
  expect(screen.getByRole("button", { name: "+ Add a Station" })).toBeDisabled();
  pending.reject("Could not open Station 1");
  expect(await screen.findByRole("alert")).toBe(feedback);
  expect(open).toBeEnabled();
  expect(open).toHaveFocus();
});

it("selects and opens from a scrollable list with keyboard or pointer without losing focus to status updates", async () => {
  const { user, status, connect } = await picker({ stations });
  const list = screen.getByRole("list", { name: "Stations" });
  const open = screen.getByRole("button", { name: "Open Station 1" });
  expect(getComputedStyle(list).overflowY).toBe("auto");
  expect(list).not.toContainElement(open);
  const radios = within(list).getAllByRole("radio");
  expect(radios).toHaveLength(9);
  expect(within(list).getAllByText("Local")).toHaveLength(1);
  expect(radios[2]).toBeChecked();
  expect(radios[2]).toHaveFocus();
  await user.keyboard("{Home}");
  expect(radios[0]).toBeChecked();
  await user.keyboard("{ArrowDown}");
  expect(radios[1]).toBeChecked();
  await user.keyboard("{End}");
  expect(radios[8]).toBeChecked();
  expect(open).toHaveTextContent("Open Station 7");
  status.resolve([{ id: "https://s7.test", online: false }, { id: "local", online: true }]);
  await screen.findByText("Offline", { selector: ":not([hidden])" });
  expect(radios[8]).toHaveFocus();
  expect(radios[8]).toHaveAccessibleDescription("s7.test Offline");
  expect(list.querySelectorAll(".dot.online")).toHaveLength(1);
  connect.mockRejectedValueOnce("Station unavailable");
  await user.keyboard("{Enter}");
  expect(connect).toHaveBeenCalledExactlyOnceWith({ id: "https://s7.test" });
  expect(screen.getByRole("alert")).toHaveTextContent("Station unavailable");
  expect(radios[8]).toHaveFocus();
  expect(open).toBeEnabled();
  await user.click(within(list).getByText("Local"));
  expect(radios[0]).toBeChecked();
  expect(open).toHaveTextContent("Open Local");
  expect(screen.queryByRole("alert")).toBeNull();
  await user.click(open);
  expect(connect).toHaveBeenLastCalledWith({ mode: "local", id: "local" });
});
