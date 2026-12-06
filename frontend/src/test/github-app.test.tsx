import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";

import { api } from "../api/client";
import type { GitHubApp, GitHubApps } from "../api/generated/types.gen";
import { GitHubApp as GitHubAppSettings, GitHubAppNotice } from "../components/GitHubApp";

const app: GitHubApp = {
  id: "station",
  resourceVersion: 2,
  appId: 7,
  slug: "meridian",
  name: "Meridian",
  htmlUrl: "https://github.com/apps/meridian",
  ownerLogin: "octocat",
  ownerType: "User",
  webhook: false,
  installUrl: "https://github.com/apps/meridian/installations/new",
  installations: [
    { id: 5, accountLogin: "octocat", accountType: "User", repositorySelection: "all", suspended: false },
  ],
};

const orgApp: GitHubApp = {
  id: "gha_org",
  resourceVersion: 1,
  appId: 9,
  slug: "meridian-org",
  name: "Meridian Org",
  htmlUrl: "https://github.com/apps/meridian-org",
  ownerLogin: "acme",
  ownerType: "Organization",
  webhook: false,
  installUrl: "https://github.com/apps/meridian-org/installations/new",
  installations: [
    { id: 6, accountLogin: "acme", accountType: "Organization", repositorySelection: "all", suspended: false },
  ],
};

const missing: GitHubApps = { canManage: true, limit: 10, apps: [] };

const installed: GitHubApps = { canManage: true, limit: 10, apps: [app] };

const notInstalled: GitHubApps = { canManage: true, limit: 10, apps: [{ ...app, installations: [] }] };

function show(ui: React.ReactNode, initialEntries: string[] = ["/"]) {
  return render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } })}>
      <MemoryRouter initialEntries={initialEntries}>{ui}</MemoryRouter>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

it("explains that Capsules have no GitHub token until an App is created", async () => {
  vi.spyOn(api, "githubApps").mockResolvedValue(missing);
  show(<GitHubAppSettings />);
  expect(await screen.findByText(/no GitHub App/)).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Create GitHub App" })).toBeInTheDocument();
});

it("opens a same-origin handoff instead of posting the manifest itself", async () => {
  vi.spyOn(api, "githubApps").mockResolvedValue(missing);
  const begin = vi.spyOn(api, "beginGitHubAppSetup").mockResolvedValue({
    handoffUrl: "/github/app/handoff?ticket=abc",
  });
  const assign = vi.fn();
  Object.defineProperty(window, "location", { configurable: true, value: { ...window.location, assign } });
  show(<GitHubAppSettings />);
  await userEvent.click(await screen.findByRole("button", { name: "Create GitHub App" }));
  expect(begin).toHaveBeenCalledWith("");
  expect(assign).toHaveBeenCalledWith("/github/app/handoff?ticket=abc");
  expect(document.querySelector("form[action*='github.com']")).toBeNull();
});

it("says to install the App and does not refresh until asked", async () => {
  vi.spyOn(api, "githubApps").mockResolvedValue(notInstalled);
  const sync = vi.spyOn(api, "syncGitHubAppInstallations").mockResolvedValue(notInstalled);
  show(<GitHubAppSettings />);
  expect(await screen.findByText(/Install it on octocat and choose All repositories/)).toBeInTheDocument();
  expect(sync).not.toHaveBeenCalled();
  await userEvent.click(screen.getByRole("button", { name: "Refresh installations" }));
  expect(sync).toHaveBeenCalledTimes(1);
  expect(sync).toHaveBeenCalledWith("station");
});

it("hides refresh and removal from someone who cannot manage the App", async () => {
  vi.spyOn(api, "githubApps").mockResolvedValue({ ...installed, canManage: false });
  show(<GitHubAppSettings />);
  expect(await screen.findByRole("listitem")).toHaveTextContent("all repositories");
  expect(screen.queryByRole("button", { name: "Refresh installations" })).not.toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Remove from this Station" })).not.toBeInTheDocument();
  expect(screen.getByRole("link", { name: "Install on GitHub" })).toBeInTheDocument();
});

it("names an installation that covers every repository and shows a ready banner", async () => {
  vi.spyOn(api, "githubApps").mockResolvedValue(installed);
  vi.spyOn(api, "syncGitHubAppInstallations").mockResolvedValue(installed);
  show(<GitHubAppSettings />);
  expect(await screen.findByRole("listitem")).toHaveTextContent("all repositories");
  expect(screen.getByRole("status")).toHaveTextContent(/Ready — Capsules can use GitHub on octocat/);
  expect(screen.getByText(/keeps polling checks/)).toBeInTheDocument();
});

it("auto-syncs installations when returning after clicking Install on GitHub", async () => {
  vi.spyOn(api, "githubApps").mockResolvedValue(notInstalled);
  const sync = vi.spyOn(api, "syncGitHubAppInstallations").mockResolvedValue(installed);
  show(<GitHubAppSettings />);
  const installLink = await screen.findByRole("link", { name: "Install on GitHub" });
  expect(sync).not.toHaveBeenCalled();
  await userEvent.click(installLink);
  expect(screen.getByText(/Waiting for installation on GitHub/)).toBeInTheDocument();
  window.dispatchEvent(new Event("focus"));
  await waitFor(() => expect(sync).toHaveBeenCalledTimes(1));
  expect(await screen.findByRole("status")).toHaveTextContent(/Ready — Capsules can use GitHub on octocat/);
});

