import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useContext, useEffect, useState } from "react";
import { useLocation } from "react-router-dom";

import { api, normalizeAPIError } from "../api/client";
import type { CoordinationGrant, NotesDelivery } from "../api/generated/types.gen";
import { queries } from "../api/queries";
import { Account } from "../components/Account";
import { HarnessSetups } from "../components/HarnessSetups";
import { rememberedHarness, rememberHarness } from "../components/NewProjectDialog";
import { notesDeliveryLabels } from "../components/notesText";
import { ProjectChecks } from "../components/ProjectChecks";
import { ProjectEnvironment } from "../components/ProjectEnvironment";
import { ProjectHarnesses } from "../components/ProjectHarnesses";
import { MCPServers, WarmMCPSummary } from "../components/MCPServers";
import { ProjectMCPServers } from "../components/ProjectMCPServers";
import { ProviderConnections, connectableHarnesses, connectionSupports, defaultConnectionOptions } from "../components/ProviderConnections";
import { Routines } from "../components/Routines";
import { profileQuery } from "../components/WorkstationProfile";
import { Badge } from "../components/ui/Badge";
import { Button } from "../components/ui/Button";
import { Input, Select } from "../components/ui/Field";
import { HarnessMark } from "../components/ui/HarnessMark";
import { RichSelect } from "../components/ui/RichSelect";
import { harnessName } from "../shell/capsuleActivity";
import { desktopBridge } from "../shell/desktop";
import { sendDesktopAlert, useDesktopAlertStatus } from "../shell/desktopAlerts";
import { isApplePlatform } from "../shell/paletteCommands";
import { hasStationSwitcher, requestStationAction } from "../shell/stationSwitch";
import { SettingsNavContext, SettingsProjectContext } from "./projectContext";

const deliveryChoices: NotesDelivery[] = ["all_threads", "leads_only", "off"];
const pauseChoices = [
  { seconds: 60 * 60, label: "1 hour" },
  { seconds: 4 * 60 * 60, label: "4 hours" },
  { seconds: 24 * 60 * 60, label: "1 day" },
  { seconds: 3 * 24 * 60 * 60, label: "3 days" },
];
const cleanupChoices = [
  { seconds: 15 * 60, label: "15 minutes" },
  { seconds: 60 * 60, label: "1 hour" },
  { seconds: 4 * 60 * 60, label: "4 hours" },
  { seconds: 24 * 60 * 60, label: "1 day" },
  { seconds: 0, label: "Never" },
];


function useLeadGrant() {
  const { pathname } = useLocation();
  const threadId = pathname.match(/\/threads\/([^/]+)/)?.[1] ?? "";
  const thread = useQuery({ ...queries.thread(threadId), enabled: threadId !== "" });
  const lead = Boolean(thread.data?.coordinationGrantId && !thread.data.parentThreadId);
  const grantId = lead ? thread.data?.coordinationGrantId ?? "" : "";
  const grant = useQuery({ ...queries.coordinationGrant(grantId), enabled: grantId !== "" });
  return { threadId, thread, grantId, grant };
}

function useGrantMutation(grantId: string, grant: CoordinationGrant | undefined) {
  const client = useQueryClient();
  return useMutation({
    mutationFn: (body: {
      spawnApproval?: "auto" | "operator";
      maxLiveCapsules?: number;
      archiveAfterSeconds?: number;
      unattendedLimitSeconds?: number;
    }) => {
      if (!grant) throw new Error("Grant is not loaded");
      return api.updateCoordinationGrant(grant, body);
    },
    onSettled: async () => {
      if (grantId) await client.invalidateQueries({ queryKey: ["coordination-grant", grantId] });
    },
  });
}

