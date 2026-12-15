import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  lazy,
  Suspense,
  useCallback,
  useEffect,
  useEffectEvent,
  useLayoutEffect,
  useMemo,
  useReducer,
  useRef,
  useState,
  useSyncExternalStore,
  type KeyboardEvent as ReactKeyboardEvent,
} from "react";
import {
  Link,
  NavLink,
  Outlet,
  useLocation,
  useNavigate,
} from "react-router-dom";

import { normalizeAPIError } from "../api/client";
import type { BoardPage, Project, Thread } from "../api/generated/types.gen";
import { queries } from "../api/queries";
import {
  AuthenticationState,
  isUnauthenticated,
  TEAM_SIGN_IN_PATH,
} from "../components/Authentication";
import { DeleteProjectDialog } from "../components/DeleteProjectDialog";
import { PullRequestsRailButton } from "../components/PullRequestsPane";
import { openSubagentIds, useLinkedSubagents } from "../components/subagentTabs";
import { safeInline } from "../components/threadText";
import { GitHubReconnectBanner } from "../components/GitHubConnect";
import { UsageIndicator } from "./UsageIndicator";
import { GatewayIndicator, useDesktopGateway } from "./GatewayIndicator";
import { NewProjectDialog } from "../components/NewProjectDialog";
import { NewSessionDialog } from "../components/NewSessionDialog";
import { isStarting } from "../components/startup";
import { ProjectTree } from "./ProjectTree";
import { CapsuleOutline } from "../components/ui/CapsuleOutline";
import { ErrorBoundary } from "../components/ui/ErrorBoundary";
import { containTab, topModal, useInert } from "../components/ui/focus";
import { HarnessMark } from "../components/ui/HarnessMark";
import { ListSkeleton } from "../components/ui/loading";
import { usePresence } from "../components/ui/motion";
import { MeridianMark } from "../components/ui/MeridianMark";
import {
  AccountIcon,
  ChangesIcon,
  ChevronIcon,
  CommandIcon,
  FilesIcon,
  GatewayIcon,
  GearIcon,
  QueueIcon,
  MenuIcon,
  PinIcon,
  PlusIcon,
  PreviewIcon,
  SearchIcon,
  RoutineIcon,
  SettingsIcon,
  TerminalIcon,
  ThreadIcon,
  TrashIcon,
} from "../components/ui/Icons";
import {
  closeSettingsSearch,
  isSettingsSection,
  openSettingsSearch,
  settingsShortcutKeys,
  useSettingsSection,
  type SettingsSectionId,
} from "../settings/settingsNavigation";
import {
  defaultSession,
  describeCapsule,
  destinationAfterProjectDelete,
  formatExpiry,
  harnessName,
  relativeTime,
  rollupSummary,
  sessionName,
  sessionPath,
  type ActivityGroup,
  type CapsuleSession,
} from "./capsuleActivity";
import { CommandPalette, KeyboardShortcutsDialog } from "./CommandPalette";
import { desktopBridge } from "./desktop";
import { useDesktopAlertStatus } from "./desktopAlerts";
import { StationSwitcher } from "./StationSwitcher";
import {
  bindStationActions,
  hasStationSwitcher,
  isStationShortcut,
  runStationAction,
  stationNeedsDraftWarning,
  type StationAction,
} from "./stationSwitch";
import { StationAwareUpdateNotice } from "./DesktopUpdateNotice";
import {
  GO_PREFIX_MS,
  nextNeedingMePath,
} from "./needsYou";
import {
  buildPaletteCommands,
  isApplePlatform,
  paletteShortcut,
  type CapsuleActionRequest,
  type PaletteCommand,
} from "./paletteCommands";
import { useNeedsYouAlerts } from "./useNeedsYouAlerts";
import { NotesToReview } from "../components/NotesToReview";
import { useWorkingSet, type WorkingSetItem } from "./useWorkingSet";
import { pinnableThread, setThreadPinned } from "./pins";
import { requestedTool, WorkspaceContext, type ContextTab } from "./WorkspaceContext";
import {
  CapsuleToolsContext,
  type CapsuleToolsActions,
  type RequestedWorkspaceFile,
} from "./capsuleToolsContext";
import { ContextResizer, contextPanelPixelWidth, contextWidthStyle, readContextWidth } from "./ContextResizer";

const SettingsDialog = lazy(() =>
  import("../settings/SettingsDialog").then((module) => ({
    default: module.SettingsDialog,
  })),
);

const pathID = (pathname: string, resource: string) => {
  const match = pathname.match(new RegExp(`/ui/${resource}/([^/]+)`));
  return match?.[1] ? decodeURIComponent(match[1]) : "";
};

const isTypingTarget = (target: EventTarget | null) => {
  if (!(target instanceof HTMLElement)) return false;
  return (
    target.matches("input, textarea, select, button, [contenteditable=true]") ||
    Boolean(target.closest(".terminal-host"))
  );
};

const inTerminal = (target: EventTarget | null) =>
  target instanceof Element && Boolean(target.closest(".terminal-host"));

// ⌘K on Apple platforms and Ctrl+K elsewhere. Ctrl+K is the shell's
// kill-line, so it is never taken from a focused terminal.
const isPaletteShortcut = (event: KeyboardEvent) => {
  if (event.key.toLowerCase() !== "k" || event.altKey || event.shiftKey) return false;
  if (isApplePlatform()) return event.metaKey && !event.ctrlKey;
  return event.ctrlKey && !event.metaKey && !inTerminal(event.target);
};

const isSettingsShortcut = (event: KeyboardEvent) => {
  if (event.key !== "," || event.altKey || event.shiftKey) return false;
  if (isApplePlatform()) return event.metaKey && !event.ctrlKey;
  return event.ctrlKey && !event.metaKey && !inTerminal(event.target);
};

// ⌘N on Apple platforms and Ctrl+N elsewhere. Ctrl+N stays with a focused
// terminal. It starts a Capsule in the open Project, or asks which Project
// when none is open.
const isNewCapsuleShortcut = (event: KeyboardEvent) => {
  if (event.key.toLowerCase() !== "n" || event.altKey || event.shiftKey) return false;
  if (isApplePlatform()) return event.metaKey && !event.ctrlKey;
  return event.ctrlKey && !event.metaKey && !inTerminal(event.target);
};

const stationShortcut = (event: KeyboardEvent) =>
  isStationShortcut(
    event,
    isApplePlatform(),
    !isApplePlatform() && inTerminal(event.target),
  );

const MAX_RECENT = 5;

// Tools start closed on every layout. Open and closed are not stored, so a
// reload or a new Thread uses the full width until the operator opens a tool.
// A route that names a tool still opens it. The primary terminal does not
// also open the side terminal.
function shouldOpenTools(tab: ContextTab | undefined, cliSession: boolean) {
  if (!tab) return false;
  if (tab === "terminal" && cliSession) return false;
  return true;
}

export type ShellOutletContext = {
  openNewProject: () => void;
  openDeleteProject: (project: Project) => void;
  // openNewSession opens the New Capsule dialog, on a Project when given.
  openNewSession: (projectId?: string) => void;
};

export function ActivityDot({ group }: { group: ActivityGroup }) {
  return <span className={`state-dot ui-activity-dot activity-dot-${group}`} aria-hidden="true" />;
}

export { sessionPath };

