import { useCallback, useEffect, useRef, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";

import { api, normalizeAPIError } from "../api/client";
import type { GitHubApp as GitHubAppValue, GitHubApps } from "../api/generated/types.gen";
import { queries } from "../api/queries";
import { desktopBridge } from "../shell/desktop";

type WaitingPhase = "idle" | "creating" | "installing" | "updating";

type Waiting = { phase: WaitingPhase; appId: string };

const CREATE_POLL_MS = 2_500;
const INSTALL_POLL_MS = 3_000;
const MAX_WAIT_MS = 5 * 60_000;

const idle: Waiting = { phase: "idle", appId: "" };

const noApps: GitHubAppValue[] = [];

// GitHubApp lists the Station's GitHub Apps (ADR 0061, ADR 0074). A private
// App installs only on the account that owns it, so a Station that serves a
// user account and an organization holds one App for each. Creating an App
// posts a manifest to GitHub. The private key comes back to the Station and is
// never shown here.
export function GitHubApp() {
  const cache = useQueryClient();
  const [searchParams, setSearchParams] = useSearchParams();
  const apps = useQuery(queries.githubApps());
  const [organization, setOrganization] = useState("");
  const [waiting, setWaiting] = useState<Waiting>(idle);
  const [syncNote, setSyncNote] = useState<{ appId: string; text: string }>({ appId: "", text: "" });
  const isDesktop = Boolean(desktopBridge());
  const syncInFlight = useRef(false);
  const autoReturnSynced = useRef(false);
  // Apps and versions when setup began, to tell which App GitHub just saved.
  const beforeSetup = useRef<Map<string, number>>(new Map());

  const store = useCallback(
    (next: GitHubApps) => cache.setQueryData(queries.githubApps().queryKey, next),
    [cache],
  );

  const sync = useMutation({
    mutationFn: async (appIds: string[]) => {
      syncInFlight.current = true;
      try {
        let latest: GitHubApps | undefined;
        for (const appId of appIds) {
          latest = await api.syncGitHubAppInstallations(appId);
        }
        return latest;
      } finally {
        syncInFlight.current = false;
      }
    },
    onSuccess: (next, appIds) => {
      if (!next) return;
      store(next);
      setWaiting((current) => {
        if (current.phase !== "installing" || !appIds.includes(current.appId)) return current;
        const app = next.apps.find((item) => item.id === current.appId);
        return app && app.installations.length > 0 ? idle : current;
      });
    },
  });

  const triggerSync = useCallback(
    (appIds: string[], manual = false) => {
      if (syncInFlight.current || appIds.length === 0) return;
      if (manual) setSyncNote({ appId: "", text: "" });
      sync.mutate(appIds, {
        onSuccess: (next) => {
          if (!manual || !next || appIds.length !== 1) return;
          const app = next.apps.find((item) => item.id === appIds[0]);
          setSyncNote({
            appId: appIds[0],
            text:
              app && app.installations.length > 0
                ? "Installations are up to date."
                : "Checked GitHub — no installations found yet.",
          });
        },
      });
    },
    [sync],
  );

  const setup = useMutation({
    mutationFn: () => api.beginGitHubAppSetup(organization.trim()),
    onSuccess: (result) => {
      // Same-origin handoff. The page there posts the manifest. A cross-origin
      // form from this page is blocked by the Station content security policy,
      // and the desktop shell opens the handoff in the system browser.
      if (!result.handoffUrl.startsWith("/") || result.handoffUrl.startsWith("//")) return;
      beforeSetup.current = new Map((apps.data?.apps ?? []).map((item) => [item.id, item.resourceVersion]));
      setSyncNote({ appId: "", text: "" });
      setWaiting({ phase: "creating", appId: "" });
      window.location.assign(result.handoffUrl);
    },
  });

  const remove = useMutation({
    mutationFn: (app: GitHubAppValue) => api.deleteGitHubApp(app.id, app.resourceVersion),
    onSuccess: (_, app) => {
      setWaiting((current) => (current.appId === app.id ? idle : current));
      setSyncNote({ appId: "", text: "" });
      void cache.invalidateQueries({ queryKey: queries.githubApps().queryKey });
    },
  });

  const list = apps.data?.apps ?? noApps;
  const canManage = apps.data?.canManage ?? false;

  // When a browser user returns from /github/app/setup-complete via its
  // "Open Account settings" link, sync installations once automatically.
  useEffect(() => {
    if (autoReturnSynced.current) return;
    if (searchParams.get("github_app") !== "installed") return;
    if (list.length === 0 || !canManage) return;
    autoReturnSynced.current = true;
    const nextParams = new URLSearchParams(searchParams);
    nextParams.delete("github_app");
    setSearchParams(nextParams, { replace: true });
    triggerSync(list.map((item) => item.id));
  }, [canManage, list, searchParams, setSearchParams, triggerSync]);

  // Step 1 -> Step 2 automatic handoff: while waiting for creation to finish
  // in the system browser, poll the Apps and move straight to waiting for
  // installation as soon as GitHub saves a new or replaced App.
  useEffect(() => {
    if (waiting.phase !== "creating") return;
    const saved = list.find((item) => beforeSetup.current.get(item.id) !== item.resourceVersion);
    if (saved) {
      if (saved.installations.length > 0 || !canManage) {
        setWaiting(idle);
        return;
      }
      setWaiting({ phase: "installing", appId: saved.id });
      triggerSync([saved.id]);
      return;
    }

    const startedAt = Date.now();
    const check = () => {
      if (Date.now() - startedAt > MAX_WAIT_MS) {
        setWaiting(idle);
        return;
      }
      void apps.refetch();
    };
    const onVisible = () => {
      if (document.visibilityState === "visible") check();
    };
    const interval = window.setInterval(check, CREATE_POLL_MS);
    window.addEventListener("focus", check);
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      window.clearInterval(interval);
      window.removeEventListener("focus", check);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [apps, canManage, list, triggerSync, waiting.phase]);

  // Step 2: while waiting for an App's first installation on GitHub, sync it
  // on window focus and on a gentle poll interval until an installation
  // appears.
  const installingApp = list.find((item) => item.id === waiting.appId);
  const installingCount = installingApp?.installations.length ?? -1;
  useEffect(() => {
    if (waiting.phase !== "installing") return;
    if (!canManage || installingCount !== 0) {
      setWaiting(idle);
      return;
    }
    const appId = waiting.appId;
    const startedAt = Date.now();
    const check = () => {
      if (Date.now() - startedAt > MAX_WAIT_MS) {
        setWaiting(idle);
        return;
      }
      triggerSync([appId]);
    };
    const onVisible = () => {
      if (document.visibilityState === "visible") check();
    };
    const interval = window.setInterval(check, INSTALL_POLL_MS);
    window.addEventListener("focus", check);
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      window.clearInterval(interval);
      window.removeEventListener("focus", check);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [canManage, installingCount, triggerSync, waiting.appId, waiting.phase]);

  // Changing repositories on an App that is already installed: sync it once
  // when the user switches back to Meridian.
  useEffect(() => {
    if (waiting.phase !== "updating") return;
    if (!canManage || !installingApp) {
      setWaiting(idle);
      return;
    }
    const appId = waiting.appId;
    const syncOnReturn = () => {
      setWaiting(idle);
      triggerSync([appId]);
    };
    const onVisible = () => {
      if (document.visibilityState === "visible") syncOnReturn();
    };
    window.addEventListener("focus", syncOnReturn);
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      window.removeEventListener("focus", syncOnReturn);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [canManage, installingApp, triggerSync, waiting.appId, waiting.phase]);

  if (apps.isPending) return <p>Loading the GitHub App…</p>;
  if (apps.isError) return <p>{normalizeAPIError(apps.error).message}</p>;
  const value = apps.data;
  const first = value.apps[0];
  const needsSetup = value.apps.length === 0 || (value.apps.length === 1 && first.installations.length === 0);
  const room = value.apps.length < value.limit;

  const createForm = (label: string, placeholder: string) => (
    <>
      <form
        className="profile-git"
        onSubmit={(event) => {
          event.preventDefault();
          setup.mutate();
        }}
      >
        <label>
          Organization
          <input
            value={organization}
            maxLength={39}
            placeholder={placeholder}
            onChange={(event) => setOrganization(event.target.value)}
          />
        </label>
        <button type="submit" className="primary-button" disabled={setup.isPending}>
          {setup.isPending ? "Opening GitHub…" : label}
        </button>
      </form>
      {isDesktop && (
        <p className="muted">
          Opens GitHub in your browser for both steps. Keep Meridian open — it picks up the finished install
          automatically when you switch back.
        </p>
      )}
      {setup.isError && <p role="alert">{normalizeAPIError(setup.error).message}</p>}
    </>
  );

  const creatingNotice = (
    <div className="github-app-waiting" role="status">
      <p>
        <strong>Waiting for GitHub…</strong> Finish creating and installing the App in your browser, then return to
        Meridian. This page updates automatically.
      </p>
      <div className="github-app-waiting-actions">
        <button type="button" onClick={() => void apps.refetch()}>
          Check now
        </button>
        <button type="button" className="secondary" onClick={() => setWaiting(idle)}>
          Cancel
        </button>
      </div>
    </div>
  );

  return (
    <section id="github-app" aria-labelledby="github-app-title">
      <h3 id="github-app-title">GitHub App</h3>
      <p>
        Capsules use a short-lived token for one repository, minted by a GitHub App that stays on this Station. The
        App's private key never enters a Capsule. Your GitHub login under Account still handles clone, push, and pull
        requests on the Station.
      </p>

      {needsSetup && (
        <ol className="github-app-steps" aria-label="GitHub App setup steps">
          <li className={first ? "is-done" : "is-current"}>
            <span className="github-app-step-num" aria-hidden="true">
              {first ? "✓" : "1"}
            </span>
            <span className="github-app-step-copy">
              <strong>Create GitHub App</strong>
              <small>
                {first
                  ? `Saved as ${first.name || first.slug} on ${first.ownerLogin}`
                  : "Creates a private App on GitHub and saves its key on this Station"}
              </small>
            </span>
          </li>
          <li className={first ? "is-current" : ""}>
            <span className="github-app-step-num" aria-hidden="true">
              2
            </span>
            <span className="github-app-step-copy">
              <strong>Install on GitHub</strong>
              <small>Grant repository access on the account or organization that owns the App</small>
            </span>
          </li>
        </ol>
      )}

      {value.apps.length === 0 ? (
        <>
          {waiting.phase === "creating" ? (
            creatingNotice
          ) : (
            <p className="is-warning" role="status">
              {/* One element: the status box is a grid, which would put each text run on its own row. */}
              <span>
                This Station has no GitHub App, so Capsules cannot use <code>gh</code>.
                {value.canManage
                  ? " Create one, then install it and choose All repositories."
                  : " Ask an administrator to create one."}
              </span>
            </p>
          )}
          {value.canManage && createForm("Create GitHub App", "Leave empty for your user account")}
        </>
      ) : (
        <>
          {value.apps.map((app) => (
            <GitHubAppCard
              key={app.id}
              app={app}
              canManage={value.canManage}
              many={value.apps.length > 1}
              waiting={waiting.appId === app.id ? waiting.phase : "idle"}
              syncing={sync.isPending && (sync.variables ?? []).includes(app.id)}
              syncError={sync.isError && (sync.variables ?? []).includes(app.id) ? sync.error : null}
              syncNote={syncNote.appId === app.id ? syncNote.text : ""}
              removing={remove.isPending && remove.variables?.id === app.id}
              removeError={remove.isError && remove.variables?.id === app.id ? remove.error : null}
              onInstall={() => {
                if (!value.canManage) return;
                setSyncNote({ appId: "", text: "" });
                setWaiting({ phase: app.installations.length === 0 ? "installing" : "updating", appId: app.id });
              }}
              onStopWaiting={() => setWaiting(idle)}
              onSync={() => triggerSync([app.id], true)}
              onRemove={() => remove.mutate(app)}
            />
          ))}

          {value.canManage && (
            <div className="github-app-add">
              <h4>Another account</h4>
              {waiting.phase === "creating" ? (
                creatingNotice
              ) : room ? (
                <>
                  <p className="muted">
                    A private GitHub App installs only on the account that owns it. To give Capsules{" "}
                    <code>gh</code> on repositories owned by another account or organization, add an App for it.
                    Adding one for an account that already has an App replaces that App.
                  </p>
                  {createForm("Add GitHub App", "Organization login, or empty for your user account")}
                </>
              ) : (
                <p className="muted">
                  This Station has {value.limit} GitHub Apps, the most it holds. Remove one to add another account.
                </p>
              )}
            </div>
          )}
        </>
      )}
    </section>
  );
}

type GitHubAppCardProps = {
  app: GitHubAppValue;
  canManage: boolean;
  many: boolean;
  waiting: WaitingPhase;
  syncing: boolean;
  syncError: unknown;
  syncNote: string;
  removing: boolean;
  removeError: unknown;
  onInstall: () => void;
  onStopWaiting: () => void;
  onSync: () => void;
  onRemove: () => void;
};

function GitHubAppCard({
  app,
  canManage,
  many,
  waiting,
  syncing,
  syncError,
  syncNote,
  removing,
  removeError,
  onInstall,
  onStopWaiting,
  onSync,
  onRemove,
}: GitHubAppCardProps) {
  const activeInstallations = app.installations.filter((item) => !item.suspended);
  const label = app.name || app.slug;
  return (
    <div className="github-app-card" aria-label={many ? `GitHub App on ${app.ownerLogin}` : undefined} role={many ? "group" : undefined}>
      {many && (
        <h4>
          {label} <span className="muted">on {app.ownerLogin}</span>
        </h4>
      )}
      {app.installations.length === 0 ? (
        waiting === "installing" ? (
          <div className="github-app-waiting" role="status">
            <p>
              <strong>Waiting for installation on GitHub…</strong> Install it on {app.ownerLogin} and choose All
              repositories, then return to Meridian.{" "}
              {syncing ? "Checking GitHub…" : "Meridian refreshes automatically when you switch back."}
            </p>
            <div className="github-app-waiting-actions">
              <button type="button" className="secondary" onClick={onStopWaiting}>
                Stop waiting
              </button>
            </div>
          </div>
        ) : (
          <p className="is-warning" role="status">
            The App is saved here and is not installed yet. Install it on {app.ownerLogin} and choose All repositories
            so private repositories work without another setup step.
          </p>
        )
      ) : activeInstallations.length > 0 ? (
        <p className="is-ready" role="status">
          {activeInstallations.length === 1
            ? `Ready — Capsules can use GitHub on ${activeInstallations[0].accountLogin} (${
                activeInstallations[0].repositorySelection === "all" ? "all repositories" : "selected repositories"
              }).`
            : `Ready — Capsules can use GitHub on ${activeInstallations.length} accounts.`}
        </p>
      ) : (
        <p className="is-warning" role="status">
          All installations of this App are suspended. Unsuspend the App on GitHub, then refresh installations.
        </p>
      )}

      <p className="muted">
        <a href={app.htmlUrl} target="_blank" rel="noreferrer">
          {label}
        </a>{" "}
        on {app.ownerLogin}. Autonomous Capsule PRs on {app.ownerLogin} repositories open as {app.slug}[bot]; commits
        use your Git commit identity below.{" "}
        {app.webhook
          ? "GitHub can notify this Station when checks change."
          : "This Station has no public HTTPS address, so it keeps polling checks."}
      </p>

      {app.installations.length > 0 && (
        <ul className="github-app-installations">
          {app.installations.map((item) => (
            <li key={item.id}>
              <span>
                <strong>{item.accountLogin}</strong> ({item.accountType.toLowerCase()}
                {item.repositorySelection === "all" ? ", all repositories" : ", selected repositories"}
                {item.suspended ? ", suspended" : ""})
              </span>
              <span className={`github-app-pill ${item.suspended ? "is-warning" : "is-ready"}`}>
                {item.suspended ? "Suspended" : "Active"}
              </span>
            </li>
          ))}
        </ul>
      )}

      <div className="github-app-actions">
        <a
          className={app.installations.length === 0 ? "button-link primary-button" : "button-link"}
          href={app.installUrl}
          target="_blank"
          rel="noreferrer"
          onClick={onInstall}
        >
          Install on GitHub
        </a>
        {canManage && (
          <>
            <button type="button" disabled={syncing} onClick={onSync}>
              {syncing ? "Checking GitHub…" : "Refresh installations"}
            </button>
            <button type="button" className="danger" disabled={removing} onClick={onRemove}>
              {removing ? "Removing…" : "Remove from this Station"}
            </button>
          </>
        )}
      </div>
      {syncNote && !syncError && <p className="muted">{syncNote}</p>}
      {Boolean(syncError) && <p role="alert">{normalizeAPIError(syncError).message}</p>}
      {Boolean(removeError) && <p role="alert">{normalizeAPIError(removeError).message}</p>}
    </div>
  );
}

// GitHubAppNotice tells the Project page when Capsules cannot use gh.
export function GitHubAppNotice({ projectId }: { projectId: string }) {
  const access = useQuery(queries.githubAppAccess(projectId));
  if (!access.data || access.data.state === "ready" || access.data.state === "not_github" || !access.data.message) {
    return null;
  }
  return (
    <p className="is-warning" role="status">
      {access.data.message}{" "}
      {access.data.state === "off" ? (
        <Link to="/ui/?settings=general">Settings, General</Link>
      ) : (
        <Link to="/ui/settings/account#github-app">GitHub App settings</Link>
      )}
      {access.data.installUrl && access.data.state === "not_installed" ? (
        <>
          {" "}
          <a href={access.data.installUrl} target="_blank" rel="noreferrer">
            Install on GitHub
          </a>
        </>
      ) : null}
    </p>
  );
}