export function AgentsLeadBanner() {
  const { thread, grantId, grant } = useLeadGrant();
  if (grantId && grant.data) {
    const label = thread.data ? `${harnessName(thread.data.harness)} lead` : "current lead Thread";
    return (
      <div className="settings-callout settings-callout--active" role="status">
        <Badge tone="ready">Active lead</Badge>
        <span>
          Editing coordination limits for <strong>{label}</strong>.
        </span>
      </div>
    );
  }
  return (
    <div className="settings-callout" role="note">
      <Badge>Defaults shown</Badge>
      <span>Lead limits apply per lead Thread. Open a lead Thread to edit these controls.</span>
    </div>
  );
}

export function SetupCheckSetting() {
  const bridge = desktopBridge();
  const client = useQueryClient();
  const check = useQuery({
    queryKey: ["desktop-setup-check"],
    queryFn: async () => (await bridge?.setupCheck?.()) !== false,
    enabled: Boolean(bridge?.setupCheck),
    retry: false,
  });
  if (!bridge?.setupCheck) {
    return <Badge>Desktop only</Badge>;
  }
  const checked = check.data !== false;
  return (
    <input
      type="checkbox"
      className="settings-switch"
      aria-label="Check this computer for setup changes"
      checked={checked}
      disabled={check.isPending}
      onChange={(event) => {
        const enabled = event.target.checked;
        client.setQueryData(["desktop-setup-check"], enabled);
        void bridge.setSetupCheck?.(enabled).catch(() => {
          client.setQueryData(["desktop-setup-check"], !enabled);
        });
      }}
    />
  );
}

export function GitIdentitySetting() {
  const cache = useQueryClient();
  const profile = useQuery(profileQuery);
  const bridge = desktopBridge();
  const [gitName, setGitName] = useState("");
  const [gitEmail, setGitEmail] = useState("");
  const [savedNotice, setSavedNotice] = useState(false);
  const [importWindow, setImportWindow] = useState<"idle" | "opened" | "failed">("idle");
  useEffect(() => {
    setGitName(profile.data?.gitName ?? "");
    setGitEmail(profile.data?.gitEmail ?? "");
  }, [profile.data?.gitName, profile.data?.gitEmail]);
  const save = useMutation({
    mutationFn: () => {
      const current = profile.data;
      if (!current) throw new Error("Profile is not loaded");
      return api.updateProfile({
        gitName: gitName.trim(),
        gitEmail: gitEmail.trim(),
        defaultConnections: current.defaultConnections,
        expectedResourceVersion: current.resourceVersion,
      });
    },
    onSuccess: (next) => {
      cache.setQueryData(["profile"], next);
      setSavedNotice(true);
    },
  });
  if (profile.isPending) return <p role="status">Loading your profile…</p>;
  if (profile.isError) return <p role="alert">{normalizeAPIError(profile.error).message}</p>;
  const dirty = gitName !== profile.data.gitName || gitEmail !== profile.data.gitEmail;
  const half = (gitName.trim() === "") !== (gitEmail.trim() === "");
  return (
    <form
      className="settings-stack"
      onSubmit={(event) => {
        event.preventDefault();
        setSavedNotice(false);
        save.mutate();
      }}
    >
      <div className="settings-form-grid">
        <label>
          Name
          <Input
            value={gitName}
            placeholder="Your name"
            maxLength={320}
            onChange={(event) => {
              setSavedNotice(false);
              setGitName(event.target.value);
            }}
          />
        </label>
        <label>
          Email
          <Input
            type="email"
            value={gitEmail}
            placeholder="you@example.com"
            maxLength={320}
            onChange={(event) => {
              setSavedNotice(false);
              setGitEmail(event.target.value);
            }}
          />
        </label>
      </div>
      <div className="settings-form-actions">
        <Button type="submit" variant="secondary" disabled={save.isPending || !dirty || half}>
          {save.isPending ? "Saving…" : "Save identity"}
        </Button>
        {half && <span className="settings-inline-hint">Enter both a name and an email.</span>}
        {savedNotice && !dirty && !save.isError && (
          <span className="settings-saved-pill" role="status">
            Saved
          </span>
        )}
      </div>
      {save.isError && <p role="alert">{normalizeAPIError(save.error).message}</p>}
      {bridge?.openImport && (
        // The page is never told what the app found (ADR 0049), so this opens
        // the app's own review window, which shows the identity and saves it.
        <div className="settings-form-actions">
          <Button
            type="button"
            onClick={() => {
              setImportWindow("idle");
              void bridge.openImport?.().then(
                (ok) => setImportWindow(ok ? "opened" : "failed"),
                () => setImportWindow("failed"),
              );
            }}
          >
            Use this computer's identity…
          </Button>
          {importWindow === "opened" ? (
            <span className="settings-inline-hint" role="status">
              Review and save in the window that opened.
            </span>
          ) : importWindow === "failed" ? (
            <span className="settings-inline-hint" role="alert">
              The review window could not open. Use the tray menu instead.
            </span>
          ) : (
            <span className="settings-inline-hint">
              Opens a review of this computer's git identity and harness settings. Nothing uploads until you save.
            </span>
          )}
        </div>
      )}
    </form>
  );
}