it("auto-syncs once when returning from the browser setup-complete page", async () => {
  vi.spyOn(api, "githubApps").mockResolvedValue(notInstalled);
  const sync = vi.spyOn(api, "syncGitHubAppInstallations").mockResolvedValue(installed);
  show(<GitHubAppSettings />, ["/ui/settings/account?github_app=installed"]);
  await waitFor(() => expect(sync).toHaveBeenCalledTimes(1));
  expect(await screen.findByRole("status")).toHaveTextContent(/Ready — Capsules can use GitHub on octocat/);
});

it("tells a Project when the App is not installed on its repository", async () => {
  vi.spyOn(api, "githubAppAccess").mockResolvedValue({
    state: "not_installed",
    message: "The GitHub App is not installed on octocat/hello.",
    installUrl: app.installUrl,
    appSlug: "meridian",
  });
  show(<GitHubAppNotice projectId="prj" />);
  const status = await screen.findByRole("status");
  expect(status).toHaveTextContent("octocat/hello");
  expect(screen.getByRole("link", { name: "GitHub App settings" })).toHaveAttribute("href", "/ui/settings/account#github-app");
  expect(screen.getByRole("link", { name: "Install on GitHub" })).toHaveAttribute("href", app.installUrl);
});

it("stays quiet when the App covers the repository", async () => {
  const access = vi.spyOn(api, "githubAppAccess").mockResolvedValue({ state: "ready", appSlug: "meridian" });
  show(<GitHubAppNotice projectId="prj" />);
  await waitFor(() => expect(access).toHaveBeenCalled());
  expect(screen.queryByRole("status")).not.toBeInTheDocument();
});

it("shows one card per App and lets each be refreshed and removed on its own", async () => {
  const both: GitHubApps = { canManage: true, limit: 10, apps: [app, orgApp] };
  vi.spyOn(api, "githubApps").mockResolvedValue(both);
  const sync = vi.spyOn(api, "syncGitHubAppInstallations").mockResolvedValue(both);
  const remove = vi.spyOn(api, "deleteGitHubApp").mockResolvedValue(undefined);
  show(<GitHubAppSettings />);
  const org = await screen.findByRole("group", { name: "GitHub App on acme" });
  expect(screen.getByRole("group", { name: "GitHub App on octocat" })).toHaveTextContent(/Ready — Capsules can use GitHub on octocat/);
  expect(org).toHaveTextContent(/Ready — Capsules can use GitHub on acme/);
  expect(org).toHaveTextContent("meridian-org[bot]");
  await userEvent.click(within(org).getByRole("button", { name: "Refresh installations" }));
  expect(sync).toHaveBeenCalledWith("gha_org");
  await userEvent.click(within(org).getByRole("button", { name: "Remove from this Station" }));
  expect(remove).toHaveBeenCalledWith("gha_org", 1);
});

it("offers to add an App for another account and explains why", async () => {
  vi.spyOn(api, "githubApps").mockResolvedValue(installed);
  const begin = vi.spyOn(api, "beginGitHubAppSetup").mockResolvedValue({ handoffUrl: "/github/app/handoff?ticket=xyz" });
  const assign = vi.fn();
  Object.defineProperty(window, "location", { configurable: true, value: { ...window.location, assign } });
  show(<GitHubAppSettings />);
  expect(await screen.findByText(/installs only on the account that owns it/)).toBeInTheDocument();
  await userEvent.type(screen.getByLabelText("Organization"), "acme");
  await userEvent.click(screen.getByRole("button", { name: "Add GitHub App" }));
  expect(begin).toHaveBeenCalledWith("acme");
  expect(assign).toHaveBeenCalledWith("/github/app/handoff?ticket=xyz");
});

it("says when the Station holds as many Apps as it can", async () => {
  vi.spyOn(api, "githubApps").mockResolvedValue({ canManage: true, limit: 2, apps: [app, orgApp] });
  show(<GitHubAppSettings />);
  expect(await screen.findByText(/has 2 GitHub Apps, the most it holds/)).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Add GitHub App" })).not.toBeInTheDocument();
});

it("hides adding another App from someone who cannot manage Apps", async () => {
  vi.spyOn(api, "githubApps").mockResolvedValue({ ...installed, canManage: false });
  show(<GitHubAppSettings />);
  await screen.findByRole("listitem");
  expect(screen.queryByRole("button", { name: "Add GitHub App" })).not.toBeInTheDocument();
});

it("tells a Project when no App belongs to its repository's owner", async () => {
  vi.spyOn(api, "githubAppAccess").mockResolvedValue({
    state: "no_app_for_owner",
    appOwner: "acme",
    message: "No GitHub App on this Station belongs to acme.",
  });
  show(<GitHubAppNotice projectId="prj" />);
  const status = await screen.findByRole("status");
  expect(status).toHaveTextContent("belongs to acme");
  expect(screen.getByRole("link", { name: "GitHub App settings" })).toHaveAttribute("href", "/ui/settings/account#github-app");
  expect(screen.queryByRole("link", { name: "Install on GitHub" })).not.toBeInTheDocument();
});
