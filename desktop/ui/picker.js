const app = document.querySelector("#app");

function invoke(command, args) {
  const internals = window.__TAURI_INTERNALS__;
  if (!internals || typeof internals.invoke !== "function") {
    return Promise.reject(new Error("This page only runs inside the Meridian window."));
  }
  return internals.invoke(command, args ?? {});
}

function errorText(error) {
  if (typeof error === "string" && error.trim() !== "") return error;
  if (error && typeof error === "object" && "message" in error && error.message) {
    return String(error.message);
  }
  return "Could not open the Station.";
}

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

function logo(small) {
  const wrap = el("div", small ? "logo-wrap small" : "logo-wrap");
  const img = document.createElement("img");
  img.src = "mark.svg";
  img.alt = "";
  img.width = small ? 64 : 104;
  img.height = small ? 64 : 104;
  wrap.append(img);
  return wrap;
}

let state = null;
let selectedId = "local";
let picked = false;
let renaming = null;
let sawAdd = false;
let busy = false;

function setBusy(next) {
  busy = next;
  for (const control of app.querySelectorAll("input, button")) control.disabled = next;
}

function showStatus(status, message, isError = false) {
  status.classList.toggle("error", isError);
  status.setAttribute("role", isError ? "alert" : "status");
  status.textContent = message || "";
  status.scrollTop = 0;
  status.tabIndex = -1;
  // Overlay scrollbars are often hidden until the user starts scrolling.
  if (status.scrollHeight > status.clientHeight) {
    status.tabIndex = 0;
    status.prepend(el("strong", "scroll-cue", "Scroll for details · "));
  }
}

async function connect(args, status, trigger) {
  if (busy) return;
  // A pointer click need not focus its button in WebKit.
  const focused = app.contains(document.activeElement) ? document.activeElement : trigger;
  showStatus(status, args.mode === "local" ? "Connecting to the local Station…" : "Opening the Station…");
  setBusy(true);
  try {
    // On success the native window navigates away. Stay locked until then.
    await invoke("gateway_connect", args);
  } catch (error) {
    setBusy(false);
    showStatus(status, errorText(error), true);
    focused.focus();
  }
}

function field(label, optional, input) {
  const wrap = el("label", "field");
  const title = el("span");
  title.append(label);
  if (optional) title.append(el("em", null, "Optional"));
  wrap.append(title, input);
  return wrap;
}

function remoteForm(sheet, status, dismiss) {
  const form = el("form", sheet ? "sheet" : "remote-panel");
  const header = document.createElement("header");
  header.append(sheet ? el("h1", null, "Add a Station") : el("strong", null, "Remote Station"));
  const close = el("button", "icon-button", "×");
  close.type = "button";
  close.setAttribute("aria-label", "Close");
  close.addEventListener("click", dismiss);
  header.append(close);
  const name = document.createElement("input");
  name.placeholder = sheet ? "North" : "Spark";
  name.autocomplete = "off";
  const address = document.createElement("input");
  address.className = "mono";
  address.placeholder = sheet ? "10.0.0.8:8080" : "spark.local:8080";
  address.spellcheck = false;
  address.autocomplete = "off";
  address.required = true;
  const fields = el("div", "fields");
  fields.append(
    field("Name", true, name),
    field("Address", false, address),
    el("p", "hint", "Host and port. Sign-in stays on the Station. Meridian doesn’t save that page’s token."),
  );
  form.append(header, fields);
  const row = el("div", "row");
  if (sheet) {
    form.setAttribute("role", "dialog");
    form.setAttribute("aria-modal", "true");
    form.setAttribute("aria-label", "Add a Station");
    form.append(status);
    const cancel = el("button", "secondary", "Cancel");
    cancel.type = "button";
    cancel.addEventListener("click", dismiss);
    row.append(cancel);
  }
  const submit = el("button", null, sheet ? "Add Station" : "Connect");
  submit.type = "submit";
  row.append(submit);
  form.append(row);
  form.addEventListener("submit", (event) => {
    event.preventDefault();
    void connect({ mode: "remote", url: address.value.trim(), name: name.value.trim() || null }, status, address);
  });
  form.addEventListener("keydown", (event) => {
    if (event.key === "Escape" && !event.isComposing && !busy) dismiss();
  });
  return { form, address };
}

function renderWelcome(status) {
  const root = el("section", "welcome");
  const intro = el("div", "welcome-intro");
  intro.append(logo(false), el("h1", null, "Meridian"));
  intro.append(el("p", "tagline", state && state.mac ? "Run Meridian on this Mac" : "Run Meridian on this computer"));
  const actions = el("div", "welcome-actions");
  const start = el("button", null, "Get started");
  start.type = "button";
  start.addEventListener("click", () => void connect({ mode: "local" }, status, start));
  const link = el("button", "text-link", "Connect to a remote Station");
  link.type = "button";
  link.setAttribute("aria-expanded", "false");
  const arrow = el("span", null, " ›");
  arrow.setAttribute("aria-hidden", "true");
  link.append(arrow);
  const { form, address } = remoteForm(false, status, () => toggle(false));
  form.hidden = true;
  function toggle(open) {
    root.classList.toggle("expanded", open);
    link.setAttribute("aria-expanded", String(open));
    arrow.textContent = open ? " ▾" : " ›";
    form.hidden = !open;
    showStatus(status, "");
    (open ? address : link).focus();
  }
  link.addEventListener("click", () => toggle(form.hidden));
  actions.append(start, link);
  root.append(intro, actions, form, status);
  return root;
}