export function CapsuleGitHubAccessSetting() {
  const cache = useQueryClient();
  const profile = useQuery(profileQuery);
  const save = useMutation({
    mutationFn: (capsuleGitHubAccess: boolean) => {
      const current = profile.data;
      if (!current) throw new Error("Profile is not loaded");
      return api.updateProfile({
        gitName: current.gitName,
        gitEmail: current.gitEmail,
        capsuleGitHubAccess,
        defaultConnections: current.defaultConnections,
        expectedResourceVersion: current.resourceVersion,
      });
    },
    onSuccess: (next) => cache.setQueryData(["profile"], next),
  });
  if (profile.isPending) return <p role="status">Loading…</p>;
  if (profile.isError) return <p role="alert">{normalizeAPIError(profile.error).message}</p>;
  return (
    <div className="settings-toggle-wrap">
      <input
        type="checkbox"
        className="settings-switch"
        aria-label="Give Capsules a GitHub App token"
        checked={profile.data.capsuleGitHubAccess}
        disabled={save.isPending}
        onChange={(event) => save.mutate(event.target.checked)}
      />
      {save.isError && <p role="alert">{normalizeAPIError(save.error).message}</p>}
    </div>
  );
}

export function CapsuleAutoApproveToolsSetting() {
  const cache = useQueryClient();
  const profile = useQuery(profileQuery);
  const save = useMutation({
    mutationFn: (capsuleAutoApproveTools: boolean) => {
      const current = profile.data;
      if (!current) throw new Error("Profile is not loaded");
      return api.updateProfile({
        gitName: current.gitName,
        gitEmail: current.gitEmail,
        capsuleAutoApproveTools,
        defaultConnections: current.defaultConnections,
        expectedResourceVersion: current.resourceVersion,
      });
    },
    onSuccess: (next) => cache.setQueryData(["profile"], next),
  });
  if (profile.isPending) return <p role="status">Loading…</p>;
  if (profile.isError) return <p role="alert">{normalizeAPIError(profile.error).message}</p>;
  return (
    <div className="settings-toggle-wrap">
      <input
        type="checkbox"
        className="settings-switch"
        aria-label="Auto-approve in-Capsule tool permissions"
        checked={profile.data.capsuleAutoApproveTools}
        disabled={save.isPending}
        onChange={(event) => save.mutate(event.target.checked)}
      />
      {save.isError && <p role="alert">{normalizeAPIError(save.error).message}</p>}
    </div>
  );
}

export function DesktopAlertsSetting() {
  const bridge = desktopBridge();
  const status = useDesktopAlertStatus();
  const [permission, setPermission] = useState<NotificationPermission | "unsupported">(
    typeof Notification === "undefined" ? "unsupported" : Notification.permission,
  );
  if (bridge) return (
    <div>
      <Button
        variant="secondary"
        disabled={status === "sending"}
        onClick={() => void sendDesktopAlert(bridge, 1)}
      >
        Send test alert
      </Button>
      <p role="status">
        {status === "failed" ? "Could not send the alert. " :
          status === "accepted" ? "Alert sent to the system. " :
          status === "sending" ? "Sending alert… " : "The test shows “1 needs you”. "}
        If no alert appears, allow Meridian notifications in your system settings.
      </p>
    </div>
  );
  if (permission === "unsupported") return <Badge>Unsupported</Badge>;
  if (permission === "granted") return <Badge tone="ready">Alerts on</Badge>;
  if (permission === "denied") return <Badge tone="failed">Alerts blocked</Badge>;
  return (
    <Button
      variant="secondary"
      onClick={() => {
        void Notification.requestPermission().then((result) => setPermission(result));
      }}
    >
      Notify me
    </Button>
  );
}