function SessionList({
  capsuleId,
  sessions,
  selected,
  now,
}: {
  capsuleId: string;
  sessions: CapsuleSession[];
  selected: string;
  now: number;
}) {
  return (
    <ul className="session-list" aria-label="Sessions">
      {sessions.map((session) => (
        <li key={session.id}>
          <Link
            to={sessionPath(capsuleId, session.id)}
            className={session.id === selected ? "selected" : undefined}
            aria-current={session.id === selected ? "page" : undefined}
            title={`${sessionName(session)} · ${harnessName(session.harness)}`}
          >
            <ActivityDot group={session.group} />
            <HarnessMark harness={session.harness} />
            <span className="session-list-label">
              {sessionName(session)}
              <small>{session.label}</small>
            </span>
            <time dateTime={session.since}>{relativeTime(session.since, now)}</time>
          </Link>
        </li>
      ))}
    </ul>
  );
}

function subscribeOnline(onChange: () => void) {
  window.addEventListener("online", onChange);
  window.addEventListener("offline", onChange);
  return () => {
    window.removeEventListener("online", onChange);
    window.removeEventListener("offline", onChange);
  };
}

function getOnlineSnapshot() {
  return typeof navigator === "undefined" ? true : navigator.onLine;
}

function useOnline() {
  return useSyncExternalStore(subscribeOnline, getOnlineSnapshot, () => true);
}

type NotificationPermissionState = NotificationPermission | "unsupported";

function notificationPermission(): NotificationPermissionState {
  return typeof Notification === "undefined" ? "unsupported" : Notification.permission;
}

const notificationListeners = new Set<() => void>();
let notificationOverride: NotificationPermissionState | undefined;

function emitNotificationChange() {
  for (const listener of notificationListeners) listener();
}

function getNotificationSnapshot(): NotificationPermissionState {
  return notificationOverride ?? notificationPermission();
}

function subscribeNotificationPermission(onChange: () => void) {
  notificationListeners.add(onChange);
  if (typeof Notification === "undefined") {
    return () => {
      notificationListeners.delete(onChange);
      if (notificationListeners.size === 0) notificationOverride = undefined;
    };
  }
  let cancelled = false;
  let status: PermissionStatus | undefined;
  const sync = () => {
    if (cancelled) return;
    notificationOverride = undefined;
    onChange();
  };
  navigator.permissions
    ?.query({ name: "notifications" as PermissionName })
    .then((result) => {
      if (cancelled) return;
      status = result;
      sync();
      result.addEventListener("change", sync);
    })
    .catch(() => undefined);
  return () => {
    cancelled = true;
    notificationListeners.delete(onChange);
    if (notificationListeners.size === 0) notificationOverride = undefined;
    status?.removeEventListener("change", sync);
  };
}

async function requestBrowserNotificationPermission() {
  if (typeof Notification === "undefined") return;
  try {
    notificationOverride = await Notification.requestPermission();
    emitNotificationChange();
  } catch {
    // Browser refused or dismissed the permission prompt.
  }
}

function GatewaySettingsButton() {
  const bridge = desktopBridge();
  const open = bridge?.openGatewaySettings;
  if (!open || hasStationSwitcher(bridge)) return null;
  return (
    <button type="button" onClick={() => open()}>
      <GatewayIcon />
      Station
    </button>
  );
}

// Opt-in uses the browser Notification permission only. Nothing is written to
// browser storage: drafts stay in memory, and there is no phone push.
// The desktop shell posts the same content-free alert itself.
function NotificationOptIn({ onSettings }: { onSettings: () => void }) {
  const bridge = desktopBridge();
  const alertStatus = useDesktopAlertStatus();
  const permission = useSyncExternalStore(
    subscribeNotificationPermission,
    getNotificationSnapshot,
    () => "unsupported",
  );
  if (bridge) {
    return (
      <button
        type="button"
        className="status-notify"
        title="Test desktop alerts in General settings. Check system notification permissions if alerts don't appear."
        onClick={onSettings}
      >
        {alertStatus === "failed" ? "Alert failed" : "Desktop alerts"}
      </button>
    );
  }
  if (permission === "unsupported") return null;
  if (permission === "granted") {
    return (
      <span
        className="status-notify-state"
        title='Alerts stay content-free: a count and "Meridian needs you". Nothing is sent to a phone.'
      >
        Alerts on
      </span>
    );
  }
  if (permission === "denied") {
    return (
      <span
        className="status-notify-state"
        title="This browser has blocked notifications for Meridian."
      >
        Alerts blocked
      </span>
    );
  }
  return (
    <button
      type="button"
      className="status-notify"
      aria-label="Enable browser notifications"
      title='Ask this browser for notifications. Alerts stay content-free: a count and "Meridian needs you".'
      onClick={() => {
        void requestBrowserNotificationPermission();
      }}
    >
      Notify me
    </button>
  );
}

const statusGroups: { group: ActivityGroup; label: string }[] = [
  { group: "attention", label: "Needs attention" },
  { group: "working", label: "Working" },
  { group: "finished", label: "Ready for review" },
];

// The status bar reports daemon reachability from the capabilities query,
// which records no Capsule activity, and counts only the working set the
// sidebar already derives. The API exposes no resource metrics to show.
function StatusBar({ items, onOpenSettings }: { items: WorkingSetItem[]; onOpenSettings: (section: SettingsSectionId) => void }) {
  const online = useOnline();
  const capabilities = useQuery({ ...queries.capabilities(), refetchInterval: 15_000 });
  const provider = capabilities.data?.providerVersion ?? "";
  const mode = useQuery(queries.authenticationMode());
  const failure = capabilities.isError ? normalizeAPIError(capabilities.error) : undefined;
  const teamSignIn = online && failure?.status === 401 && mode.data?.mode === "team";
  const connection = !online
    ? { state: "offline", label: "Offline", title: "This browser is offline" }
    : failure
      ? failure.status === 401
        ? { state: "offline", label: "Sign-in required", title: "The daemon rejected this browser session" }
        : { state: "offline", label: "Daemon unreachable", title: failure.message }
      : capabilities.isPending
        ? { state: "pending", label: "Connecting…", title: "Contacting the daemon" }
        : { state: "online", label: "Connected", title: "The daemon API is reachable" };
  return (
    <footer className="status-bar" aria-label="Status bar">
      <span
        className={`status-connection ${connection.state}`}
        role="status"
        title={connection.title}
      >
        <i aria-hidden="true" />
        {teamSignIn ? (
          <a className="status-connection-label" href={TEAM_SIGN_IN_PATH}>
            Sign in
          </a>
        ) : (
          <span className="status-connection-label">{connection.label}</span>
        )}
      </span>
      {provider && (
        <span className="status-provider" title="Capsule provider">
          <span className="sr-only">Provider </span>
          {provider}
        </span>
      )}
      <GatewayIndicator />
      <UsageIndicator onOpenSettings={() => onOpenSettings("models")} />
      <div className="status-trailing">
        <NotificationOptIn onSettings={() => onOpenSettings("general")} />
        <nav className="status-counts" aria-label="Capsule activity summary">
          {statusGroups.map(({ group, label }) => {
            const count = items.filter((item) => item.activity.group === group).length;
            return (
              <Link
                key={group}
                to="/ui/"
                className={count === 0 ? "empty" : undefined}
                aria-label={`${label}: ${count}`}
                title={label}
              >
                <ActivityDot group={group} />
                {count}
                <span className="status-long" aria-hidden="true">
                  {label.toLowerCase()}
                </span>
              </Link>
            );
          })}
        </nav>
      </div>
    </footer>
  );
}