function renderList(status) {
  const stage = el("div", "picker-list");
  stage.append(logo(true), el("h1", null, "Meridian"), el("p", null, "Choose a Station"));
  const card = el("section", "station-card");
  const list = document.createElement("ul");
  list.setAttribute("aria-label", "Stations");
  const stations = state.stations || [];
  let selected = stations.find((station) => station.id === selectedId) || stations[0];
  const open = el("button", null, selected ? `Open ${selected.name}` : "Open");
  open.type = "button";
  open.addEventListener("click", () => {
    if (!selected) return;
    void connect(selected.local ? { mode: "local", id: "local" } : { id: selected.id }, status, open);
  });
  for (const [index, station] of stations.entries()) {
    const item = document.createElement("li");
    const row = el("div", "station");
    row.dataset.id = station.id;
    const radio = el("input", "station-choice");
    radio.type = "radio";
    radio.name = "station";
    radio.checked = station === selected;
    radio.setAttribute("aria-label", station.name);
    radio.setAttribute("aria-describedby", `host-${index} availability-${index}`);
    row.addEventListener("click", (event) => {
      if (event.target.closest("button, input") || radio.disabled) return;
      radio.focus();
      radio.click();
    });
    radio.addEventListener("change", () => {
      picked = true;
      selectedId = station.id;
      selected = station;
      open.textContent = `Open ${station.name}`;
      showStatus(status, "");
      row.scrollIntoView?.({ block: "nearest" });
    });
    radio.addEventListener("keydown", (event) => {
      if (event.key === "Enter") {
        event.preventDefault();
        open.click();
      } else if (event.key === "Home" || event.key === "End") {
        event.preventDefault();
        const target = event.key === "Home" ? list.firstElementChild : list.lastElementChild;
        const choice = target.querySelector(".station-choice");
        choice.focus();
        choice.click();
      }
    });
    const copy = el("span", "station-copy");
    const name = el("span", "station-name");
    if (renaming === station.id) {
      const input = document.createElement("input");
      input.className = "rename-input";
      input.setAttribute("aria-label", "Station name");
      input.value = station.name;
      input.addEventListener("keydown", (event) => {
        if (busy || event.isComposing) return;
        if (event.key === "Escape") {
          renaming = null;
          render();
        }
        if (event.key === "Enter") {
          event.preventDefault();
          void saveName(station.id, input, status);
        }
      });
      name.append(input);
    } else {
      name.append(el("span", "station-title", station.name));
      if (station.local && station.name.trim().toLowerCase() !== "local") name.append(el("span", "badge", "Local"));
    }
    const host = el("span", "station-host");
    const address = el("span", "mono", station.local ? "This computer" : station.host);
    address.id = `host-${index}`;
    const availability = el("span", "offline-label");
    availability.id = `availability-${index}`;
    host.append(el("span", "dot"), address, availability);
    copy.append(name, host);
    row.append(radio, copy);
    updateStatusDot(row, station.online);
    const actions = el("span", "row-actions");
    const rename = el("button", "quiet rename", renaming === station.id ? "Save" : "Rename");
    rename.type = "button";
    rename.addEventListener("click", () => {
      if (renaming === station.id) {
        void saveName(station.id, row.querySelector(".rename-input"), status);
        return;
      }
      renaming = station.id;
      render();
    });
    actions.append(rename);
    if (!station.local) {
      const remove = el("button", "quiet remove", "Remove");
      remove.type = "button";
      remove.addEventListener("click", () => showConfirm(station, remove, status));
      actions.append(remove);
    }
    row.append(actions);
    item.append(row);
    list.append(item);
  }
  card.append(list);
  const add = el("button", "add-station", "+ Add a Station");
  add.type = "button";
  add.addEventListener("click", () => showAdd(add));
  stage.append(card, open, add, status);
  return stage;
}

async function saveName(id, input, status) {
  if (busy) return;
  setBusy(true);
  showStatus(status, "Saving Station name…");
  status.focus();
  try {
    await invoke("gateway_rename", { id, name: input.value });
    renaming = null;
    await refresh(id);
  } catch (error) {
    setBusy(false);
    showStatus(status, errorText(error), true);
    input.focus();
  }
}