export function DefaultHarnessSetting() {
  const capabilities = useQuery(queries.capabilities());
  const packs = capabilities.data?.harnessImages ?? [];
  const [stored, setStored] = useState(rememberedHarness);
  const value = packs.some((pack) => pack.name === stored) ? stored : packs[0]?.name ?? "";
  if (capabilities.isPending) return <p role="status">Loading…</p>;
  if (packs.length === 0) return <Badge>No packs installed</Badge>;
  return (
    <RichSelect
      ariaLabel="Default harness for a new project"
      value={value}
      onChange={(next) => {
        setStored(next);
        rememberHarness(next);
      }}
      options={packs.map((pack) => ({
        value: pack.name,
        label: harnessName(pack.name),
        icon: <HarnessMark harness={pack.name} size="sm" />,
      }))}
    />
  );
}

export function DefaultConnectionsSetting() {
  const cache = useQueryClient();
  const profile = useQuery(profileQuery);
  const connections = useQuery({ queryKey: ["provider-connections"], queryFn: api.providerConnections });
  const save = useMutation({
    mutationFn: (defaultConnections: Record<string, string>) => {
      const current = profile.data;
      if (!current) throw new Error("Profile is not loaded");
      return api.updateProfile({
        gitName: current.gitName,
        gitEmail: current.gitEmail,
        defaultConnections,
        expectedResourceVersion: current.resourceVersion,
      });
    },
    onSuccess: (next) => cache.setQueryData(["profile"], next),
  });
  if (profile.isPending || connections.isPending) return <p role="status">Loading connections…</p>;
  if (profile.isError) return <p role="alert">{normalizeAPIError(profile.error).message}</p>;
  const value = profile.data;
  const names = [...new Set([...connectableHarnesses, ...Object.keys(value.defaultConnections)])].sort();
  return (
    <div className="settings-stack">
      <div className="settings-connection-grid">
        {names.map((harness) => {
          const options = (connections.data?.items ?? []).filter(
            (item) => !item.revoked && connectionSupports(harness, item),
          );
          const current = value.defaultConnections[harness] ?? "";
          return (
            <div key={harness} className="settings-connection-field">
              <span className="settings-connection-name">
                <HarnessMark harness={harness} size="sm" />
                {harnessName(harness)}
              </span>
              <RichSelect
                ariaLabel={`Default connection for ${harnessName(harness)}`}
                value={options.some((item) => item.id === current) ? current : ""}
                disabled={save.isPending}
                onChange={(connection) => {
                  const next = { ...value.defaultConnections };
                  if (connection) next[harness] = connection;
                  else delete next[harness];
                  save.mutate(next);
                }}
                options={defaultConnectionOptions(options)}
              />
            </div>
          );
        })}
      </div>
      {save.isError && <p role="alert">{normalizeAPIError(save.error).message}</p>}
    </div>
  );
}

export function HarnessSetupsSetting() {
  return <HarnessSetups embedded />;
}

export function ProviderConnectionsSetting() {
  return <ProviderConnections embedded />;
}

export function MCPServersSetting() {
  return <MCPServers embedded />;
}

export function ProjectMCPServersSetting() {
  const project = useContext(SettingsProjectContext);
  if (!project) return <p>Create a project to authorize MCP servers.</p>;
  return <ProjectMCPServers projectId={project.id} />;
}

export function WarmMCPSetting() {
  return <WarmMCPSummary />;
}