const CLOCK_INTERVAL_MS = 30_000;
let clockNow = Date.now();
const clockListeners = new Set<() => void>();
let clockTimer: number | undefined;

function subscribeClock(onChange: () => void) {
  clockListeners.add(onChange);
  if (clockTimer === undefined && typeof window !== "undefined") {
    clockNow = Date.now();
    clockTimer = window.setInterval(() => {
      clockNow = Date.now();
      for (const listener of clockListeners) listener();
    }, CLOCK_INTERVAL_MS);
  }
  return () => {
    clockListeners.delete(onChange);
    if (clockListeners.size === 0 && clockTimer !== undefined && typeof window !== "undefined") {
      window.clearInterval(clockTimer);
      clockTimer = undefined;
    }
  };
}

function getClockSnapshot() {
  return clockNow;
}

type ShellState = {
  filter: string;
  sessionProject: string;
  newSessionOpen: boolean;
  sidebarOpen: boolean;
  contextOpen: boolean;
  contextTab?: ContextTab;
  requestedTab?: { tab: ContextTab; nonce: number };
  requestedFile?: RequestedWorkspaceFile;
  requestNonce: number;
  contextWidth: number | undefined;
  newProjectOpen: boolean;
  deleteProject?: Project;
  paletteOpen: boolean;
  shortcutsOpen: boolean;
  pendingStation: StationAction | null;
  recentCommands: string[];
};

function createInitialShellState(initialContextOpen: boolean): ShellState {
  return {
    filter: "",
    sessionProject: "",
    newSessionOpen: false,
    sidebarOpen: false,
    contextOpen: initialContextOpen,
    requestNonce: 0,
    contextWidth: readContextWidth(),
    newProjectOpen: false,
    paletteOpen: false,
    shortcutsOpen: false,
    pendingStation: null,
    recentCommands: [],
  };
}

type ShellAction =
  | { type: "setFilter"; value: string }
  | { type: "setSessionProject"; value: string }
  | { type: "openNewSession"; projectId?: string }
  | { type: "closeNewSession" }
  | { type: "openSidebar" }
  | { type: "closeSidebar" }
  | { type: "openContext"; tab?: ContextTab }
  | { type: "openFile"; path: string; line?: number }
  | { type: "hideContext" }
  | { type: "syncTools"; open: boolean; tab?: ContextTab }
  | { type: "setContextWidth"; width: number | undefined }
  | { type: "setNewProjectOpen"; open: boolean }
  | { type: "setDeleteProject"; project?: Project }
  | { type: "openPalette" }
  | { type: "closePalette" }
  | { type: "togglePalette" }
  | { type: "runPaletteCommand"; id: string }
  | { type: "setShortcutsOpen"; open: boolean }
  | { type: "setPendingStation"; action: StationAction | null };

function shellReducer(state: ShellState, action: ShellAction): ShellState {
  switch (action.type) {
    case "setFilter":
      return { ...state, filter: action.value };
    case "setSessionProject":
      return { ...state, sessionProject: action.value };
    case "openNewSession":
      return {
        ...state,
        sessionProject: action.projectId ?? "",
        sidebarOpen: false,
        newSessionOpen: true,
      };
    case "closeNewSession":
      return state.newSessionOpen ? { ...state, newSessionOpen: false } : state;
    case "openSidebar":
      return state.sidebarOpen ? state : { ...state, sidebarOpen: true };
    case "closeSidebar":
      return state.sidebarOpen ? { ...state, sidebarOpen: false } : state;
    case "openContext": {
      const nextNonce = action.tab ? state.requestNonce + 1 : state.requestNonce;
      return {
        ...state,
        requestNonce: nextNonce,
        contextOpen: true,
        contextTab: action.tab,
        requestedTab: action.tab ? { tab: action.tab, nonce: nextNonce } : state.requestedTab,
      };
    }
    case "openFile": {
      const nextNonce = state.requestNonce + 1;
      return {
        ...state,
        requestNonce: nextNonce,
        contextOpen: true,
        contextTab: "files",
        requestedTab: { tab: "files", nonce: nextNonce },
        requestedFile: { path: action.path, line: action.line, nonce: nextNonce },
      };
    }
    case "hideContext":
      return state.contextOpen ? { ...state, contextOpen: false } : state;
    case "syncTools":
      return state.contextOpen === action.open && state.contextTab === action.tab
        ? state
        : { ...state, contextOpen: action.open, contextTab: action.tab };
    case "setContextWidth":
      return { ...state, contextWidth: action.width };
    case "setNewProjectOpen":
      return state.newProjectOpen === action.open ? state : { ...state, newProjectOpen: action.open };
    case "setDeleteProject":
      return { ...state, deleteProject: action.project };
    case "openPalette":
      return { ...state, sidebarOpen: false, paletteOpen: true };
    case "closePalette":
      return state.paletteOpen ? { ...state, paletteOpen: false } : state;
    case "togglePalette":
      return { ...state, shortcutsOpen: false, paletteOpen: !state.paletteOpen };
    case "runPaletteCommand":
      return {
        ...state,
        paletteOpen: false,
        recentCommands: [
          action.id,
          ...state.recentCommands.filter((id) => id !== action.id),
        ].slice(0, MAX_RECENT),
      };
    case "setShortcutsOpen":
      return state.shortcutsOpen === action.open ? state : { ...state, shortcutsOpen: action.open };
    case "setPendingStation":
      return { ...state, pendingStation: action.action };
  }
}

const toolTitles: Record<ContextTab, string> = {
  changes: "Changes", preview: "Preview", screen: "Screen", files: "Files",
  terminal: "Terminal", queue: "Queue", prs: "Pull requests", activity: "Activity",
};