function showAdd(trigger) {
  const stage = trigger.closest(".picker-list");
  const backdrop = el("div", "backdrop");
  function dismiss() {
    if (busy) return;
    backdrop.remove();
    stage.inert = false;
    trigger.focus();
  }
  const status = el("p", "picker-status");
  const { form, address } = remoteForm(true, status, dismiss);
  backdrop.append(form);
  backdrop.addEventListener("click", (event) => {
    if (event.target === backdrop) dismiss();
  });
  stage.inert = true;
  app.append(backdrop);
  showStatus(status, "");
  address.focus();
}

function showConfirm(station, trigger, status) {
  const stage = trigger.closest(".picker-list");
  if (busy || stage.inert) return;
  showStatus(status, "");
  const backdrop = el("div", "backdrop");
  const dialog = el("section", "confirm");
  dialog.tabIndex = -1;
  dialog.setAttribute("role", "dialog");
  dialog.setAttribute("aria-modal", "true");
  dialog.setAttribute("aria-label", "Remove Station");
  const title = el("h1", null, `Remove ${station.name}?`);
  title.id = "remove-title";
  const note = el("p", null, "Meridian forgets this address. The Station itself is left as it is.");
  note.id = "remove-note";
  dialog.setAttribute("aria-describedby", "remove-title remove-note");
  dialog.append(title, note);
  function dismiss() {
    if (busy) return;
    backdrop.remove();
    stage.inert = false;
    trigger.focus();
  }
  const row = el("div", "row");
  const cancel = el("button", "secondary", "Cancel");
  cancel.type = "button";
  cancel.addEventListener("click", dismiss);
  // Removing is destructive, so it does not get the accent of a primary action.
  const remove = el("button", "danger", "Remove");
  remove.type = "button";
  remove.addEventListener("click", async () => {
    if (busy) return;
    setBusy(true);
    dialog.setAttribute("aria-busy", "true");
    remove.textContent = "Removing…";
    // Both buttons are disabled until the native call and refresh finish.
    dialog.focus();
    try {
      await invoke("gateway_remove", { id: station.id });
      if (renaming === station.id) renaming = null;
      if (selectedId === station.id) selectedId = "local";
      await refresh();
    } catch (error) {
      setBusy(false);
      dismiss();
      showStatus(status, errorText(error), true);
    }
  });
  dialog.addEventListener("keydown", (event) => {
    if (event.key === "Escape" && !event.isComposing) {
      event.preventDefault();
      dismiss();
    } else if (event.key === "Tab") {
      event.preventDefault();
      if (!busy) (document.activeElement === cancel ? remove : cancel).focus();
    }
  });
  // Clicking the message or backdrop must not move focus to the document.
  backdrop.addEventListener("mousedown", (event) => {
    if (busy || !event.target.closest("button")) event.preventDefault();
  });
  row.append(cancel, remove);
  dialog.append(row);
  backdrop.append(dialog);
  stage.inert = true;
  app.append(backdrop);
  cancel.focus();
}

function render({ message = state?.message, isError = state?.phase === "error", renamedId } = {}) {
  const status = el("p", "picker-status");
  status.id = "status";
  const first = !state || state.firstRun;
  app.replaceChildren(first ? renderWelcome(status) : renderList(status));
  showStatus(status, message, isError);
  const choice = app.querySelector(".station-choice:checked");
  choice?.scrollIntoView?.({ block: "nearest" });
  if (!first && state.addSheet && !sawAdd && state.phase !== "starting") {
    sawAdd = true;
    showAdd(app.querySelector(".add-station"));
  } else if (!first && state.phase !== "starting") {
    const renamed = renamedId && Array.from(app.querySelectorAll(".station"))
      .find((row) => row.dataset.id === renamedId);
    (renamed?.querySelector(".rename") || app.querySelector(".rename-input") || choice)?.focus();
  }
}

async function refresh(renamedId) {
  try {
    state = await invoke("gateway_state");
    const current = (state.stations || []).find((station) => station.current);
    if (!picked && current) selectedId = current.id;
    render({ renamedId });
    setBusy(state.phase === "starting");
    if (state.phase === "starting") window.setTimeout(refresh, 400);
    void loadStatus(state);
  } catch (error) {
    setBusy(false);
    render({ message: errorText(error), isError: true });
  }
}

function updateStatusDot(row, online) {
  const dot = row.querySelector(".dot");
  dot.classList.toggle("online", online === true);
  dot.classList.toggle("offline", online === false);
  const availability = row.querySelector(".offline-label");
  availability.hidden = online !== false;
  availability.textContent = online === undefined ? "" : online ? "Online" : "Offline";
}

async function loadStatus(view) {
  try {
    const statuses = await invoke("gateway_status");
    if (!Array.isArray(statuses) || state !== view) return;
    const online = new Map(statuses.map((item) => [item.id, item.online === true]));
    for (const station of view.stations || []) station.online = online.get(station.id);
    for (const row of app.querySelectorAll(".station")) updateStatusDot(row, online.get(row.dataset.id));
  } catch {
    // Dots stay unknown. Opening a Station does not wait on this.
  }
}

void refresh();
