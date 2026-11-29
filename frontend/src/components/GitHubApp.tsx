import { useCallback, useEffect, useRef, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";

import { api, normalizeAPIError } from "../api/client";
import { queries } from "../api/queries";
import { desktopBridge } from "../shell/desktop";

type WaitingPhase = "idle" | "creating" | "installing" | "updating";

const CREATE_POLL_MS = 2_500;
const INSTALL_POLL_MS = 3_000;
const MAX_WAIT_MS = 5 * 60_000;

// GitHubApp is the Station's GitHub App (ADR 0061). Creating it posts a
// manifest to GitHub. The private key comes back to the Station and is never
// shown here.
export function GitHubApp() {
  const cache = useQueryClient();
  const [searchParams, setSearchParams] = useSearchParams();
  const app = useQuery(queries.githubApp());
  const [organization, setOrganization] = useState("");
  const [waiting, setWaiting] = useState<WaitingPhase>("idle");
  const [syncNote, setSyncNote] = useState("");
  const isDesktop = Boolean(desktopBridge());
  const syncInFlight = useRef(false);
  const autoReturnSynced = useRef(false);

  const sync = useMutation({
    mutationFn: async () => {
      syncInFlight.current = true;
      try {
        return await api.syncGitHubAppInstallations();
      } finally {
        syncInFlight.current = false;
      }
    },
    onSuccess: (next) => {
      cache.setQueryData(queries.githubApp().queryKey, next);
      if (next.installations.length > 0) {
        setWaiting("idle");
      }
    },
  });

  const triggerSync = useCallback(
    (manual = false) => {
      if (syncInFlight.current) return;
      if (manual) setSyncNote("");
      sync.mutate(undefined, {
        onSuccess: (next) => {
          if (manual) {
            setSyncNote(
              next.installations.length > 0
                ? "Installations are up to date."
                : "Checked GitHub — no installations found yet.",
            );
          }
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
      setSyncNote("");
      setWaiting("creating");
      window.location.assign(result.handoffUrl);
    },
  });

  const remove = useMutation({
    mutationFn: () => api.deleteGitHubApp(app.data?.resourceVersion ?? 0),
    onSuccess: () => {
      setWaiting("idle");
      setSyncNote("");
      void cache.invalidateQueries({ queryKey: queries.githubApp().queryKey });
    },
  });

  const configured = app.data?.configured ?? false;
  const canManage = app.data?.canManage ?? false;
  const installationCount = app.data?.installations.length ?? 0;

  // When a browser user returns from /github/app/setup-complete via its
  // "Open Account settings" link, sync installations once automatically.
  useEffect(() => {
    if (autoReturnSynced.current) return;
    if (searchParams.get("github_app") !== "installed") return;
    if (!configured || !canManage) return;
    autoReturnSynced.current = true;
    const nextParams = new URLSearchParams(searchParams);
    nextParams.delete("github_app");
    setSearchParams(nextParams, { replace: true });
    triggerSync(false);
  }, [canManage, configured, searchParams, setSearchParams, triggerSync]);

  // Step 1 -> Step 2 automatic handoff: while waiting for creation to finish
  // in the system browser, poll GET /github/app and transition straight to
  // waiting for installation as soon as the App is saved.
  useEffect(() => {
    if (waiting !== "creating") return;
    if (configured) {
      if (installationCount > 0) {
        setWaiting("idle");
        return;
      }
      setWaiting(canManage ? "installing" : "idle");
      if (canManage) {
        triggerSync(false);
      }
      return;
    }

    const startedAt = Date.now();
    const check = () => {
      if (Date.now() - startedAt > MAX_WAIT_MS) {
        setWaiting("idle");
        return;
      }
      void app.refetch();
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
  }, [app, canManage, configured, installationCount, triggerSync, waiting]);

  // Step 2: while waiting for the first installation on GitHub, sync
  // automatically on window focus and on a gentle poll interval until an
  // installation appears.
  useEffect(() => {
    if (waiting !== "installing") return;
    if (!configured || !canManage || installationCount > 0) {
      setWaiting("idle");
      return;
    }

    const startedAt = Date.now();
    const check = () => {
      if (Date.now() - startedAt > MAX_WAIT_MS) {
        setWaiting("idle");
        return;
      }
      triggerSync(false);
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
  }, [canManage, configured, installationCount, triggerSync, waiting]);

  // Adding an organization or updating repositories after already installed:
  // perform a single sync when the user switches back to Meridian.
  useEffect(() => {
    if (waiting !== "updating") return;
    if (!configured || !canManage) {
      setWaiting("idle");
      return;
    }

    const syncOnReturn = () => {
      setWaiting("idle");
      triggerSync(false);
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
  }, [canManage, configured, triggerSync, waiting]);

  if (app.isPending) return <p>Loading the GitHub App…</p>;
  if (app.isError) return <p>{normalizeAPIError(app.error).message}</p>;
  const value = app.data;
  const isInstalled = value.configured && value.installations.length > 0;
  const activeInstallations = value.installations.filter((item) => !item.suspended);
  const needsSetup = !isInstalled;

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
          <li className={value.configured ? "is-done" : "is-current"}>
            <span className="github-app-step-num" aria-hidden="true">
              {value.configured ? "✓" : "1"}
            </span>
            <span className="github-app-step-copy">
              <strong>Create GitHub App</strong>
              <small>
                {value.configured
                  ? `Saved as ${value.name ?? value.slug}${value.ownerLogin ? ` on ${value.ownerLogin}` : ""}`
                  : "Creates a private App on GitHub and saves its key on this Station"}
              </small>
            </span>
          </li>
          <li className={value.configured ? "is-current" : ""}>
            <span className="github-app-step-num" aria-hidden="true">
              2
            </span>
            <span className="github-app-step-copy">
              <strong>Install on GitHub</strong>
              <small>Grant repository access on your account or organization</small>
            </span>
          </li>
        </ol>
      )}

      {!value.configured ? (
        <>
          {waiting === "creating" ? (
            <div className="github-app-waiting" role="status">
              <p>
                <strong>Waiting for GitHub…</strong> Finish creating and installing the App in your browser, then
                return to Meridian. This page updates automatically.
              </p>
              <div className="github-app-waiting-actions">
                <button type="button" onClick={() => void app.refetch()}>
                  Check now
                </button>
                <button type="button" className="secondary" onClick={() => setWaiting("idle")}>
                  Cancel
                </button>
              </div>
            </div>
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
          {value.canManage && (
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
                    placeholder="Leave empty for your user account"
                    onChange={(event) => setOrganization(event.target.value)}
                  />
                </label>
                <button type="submit" className="primary-button" disabled={setup.isPending}>
                  {setup.isPending ? "Opening GitHub…" : "Create GitHub App"}
                </button>
              </form>
              {isDesktop && (
                <p className="muted">
                  Opens GitHub in your browser for both steps. Keep Meridian open — it picks up the finished install
                  automatically when you switch back.
                </p>
              )}
            </>
          )}
          {setup.isError && <p role="alert">{normalizeAPIError(setup.error).message}</p>}
        </>
      ) : (
        <>
          {value.installations.length === 0 ? (
            waiting === "installing" ? (
              <div className="github-app-waiting" role="status">
                <p>
                  <strong>Waiting for installation on GitHub…</strong> Choose All repositories on GitHub, then return
                  to Meridian.{" "}
                  {sync.isPending ? "Checking GitHub…" : "Meridian refreshes automatically when you switch back."}
                </p>
                <div className="github-app-waiting-actions">
                  <button type="button" className="secondary" onClick={() => setWaiting("idle")}>
                    Stop waiting
                  </button>
                </div>
              </div>
            ) : (
              <p className="is-warning" role="status">
                The App is saved here and is not installed yet. Install it on your account or organization and choose
                All repositories so private repositories work without another setup step.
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
              All GitHub App installations are suspended. Unsuspend the App on GitHub, then refresh installations.
            </p>
          )}

          <p className="muted">
            <a href={value.htmlUrl} target="_blank" rel="noreferrer">
              {value.name ?? value.slug}
            </a>
            {value.ownerLogin ? ` on ${value.ownerLogin}` : ""}.{" "}
            {value.slug
              ? `Autonomous Capsule PRs open as ${value.slug}[bot]; commits use your Git commit identity below. `
              : ""}
            {value.webhook
              ? "GitHub can notify this Station when checks change."
              : "This Station has no public HTTPS address, so it keeps polling checks."}
          </p>

          {value.installations.length > 0 && (
            <ul className="github-app-installations">
              {value.installations.map((item) => (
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
            {value.installUrl && (
              <a
                className={value.installations.length === 0 ? "button-link primary-button" : "button-link"}
                href={value.installUrl}
                target="_blank"
                rel="noreferrer"
                onClick={() => {
                  if (!value.canManage) return;
                  setSyncNote("");
                  setWaiting(value.installations.length === 0 ? "installing" : "updating");
                }}
              >
                Install on GitHub
              </a>
            )}
            {value.canManage && (
              <>
                <button type="button" disabled={sync.isPending} onClick={() => triggerSync(true)}>
                  {sync.isPending ? "Checking GitHub…" : "Refresh installations"}
                </button>
                <button type="button" className="danger" disabled={remove.isPending} onClick={() => remove.mutate()}>
                  {remove.isPending ? "Removing…" : "Remove from this Station"}
                </button>
              </>
            )}
          </div>
          {syncNote && !sync.isError && <p className="muted">{syncNote}</p>}
          {sync.isError && <p role="alert">{normalizeAPIError(sync.error).message}</p>}
          {remove.isError && <p role="alert">{normalizeAPIError(remove.error).message}</p>}
        </>
      )}
    </section>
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