export function AppShell() {
  const location = useLocation();
  const navigate = useNavigate();
  const settingsSection = useSettingsSection();
  // Closed until the operator opens a tool. A review route can open on the
  // first paint; the terminal tool waits until we know it is not the primary
  // surface.
  const [state, dispatch] = useReducer(
    shellReducer,
    requestedTool(location.pathname, location.hash) === "changes",
    createInitialShellState,
  );
  const {
    filter,
    sessionProject,
    newSessionOpen,
    sidebarOpen,
    contextOpen,
    contextTab,
    requestedTab,
    requestedFile,
    contextWidth,
    newProjectOpen,
    deleteProject,
    paletteOpen,
    shortcutsOpen,
    pendingStation,
    recentCommands,
  } = state;
  const [mobileQuery] = useState(() => window.matchMedia("(max-width: 720px)"));
  const [mobile, setMobile] = useState(mobileQuery.matches);
  const menu = useRef<HTMLButtonElement>(null);
  const sidebar = useRef<HTMLElement>(null);
  const workspace = useRef<HTMLElement>(null);
  const toolsToggle = useRef<HTMLButtonElement>(null);
  const [activeTool, setActiveTool] = useState<ContextTab>("changes");
  const drawerOpen = mobile && sidebarOpen;
  useInert(sidebar, mobile && !drawerOpen);
  const wasOpen = useRef(false);
  useEffect(() => {
    const resize = () => {
      setMobile(mobileQuery.matches);
      dispatch({ type: "closeSidebar" });
      if (mobileQuery.matches && sidebar.current?.contains(document.activeElement)) menu.current?.focus();
    };
    mobileQuery.addEventListener("change", resize);
    return () => mobileQuery.removeEventListener("change", resize);
  }, [mobileQuery]);
  useLayoutEffect(() => {
    if (drawerOpen) sidebar.current?.querySelector<HTMLElement>("a,button")?.focus();
    else if (mobile && wasOpen.current && !document.querySelector('[aria-modal="true"]')) menu.current?.focus();
    wasOpen.current = drawerOpen;
  }, [drawerOpen, mobile]);
  const openSettings = useCallback((section: SettingsSectionId) => {
    dispatch({ type: "closeSidebar" });
    navigate({
      pathname: location.pathname,
      search: openSettingsSearch(location.search, section),
      hash: location.hash,
    });
  }, [location.hash, location.pathname, location.search, navigate]);
  const closeSettings = useCallback(() => {
    navigate(
      {
        pathname: location.pathname,
        search: closeSettingsSearch(location.search),
        hash: location.hash,
      },
      { replace: true },
    );
  }, [location.hash, location.pathname, location.search, navigate]);
  const queryClient = useQueryClient();
  const stationSwitcher = hasStationSwitcher(desktopBridge());
  const openGateway = useDesktopGateway();
  const onLocalStation = openGateway.data?.local === true;
  // Leaving this page for another Station loses an unsent draft, so ask
  // first. Slot 1 is this computer; the desktop app ignores it when that
  // Station is already open, so there is nothing to ask.
  const requestStation = useCallback(
    (action: StationAction) => {
      if (action.kind === "slot" && action.slot === 1 && onLocalStation) return;
      if (stationNeedsDraftWarning()) dispatch({ type: "setPendingStation", action });
      else runStationAction(action);
    },
    [onLocalStation],
  );
  const onStationAction = useEffectEvent((action: StationAction) => requestStation(action));
  useEffect(() => bindStationActions(onStationAction), []);
  const now = useSyncExternalStore(subscribeClock, getClockSnapshot, () => Date.now());

  useEffect(() => {
    dispatch({ type: "closeNewSession" });
  }, [location.key]);

  const { projects, projectItems, items, ready, sessionsReady } = useWorkingSet();
  // Only a successful local launch can animate a row. Consume its ID at
  // first insertion, not on every board refresh, sort or filter change.
  const arrivals = useRef(new Set<string>());
  const enterRow = useCallback((row: HTMLLIElement | null) => {
    if (!row || (!row.hasAttribute("data-arriving") && !arrivals.current.delete(row.dataset.capsule ?? ""))) return;
    if (window.matchMedia("(prefers-reduced-motion: reduce)").matches) return;
    row.dataset.arriving = "";
    const timer = window.setTimeout(() => delete row.dataset.arriving, 1_300);
    return () => window.clearTimeout(timer);
  }, []);

  const threadId = pathID(location.pathname, "threads");
  const runId = pathID(location.pathname, "runs");
  const momentId = pathID(location.pathname, "moments");
  const timelineId = pathID(location.pathname, "timelines");
  const directCapsuleId = pathID(location.pathname, "capsules");
  // Observe the open workspace's more frequent startup snapshots without
  // adding a request or a polling interval to the sidebar.
  const openCapsule = useQuery({
    ...queries.capsule(directCapsuleId),
    enabled: false,
  }).data;
  const sessionId = new URLSearchParams(location.search).get("session") ?? "";
  const thread = useQuery(queries.thread(threadId));
  const run = useQuery(queries.run(runId));
  const moment = useQuery(queries.moment(momentId));
  const timeline = useQuery(queries.timeline(timelineId));
  const capabilities = useQuery(queries.capabilities());
  // A signed-out browser sees the sign-in screen rather than an empty
  // workspace: in team mode the identity provider, and in single-user mode
  // the installation token form, which a browser off loopback (a Station
  // behind a TLS proxy) needs once. Account handles its own signed-out state
  // (ADR 0046).
  const signInRequired = capabilities.isError && isUnauthenticated(capabilities.error);
  const capsuleId =
    directCapsuleId ||
    thread.data?.capsuleId ||
    run.data?.capsuleId ||
    moment.data?.capsuleId ||
    timeline.data?.timeline.capsuleId ||
    "";
  // A lead Capsule's page can show a subagent's Thread as a tab. The tools
  // then follow that subagent's Capsule, and say so, so Changes and Files
  // match the conversation in view.
  const subagentTab =
    Boolean(directCapsuleId) &&
    openSubagentIds(new URLSearchParams(location.search)).includes(sessionId);
  const capsuleThreads = useQuery({
    ...queries.threads(directCapsuleId),
    enabled: Boolean(directCapsuleId),
  });
  const tabLink = useLinkedSubagents(
    directCapsuleId,
    subagentTab ? capsuleThreads.data?.items : undefined,
    subagentTab ? [sessionId] : [],
  ).tabs[0];
  const onSubagentTab = Boolean(tabLink);
  const tabName = tabLink ? safeInline(tabLink.name) || "Subagent" : "";
  const toolsCapsuleId = tabLink && !tabLink.capsuleRemoved ? tabLink.childCapsuleId : capsuleId;
  const toolsScope = tabLink
    ? tabLink.capsuleRemoved
      ? `Lead Capsule. ${tabName}'s Capsule was removed.`
      : `Subagent ${tabName}'s Capsule`
    : undefined;
  const leadThreadId = useMemo(() => {
    if (onSubagentTab) return undefined;
    if (threadId && thread.data?.coordinationGrantId && !thread.data.parentThreadId) {
      return thread.data.id;
    }
    if (!directCapsuleId) return undefined;
    const list = capsuleThreads.data?.items ?? [];
    const active =
      (sessionId ? list.find((item) => item.id === sessionId) : undefined) ??
      list.find((item) => item.state === "active") ??
      list[0];
    return active?.coordinationGrantId && !active.parentThreadId ? active.id : undefined;
  }, [onSubagentTab, threadId, thread.data, directCapsuleId, capsuleThreads.data?.items, sessionId]);

  const visibleItems = useMemo(() => {
    const query = filter.trim().toLowerCase();
    return items.filter(({ capsule, activity }) => {
      if (!query) return true;
      return [capsule.name, activity.agent, activity.label].some((value) =>
        value.toLowerCase().includes(query),
      );
    });
  }, [items, filter]);
  const visibleCapsules = useMemo(
    () => visibleItems.map((item) => item.capsule),
    [visibleItems],
  );
  const attentionCount = items.filter(
    (item) => item.activity.group === "attention",
  ).length;
  const page = settingsSection ? "Settings"
    : capsuleId ? (contextOpen ? `${toolTitles[activeTool]} · Capsule` : "Capsule")
      : pathID(location.pathname, "projects") ? "Project" : "Home";
  useNeedsYouAlerts({ items, ready, page });
  const goPrefix = useRef(false);
  const goPrefixTimer = useRef(0);

  const cliSession = useMemo(() => {
    if (!location.pathname.includes("/capsules/")) return false;
    const current = items.find((item) => item.capsule.id === capsuleId);
    if (!current || onSubagentTab) return false;
    const selected =
      current.sessions.find((session) => session.id === sessionId) ??
      defaultSession(current.sessions);
    return selected?.kind === "terminal";
  }, [items, capsuleId, sessionId, location.pathname, onSubagentTab]);
  const toolsRoute = useRef("");
  // Set when the operator opens or closes tools on this route, so a late
  // working-set update cannot override that choice.
  const toolsChoice = useRef<{ route: string; open: boolean } | null>(null);
  const toolsRouteKey = `${location.pathname}?${sessionId}${location.hash}`;
  const openContext = (tab?: ContextTab) => {
    toolsChoice.current = { route: toolsRouteKey, open: true };
    dispatch({ type: "openContext", tab });
  };
  const capsuleToolsActions = useMemo<CapsuleToolsActions | undefined>(
    () =>
      capsuleId
        ? {
            openChanges: () => {
              toolsChoice.current = { route: toolsRouteKey, open: true };
              dispatch({ type: "openContext", tab: "changes" });
            },
            openFile: (path: string, line?: number) => {
              toolsChoice.current = { route: toolsRouteKey, open: true };
              dispatch({ type: "openFile", path, line });
            },
          }
        : undefined,
    [capsuleId, toolsRouteKey],
  );
  const hideContext = () => {
    toolsChoice.current = { route: toolsRouteKey, open: false };
    dispatch({ type: "hideContext" });
  };

  // Navigating closes the phone sidebar. This must not depend on the working
  // set, which is rebuilt on every render and would close it as it opens.
  useEffect(() => {
    dispatch({ type: "closeSidebar" });
  }, [location.pathname, sessionId]);

  useEffect(() => {
    if (toolsChoice.current?.route === toolsRouteKey) return;
    if (toolsRoute.current === toolsRouteKey) return;
    const requested = requestedTool(location.pathname, location.hash);
    const waiting =
      Boolean(capsuleId) &&
      (!sessionsReady || !items.some((item) => item.capsule.id === capsuleId));
    // Close immediately on a route that does not ask for a tool, before the
    // working set catches up, so an open panel does not linger on a new Thread.
    if (waiting) {
      if (!requested) {
        dispatch({ type: "syncTools", open: false, tab: undefined });
      }
      return;
    }
    toolsRoute.current = toolsRouteKey;
    dispatch({ type: "syncTools", open: shouldOpenTools(requested, cliSession), tab: requested });
  }, [toolsRouteKey, location.pathname, location.hash, capsuleId, items, cliSession, sessionsReady]);

  const openDeleteProject = useCallback((project?: Project) => {
    dispatch({ type: "setDeleteProject", project });
  }, []);
  const openNewProject = useCallback(() => {
    dispatch({ type: "setNewProjectOpen", open: true });
  }, []);
  const openNewSession = useCallback((projectId?: string) => {
    dispatch({ type: "openNewSession", projectId });
  }, []);

  const handleCaptureKeyDown = useEffectEvent((event: KeyboardEvent) => {
    if (event.defaultPrevented || event.isComposing) return;
    if (!event.ctrlKey && !event.metaKey) return;
    const station = stationSwitcher && stationShortcut(event);
    const palette = isPaletteShortcut(event);
    const settings = isSettingsShortcut(event);
    if (!station && !palette && !settings && !isNewCapsuleShortcut(event)) return;
    event.preventDefault();
    event.stopPropagation();
    // Settings allows the palette above itself. Never launch another dialog
    // under a portal or close Settings from a nested drawer.
    const modal = topModal();
    if (modal && !(palette && modal.matches(".command-palette, .settings-window")) &&
        !(settings && modal.matches(".settings-window"))) return;
    if (station) {
      requestStation({ kind: "slot", slot: Number(event.key) });
    } else if (palette) {
      dispatch({ type: "togglePalette" });
    } else if (settings) {
      if (settingsSection) closeSettings();
      else openSettings("general");
    } else {
      if (newSessionOpen || newProjectOpen || paletteOpen) return;
      const routeProjectId = pathID(location.pathname, "projects");
      const capsuleProjectId =
        items.find((item) => item.capsule.id === capsuleId)?.capsule.projectId ?? "";
      const current = routeProjectId || capsuleProjectId;
      if (!current && projectItems.length === 0) {
        dispatch({ type: "setNewProjectOpen", open: true });
        return;
      }
      openNewSession(current || undefined);
    }
  });

  const handleKeyDown = useEffectEvent((event: KeyboardEvent) => {
    if (event.defaultPrevented || document.querySelector('[aria-modal="true"]') ||
        (event.target instanceof Element && event.target.closest(".diff-rows")) ||
        isTypingTarget(event.target) || event.metaKey || event.ctrlKey || event.altKey) {
      goPrefix.current = false;
      window.clearTimeout(goPrefixTimer.current);
      return;
    }
    const key = event.key.toLowerCase();
    if (goPrefix.current) {
      goPrefix.current = false;
      window.clearTimeout(goPrefixTimer.current);
      if (key === "n") {
        event.preventDefault();
        const path = nextNeedingMePath(items, capsuleId);
        if (path) navigate(path);
        return;
      }
    }
    if (key === "g") {
      goPrefix.current = true;
      window.clearTimeout(goPrefixTimer.current);
      goPrefixTimer.current = window.setTimeout(() => {
        goPrefix.current = false;
      }, GO_PREFIX_MS);
      return;
    }
    if (event.key === "?") {
      event.preventDefault();
      dispatch({ type: "setShortcutsOpen", open: true });
      return;
    }
    if (event.key === "n") {
      event.preventDefault();
      dispatch({ type: "setNewProjectOpen", open: true });
      return;
    }
    if (event.key === "/") {
      event.preventDefault();
      if (mobile) dispatch({ type: "openSidebar" });
      window.requestAnimationFrame(() => document.querySelector<HTMLInputElement>("#activity-filter")?.focus());
      return;
    }
    if (!["j", "k", "ArrowDown", "ArrowUp"].includes(event.key)) return;
    if (visibleCapsules.length === 0) return;
    event.preventDefault();
    const current = visibleCapsules.findIndex((capsule) => capsule.id === capsuleId);
    const direction = event.key === "j" || event.key === "ArrowDown" ? 1 : -1;
    const next =
      current < 0
        ? direction > 0
          ? 0
          : visibleCapsules.length - 1
        : (current + direction + visibleCapsules.length) % visibleCapsules.length;
    navigate(`/ui/capsules/${encodeURIComponent(visibleCapsules[next].id)}`);
  });

  useEffect(() => {
    // Capture so a focused terminal cannot consume global ⌘K / ⌘, / ⌘N / station shortcuts.
    window.addEventListener("keydown", handleCaptureKeyDown, true);
    window.addEventListener("keydown", handleKeyDown);
    return () => {
      window.removeEventListener("keydown", handleCaptureKeyDown, true);
      window.removeEventListener("keydown", handleKeyDown);
      window.clearTimeout(goPrefixTimer.current);
    };
  }, []);

  const requestCapsuleAction = useCallback(
    (id: string, action: CapsuleActionRequest) => {
      // Already viewing this Capsule, including its diff. Replace so a later
      // delete can drop the page in one step and Back cannot return to it.
      const onThisCapsule = id === directCapsuleId;
      navigate(
        {
          pathname: `/ui/capsules/${encodeURIComponent(id)}`,
          search: onThisCapsule ? location.search : "",
        },
        { replace: onThisCapsule, state: { capsuleAction: action } },
      );
    },
    [directCapsuleId, location.search, navigate],
  );
  // Pinning is presentation only (ADR 0059). Optimistically update the
  // board cache so the sidebar reorders immediately, then reconcile.
  const pin = useMutation({
    mutationFn: ({ thread, pinned }: { thread: Thread; pinned: boolean }) =>
      setThreadPinned(thread, pinned),
    onMutate: async ({ thread, pinned }) => {
      const boardKey = queries.board("attention").queryKey;
      await queryClient.cancelQueries({ queryKey: boardKey });
      const previousBoard = queryClient.getQueryData<BoardPage>(boardKey);
      if (previousBoard) {
        const pinnedAt = pinned ? new Date().toISOString() : undefined;
        queryClient.setQueryData<BoardPage>(boardKey, {
          ...previousBoard,
          items: previousBoard.items.map((item) =>
            item.thread?.id === thread.id
              ? { ...item, thread: { ...item.thread, pinnedAt } }
              : item,
          ),
        });
      }
      return { previousBoard };
    },
    onError: (_error, _variables, context) => {
      if (context?.previousBoard) {
        queryClient.setQueryData(queries.board("attention").queryKey, context.previousBoard);
      }
    },
    onSettled: async (_result, _error, { thread }) => {
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ["board"] }),
        queryClient.invalidateQueries({ queryKey: ["threads", thread.capsuleId] }),
        queryClient.invalidateQueries({ queryKey: ["thread", thread.id] }),
      ]);
    },
  });
  const paletteCommands = useMemo(
    () =>
      paletteOpen
        ? buildPaletteCommands({
            items,
            projects: projectItems,
            capsuleId,
            capabilities: capabilities.data,
            actions: {
              navigate,
              requestCapsuleAction,
              openNewProject,
              openNewSession,
              openDeleteProject,
              openShortcuts: () => dispatch({ type: "setShortcutsOpen", open: true }),
              openSettings: (section) => {
                if (isSettingsSection(section)) openSettings(section);
              },
              openAddStation:
                stationSwitcher && desktopBridge()?.openAddStation
                  ? () => requestStation({ kind: "add" })
                  : undefined,
              manageStations: stationSwitcher ? () => requestStation({ kind: "picker" }) : undefined,
            },
          })
        : [],
    [
      paletteOpen,
      items,
      projectItems,
      capsuleId,
      capabilities.data,
      navigate,
      requestCapsuleAction,
      openNewProject,
      openNewSession,
      openDeleteProject,
      stationSwitcher,
      requestStation,
      openSettings,
    ],
  );
  const runPaletteCommand = (command: PaletteCommand) => {
    dispatch({ type: "runPaletteCommand", id: command.id });
    command.run();
  };

  const onSidebarKeyDown = (event: ReactKeyboardEvent<HTMLElement>) => {
    if (!drawerOpen) return;
    containTab(event);
    if (!event.defaultPrevented && event.key === "Escape") dispatch({ type: "closeSidebar" });
  };

  const grouped = projectItems.map((project) => ({
    project,
    items: visibleItems.filter((item) => item.capsule.projectId === project.id),
  }));
  const hasContext = Boolean(capsuleId);
  const showRail = hasContext && !contextOpen;
  const contextDrawer = usePresence(Boolean(hasContext && contextOpen));
  const panelPx = hasContext ? contextPanelPixelWidth(contextWidth) : 0;
  useInert(workspace, mobile && hasContext && contextOpen);
  const previousContext = useRef(contextOpen);
  useLayoutEffect(() => {
    const changed = previousContext.current !== contextOpen;
    previousContext.current = contextOpen;
    if (!changed || !hasContext || toolsChoice.current?.route !== toolsRouteKey ||
        toolsChoice.current.open !== contextOpen || topModal()) return;
    const tab = document.querySelector<HTMLElement>('.context-tabs [aria-selected="true"]');
    (contextOpen && tab ? tab : toolsToggle.current)?.focus();
  }, [contextOpen, hasContext, toolsRouteKey]);
  const projectName = new Map(projectItems.map((project) => [project.id, project.name]));
  const byTime = (value: WorkingSetItem) => Date.parse(value.activity.since ?? value.capsule.updatedAt);
  const attentionItems = visibleItems
    .filter((item) => item.activity.group === "attention")
    .sort((left, right) => byTime(left) - byTime(right));
  const activeProjectId = items.find((item) => item.capsule.id === capsuleId)?.capsule.projectId;
  const prefetchTimerRef = useRef<number | undefined>(undefined);
  const cancelPrefetch = useCallback(() => {
    if (prefetchTimerRef.current !== undefined) {
      window.clearTimeout(prefetchTimerRef.current);
      prefetchTimerRef.current = undefined;
    }
  }, []);
  useEffect(() => cancelPrefetch, [cancelPrefetch]);
  const schedulePrefetch = useCallback(
    (targetCapsuleId: string, primaryThreadId?: string) => {
      cancelPrefetch();
      if (targetCapsuleId === capsuleId) return;
      prefetchTimerRef.current = window.setTimeout(() => {
        prefetchTimerRef.current = undefined;
        void queryClient.prefetchQuery(queries.capsule(targetCapsuleId));
        if (primaryThreadId) {
          void queryClient.prefetchQuery(queries.thread(primaryThreadId));
        }
      }, 100);
    },
    [cancelPrefetch, capsuleId, queryClient],
  );
  const outletContext = useMemo<ShellOutletContext>(
    () => ({
      openNewProject,
      openDeleteProject,
      openNewSession,
    }),
    [openDeleteProject, openNewProject, openNewSession],
  );
  const startCapsuleIn = (project: Project) => openNewSession(project.id);
  const renderItem = (
    { capsule, activity, sessions, rollup, threads, pinned }: WorkingSetItem,
    { showProject = true, subagents = [] }: { showProject?: boolean; subagents?: WorkingSetItem[] } = {},
  ) => {
    const selected = capsule.id === capsuleId;
    const starting = isStarting(capsule);
    const progress = starting && openCapsule?.id === capsule.id && openCapsule.resourceVersion >= capsule.resourceVersion
      ? openCapsule
      : undefined;
    const rowActivity = progress ? describeCapsule(progress, [], threads) : activity;
    const pinTarget = pinnableThread({ capsule, threads });
    const live = sessions.filter((session) => !session.archived);
    const primaryThread = live.find((session) => session.kind === "thread");
    const harness = capsule.harness || live[0]?.harness;
    // A Thread isn't listed until provisioning succeeds. Only CLI Capsules
    // have a launcher harness, even when no session has started yet.
    const kind = primaryThread || !capsule.harness ? "thread" : "cli";
    const project = showProject ? projectName.get(capsule.projectId) : undefined;
    const expiry =
      capsule.state === "Ready" || capsule.state === "Paused"
        ? formatExpiry(capsule.expiresAt, now)
        : undefined;
    const showSidebarExpiry =
      expiry !== undefined &&
      (activity.group === "paused" || expiry.tone === "warning" || expiry.tone === "expired");
    const deletable =
      capsule.role !== "sub" && !["Sealed", "Deleting", "Deleted"].includes(capsule.state);
    return (
      <li
        key={capsule.id}
        className="capsule-node"
        data-capsule={capsule.id}
        data-starting={isStarting(progress ?? capsule)}
        ref={enterRow}
      >
        <NavLink
          to={sessionPath(capsule.id)}
          className={selected ? "capsule-row selected" : "capsule-row"}
          title={activity.detail ?? expiry?.title}
          onMouseEnter={() => schedulePrefetch(capsule.id, primaryThread?.id)}
          onMouseLeave={cancelPrefetch}
          onFocus={() => schedulePrefetch(capsule.id, primaryThread?.id)}
          onBlur={cancelPrefetch}
        >
          <ActivityDot group={rowActivity.group} />
          <span className="capsule-row-body">
            <span className="capsule-row-top">
              {selected || starting ? (
                <span className="capsule-row-icon">
                  <CapsuleOutline />
                  {kind === "thread" ? <ThreadIcon /> : <TerminalIcon />}
                </span>
              ) : kind === "thread" ? <ThreadIcon /> : <TerminalIcon />}
              <span className="sr-only">{kind === "thread" ? "Thread" : "CLI"}</span>
              <strong>{capsule.name}</strong>
              {pinned && (
                <span className="capsule-row-pinned" title="Pinned">
                  <PinIcon />
                  <span className="sr-only">Pinned</span>
                </span>
              )}
              <time dateTime={activity.since}>{relativeTime(activity.since, now)}</time>
            </span>
            <span className="capsule-row-sub">
              {harness && <HarnessMark harness={harness} />}
              <span>
                {project}
                {project ? " · " : ""}
                {progress?.state === "Ready" ? "Ready" : rowActivity.label}
                {showSidebarExpiry && (
                  <>
                    {" · "}
                    <span className={`expiry-inline expiry-inline-${expiry.tone}`} title={expiry.title}>
                      {expiry.shortLabel}
                    </span>
                  </>
                )}
              </span>
              {!selected && live.length > 1 && (
                <small className="session-count" aria-label={`${live.length} sessions`}>
                  {live.length}
                </small>
              )}
            </span>
            {rollup && <small className="activity-item-rollup">{rollupSummary(rollup)}</small>}
          </span>
        </NavLink>
        {pinTarget && (
          <button
            type="button"
            className={`icon-button capsule-row-pin${deletable ? "" : " alone"}`}
            aria-label={`${pinned ? "Unpin" : "Pin"} ${capsule.name}`}
            aria-pressed={Boolean(pinned)}
            title={pinned ? "Unpin" : "Pin to the top of the Project"}
            disabled={pin.isPending}
            onClick={() => pin.mutate({ thread: pinTarget, pinned: !pinned })}
          >
            <PinIcon />
          </button>
        )}
        {deletable && (
          <button
            type="button"
            className="icon-button capsule-row-delete"
            aria-label={`Delete ${capsule.name}`}
            title="Delete Capsule"
            onClick={() => {
              dispatch({ type: "closeSidebar" });
              requestCapsuleAction(capsule.id, "delete");
            }}
          >
            <TrashIcon />
          </button>
        )}
        {selected && live.length > 1 && (
          <SessionList
            capsuleId={capsule.id}
            sessions={live}
            selected={sessionId || defaultSession(live)?.id || ""}
            now={now}
          />
        )}
        {subagents.length > 0 && (
          <ul className="sidebar-subagents" aria-label={`Subagents of ${capsule.name}`}>
            {subagents.map((subagent) => renderItem(subagent))}
          </ul>
        )}
      </li>
    );
  };

  return (
    <div
      className={`app-shell workbench ${hasContext && contextDrawer.present ? "has-context" : "no-context"}${
        contextDrawer.present && !contextDrawer.shown ? " context-closing" : ""
      }${showRail ? " with-rail" : ""
      }${hasContext && contextOpen ? " with-context-toggle" : ""}${cliSession ? " cli-session" : ""}`}
      style={{
        ...contextWidthStyle(contextWidth),
        ...(hasContext ? { "--context-panel-px": `${contextDrawer.shown ? panelPx : 0}px` } : {}),
      }}
    >
      <a className="skip-link" href="#content">
        Skip to workspace
      </a>
      <button
        type="button"
        ref={menu}
        className="mobile-menu-button icon-button"
        aria-label="Open activity sidebar"
        aria-controls="activity-sidebar"
        aria-expanded={drawerOpen}
        onClick={() => dispatch({ type: "openSidebar" })}
      >
        <MenuIcon />
      </button>
      {drawerOpen && (
        <button
          type="button"
          className="sidebar-scrim"
          tabIndex={-1}
          aria-label="Close activity sidebar"
          onClick={() => dispatch({ type: "closeSidebar" })}
        />
      )}
      <aside
        ref={sidebar}
        id="activity-sidebar"
        className={`activity-sidebar ${drawerOpen ? "open" : ""}`}
        aria-label="Activity"
        onKeyDown={onSidebarKeyDown}
      >
        <header className="sidebar-header">
          {stationSwitcher ? (
            <StationSwitcher />
          ) : (
            <Link className="brand" to="/ui/" aria-label="Meridian home">
              <span className="brand-mark">
                <MeridianMark />
              </span>
              <span>Meridian</span>
            </Link>
          )}
          <button
            type="button"
            className="header-commands"
            aria-label="Commands"
            aria-keyshortcuts={isApplePlatform() ? "Meta+K" : "Control+K"}
            onClick={() => dispatch({ type: "openPalette" })}
          >
            <CommandIcon />
            <span className="key-combo" aria-hidden="true">
              {paletteShortcut().map((key) => (
                <kbd key={key}>{key}</kbd>
              ))}
            </span>
          </button>
        </header>
        <button
          type="button"
          className="primary-button new-capsule"
          onClick={openNewProject}
        >
          <PlusIcon />
          {projects.isSuccess && projectItems.length === 0 ? "Create your first project" : "New project"}
        </button>
        <label className="activity-filter" htmlFor="activity-filter">
          <SearchIcon />
          <span className="sr-only">Filter Capsules</span>
          <input
            id="activity-filter"
            value={filter}
            placeholder="Filter work"
            onChange={(event) => dispatch({ type: "setFilter", value: event.target.value })}
          />
          <kbd>/</kbd>
        </label>
        <nav className="sidebar-links" aria-label="Views">
          <button type="button" onClick={() => openSettings("models")}>
            <SettingsIcon />
            Harness settings
          </button>
          <button type="button" onClick={() => openSettings("account")}>
            <AccountIcon />
            Account
          </button>
          <button type="button" onClick={() => openSettings("routines")}>
            <RoutineIcon />
            Routines
          </button>
          <GatewaySettingsButton />
        </nav>
        <nav className="activity-nav" aria-label="Capsule activity">
          {signInRequired ? (
            <p className="sidebar-status">Sign in to see your Projects</p>
          ) : projects.isPending ? (
            <ListSkeleton label="Loading activity…" />
          ) : projects.isError ? (
            <p className="sidebar-status" role="alert">
              Projects could not be loaded
            </p>
          ) : grouped.length === 0 ? (
            <nav className="first-run" aria-label="Get started">
              <Link to="/ui/settings/harnesses#import-setup">Import setup</Link>
              <Link
                to={{ search: openSettingsSearch(location.search, "models") }}
                onClick={() => dispatch({ type: "closeSidebar" })}
              >
                Connect a provider
              </Link>
              <Link to="/ui/settings/account#github">Connect GitHub</Link>
            </nav>
          ) : (
            <>
              <section className="capsule-group">
                <h2>
                  Needs you
                  {attentionItems.length > 0 && (
                    <b aria-label={`${attentionItems.length} need attention`}>{attentionItems.length}</b>
                  )}
                </h2>
                {attentionItems.length === 0 ? (
                  <p className="capsule-empty">Nothing waiting</p>
                ) : (
                  <ul>
                    {attentionItems.map((item) => renderItem(item))}
                  </ul>
                )}
              </section>
              <NotesToReview projects={projectItems} />
              <ProjectTree
                projects={projectItems}
                items={visibleItems}
                filter={filter}
                activeProjectId={activeProjectId}
                renderItem={(item) => renderItem(item, { showProject: false })}
                onNewCapsule={startCapsuleIn}
                onDeleteProject={openDeleteProject}
              />
              {pin.isError && (
                <p className="sidebar-status" role="alert">
                  The pin was not changed: {normalizeAPIError(pin.error).message}
                </p>
              )}
            </>
          )}
        </nav>
        <footer className="sidebar-footer">
          <StationAwareUpdateNotice />
          <button
            type="button"
            className="palette-trigger settings-gear"
            aria-keyshortcuts={isApplePlatform() ? "Meta+Comma" : "Control+Comma"}
            aria-expanded={settingsSection !== null}
            onClick={() => openSettings(settingsSection ?? "general")}
          >
            <GearIcon />
            Settings
            <span className="key-combo" aria-hidden="true">
              {settingsShortcutKeys().map((key) => (
                <kbd key={key}>{key}</kbd>
              ))}
            </span>
          </button>
        </footer>
      </aside>

      <main ref={workspace} id="content" className="workspace-main" tabIndex={-1}>
        {!signInRequired && <GitHubReconnectBanner />}
        {signInRequired && !location.pathname.startsWith("/ui/settings/account") ? (
          <AuthenticationState />
        ) : (
          <CapsuleToolsContext.Provider value={capsuleToolsActions}>
            <ErrorBoundary resetKey={`${location.pathname}${location.search}`}>
              <Outlet context={outletContext} />
            </ErrorBoundary>
          </CapsuleToolsContext.Provider>
        )}
      </main>

      {deleteProject && (
        <DeleteProjectDialog
          project={deleteProject}
          onCancel={() => dispatch({ type: "setDeleteProject", project: undefined })}
          onDeleted={(deleted) => {
            navigate(
              destinationAfterProjectDelete(
                deleted.id,
                projectItems,
                items.map((item) => item.capsule),
              ),
              { replace: true },
            );
            dispatch({ type: "setDeleteProject", project: undefined });
            void queryClient.invalidateQueries({ queryKey: ["projects"] });
            void queryClient.invalidateQueries({ queryKey: ["board"] });
            void queryClient.invalidateQueries({ queryKey: ["capsules", deleted.id] });
          }}
        />
      )}

      {showRail && (
        <nav className="tool-rail" aria-label="Capsule tools">
          <button ref={toolsToggle} type="button" className="tool-rail-expand" aria-label="Show Capsule tools" title="Show Capsule tools" onClick={() => openContext()}>
            <ChevronIcon />
          </button>
          {leadThreadId && (
            <>
              <button type="button" onClick={() => openContext("queue")}>
                <QueueIcon />
                Queue
              </button>
              <PullRequestsRailButton
                leadThreadId={leadThreadId}
                leadCapsule={items.find((item) => item.capsule.id === capsuleId)?.capsule}
                onOpen={() => openContext("prs")}
              />
            </>
          )}
          <button type="button" onClick={() => openContext("changes")}>
            <ChangesIcon />
            Changes
          </button>
          <button type="button" onClick={() => openContext("files")}>
            <FilesIcon />
            Files
          </button>
          <button type="button" onClick={() => openContext("preview")}>
            <PreviewIcon />
            Preview
          </button>
          {!cliSession && (
            <button type="button" onClick={() => openContext("terminal")}>
              <TerminalIcon />
              Terminal
            </button>
          )}
        </nav>
      )}
      {hasContext && (
        <>
          {contextOpen && (
          <button
            type="button"
            ref={toolsToggle}
            className="context-toggle open"
            aria-label="Hide Capsule tools"
            onClick={hideContext}
          >
            <ChevronIcon />
          </button>
          )}
          {contextOpen && (
            <ContextResizer
              width={contextWidth}
              onChange={(width) => dispatch({ type: "setContextWidth", width })}
            />
          )}
          {hasContext && contextDrawer.present && (
            <ErrorBoundary compact resetKey={`${toolsCapsuleId}:${contextTab ?? ""}`}>
              <WorkspaceContext
                key={toolsCapsuleId}
                capsuleId={toolsCapsuleId}
                scope={toolsScope}
                pathname={`${location.pathname}${location.hash}`}
                session={sessionId}
                capabilities={capabilities.data}
                initialTab={contextTab}
                requestedTab={requestedTab}
                requestedFile={requestedFile}
                onTabChange={setActiveTool}
                leadThreadId={leadThreadId}
                panelClassName={contextDrawer.shown ? undefined : "is-closed"}
                onPanelTransitionEnd={contextDrawer.onTransitionEnd}
              />
            </ErrorBoundary>
          )}
        </>
      )}

      <StatusBar items={items} onOpenSettings={openSettings} />

      <NewProjectDialog
        open={newProjectOpen}
        harnessImages={capabilities.data?.harnessImages ?? []}
        verifiedIsolation={capabilities.data?.isolation}
        onClose={() => dispatch({ type: "setNewProjectOpen", open: false })}
      />
      {newSessionOpen && (
        <NewSessionDialog
          projectId={sessionProject}
          onStarted={(id) => arrivals.current.add(id)}
          onProjectChange={(value) => dispatch({ type: "setSessionProject", value })}
          onClose={() => dispatch({ type: "closeNewSession" })}
        />
      )}
      {pendingStation && (
        <div className="dialog-backdrop" role="presentation">
          <section
            className="launch-dialog"
            role="dialog"
            aria-labelledby="switch-station-title"
            aria-modal="true"
            onKeyDown={(event) => {
              if (event.key === "Escape") {
                event.stopPropagation();
                dispatch({ type: "setPendingStation", action: null });
              }
            }}
          >
            <header className="dialog-header">
              <h1 id="switch-station-title">Switch Station?</h1>
            </header>
            <div className="dialog-body">
              <p>
                Switching reloads the window and discards unsent messages and pending review comments.
              </p>
              <div className="dialog-actions">
                <button
                  type="button"
                  className="secondary"
                  autoFocus
                  onClick={() => dispatch({ type: "setPendingStation", action: null })}
                >
                  Stay
                </button>
                <button
                  type="button"
                  className="primary-button"
                  onClick={() => {
                    const action = pendingStation;
                    dispatch({ type: "setPendingStation", action: null });
                    runStationAction(action);
                  }}
                >
                  Switch
                </button>
              </div>
            </div>
          </section>
        </div>
      )}
      {settingsSection && (
        <Suspense fallback={null}>
          <SettingsDialog
            section={settingsSection}
            onSection={(section) => openSettings(section)}
            onClose={closeSettings}
          />
        </Suspense>
      )}
      {paletteOpen && (
        <CommandPalette
          commands={paletteCommands}
          recent={recentCommands}
          onRun={runPaletteCommand}
          onClose={() => dispatch({ type: "closePalette" })}
        />
      )}
      {shortcutsOpen && (
        <KeyboardShortcutsDialog onClose={() => dispatch({ type: "setShortcutsOpen", open: false })} />
      )}
    </div>
  );
}