export function ProjectHarnessesSetting() {
  const project = useContext(SettingsProjectContext);
  if (!project) return <p>Create a project to add harness packs.</p>;
  return <ProjectHarnesses project={project} embedded />;
}

export function ProjectChecksSetting() {
  const project = useContext(SettingsProjectContext);
  if (!project) return <p>Create a project to edit checks.</p>;
  return <ProjectChecks projectId={project.id} embedded />;
}

export function ProjectEnvironmentSetting() {
  const project = useContext(SettingsProjectContext);
  if (!project) return <p>Create a project to edit its environment.</p>;
  return <ProjectEnvironment projectId={project.id} embedded />;
}

export function NotesDeliverySetting() {
  const project = useContext(SettingsProjectContext);
  const client = useQueryClient();
  const notes = useQuery({ ...queries.projectNotes(project?.id ?? ""), enabled: Boolean(project) });
  const save = useMutation({
    mutationFn: (choice: NotesDelivery) => {
      if (!project || !notes.data) throw new Error("Notes are not loaded");
      return api.setProjectNotesDelivery(project.id, choice, notes.data.settingsVersion);
    },
    onSettled: () => {
      if (project) void client.invalidateQueries({ queryKey: ["project-notes", project.id] });
    },
  });
  if (!project) return <Badge>No project</Badge>;
  if (notes.isPending) return <p role="status">Loading…</p>;
  if (notes.isError) return <p role="alert">{normalizeAPIError(notes.error).message}</p>;
  return (
    <div className="settings-stack">
      <Select
        aria-label="Deliver to"
        value={notes.data.notesDelivery}
        disabled={save.isPending}
        onChange={(event) => save.mutate(event.target.value as NotesDelivery)}
      >
        {deliveryChoices.map((choice) => (
          <option key={choice} value={choice}>
            {notesDeliveryLabels[choice]}
          </option>
        ))}
      </Select>
      {save.isError && <p role="alert">{normalizeAPIError(save.error).message}</p>}
    </div>
  );
}

function LeadSelect({
  label,
  value,
  options,
  onChange,
  pending,
  error,
}: {
  label: string;
  value: string;
  options: { value: string; label: string }[];
  onChange: (value: string) => void;
  pending: boolean;
  error?: unknown;
}) {
  const { grantId, grant } = useLeadGrant();
  const disabled = !grantId || !grant.data || pending;
  return (
    <div className="settings-stack">
      <Select aria-label={label} value={value} disabled={disabled} onChange={(event) => onChange(event.target.value)}>
        {options.map((option) => (
          <option key={option.value} value={option.value}>
            {option.label}
          </option>
        ))}
      </Select>
      {error ? <p role="alert">{normalizeAPIError(error).message}</p> : null}
    </div>
  );
}

export function LeadPauseSetting() {
  const { grantId, grant } = useLeadGrant();
  const save = useGrantMutation(grantId, grant.data);
  const current = String(grant.data?.unattendedLimitSeconds ?? 24 * 60 * 60);
  return (
    <LeadSelect
      label="Pause without you"
      value={pauseChoices.some((choice) => String(choice.seconds) === current) ? current : String(pauseChoices[2]?.seconds)}
      options={pauseChoices.map((choice) => ({ value: String(choice.seconds), label: choice.label }))}
      pending={save.isPending}
      error={save.isError ? save.error : undefined}
      onChange={(value) => save.mutate({ unattendedLimitSeconds: Number(value) })}
    />
  );
}

export function LeadAtOnceSetting() {
  const { grantId, grant } = useLeadGrant();
  const save = useGrantMutation(grantId, grant.data);
  const current = String(grant.data?.maxLiveCapsules ?? 4);
  return (
    <LeadSelect
      label="Run at once"
      value={current}
      options={Array.from({ length: 16 }, (_, index) => {
        const count = String(index + 1);
        return { value: count, label: count };
      })}
      pending={save.isPending}
      error={save.isError ? save.error : undefined}
      onChange={(value) => save.mutate({ maxLiveCapsules: Number(value) })}
    />
  );
}

