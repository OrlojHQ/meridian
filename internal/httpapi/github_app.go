package httpapi

import (
	"errors"
	"html"
	"io"
	"net/http"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
)

func (s *Server) listGitHubApps(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	view, err := s.service.GitHubApps(request.Context())
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, view)
}

func (s *Server) beginGitHubAppSetup(writer http.ResponseWriter, request *http.Request) {
	var body struct {
		Organization string `json:"organization"`
	}
	if !decode(writer, request, &body) {
		return
	}
	setup, err := s.service.BeginGitHubAppSetup(request.Context(), body.Organization, request.Header.Get("Origin"), request.Host)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, setup)
}

func (s *Server) deleteGitHubApp(writer http.ResponseWriter, request *http.Request) {
	var body struct {
		ExpectedResourceVersion int64 `json:"expectedResourceVersion"`
	}
	if !decode(writer, request, &body) {
		return
	}
	if err := s.service.DeleteGitHubApp(request.Context(), request.PathValue("appId"), domain.ResourceVersion(body.ExpectedResourceVersion)); err != nil {
		writeError(writer, err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (s *Server) syncGitHubAppInstallations(writer http.ResponseWriter, request *http.Request) {
	view, err := s.service.SyncGitHubAppInstallations(request.Context(), request.PathValue("appId"))
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, view)
}

func (s *Server) getGitHubAppAccess(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	projectID := domain.ProjectID(request.URL.Query().Get("projectId"))
	if projectID == "" {
		writeError(writer, domain.ErrInvalid)
		return
	}
	access, err := s.service.GitHubAppAccess(request.Context(), projectID)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, access)
}

func (s *Server) githubAppCallback(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Referrer-Policy", "no-referrer")
	query := request.URL.Query()
	if query.Get("error") != "" {
		writeGitHubAppPage(writer, http.StatusBadRequest, githubAppPage{
			title:   "GitHub App not created",
			badge:   "Setup cancelled",
			message: "GitHub did not create the App. Close this tab and start again from Meridian.",
			note:    "Using Meridian in this browser?",
			noteURL: "/ui/settings/account#github-app",
			noteCTA: "Open Account settings",
		})
		return
	}
	completed, err := s.service.CompleteGitHubAppSetup(request.Context(), query.Get("state"), query.Get("code"))
	if err != nil {
		writeGitHubAppPage(writer, http.StatusBadRequest, githubAppPage{
			title:   "Could not save GitHub App",
			badge:   "Setup error",
			message: "Meridian could not save the GitHub App. Close this tab and start again from settings.",
			note:    "Using Meridian in this browser?",
			noteURL: "/ui/settings/account#github-app",
			noteCTA: "Open Account settings",
		})
		return
	}
	writeGitHubAppPage(writer, http.StatusOK, githubAppPage{
		title:      "Step 1 of 2 complete",
		badge:      "App saved on this Station",
		tone:       "ready",
		message:    completed.Name + " is saved on this Station. Next, install it on your GitHub account or organization and choose All repositories so private repositories work without another setup step.",
		primaryURL: completed.InstallURL,
		primaryCTA: "Continue to Step 2: Install on GitHub",
		note:       "Prefer to install later in this browser?",
		noteURL:    "/ui/settings/account#github-app",
		noteCTA:    "Open Account settings",
	})
}

func (s *Server) githubAppHandoff(writer http.ResponseWriter, request *http.Request) {
	action, manifest, err := s.service.GitHubAppHandoff(request.URL.Query().Get("ticket"))
	if err != nil {
		writeGitHubAppPage(writer, http.StatusBadRequest, githubAppPage{
			title:   "Setup link expired",
			badge:   "Expired",
			message: "This GitHub App setup has expired. Close this tab and start again from Meridian.",
			note:    "Using Meridian in this browser?",
			noteURL: "/ui/settings/account#github-app",
			noteCTA: "Open Account settings",
		})
		return
	}
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Referrer-Policy", "no-referrer")
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action https://github.com; frame-ancestors 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'")
	writer.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(writer, `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="referrer" content="no-referrer"><title>Create GitHub App · Meridian</title><style>`+githubAppPageCSS+`</style></head>
<body><main class="card"><span class="badge">Step 1 of 2</span><h1>Opening GitHub…</h1><p>Continue to GitHub to create the App. The private key comes back to this Station and is never shown.</p>
<form id="github-app-manifest" method="post" action="`+html.EscapeString(action)+`">
<input type="hidden" name="manifest" value="`+html.EscapeString(manifest)+`">
<button class="button primary" type="submit">Continue to GitHub</button>
</form></main>
<script>document.getElementById("github-app-manifest").submit()</script>
</body></html>`)
}

func (s *Server) githubAppSetupComplete(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Referrer-Policy", "no-referrer")
	// The installation id in the query is not stored here. Settings asks
	// GitHub, with the App key, which installations exist.
	_ = request
	writeGitHubAppPage(writer, http.StatusOK, githubAppPage{
		title:   "You're all set on GitHub",
		badge:   "Setup complete",
		tone:    "ready",
		message: "Your GitHub App is installed. Close this tab and return to Meridian — Settings updates automatically when you switch back.",
		note:    "Using Meridian in this browser?",
		noteURL: "/ui/settings/account?github_app=installed#github-app",
		noteCTA: "Open Account settings",
	})
}

func (s *Server) githubAppWebhook(writer http.ResponseWriter, request *http.Request) {
	body, err := io.ReadAll(io.LimitReader(request.Body, 1<<20+1))
	if err != nil {
		writeError(writer, domain.ErrInvalid)
		return
	}
	if len(body) > 1<<20 {
		writer.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	err = s.service.ReceiveGitHubAppWebhook(
		request.Context(),
		request.Header.Get("X-GitHub-Event"),
		request.Header.Get("X-GitHub-Hook-Installation-Target-ID"),
		request.Header.Get("X-Hub-Signature-256"),
		body,
	)
	if errors.Is(err, app.ErrGitHubAppSignature) {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

type githubAppPage struct {
	title      string
	badge      string
	tone       string
	message    string
	primaryURL string
	primaryCTA string
	note       string
	noteURL    string
	noteCTA    string
}

const githubAppPageCSS = `
:root{color-scheme:light dark;--bg:#f6f7f6;--card:#ffffff;--border:#dfe3e0;--text:#18201c;--muted:#526059;--accent:#315c4e;--accent-hover:#26493e;--accent-contrast:#ffffff;--ready-bg:#d7f0e3;--ready-fg:#145239;--badge-bg:#edf1ef;--badge-fg:#394740}
@media (prefers-color-scheme:dark){:root{--bg:#111513;--card:#181e1b;--border:#29332e;--text:#e9efec;--muted:#9eb0a7;--accent:#315c4e;--accent-hover:#3d6e5d;--accent-contrast:#ffffff;--ready-bg:#1c3d2e;--ready-fg:#b7ebcf;--badge-bg:#222b26;--badge-fg:#b6c6be}}
*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:grid;place-items:center;padding:24px;background:var(--bg);color:var(--text);font:15px/1.55 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif}
.card{width:100%;max-width:460px;background:var(--card);border:1px solid var(--border);border-radius:14px;padding:28px;display:grid;gap:14px}
.badge{justify-self:start;font-size:12px;font-weight:600;padding:4px 10px;border-radius:999px;background:var(--badge-bg);color:var(--badge-fg)}
.badge.ready{background:var(--ready-bg);color:var(--ready-fg)}
h1{margin:0;font-size:20px;line-height:1.25}
p{margin:0;color:var(--muted)}
.button{display:inline-flex;align-items:center;justify-content:center;padding:10px 16px;border-radius:8px;border:1px solid var(--border);text-decoration:none;font:inherit;font-weight:600;cursor:pointer;justify-self:start}
.button.primary{background:var(--accent);border-color:transparent;color:var(--accent-contrast)}
.button.primary:hover{background:var(--accent-hover)}
.note{font-size:13px;padding-top:6px;border-top:1px solid var(--border)}
.note a{color:var(--text)}
`

func writeGitHubAppPage(writer http.ResponseWriter, status int, page githubAppPage) {
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Referrer-Policy", "no-referrer")
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'; style-src 'unsafe-inline'")
	writer.WriteHeader(status)
	badgeClass := "badge"
	if page.tone == "ready" {
		badgeClass = "badge ready"
	}
	var primary, note string
	if page.primaryURL != "" && page.primaryCTA != "" {
		primary = `<p><a class="button primary" href="` + html.EscapeString(page.primaryURL) + `">` + html.EscapeString(page.primaryCTA) + `</a></p>`
	}
	if page.noteURL != "" && page.noteCTA != "" {
		note = `<p class="note">` + html.EscapeString(page.note) + ` <a href="` + html.EscapeString(page.noteURL) + `">` + html.EscapeString(page.noteCTA) + `</a></p>`
	}
	_, _ = io.WriteString(writer, `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="referrer" content="no-referrer"><title>`+html.EscapeString(page.title)+` · Meridian</title><style>`+githubAppPageCSS+`</style></head>
<body><main class="card"><span class="`+badgeClass+`">`+html.EscapeString(page.badge)+`</span><h1>`+html.EscapeString(page.title)+`</h1><p>`+html.EscapeString(page.message)+`</p>`+primary+note+`</main></body></html>`)
}