export function LeadCleanupSetting() {
  const { grantId, grant } = useLeadGrant();
  const save = useGrantMutation(grantId, grant.data);
  const current = String(grant.data?.archiveAfterSeconds ?? 60 * 60);
  return (
    <LeadSelect
      label="Clean up finished subagents"
      value={cleanupChoices.some((choice) => String(choice.seconds) === current) ? current : "3600"}
      options={cleanupChoices.map((choice) => ({ value: String(choice.seconds), label: choice.label }))}
      pending={save.isPending}
      error={save.isError ? save.error : undefined}
      onChange={(value) => save.mutate({ archiveAfterSeconds: Number(value) })}
    />
  );
}

export function LeadApproveSetting() {
  const { grantId, grant } = useLeadGrant();
  const save = useGrantMutation(grantId, grant.data);
  const checked = grant.data ? grant.data.spawnApproval === "operator" : false;
  return (
    <div className="settings-toggle-wrap">
      <input
        type="checkbox"
        className="settings-switch"
        aria-label="Approve each spawn"
        checked={checked}
        disabled={!grantId || !grant.data || save.isPending}
        onChange={(event) => save.mutate({ spawnApproval: event.target.checked ? "operator" : "auto" })}
      />
      {save.isError && <p role="alert">{normalizeAPIError(save.error).message}</p>}
    </div>
  );
}

export function RoutinesSetting() {
  return <Routines embedded />;
}

export { CheckUpdatesSetting } from "./UpdatesSetting";

export function AccountSetting() {
  return <Account embedded />;
}

export function StationSetting() {
  const bridge = desktopBridge();
  if (!bridge?.openGatewaySettings && !hasStationSwitcher(bridge)) {
    return <Badge>Desktop only</Badge>;
  }
  return (
    <div className="settings-station-control">
      <Button variant="secondary" onClick={() => requestStationAction({ kind: "picker" })}>
        Switch or manage Stations…
      </Button>
      <span className="settings-kbd-hint">{isApplePlatform() ? "⌘1–⌘9" : "Ctrl+1–Ctrl+9"}</span>
    </div>
  );
}

export function TeamModeSetting() {
  const openSection = useContext(SettingsNavContext);
  const mode = useQuery(queries.authenticationMode());
  const connections = useQuery({ queryKey: ["provider-connections"], queryFn: api.providerConnections });
  const capabilities = useQuery(queries.capabilities());
  if (mode.isPending) return <p role="status">Loading…</p>;
  if (mode.isError) return <p role="alert">{normalizeAPIError(mode.error).message}</p>;
  const isTeam = mode.data.mode === "team";
  const gatewayState = connections.data ? (connections.data.enabled ? "on" : "off") : "loading";
  return (
    <div className="settings-meta-card">
      <div className="settings-kv-row">
        <span className="settings-kv-key">Authentication mode</span>
        <span className="settings-kv-val">
          <Badge tone={isTeam ? "ready" : undefined}>{isTeam ? "Team mode" : "Single-user"}</Badge>
          {mode.data.claimable && openSection && (
            <Button variant="secondary" onClick={() => openSection("account")}>
              Claim in Account
            </Button>
          )}
        </span>
      </div>
      <div className="settings-kv-row">
        <span className="settings-kv-key">Provider gateway</span>
        <span className="settings-kv-val">
          {gatewayState === "loading" ? (
            <span className="settings-inline-hint">Loading…</span>
          ) : (
            <Badge tone={gatewayState === "on" ? "ready" : undefined}>{gatewayState === "on" ? "On" : "Off"}</Badge>
          )}
        </span>
      </div>
      {capabilities.data && (
        <div className="settings-kv-row">
          <span className="settings-kv-key">Runtime isolation</span>
          <span className="settings-kv-val">
            <Badge>{capabilities.data.isolation}</Badge>
            <code className="mono">{capabilities.data.providerVersion}</code>
          </span>
        </div>
      )}
    </div>
  );
}
