// Package httpapi adapts the Meridian application service to its OpenAPI routes.
package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/OrlojHQ/meridian/internal/apiauth"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/buildinfo"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/gitgateway"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/observability"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/webui"
	"github.com/coder/websocket"
	"github.com/felixge/httpsnoop"
)

type Server struct {
	service       *app.Service
	capabilities  ports.ProviderCapabilities
	ready         atomic.Bool
	mux           *http.ServeMux
	ui            http.Handler
	tickets       *attachTicketRegistry
	previews      *previewTicketRegistry
	previewBase   string
	metrics       *observability.Metrics
	apiToken      *apiauth.Token
	browser       browserSessions
	harnessImages []domain.HarnessPack
	identity      *app.Identity
}

const browserSessionCookie = "meridian_session"

func New(service *app.Service, token *apiauth.Token) *Server {
	return NewWithCapabilities(service, ports.ProviderCapabilities{}, token)
}

func NewWithCapabilities(
	service *app.Service,
	capabilities ports.ProviderCapabilities,
	token *apiauth.Token,
) *Server {
	return NewWithPreview(service, capabilities, "", token)
}

func NewWithPreview(
	service *app.Service,
	capabilities ports.ProviderCapabilities,
	previewBaseURL string,
	token *apiauth.Token,
) *Server {
	server := &Server{
		service:      service,
		capabilities: capabilities,
		mux:          http.NewServeMux(),
		ui:           webui.Handler(),
		tickets:      newAttachTicketRegistry(maxOutstandingAttachTickets),
		previews:     newPreviewTicketRegistry(maxPreviewTickets),
		previewBase:  previewBaseURL,
		apiToken:     token,
		browser:      newBrowserSessions(token),
	}
	server.routes()
	return server
}

func (s *Server) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if s.metrics == nil {
		s.serveHTTP(writer, request)
		return
	}
	started := time.Now()
	ctx, span := observability.StartSpan(request.Context(), "http.request")
	request = request.WithContext(ctx)
	measured := httpsnoop.CaptureMetrics(snoopHandlerFunc(s.serveHTTP), writer, request)
	span.End()
	s.metrics.HTTP(request.Method, request.Pattern, measured.Code, time.Since(started))
}

type snoopHandlerFunc func(http.ResponseWriter, *http.Request)

func (f snoopHandlerFunc) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	f(writer, request)
}

func (s *Server) serveHTTP(writer http.ResponseWriter, request *http.Request) {
	// A request starts with no principal, whatever the listener's base
	// context carried; only authentication below attaches one (ADR 0046).
	request = request.WithContext(principal.Without(request.Context()))
	// The gateway authenticates its own Capsule lease, and the request acts
	// as that Capsule inside internal/app, never as a user.
	if strings.HasPrefix(request.URL.Path, "/provider-gateway/") && s.service.ProviderGatewayOnAPIListener() {
		s.service.ProviderGateway().ServeHTTP(writer, request)
		return
	}
	// The Git gateway authenticates its one-time push capability itself
	// (ADR 0054); the request acts as no user.
	if strings.HasPrefix(request.URL.Path, gitgateway.Prefix) && s.service.GitGatewayOnAPIListener() {
		s.service.GitGatewayHandler().ServeHTTP(writer, request)
		return
	}
	if strings.HasPrefix(request.URL.Path, mcpgateway.Prefix) && s.service.MCPGatewayOnAPIListener() {
		if handler := s.service.MCPGateway(); handler != nil {
			handler.ServeHTTP(writer, request)
			return
		}
	}
	if request.URL.Path == "/" || request.URL.Path == "/ui" ||
		request.URL.Path == "/ui/" || strings.HasPrefix(request.URL.Path, "/ui/") {
		// In team mode a page load mints nothing: any local process on a
		// shared server could otherwise become the owner (ADR 0046).
		if !s.teamMode() {
			s.bootstrapLoopbackBrowser(writer, request)
		}
		s.ui.ServeHTTP(writer, request)
		return
	}
	// Exempt routes get no principal. Ticket redemption acts as the
	// principal that minted the ticket, and the Claude callback as the one
	// that began the sign-in.
	if !authExempt(request) {
		result, authenticated := s.authenticate(request)
		if !authenticated {
			writeUnauthorized(writer)
			return
		}
		if result.browser && !safeMethod(request.Method) && !sameOrigin(request) {
			writeJSON(writer, http.StatusForbidden, errorEnvelope{
				Error: apiError{Code: "forbidden", Message: "same-origin request required"},
			})
			return
		}
		if result.readOnly && !safeMethod(request.Method) {
			writeJSON(writer, http.StatusForbidden, errorEnvelope{
				Error: apiError{Code: "forbidden", Message: "this personal access token is read-only"},
			})
			return
		}
		// In team mode the installation bearer is break-glass: it reaches
		// administration only, and every use is audited (ADR 0046).
		if breakGlass(result.caller) {
			if !breakGlassRoute(request) {
				writeJSON(writer, http.StatusForbidden, errorEnvelope{
					Error: apiError{Code: "forbidden", Message: "in team mode the installation token is for break-glass administration only; sign in instead"},
				})
				return
			}
			s.identity.RecordBreakGlass(request.Context(), request.Method+" "+request.URL.Path)
		}
		if result.renew {
			s.setBrowserCookie(writer, request)
		}
		ctx := principal.With(request.Context(), result.caller)
		if result.session != "" {
			ctx = context.WithValue(ctx, sessionKey{}, result.session)
		}
		request = request.WithContext(ctx)
	}
	if shouldCompressRequest(request) {
		gzWriter := &gzipResponseWriter{ResponseWriter: writer}
		defer gzWriter.finish()
		s.mux.ServeHTTP(gzWriter, request)
		return
	}
	s.mux.ServeHTTP(writer, request)
}

func (s *Server) ConfigureObservability(metrics *observability.Metrics) {
	s.metrics = metrics
}

func (s *Server) SetHarnessPacks(items []domain.HarnessPack) {
	s.harnessImages = append([]domain.HarnessPack(nil), items...)
}

func (s *Server) SetReady(ready bool) {
	s.ready.Store(ready)
	if s.metrics != nil {
		s.metrics.SetReady(ready)
	}
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /projects/{projectId}/harnesses/{harness}/setup", s.projectHarnessSetup)
	s.mux.HandleFunc("PUT /projects/{projectId}/harnesses/{harness}/setup", s.projectHarnessSetup)
	s.mux.HandleFunc("POST /claude-login", s.beginClaudeLogin)
	s.mux.HandleFunc("GET /claude-login/finished", s.claudeLoginFinished)
	s.mux.HandleFunc("GET /claude-login/{loginId}", s.getClaudeLogin)
	s.mux.HandleFunc("POST /claude-login/{loginId}", s.completeClaudeLogin)
	s.mux.HandleFunc("GET /callback", s.claudeLoginCallback)
	s.mux.HandleFunc("GET /mcp-servers", s.listMCPServers)
	s.mux.HandleFunc("POST /mcp-servers", s.createMCPServer)
	s.mux.HandleFunc("POST /mcp-servers/stop-all", s.stopAllMCPServers)
	s.mux.HandleFunc("GET /mcp-servers/events", s.streamMCPServers)
	s.mux.HandleFunc("GET /mcp-servers/{serverId}", s.getMCPServer)
	s.mux.HandleFunc("PATCH /mcp-servers/{serverId}", s.updateMCPServer)
	s.mux.HandleFunc("DELETE /mcp-servers/{serverId}", s.deleteMCPServer)
	s.mux.HandleFunc("POST /mcp-servers/{serverId}/probe", s.probeMCPServer)
	s.mux.HandleFunc("POST /mcp-servers/{serverId}/stop", s.stopMCPServer)
	s.mux.HandleFunc("POST /mcp-servers/{serverId}/oauth", s.beginMCPOAuth)
	s.mux.HandleFunc("POST /mcp-servers/{serverId}/oauth/complete", s.completeMCPOAuth)
	s.mux.HandleFunc("DELETE /mcp-servers/{serverId}/oauth", s.disconnectMCPOAuth)
	s.mux.HandleFunc("GET /mcp-oauth/callback", s.mcpOAuthCallback)
	s.mux.HandleFunc("GET /mcp-oauth/finished", s.mcpOAuthFinished)
	s.mux.HandleFunc("GET /projects/{projectId}/mcp-servers", s.listProjectMCPServers)
	s.mux.HandleFunc("PUT /projects/{projectId}/mcp-servers", s.putProjectMCPServers)
	s.mux.HandleFunc("GET /projects/{projectId}/services", s.listProjectServices)
	s.mux.HandleFunc("POST /projects/{projectId}/services", s.createProjectService)
	s.mux.HandleFunc("PATCH /projects/{projectId}/services/{serviceId}", s.updateProjectService)
	s.mux.HandleFunc("DELETE /projects/{projectId}/services/{serviceId}", s.deleteProjectService)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/services", s.listCapsuleServices)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/services/{name}/reset", s.resetCapsuleService)
	s.mux.HandleFunc("GET /projects/{projectId}/screen", s.getProjectScreen)
	s.mux.HandleFunc("PUT /projects/{projectId}/screen", s.putProjectScreen)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/screen", s.getCapsuleScreen)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/screen/start", s.startCapsuleScreen)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/screen/stop", s.stopCapsuleScreen)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/screen/ticket", s.createScreenTicket)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/screen/attach", s.attachScreen)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/screen/screenshot", s.captureCapsuleScreenshot)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/screen/recording/start", s.startCapsuleRecording)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/screen/recording/stop", s.stopCapsuleRecording)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/media", s.listCapsuleMedia)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/media/{mediaId}", s.getCapsuleMedia)
	s.mux.HandleFunc("DELETE /capsules/{capsuleId}/media/{mediaId}", s.deleteCapsuleMedia)
	s.mux.HandleFunc("PUT /projects/{projectId}/lazy-npx", s.putProjectLazyNpx)
	s.mux.HandleFunc("GET /provider-connections", s.listProviderConnections)
	s.mux.HandleFunc("POST /provider-connections", s.putProviderConnection)
	s.mux.HandleFunc("POST /provider-connections/models", s.listEndpointModels)
	s.mux.HandleFunc("PUT /provider-connections/{connectionId}", s.putProviderConnection)
	s.mux.HandleFunc("DELETE /provider-connections/{connectionId}", s.deleteProviderConnection)
	s.mux.HandleFunc("POST /provider-connections/chatgpt/sign-ins", s.startChatGPTSignIn)
	s.mux.HandleFunc("GET /provider-connections/chatgpt/sign-ins/{signInId}", s.chatGPTSignIn)
	s.mux.HandleFunc("POST /provider-connections/chatgpt/sign-ins/{signInId}/complete", s.completeChatGPTSignIn)
	s.mux.HandleFunc("POST /provider-connections/grok/sign-ins", s.startGrokSignIn)
	s.mux.HandleFunc("GET /provider-connections/grok/sign-ins/{signInId}", s.grokSignIn)
	s.mux.HandleFunc("DELETE /provider-connections/grok/sign-ins/{signInId}", s.cancelGrokSignIn)
	s.mux.HandleFunc("POST /provider-connections/cursor/sign-ins", s.startCursorSignIn)
	s.mux.HandleFunc("GET /provider-connections/cursor/sign-ins/{signInId}", s.cursorSignIn)
	s.mux.HandleFunc("DELETE /provider-connections/cursor/sign-ins/{signInId}", s.cancelCursorSignIn)
	s.mux.HandleFunc("POST /provider-connections/antigravity/sign-ins", s.startAntigravitySignIn)
	s.mux.HandleFunc("GET /provider-connections/antigravity/sign-ins/{signInId}", s.antigravitySignIn)
	s.mux.HandleFunc("DELETE /provider-connections/antigravity/sign-ins/{signInId}", s.cancelAntigravitySignIn)
	s.mux.HandleFunc("POST /provider-connections/antigravity/sign-ins/{signInId}/code", s.sendAntigravitySignInCode)
	s.mux.HandleFunc("GET /projects/{projectId}/harnesses/{harness}/connection", s.projectProviderConnection)
	s.mux.HandleFunc("PUT /projects/{projectId}/harnesses/{harness}/connection", s.projectProviderConnection)
	s.mux.HandleFunc("GET /harness-setups/{setupId}/contents", s.harnessSetupContents)
	s.mux.HandleFunc("GET /harness-setups", s.listHarnessSetups)
	s.mux.HandleFunc("POST /harness-setups", s.importHarnessSetup)
	s.mux.HandleFunc("POST /harness-setups/preview", s.previewHarnessSetup)
	s.mux.HandleFunc("PATCH /harness-setups/{setupId}", s.mutateHarnessSetup)
	s.mux.HandleFunc("GET /harness-setups/{setupId}/revisions", s.listHarnessSetupRevisions)
	s.mux.HandleFunc("GET /profile", s.getProfile)
	s.mux.HandleFunc("PUT /profile", s.updateProfile)
	s.mux.HandleFunc("POST /profile/imports", s.importProfile)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/profile-diagnostic", s.capsuleProfileDiagnostic)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/profile-update", s.updateCapsuleProfile)
	s.mux.HandleFunc("GET /healthz", s.health)
	s.mux.HandleFunc("GET /readyz", s.readiness)
	s.mux.HandleFunc("POST /auth/browser-session", s.createBrowserSession)
	s.mux.HandleFunc("GET /auth/mode", s.authenticationMode)
	s.mux.HandleFunc("GET /auth/oidc/start", s.withIdentity(s.startOIDCSignIn))
	s.mux.HandleFunc("GET /auth/oidc/callback", s.withIdentity(s.completeOIDCSignIn))
	s.mux.HandleFunc("POST /auth/desktop/redeem", s.withIdentity(s.redeemDesktopSignIn))
	s.mux.HandleFunc("POST /auth/claim", s.withIdentity(s.claimInstallation))
	s.mux.HandleFunc("GET /auth/me", s.withIdentity(s.currentMember))
	s.mux.HandleFunc("POST /auth/sign-out", s.withIdentity(s.signOut))
	s.mux.HandleFunc("GET /auth/sessions", s.withIdentity(s.listSessions))
	s.mux.HandleFunc("POST /auth/sessions/{sessionId}/revoke", s.withIdentity(s.revokeSession))
	s.mux.HandleFunc("GET /users", s.withIdentity(s.listMembers))
	s.mux.HandleFunc("POST /users/{userId}/disable", s.withIdentity(s.disableMember))
	s.mux.HandleFunc("POST /users/{userId}/enable", s.withIdentity(s.enableMember))
	s.mux.HandleFunc("PUT /users/{userId}/role", s.withIdentity(s.setMemberRole))
	s.mux.HandleFunc("POST /users/{userId}/revoke-credentials", s.withIdentity(s.revokeMemberCredentials))
	s.mux.HandleFunc("POST /users/{userId}/identity-rebind", s.withIdentity(s.beginMemberIdentityRebind))
	s.mux.HandleFunc("POST /users/{userId}/identity-rebind/complete", s.withIdentity(s.completeMemberIdentityRebind))
	s.mux.HandleFunc("POST /users/{userId}/transfer", s.transferMemberObjects)
	s.mux.HandleFunc("POST /users/{userId}/delete-objects", s.deleteMemberObjects)
	s.mux.HandleFunc("POST /auth/device", s.withIdentity(s.beginDeviceLogin))
	s.mux.HandleFunc("POST /auth/device/token", s.withIdentity(s.pollDeviceLogin))
	s.mux.HandleFunc("GET /auth/tokens", s.withIdentity(s.listTokens))
	s.mux.HandleFunc("POST /auth/tokens", s.withIdentity(s.mintToken))
	s.mux.HandleFunc("POST /auth/tokens/{tokenId}/revoke", s.withIdentity(s.revokeToken))
	s.mux.HandleFunc("GET /capabilities", s.getCapabilities)
	s.mux.HandleFunc("POST /projects", s.createProject)
	s.mux.HandleFunc("GET /projects", s.listProjects)
	s.mux.HandleFunc("GET /projects/{projectId}", s.getProject)
	s.mux.HandleFunc("PATCH /projects/{projectId}", s.patchProject)
	s.mux.HandleFunc("POST /projects/{projectId}/delete", s.deleteProject)
	s.mux.HandleFunc("POST /projects/{projectId}/threads", s.createProjectThread)
	s.mux.HandleFunc("GET /project-thread-intents/{intentId}", s.getProjectThreadIntent)
	s.mux.HandleFunc("GET /board", s.getBoard)
	s.mux.HandleFunc("GET /threads/{threadId}/links", s.listThreadLinks)
	s.mux.HandleFunc("GET /thread-links/{linkId}", s.getThreadLink)
	s.mux.HandleFunc("POST /thread-links/{linkId}/remove", s.removeSubagent)
	s.mux.HandleFunc("GET /coordination-grants/{grantId}", s.getCoordinationGrant)
	s.mux.HandleFunc("PATCH /coordination-grants/{grantId}", s.updateCoordinationGrant)
	s.mux.HandleFunc("POST /coordination-grants/{grantId}/revoke", s.revokeCoordinationGrant)
	s.mux.HandleFunc("GET /coordination-requests", s.listCoordinationRequests)
	s.mux.HandleFunc("POST /coordination-requests/{requestId}/approve", s.approveCoordinationRequest)
	s.mux.HandleFunc("POST /coordination-requests/{requestId}/deny", s.denyCoordinationRequest)
	s.mux.HandleFunc("GET /audit-records", s.listAuditRecords)
	s.mux.HandleFunc("PUT /secrets/{secretName}", s.putSecret)
	s.mux.HandleFunc("GET /secrets", s.listSecrets)
	s.mux.HandleFunc("DELETE /secrets/{secretName}", s.deleteSecret)
	s.mux.HandleFunc("GET /github/connection", s.getGitHubConnection)
	s.mux.HandleFunc("DELETE /github/connection", s.disconnectGitHub)
	s.mux.HandleFunc("POST /github/connection/check", s.checkGitHubConnection)
	s.mux.HandleFunc("GET /github/connection/host", s.getHostGitHubLogin)
	s.mux.HandleFunc("POST /github/connection/host", s.useHostGitHubLogin)
	s.mux.HandleFunc("POST /github/connection/token", s.connectGitHubToken)
	s.mux.HandleFunc("POST /github/connection/device", s.beginGitHubDevice)
	s.mux.HandleFunc("GET /github/connection/device", s.pollGitHubDevice)
	s.mux.HandleFunc("DELETE /github/connection/device", s.cancelGitHubDevice)
	s.mux.HandleFunc("GET /github/repos", s.searchGitHubRepos)
	s.mux.HandleFunc("GET /github/apps", s.listGitHubApps)
	s.mux.HandleFunc("POST /github/app/setup", s.beginGitHubAppSetup)
	s.mux.HandleFunc("DELETE /github/apps/{appId}", s.deleteGitHubApp)
	s.mux.HandleFunc("POST /github/apps/{appId}/installations/sync", s.syncGitHubAppInstallations)
	s.mux.HandleFunc("GET /github/app/access", s.getGitHubAppAccess)
	s.mux.HandleFunc("GET /github/app/handoff", s.githubAppHandoff)
	s.mux.HandleFunc("GET /github/app/callback", s.githubAppCallback)
	s.mux.HandleFunc("GET /github/app/setup-complete", s.githubAppSetupComplete)
	s.mux.HandleFunc("POST /github/app/webhook", s.githubAppWebhook)
	s.mux.HandleFunc("POST /projects/{projectId}/capsules", s.createCapsule)
	s.mux.HandleFunc("GET /projects/{projectId}/capsules", s.listCapsules)
	s.mux.HandleFunc("GET /capsules/{capsuleId}", s.getCapsule)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/harness-profiles", s.listHarnessProfiles)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/threads", s.createThread)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/threads", s.listThreads)
	s.mux.HandleFunc("GET /threads/{threadId}", s.getThread)
	s.mux.HandleFunc("POST /threads/{threadId}/archive", s.archiveThread)
	s.registerNoteRoutes()
	s.mux.HandleFunc("POST /threads/{threadId}/pin", s.pinThread)
	s.mux.HandleFunc("POST /threads/{threadId}/unpin", s.unpinThread)
	s.mux.HandleFunc("POST /threads/{threadId}/coordination-grant", s.makeThreadLead)
	s.registerWorkQueueRoutes()
	s.mux.HandleFunc("POST /threads/{threadId}/delete", s.deleteThread)
	s.mux.HandleFunc("POST /threads/{threadId}/start", s.startThread)
	s.mux.HandleFunc("POST /threads/{threadId}/resume", s.resumeThread)
	s.mux.HandleFunc("POST /threads/{threadId}/messages", s.sendThreadMessage)
	s.mux.HandleFunc("POST /threads/{threadId}/responses", s.respondThread)
	s.mux.HandleFunc("POST /threads/{threadId}/model", s.setThreadModel)
	s.mux.HandleFunc("POST /threads/{threadId}/effort", s.setThreadEffort)
	s.mux.HandleFunc("POST /threads/{threadId}/cancel", s.cancelThread)
	s.mux.HandleFunc("GET /threads/{threadId}/blocks", s.listThreadBlocks)
	s.mux.HandleFunc("GET /threads/{threadId}/blocks/stream", s.streamThreadBlocks)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/previews", s.listPreviewPorts)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/previews/{port}/tickets", s.createPreviewTicket)
	s.mux.HandleFunc("GET /projects/{projectId}/environment", s.projectEnvironment)
	s.mux.HandleFunc("PUT /projects/{projectId}/environment", s.projectEnvironment)
	s.mux.HandleFunc("GET /projects/{projectId}/checks", s.projectChecks)
	s.mux.HandleFunc("PUT /projects/{projectId}/checks", s.projectChecks)
	s.mux.HandleFunc("GET /projects/{projectId}/checks/suggestion", s.suggestProjectChecks)
	s.mux.HandleFunc("GET /projects/{projectId}/routines", s.projectRoutines)
	s.mux.HandleFunc("POST /projects/{projectId}/routines", s.projectRoutines)
	s.mux.HandleFunc("GET /projects/{projectId}/harnesses/{harness}/reported-models", s.reportedModels)
	s.mux.HandleFunc("GET /routines", s.ownedRoutines)
	s.mux.HandleFunc("GET /routines/{routineId}", s.routine)
	s.mux.HandleFunc("PATCH /routines/{routineId}", s.routine)
	s.mux.HandleFunc("POST /routines/{routineId}/delete", s.deleteRoutine)
	s.mux.HandleFunc("POST /routines/{routineId}/run", s.runRoutine)
	s.mux.HandleFunc("GET /routines/{routineId}/fires", s.routineFires)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/check-runs", s.capsuleCheckRuns)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/remote-ci", s.capsuleRemoteCI)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/check-runs", s.capsuleCheckRuns)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/checks/auto-rework", s.capsuleAutoRework)
	s.mux.HandleFunc("GET /check-runs/{checkRunId}", s.checkRun)
	s.mux.HandleFunc("POST /check-runs/{checkRunId}/cancel", s.cancelCheckRun)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/pause", s.pauseCapsule)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/upgrade", s.upgradeCapsule)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/promote", s.promoteCapsule)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/name", s.renameCapsule)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/resume", s.resumeCapsule)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/retry", func(w http.ResponseWriter, r *http.Request) { s.lifecycle(w, r, s.service.RetryCapsule) })
	s.mux.HandleFunc("POST /capsules/{capsuleId}/delete", s.deleteCapsule)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/runs", s.startRun)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/runs", s.listRuns)
	s.mux.HandleFunc("GET /runs/{runId}", s.getRun)
	s.mux.HandleFunc("POST /runs/{runId}/cancel", s.cancelRun)
	s.mux.HandleFunc("GET /runs/{runId}/events", s.runEvents)
	s.mux.HandleFunc("GET /runs/{runId}/events/stream", s.streamRunEvents)
	s.mux.HandleFunc("POST /runs/{runId}/attach-ticket", s.createAttachTicket)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/shell/attach-ticket", s.createShellTicket)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/shell/attach", s.attachShell)
	s.mux.HandleFunc("GET /runs/{runId}/attach", s.attachRun)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/git/status", s.gitStatus)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/git/diff", s.gitDiff)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/files", s.listCapsuleFiles)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/files/content", s.readCapsuleFile)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/workspace", s.exportWorkspace)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/deliveries/inspection", s.inspectDelivery)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/deliveries", s.createDelivery)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/deliveries", s.listDeliveries)
	s.mux.HandleFunc("GET /deliveries/{deliveryId}", s.getDelivery)
	s.mux.HandleFunc("POST /deliveries/{deliveryId}/approve", s.approveDelivery)
	s.mux.HandleFunc("POST /deliveries/{deliveryId}/reject", s.rejectDelivery)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/moments", s.captureMoment)
	s.mux.HandleFunc("GET /capsules/{capsuleId}/moments", s.listMoments)
	s.mux.HandleFunc("GET /moments/{momentId}", s.getMoment)
	s.mux.HandleFunc("GET /timelines/{timelineId}", s.getTimeline)
	s.mux.HandleFunc("POST /moments/{momentId}/shards", s.createShard)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/rewind", s.rewindCapsule)
	s.mux.HandleFunc("POST /capsules/{capsuleId}/seal", s.sealCapsule)
}

type authentication struct {
	caller   principal.Principal
	browser  bool
	session  string
	readOnly bool
	// renew asks for a fresh single-user browser cookie (ADR 0066).
	renew bool
}

// authenticate resolves a request's credential (ADR 0046).
//
// In single-user mode the installation bearer and the browser cookie
// minted from it authenticate as the bootstrap owner. In team mode a
// member's session cookie authenticates as that member, the installation
// bearer as the break-glass admin, and the installation cookie not at all.
func (s *Server) authenticate(request *http.Request) (authentication, bool) {
	team := s.teamMode()
	values := request.Header.Values("Authorization")
	if len(values) > 0 {
		if len(values) != 1 {
			return authentication{}, false
		}
		scheme, value, ok := strings.Cut(values[0], " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") ||
			value == "" || strings.ContainsAny(value, " \t\r\n") {
			return authentication{}, false
		}
		// A member's personal access token, in team mode only.
		if team && strings.HasPrefix(value, app.TokenPrefix) {
			caller, readOnly, err := s.identity.Token(request.Context(), value)
			if err != nil {
				return authentication{}, false
			}
			return authentication{caller: caller, readOnly: readOnly}, true
		}
		if !s.apiToken.Matches(value) {
			return authentication{}, false
		}
		if team {
			return authentication{caller: principal.BreakGlass()}, true
		}
		return authentication{caller: principal.Owner()}, true
	}
	if team {
		token, ok := singleCookie(request, userCookieName(request))
		if !ok {
			return authentication{browser: true}, false
		}
		caller, session, err := s.identity.Session(request.Context(), token)
		if err != nil {
			return authentication{browser: true}, false
		}
		return authentication{caller: caller, browser: true, session: session}, true
	}
	cookieValue, ok := singleCookie(request, browserSessionCookie)
	if !ok {
		return authentication{browser: true}, false
	}
	valid, renew := s.browser.verify(cookieValue)
	if !valid {
		return authentication{browser: true}, false
	}
	return authentication{caller: principal.Owner(), browser: true, renew: renew}, true
}

func (s *Server) createBrowserSession(writer http.ResponseWriter, request *http.Request) {
	if s.teamMode() {
		writeJSON(writer, http.StatusForbidden, errorEnvelope{
			Error: apiError{Code: "forbidden", Message: "in team mode, sign in instead"},
		})
		return
	}
	s.setBrowserCookie(writer, request)
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(http.StatusNoContent)
}

func (s *Server) bootstrapLoopbackBrowser(writer http.ResponseWriter, request *http.Request) {
	if isLoopbackRequest(request) {
		s.setBrowserCookie(writer, request)
	}
}

func isLoopbackRequest(request *http.Request) bool {
	host := request.Host
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		host = parsedHost
	} else {
		host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	}
	remote, _, err := net.SplitHostPort(request.RemoteAddr)
	if err != nil {
		return false
	}
	remoteIP := net.ParseIP(remote)
	hostIP := net.ParseIP(host)
	hostIsLoopback := strings.EqualFold(host, "localhost") ||
		(hostIP != nil && hostIP.IsLoopback())
	return remoteIP != nil && remoteIP.IsLoopback() && hostIsLoopback
}

func (s *Server) setBrowserCookie(writer http.ResponseWriter, request *http.Request) {
	if !s.browser.enabled() {
		return
	}
	// A lasting cookie, so quitting the desktop app or the browser does not
	// end the session; its signed expiry still does (ADR 0066).
	http.SetCookie(writer, &http.Cookie{
		Name: browserSessionCookie, Value: s.browser.mint(), Path: "/",
		MaxAge:   int(browserSessionLifetime.Seconds()),
		HttpOnly: true, Secure: request.TLS != nil || !isLoopbackRequest(request),
		SameSite: http.SameSiteStrictMode,
	})
}

func authExempt(request *http.Request) bool {
	if request.Method == http.MethodGet &&
		(request.URL.Path == "/healthz" || request.URL.Path == "/readyz" ||
			request.URL.Path == "/callback" || request.URL.Path == "/claude-login/finished" ||
			request.URL.Path == "/mcp-oauth/callback" || request.URL.Path == "/mcp-oauth/finished" ||
			request.URL.Path == "/auth/mode" || request.URL.Path == "/auth/oidc/start" ||
			request.URL.Path == "/auth/oidc/callback" ||
			request.URL.Path == "/github/app/callback" ||
			request.URL.Path == "/github/app/handoff" ||
			request.URL.Path == "/github/app/setup-complete") {
		return true
	}
	// The GitHub App webhook authenticates with its signature (ADR 0061).
	if request.Method == http.MethodPost && request.URL.Path == "/github/app/webhook" {
		return true
	}
	// meridian login starts and polls without a credential; its own
	// single-use handle authorizes the poll. The desktop shell's handoff
	// ticket and verifier authorize its redemption (ADR 0047).
	if request.Method == http.MethodPost &&
		(request.URL.Path == "/auth/device" || request.URL.Path == "/auth/device/token" ||
			request.URL.Path == "/auth/desktop/redeem") {
		return true
	}
	if request.Method != http.MethodGet {
		return false
	}
	parts := strings.Split(strings.Trim(request.URL.Path, "/"), "/")
	if len(parts) == 3 && parts[0] == "runs" && parts[1] != "" && parts[2] == "attach" {
		return true
	}
	if len(parts) == 4 && parts[0] == "capsules" && parts[1] != "" && parts[2] == "shell" && parts[3] == "attach" {
		return true
	}
	return len(parts) == 4 && parts[0] == "capsules" && parts[1] != "" && parts[2] == "screen" && parts[3] == "attach"
}

func safeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

func sameOrigin(request *http.Request) bool {
	origin := request.Header.Get("Origin")
	if origin == "" {
		return false
	}
	parsed, err := url.Parse(origin)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") &&
		strings.EqualFold(parsed.Host, request.Host)
}

func writeUnauthorized(writer http.ResponseWriter) {
	writer.Header().Set("WWW-Authenticate", `Bearer realm="meridian"`)
	writer.Header().Set("Cache-Control", "no-store")
	writeJSON(writer, http.StatusUnauthorized, errorEnvelope{
		Error: apiError{Code: "unauthorized", Message: "authentication required"},
	})
}

func (s *Server) listHarnessProfiles(writer http.ResponseWriter, request *http.Request) {
	items, err := s.service.ListHarnessProfiles(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")))
	if err != nil {
		writeError(writer, err)
		return
	}
	response := make([]harnessProfileJSON, len(items))
	for index, item := range items {
		response[index] = harnessProfileJSON{
			Name: item.Name, Structured: item.Structured, AdapterKind: item.AdapterKind,
			Protocol: item.Protocol, PTY: item.PTY,
		}
	}
	writeJSON(writer, http.StatusOK, map[string]any{"items": response})
}

func (s *Server) createThread(writer http.ResponseWriter, request *http.Request) {
	var input createThreadRequest
	if !decode(writer, request, &input) {
		return
	}
	result, err := s.service.CreateThread(request.Context(), app.CreateThreadInput{
		CapsuleID: domain.CapsuleID(request.PathValue("capsuleId")), Harness: input.Harness,
		FirstMessage: input.FirstMessage, Start: input.Start,
		IdempotencyKey: request.Header.Get("Idempotency-Key"),
		NoteChoice:     noteChoiceOf(input.IncludeProjectNotes),
	})
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(result.Thread.ResourceVersion))
	writeJSON(writer, http.StatusCreated, s.threadMutationResponse(request.Context(), result))
}

func (s *Server) createProjectThread(writer http.ResponseWriter, request *http.Request) {
	var input createProjectThreadRequest
	if !decode(writer, request, &input) {
		return
	}
	coordination, err := input.Coordination.policy()
	if err != nil {
		writeError(writer, err)
		return
	}
	var mcpIDs *[]domain.MCPServerID
	if input.MCPServerIDs != nil {
		ids := make([]domain.MCPServerID, 0, len(*input.MCPServerIDs))
		for _, id := range *input.MCPServerIDs {
			ids = append(ids, domain.MCPServerID(id))
		}
		mcpIDs = &ids
	}
	result, err := s.service.CreateProjectThread(
		request.Context(),
		app.CreateProjectThreadInput{
			ProjectID: domain.ProjectID(request.PathValue("projectId")),
			Name:      input.Name, Harness: input.Harness, Prompt: input.Prompt,
			IdempotencyKey: request.Header.Get("Idempotency-Key"),
			Coordination:   coordination,
			NoteChoice:     noteChoiceOf(input.IncludeProjectNotes),
			MCPServerIDs:   mcpIDs,
			ServiceNames:   input.ServiceNames,
		},
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(result.Intent.ResourceVersion))
	writeJSON(writer, http.StatusAccepted, s.projectThreadIntentResponse(request.Context(), result))
}

func (s *Server) getProjectThreadIntent(writer http.ResponseWriter, request *http.Request) {
	result, err := s.service.GetProjectThreadIntent(
		request.Context(),
		domain.ProjectThreadIntentID(request.PathValue("intentId")),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	if checkETag(writer, request, etag(result.Intent.ResourceVersion)) {
		return
	}
	writeJSON(writer, http.StatusOK, s.projectThreadIntentResponse(request.Context(), result))
}

func (s *Server) listThreads(writer http.ResponseWriter, request *http.Request) {
	offset, limit, err := pagination(request)
	if err != nil {
		writeError(writer, err)
		return
	}
	page, err := s.service.ListThreads(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")), offset, limit)
	if err != nil {
		writeError(writer, err)
		return
	}
	items := make([]threadJSON, len(page.Items))
	for index := range page.Items {
		items[index] = s.threadResponse(request.Context(), page.Items[index])
	}
	response := threadPageJSON{Items: items}
	if page.NextOffset > 0 {
		response.NextCursor = encodeCursor(page.NextOffset)
	}
	writeJSON(writer, http.StatusOK, response)
}

func (s *Server) getThread(writer http.ResponseWriter, request *http.Request) {
	thread, err := s.service.GetThread(
		request.Context(), domain.ThreadID(request.PathValue("threadId")))
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSONWithCompositeETag(writer, request, http.StatusOK, s.threadResponse(request.Context(), thread))
}

func (s *Server) archiveThread(writer http.ResponseWriter, request *http.Request) {
	s.threadLifecycle(writer, request, s.service.ArchiveThread)
}

func (s *Server) pinThread(writer http.ResponseWriter, request *http.Request) {
	s.threadLifecycle(writer, request, s.service.PinThread)
}

func (s *Server) unpinThread(writer http.ResponseWriter, request *http.Request) {
	s.threadLifecycle(writer, request, s.service.UnpinThread)
}

func (s *Server) deleteThread(writer http.ResponseWriter, request *http.Request) {
	var input deleteThreadRequest
	if !decode(writer, request, &input) {
		return
	}
	if input.Confirmation != "crypto-shred" {
		writeError(writer, fmt.Errorf("%w: confirmation must be crypto-shred", domain.ErrInvalid))
		return
	}
	thread, err := s.service.DeleteThread(
		request.Context(), domain.ThreadID(request.PathValue("threadId")),
		domain.ResourceVersion(input.ExpectedResourceVersion),
		request.Header.Get("Idempotency-Key"))
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(thread.ResourceVersion))
	writeJSON(writer, http.StatusOK, s.threadResponse(request.Context(), thread))
}

func (s *Server) threadLifecycle(
	writer http.ResponseWriter,
	request *http.Request,
	operation func(context.Context, domain.ThreadID, domain.ResourceVersion, string) (domain.Thread, error),
) {
	var input lifecycleRequest
	if !decode(writer, request, &input) {
		return
	}
	thread, err := operation(
		request.Context(), domain.ThreadID(request.PathValue("threadId")),
		domain.ResourceVersion(input.ExpectedResourceVersion),
		request.Header.Get("Idempotency-Key"))
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(thread.ResourceVersion))
	writeJSON(writer, http.StatusOK, s.threadResponse(request.Context(), thread))
}

func (s *Server) startThread(writer http.ResponseWriter, request *http.Request) {
	s.threadSessionLifecycle(writer, request, s.service.StartThread)
}

func (s *Server) resumeThread(writer http.ResponseWriter, request *http.Request) {
	s.threadSessionLifecycle(writer, request, s.service.ResumeThread)
}

func (s *Server) cancelThread(writer http.ResponseWriter, request *http.Request) {
	s.threadSessionLifecycle(writer, request, s.service.CancelThread)
}

func (s *Server) threadSessionLifecycle(
	writer http.ResponseWriter,
	request *http.Request,
	operation func(context.Context, domain.ThreadID, domain.ResourceVersion, string) (app.ThreadMutationResult, error),
) {
	var input lifecycleRequest
	if !decode(writer, request, &input) {
		return
	}
	result, err := operation(
		request.Context(), domain.ThreadID(request.PathValue("threadId")),
		domain.ResourceVersion(input.ExpectedResourceVersion),
		request.Header.Get("Idempotency-Key"))
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(result.Thread.ResourceVersion))
	writeJSON(writer, http.StatusAccepted, s.threadMutationResponse(request.Context(), result))
}

func (s *Server) sendThreadMessage(writer http.ResponseWriter, request *http.Request) {
	var input sendThreadMessageRequest
	if !decodeMessage(writer, request, &input) {
		return
	}
	attachments, err := decodeAttachmentData(input.Attachments)
	if err != nil {
		writeError(writer, err)
		return
	}
	result, err := s.service.SendThreadMessageWithAttachments(
		request.Context(), domain.ThreadID(request.PathValue("threadId")),
		domain.ResourceVersion(input.ExpectedResourceVersion), input.Content,
		request.Header.Get("Idempotency-Key"), input.Delivery, attachments)
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(result.Thread.ResourceVersion))
	writeJSON(writer, http.StatusAccepted, s.threadMutationResponse(request.Context(), result))
}

func (s *Server) respondThread(writer http.ResponseWriter, request *http.Request) {
	var input threadResponseRequest
	if !decode(writer, request, &input) {
		return
	}
	if (input.Choice == nil) == (input.Input == nil) {
		writeError(writer, fmt.Errorf("%w: exactly one choice or input is required", domain.ErrInvalid))
		return
	}
	result, err := s.service.RespondThread(
		request.Context(), domain.ThreadID(request.PathValue("threadId")),
		domain.ResourceVersion(input.ExpectedResourceVersion), input.ResponseTo,
		input.Choice, input.Input, request.Header.Get("Idempotency-Key"))
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(result.Thread.ResourceVersion))
	writeJSON(writer, http.StatusAccepted, s.threadMutationResponse(request.Context(), result))
}

func (s *Server) setThreadModel(writer http.ResponseWriter, request *http.Request) {
	var input threadModelRequest
	if !decode(writer, request, &input) {
		return
	}
	result, err := s.service.SetThreadModel(
		request.Context(), domain.ThreadID(request.PathValue("threadId")),
		domain.ResourceVersion(input.ExpectedResourceVersion), input.Model,
		request.Header.Get("Idempotency-Key"))
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(result.Thread.ResourceVersion))
	writeJSON(writer, http.StatusAccepted, s.threadMutationResponse(request.Context(), result))
}

func (s *Server) setThreadEffort(writer http.ResponseWriter, request *http.Request) {
	var input threadEffortRequest
	if !decode(writer, request, &input) {
		return
	}
	result, err := s.service.SetThreadEffort(
		request.Context(), domain.ThreadID(request.PathValue("threadId")),
		domain.ResourceVersion(input.ExpectedResourceVersion), input.Effort,
		request.Header.Get("Idempotency-Key"))
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(result.Thread.ResourceVersion))
	writeJSON(writer, http.StatusAccepted, s.threadMutationResponse(request.Context(), result))
}

func (s *Server) listThreadBlocks(writer http.ResponseWriter, request *http.Request) {
	after, limit, tail, err := threadBlockPageRequest(request)
	if err != nil {
		writeError(writer, err)
		return
	}
	threadID := domain.ThreadID(request.PathValue("threadId"))
	var page app.ThreadBlockPage
	if tail {
		page, err = s.service.ThreadBlocksTail(request.Context(), threadID, limit)
	} else {
		page, err = s.service.ThreadBlocks(request.Context(), threadID, after, limit)
	}
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, page)
}

func (s *Server) streamThreadBlocks(writer http.ResponseWriter, request *http.Request) {
	afterValue := request.URL.Query().Get("after")
	if last := request.Header.Get("Last-Event-ID"); last != "" {
		afterValue = last
	}
	after, err := strconv.ParseInt(defaultQuery(afterValue, "0"), 10, 64)
	if err != nil || after < 0 {
		writeError(writer, fmt.Errorf("%w: invalid Thread cursor", domain.ErrInvalid))
		return
	}
	threadID := domain.ThreadID(request.PathValue("threadId"))
	sub, err := s.service.SubscribeThread(request.Context(), threadID)
	if err != nil {
		writeError(writer, err)
		return
	}
	defer sub.Close()
	initial, err := s.service.ThreadBlocks(request.Context(), threadID, after, 100)
	if err != nil {
		writeError(writer, err)
		return
	}
	flusher, ok := writer.(http.Flusher)
	if !ok {
		writeError(writer, domain.ErrUnsupported)
		return
	}
	writer.Header().Set("Content-Type", "text/event-stream")
	writer.Header().Set("Cache-Control", "no-cache")
	writer.Header().Set("X-Accel-Buffering", "no")
	writer.WriteHeader(http.StatusOK)
	flusher.Flush()
	fallback := time.NewTicker(10 * time.Second)
	heartbeat := time.NewTicker(15 * time.Second)
	defer fallback.Stop()
	defer heartbeat.Stop()
	page := initial
	for {
		for _, block := range page.Items {
			value, _ := json.Marshal(block)
			controller := http.NewResponseController(writer)
			_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := fmt.Fprintf(writer, "id: %d\nevent: block\ndata: %s\n\n",
				block.MessageSequence, value); err != nil {
				if s.metrics != nil {
					s.metrics.EventBackpressure("slow_client")
				}
				return
			}
			after = block.MessageSequence
		}
		if len(page.Items) > 0 {
			flusher.Flush()
		}
		if page.More {
			page, err = s.service.ThreadBlocksStored(request.Context(), threadID, after, 100)
			if err != nil {
				return
			}
			continue
		}
		thread, err := s.service.GetThread(request.Context(), threadID)
		if err != nil {
			return
		}
		if thread.State == domain.ThreadArchived || thread.State == domain.ThreadDeleted {
			return
		}
		if thread.CurrentRunID != "" {
			run, runErr := s.service.GetRunStored(request.Context(), thread.CurrentRunID)
			if runErr == nil && run.State.Terminal() {
				// Re-check stored blocks one final time before closing in case
				// blocks landed right as the run reached terminal state.
				finalPage, finalErr := s.service.ThreadBlocksStored(request.Context(), threadID, after, 100)
				if finalErr == nil && len(finalPage.Items) > 0 {
					page = finalPage
					continue
				}
				return
			}
		}
		syncOnWake := false
		select {
		case <-request.Context().Done():
			return
		case <-heartbeat.C:
			controller := http.NewResponseController(writer)
			_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.WriteString(writer, ": heartbeat\n\n"); err != nil {
				if s.metrics != nil {
					s.metrics.EventBackpressure("slow_client")
				}
				return
			}
			flusher.Flush()
			page = app.ThreadBlockPage{NextCursor: after}
			continue
		case <-sub.C:
		case <-fallback.C:
			syncOnWake = true
		}
		if syncOnWake {
			page, err = s.service.ThreadBlocks(request.Context(), threadID, after, 100)
		} else {
			page, err = s.service.ThreadBlocksStored(request.Context(), threadID, after, 100)
		}
		if err != nil {
			return
		}
	}
}

func threadBlockPageRequest(request *http.Request) (int64, int, bool, error) {
	after, err := strconv.ParseInt(defaultQuery(request.URL.Query().Get("after"), "0"), 10, 64)
	if err != nil || after < 0 {
		return 0, 0, false, fmt.Errorf("%w: invalid Thread cursor", domain.ErrInvalid)
	}
	limit := 100
	if raw := request.URL.Query().Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 1000 {
			return 0, 0, false, fmt.Errorf("%w: Thread block limit must be between 1 and 1000", domain.ErrInvalid)
		}
	}
	tail := false
	if raw := request.URL.Query().Get("tail"); raw != "" {
		tail, err = strconv.ParseBool(raw)
		if err != nil {
			return 0, 0, false, fmt.Errorf("%w: invalid tail parameter", domain.ErrInvalid)
		}
	}
	return after, limit, tail, nil
}

func (s *Server) captureMoment(writer http.ResponseWriter, request *http.Request) {
	var input captureMomentRequest
	if !decode(writer, request, &input) {
		return
	}
	moment, err := s.service.CaptureMoment(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")), input.Name,
		domain.ResourceVersion(input.ExpectedResourceVersion), request.Header.Get("Idempotency-Key"),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusCreated, momentResponse(moment))
}

func (s *Server) listMoments(writer http.ResponseWriter, request *http.Request) {
	offset, limit, err := pagination(request)
	if err != nil {
		writeError(writer, err)
		return
	}
	page, err := s.service.ListMoments(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")), offset, limit,
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	items := make([]momentJSON, len(page.Items))
	for i := range page.Items {
		items[i] = momentResponse(page.Items[i])
	}
	response := momentPageJSON{Items: items}
	if page.NextOffset > 0 {
		response.NextCursor = encodeCursor(page.NextOffset)
	}
	writeJSON(writer, http.StatusOK, response)
}

func (s *Server) getMoment(writer http.ResponseWriter, request *http.Request) {
	moment, err := s.service.GetMoment(
		request.Context(), domain.MomentID(request.PathValue("momentId")),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, momentResponse(moment))
}

func (s *Server) getTimeline(writer http.ResponseWriter, request *http.Request) {
	view, err := s.service.GetTimeline(
		request.Context(), domain.TimelineID(request.PathValue("timelineId")),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	ancestry := make([]timelineJSON, len(view.Ancestry))
	for i := range view.Ancestry {
		ancestry[i] = timelineResponse(view.Ancestry[i])
	}
	writeJSON(writer, http.StatusOK, timelineViewJSON{
		Timeline: timelineResponse(view.Timeline), Ancestry: ancestry,
	})
}

func (s *Server) createShard(writer http.ResponseWriter, request *http.Request) {
	var input createRequest
	if !decode(writer, request, &input) {
		return
	}
	result, err := s.service.CreateShard(
		request.Context(), domain.MomentID(request.PathValue("momentId")), input.Name,
		request.Header.Get("Idempotency-Key"),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	s.writeDescendant(writer, request, http.StatusAccepted, result)
}

func (s *Server) rewindCapsule(writer http.ResponseWriter, request *http.Request) {
	var input rewindRequest
	if !decode(writer, request, &input) {
		return
	}
	result, err := s.service.Rewind(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")),
		domain.MomentID(input.MomentID), input.Name, request.Header.Get("Idempotency-Key"),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	s.writeDescendant(writer, request, http.StatusAccepted, result)
}

func (s *Server) sealCapsule(writer http.ResponseWriter, request *http.Request) {
	var input lifecycleRequest
	if !decode(writer, request, &input) {
		return
	}
	result, err := s.service.Seal(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")),
		domain.ResourceVersion(input.ExpectedResourceVersion), request.Header.Get("Idempotency-Key"),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	s.previews.revokeCapsule(domain.CapsuleID(request.PathValue("capsuleId")))
	s.service.RevokeCapsuleScreen(domain.CapsuleID(request.PathValue("capsuleId")))
	s.writeSeal(writer, request, http.StatusCreated, result)
}

func (s *Server) health(writer http.ResponseWriter, _ *http.Request) {
	writeJSON(writer, http.StatusOK, probeResponse{Status: "ok"})
}

func (s *Server) readiness(writer http.ResponseWriter, _ *http.Request) {
	if !s.ready.Load() {
		writeJSON(writer, http.StatusServiceUnavailable, probeResponse{Status: "not_ready"})
		return
	}
	writeJSON(writer, http.StatusOK, probeResponse{Status: "ok"})
}

func (s *Server) getCapabilities(writer http.ResponseWriter, request *http.Request) {
	build := buildinfo.Current()
	writeJSONWithCompositeETag(writer, request, http.StatusOK, capabilitiesJSON{
		Build:           buildInfoJSON{Version: build.Version, Commit: build.Commit, Date: build.Date},
		ProviderVersion: s.capabilities.Version,
		Attach:          s.capabilities.Attach,
		Run:             s.capabilities.Run,
		Structured:      s.capabilities.Structured,
		StructuredProtocol: func() string {
			if s.capabilities.Structured {
				return "meridian.adapter.v1"
			}
			return ""
		}(),
		PTYFallback:     s.capabilities.Run && s.capabilities.Attach,
		Git:             s.capabilities.Git,
		Pause:           s.capabilities.Pause,
		Snapshot:        s.capabilities.Snapshot,
		Clone:           s.capabilities.Clone,
		Preview:         s.capabilities.Preview && s.previewBase != "" && s.service != nil,
		Screen:          s.service != nil && s.service.ScreenAvailable(),
		Browse:          s.capabilities.Browse,
		Delivery:        s.capabilities.Delivery,
		UpgradeImage:    s.capabilities.UpgradeImage,
		ResourceMetrics: false,
		Isolation:       string(s.capabilities.Isolation),
		Coordination:    s.coordinationCapability(),
		HarnessImages:   harnessPacksToJSON(s.harnessImages),
	})
}

func (s *Server) createProject(writer http.ResponseWriter, request *http.Request) {
	var input createProjectRequest
	if !decode(writer, request, &input) {
		return
	}
	project, err := s.service.CreateProjectConfigured(
		request.Context(),
		input.Name,
		app.ProjectConfiguration{
			RepositoryURL: input.RepositoryURL, Setup: input.Setup, ImageReference: input.ImageReference,
			HarnessImages:       harnessImagesFromRequest(input.HarnessImages),
			GitSecretName:       input.GitSecretName,
			HarnessSecretNames:  input.HarnessSecretNames,
			GitPushSecretName:   input.GitPushSecretName,
			GitHubAPISecretName: input.GitHubAPISecretName,
			CommitAuthorName:    input.CommitAuthorName,
			CommitAuthorEmail:   input.CommitAuthorEmail,
			DefaultBaseBranch:   input.DefaultBaseBranch,
			RequiredIsolation:   domain.IsolationClass(input.RequiredIsolation),
		},
		request.Header.Get("Idempotency-Key"),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(project.ResourceVersion))
	writeJSON(writer, http.StatusCreated, projectResponse(project))
}

func (s *Server) putSecret(writer http.ResponseWriter, request *http.Request) {
	var input putSecretRequest
	if !decode(writer, request, &input) {
		return
	}
	secret, err := s.service.PutSecret(
		request.Context(), request.PathValue("secretName"),
		app.SecretInput{
			Purpose: domain.SecretPurpose(input.Purpose), Value: input.Value,
			Username: input.Username, Password: input.Password,
		},
		domain.ResourceVersion(input.ExpectedResourceVersion),
		request.Header.Get("Idempotency-Key"),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(secret.ResourceVersion))
	writeJSON(writer, http.StatusOK, secretResponse(secret))
}

func (s *Server) listSecrets(writer http.ResponseWriter, request *http.Request) {
	offset, limit, err := pagination(request)
	if err != nil {
		writeError(writer, err)
		return
	}
	page, err := s.service.ListSecrets(request.Context(), offset, limit)
	if err != nil {
		writeError(writer, err)
		return
	}
	items := make([]secretJSON, len(page.Items))
	for index := range page.Items {
		items[index] = secretResponse(page.Items[index])
	}
	response := secretPageJSON{Items: items}
	if page.NextOffset > 0 {
		response.NextCursor = encodeCursor(page.NextOffset)
	}
	writeJSON(writer, http.StatusOK, response)
}

func (s *Server) deleteSecret(writer http.ResponseWriter, request *http.Request) {
	var input deleteSecretRequest
	if !decode(writer, request, &input) {
		return
	}
	secret, err := s.service.DeleteSecret(
		request.Context(), request.PathValue("secretName"),
		domain.ResourceVersion(input.ExpectedResourceVersion),
		request.Header.Get("Idempotency-Key"),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, secretResponse(secret))
}

func (s *Server) listProjects(writer http.ResponseWriter, request *http.Request) {
	offset, limit, err := pagination(request)
	if err != nil {
		writeError(writer, err)
		return
	}
	page, err := s.service.ListProjects(request.Context(), offset, limit)
	if err != nil {
		writeError(writer, err)
		return
	}
	items := make([]projectJSON, len(page.Items))
	for i := range page.Items {
		items[i] = projectResponse(page.Items[i])
	}
	response := projectPageJSON{Items: items}
	if page.NextOffset > 0 {
		response.NextCursor = encodeCursor(page.NextOffset)
	}
	writeJSON(writer, http.StatusOK, response)
}

func (s *Server) getProject(writer http.ResponseWriter, request *http.Request) {
	project, err := s.service.GetProject(
		request.Context(), domain.ProjectID(request.PathValue("projectId")),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	if checkETag(writer, request, etag(project.ResourceVersion)) {
		return
	}
	writeJSON(writer, http.StatusOK, projectResponse(project))
}

func (s *Server) patchProject(writer http.ResponseWriter, request *http.Request) {
	var input patchProjectRequest
	if !decode(writer, request, &input) {
		return
	}
	project, err := s.service.UpdateProjectHarnessImages(
		request.Context(),
		domain.ProjectID(request.PathValue("projectId")),
		harnessImagesFromRequest(input.HarnessImages),
		domain.ResourceVersion(input.ExpectedResourceVersion),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(project.ResourceVersion))
	writeJSON(writer, http.StatusOK, projectResponse(project))
}

func (s *Server) deleteProject(writer http.ResponseWriter, request *http.Request) {
	var input lifecycleRequest
	if !decode(writer, request, &input) {
		return
	}
	projectID := domain.ProjectID(request.PathValue("projectId"))
	project, err := s.service.DeleteProject(
		request.Context(),
		projectID,
		domain.ResourceVersion(input.ExpectedResourceVersion),
		request.Header.Get("Idempotency-Key"),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	if s.previews != nil {
		offset := 0
		for {
			page, err := s.service.ListCapsules(request.Context(), projectID, "", offset, 100)
			if err != nil {
				break
			}
			for _, capsule := range page.Items {
				s.previews.revokeCapsule(capsule.ID)
			}
			if page.NextOffset == 0 {
				break
			}
			offset = page.NextOffset
		}
	}
	writer.Header().Set("ETag", etag(project.ResourceVersion))
	writeJSON(writer, http.StatusAccepted, projectResponse(project))
}

func (s *Server) createCapsule(writer http.ResponseWriter, request *http.Request) {
	var input createRequest
	if !decode(writer, request, &input) {
		return
	}
	ctx := request.Context()
	if input.MCPServerIDs != nil {
		ids := make([]domain.MCPServerID, 0, len(*input.MCPServerIDs))
		for _, id := range *input.MCPServerIDs {
			ids = append(ids, domain.MCPServerID(id))
		}
		ctx = app.ContextWithMCPServers(ctx, ids)
	}
	if input.ServiceNames != nil {
		ctx = app.ContextWithServices(ctx, *input.ServiceNames)
	}
	capsule, err := s.service.CreateCapsuleForHarness(
		ctx,
		domain.ProjectID(request.PathValue("projectId")),
		input.Name,
		input.Harness,
		request.Header.Get("Idempotency-Key"),
		input.Setup,
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	s.writeCapsule(writer, request, http.StatusAccepted, capsule)
}

func (s *Server) listCapsules(writer http.ResponseWriter, request *http.Request) {
	projectID := domain.ProjectID(request.PathValue("projectId"))
	if _, err := s.service.GetProject(request.Context(), projectID); err != nil {
		writeError(writer, err)
		return
	}
	offset, limit, err := pagination(request)
	if err != nil {
		writeError(writer, err)
		return
	}
	page, err := s.service.ListCapsules(
		request.Context(), projectID, domain.CapsuleRole(request.URL.Query().Get("role")), offset, limit)
	if err != nil {
		writeError(writer, err)
		return
	}
	items, err := s.capsulesJSON(request.Context(), page.Items)
	if err != nil {
		writeError(writer, err)
		return
	}
	response := capsulePageJSON{Items: items}
	if page.NextOffset > 0 {
		response.NextCursor = encodeCursor(page.NextOffset)
	}
	writeJSON(writer, http.StatusOK, response)
}

func (s *Server) getCapsule(writer http.ResponseWriter, request *http.Request) {
	capsule, err := s.service.GetCapsule(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	item, err := s.capsuleJSON(request.Context(), capsule)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSONWithCompositeETag(writer, request, http.StatusOK, item)
}

func (s *Server) listPreviewPorts(writer http.ResponseWriter, request *http.Request) {
	if !s.capabilities.Preview || s.previewBase == "" || s.service == nil {
		writeError(writer, domain.ErrUnsupported)
		return
	}
	items, err := s.service.DiscoverPreviewPorts(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	response := previewPortPageJSON{Items: make([]previewPortJSON, len(items))}
	for index, item := range items {
		response.Items[index] = previewPortJSON{Port: item.Port}
	}
	writeJSON(writer, http.StatusOK, response)
}

func (s *Server) createPreviewTicket(writer http.ResponseWriter, request *http.Request) {
	if !s.capabilities.Preview || s.previewBase == "" || s.service == nil {
		writeError(writer, domain.ErrUnsupported)
		return
	}
	portValue, err := strconv.ParseUint(request.PathValue("port"), 10, 16)
	if err != nil || portValue < 1024 || portValue == 7777 {
		writeError(writer, fmt.Errorf("%w: invalid preview port", domain.ErrInvalid))
		return
	}
	capsuleID := domain.CapsuleID(request.PathValue("capsuleId"))
	port := uint16(portValue)
	items, err := s.service.DiscoverPreviewPorts(request.Context(), capsuleID)
	if err != nil {
		writeError(writer, err)
		return
	}
	found := false
	for _, item := range items {
		found = found || item.Port == port
	}
	if !found {
		writeError(writer, domain.ErrNotFound)
		return
	}
	now := time.Now().UTC()
	expiresAt := now.Add(previewTicketTTL)
	caller, _ := principal.From(request.Context())
	token, err := s.previews.mint(capsuleID, port, caller, expiresAt, now)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusCreated, previewTicketJSON{
		URL:         previewURL(s.previewBase, token, capsuleID, port),
		ExpiresAt:   expiresAt.Format(time.RFC3339Nano),
		ReusePolicy: "reusable_until_expiry",
	})
}

func (s *Server) pauseCapsule(writer http.ResponseWriter, request *http.Request) {
	s.lifecycle(writer, request, s.service.PauseCapsule)
}

func (s *Server) upgradeCapsule(writer http.ResponseWriter, request *http.Request) {
	var input lifecycleRequest
	if !decode(writer, request, &input) {
		return
	}
	capsule, err := s.service.UpgradeCapsule(
		request.Context(),
		domain.CapsuleID(request.PathValue("capsuleId")),
		domain.ResourceVersion(input.ExpectedResourceVersion),
		request.Header.Get("Idempotency-Key"),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	s.writeCapsule(writer, request, http.StatusOK, capsule)
}

func (s *Server) renameCapsule(writer http.ResponseWriter, request *http.Request) {
	var input renameCapsuleRequest
	if !decode(writer, request, &input) {
		return
	}
	capsule, err := s.service.RenameCapsule(
		request.Context(),
		domain.CapsuleID(request.PathValue("capsuleId")),
		input.Name,
		domain.ResourceVersion(input.ExpectedResourceVersion),
		request.Header.Get("Idempotency-Key"),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	s.writeCapsule(writer, request, http.StatusOK, capsule)
}

func (s *Server) resumeCapsule(writer http.ResponseWriter, request *http.Request) {
	s.lifecycle(writer, request, s.service.ResumeCapsule)
}

func (s *Server) deleteCapsule(writer http.ResponseWriter, request *http.Request) {
	var input lifecycleRequest
	if !decode(writer, request, &input) {
		return
	}
	ctx := request.Context()
	id := domain.CapsuleID(request.PathValue("capsuleId"))
	remove := s.service.DeleteCapsule
	if input.Force {
		remove = s.service.ForceDeleteCapsule
	}
	capsule, err := remove(ctx, id, domain.ResourceVersion(input.ExpectedResourceVersion), request.Header.Get("Idempotency-Key"))
	if err != nil {
		writeError(writer, err)
		return
	}
	s.previews.revokeCapsule(id)
	s.writeCapsule(writer, request, http.StatusAccepted, capsule)
}

func (s *Server) lifecycle(
	writer http.ResponseWriter,
	request *http.Request,
	operation func(
		context.Context,
		domain.CapsuleID,
		domain.ResourceVersion,
		string,
	) (domain.Capsule, error),
) {
	var input lifecycleRequest
	if !decode(writer, request, &input) {
		return
	}
	capsule, err := operation(
		request.Context(),
		domain.CapsuleID(request.PathValue("capsuleId")),
		domain.ResourceVersion(input.ExpectedResourceVersion),
		request.Header.Get("Idempotency-Key"),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	s.writeCapsule(writer, request, http.StatusAccepted, capsule)
}

func (s *Server) startRun(writer http.ResponseWriter, request *http.Request) {
	var input startRunRequest
	if !decode(writer, request, &input) {
		return
	}
	run, err := s.service.StartRun(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")),
		input.Harness, input.Prompt, request.Header.Get("Idempotency-Key"),
		input.Columns, input.Rows,
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeRun(writer, http.StatusAccepted, run)
}

func (s *Server) listRuns(writer http.ResponseWriter, request *http.Request) {
	offset, limit, err := pagination(request)
	if err != nil {
		writeError(writer, err)
		return
	}
	page, err := s.service.ListRuns(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")), offset, limit,
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	items := make([]runJSON, len(page.Items))
	for index := range page.Items {
		items[index] = runResponse(page.Items[index])
	}
	response := runPageJSON{Items: items}
	if page.NextOffset > 0 {
		response.NextCursor = encodeCursor(page.NextOffset)
	}
	writeJSON(writer, http.StatusOK, response)
}

func (s *Server) getRun(writer http.ResponseWriter, request *http.Request) {
	run, err := s.service.GetRun(request.Context(), domain.RunID(request.PathValue("runId")))
	if err != nil {
		writeError(writer, err)
		return
	}
	if checkETag(writer, request, etag(run.ResourceVersion)) {
		return
	}
	writeJSON(writer, http.StatusOK, runResponse(run))
}

func (s *Server) cancelRun(writer http.ResponseWriter, request *http.Request) {
	var input lifecycleRequest
	if !decode(writer, request, &input) {
		return
	}
	run, err := s.service.CancelRun(
		request.Context(), domain.RunID(request.PathValue("runId")),
		domain.ResourceVersion(input.ExpectedResourceVersion),
		request.Header.Get("Idempotency-Key"),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeRun(writer, http.StatusAccepted, run)
}

func (s *Server) runEvents(writer http.ResponseWriter, request *http.Request) {
	after, err := strconv.ParseInt(defaultQuery(request.URL.Query().Get("after"), "0"), 10, 64)
	if err != nil || after < 0 {
		writeError(writer, fmt.Errorf("%w: invalid event cursor", domain.ErrInvalid))
		return
	}
	limit := 100
	if value := request.URL.Query().Get("limit"); value != "" {
		limit, err = strconv.Atoi(value)
		if err != nil || limit < 1 || limit > 1000 {
			writeError(writer, fmt.Errorf("%w: event limit must be between 1 and 1000", domain.ErrInvalid))
			return
		}
	}
	tail, err := strconv.ParseBool(defaultQuery(request.URL.Query().Get("tail"), "false"))
	if err != nil || tail && after != 0 {
		writeError(writer, fmt.Errorf("%w: invalid event tail or cursor", domain.ErrInvalid))
		return
	}
	id := domain.RunID(request.PathValue("runId"))
	var page app.RunEventPage
	if tail {
		page, err = s.service.RunEventsTail(request.Context(), id, limit)
	} else {
		page, err = s.service.RunEvents(request.Context(), id, after, limit)
	}
	if err != nil {
		writeError(writer, err)
		return
	}
	items := make([]runEventJSON, len(page.Items))
	for index, event := range page.Items {
		items[index] = runEventJSON{
			Sequence: event.Sequence, Type: event.Type,
			Timestamp: event.Timestamp.UTC().Format(time.RFC3339Nano),
			Metadata:  json.RawMessage(event.Data),
		}
		if len(event.Data) == 0 {
			items[index].Metadata = nil
		}
	}
	writeJSON(writer, http.StatusOK, runEventPageJSON{
		Items: items, NextCursor: page.NextCursor, More: page.More,
	})
}

func (s *Server) streamRunEvents(writer http.ResponseWriter, request *http.Request) {
	afterValue := request.URL.Query().Get("after")
	if last := request.Header.Get("Last-Event-ID"); last != "" {
		afterValue = last
	}
	after, err := strconv.ParseInt(defaultQuery(afterValue, "0"), 10, 64)
	if err != nil || after < 0 {
		writeError(writer, fmt.Errorf("%w: invalid event cursor", domain.ErrInvalid))
		return
	}
	flusher, ok := writer.(http.Flusher)
	if !ok {
		writeError(writer, domain.ErrUnsupported)
		return
	}
	runID := domain.RunID(request.PathValue("runId"))
	changes, unsubscribe, err := s.service.SubscribeRun(request.Context(), runID)
	if err != nil {
		writeError(writer, err)
		return
	}
	defer unsubscribe()
	writer.Header().Set("Content-Type", "text/event-stream")
	writer.Header().Set("Cache-Control", "no-cache")
	writer.Header().Set("X-Accel-Buffering", "no")
	writer.WriteHeader(http.StatusOK)
	flusher.Flush()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		page, err := s.service.RunEvents(request.Context(), runID, after, 100)
		if err != nil {
			return
		}
		for _, event := range page.Items {
			value, _ := json.Marshal(runEventJSON{
				Sequence: event.Sequence, Type: event.Type,
				Timestamp: event.Timestamp.UTC().Format(time.RFC3339Nano),
				Metadata:  json.RawMessage(event.Data),
			})
			controller := http.NewResponseController(writer)
			_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := fmt.Fprintf(
				writer, "id: %d\nevent: %s\ndata: %s\n\n",
				event.Sequence, event.Type, value,
			); err != nil {
				if s.metrics != nil {
					s.metrics.EventBackpressure("slow_client")
				}
				return
			}
			after = event.Sequence
		}
		if len(page.Items) > 0 {
			flusher.Flush()
		}
		if page.RunState.Terminal() && !page.More {
			return
		}
		if page.More {
			continue
		}
		select {
		case <-request.Context().Done():
			return
		case <-heartbeat.C:
			controller := http.NewResponseController(writer)
			_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.WriteString(writer, ": heartbeat\n\n"); err != nil {
				if s.metrics != nil {
					s.metrics.EventBackpressure("slow_client")
				}
				return
			}
			flusher.Flush()
		case _, ok := <-changes:
			if !ok {
				return
			}
		}
	}
}

func (s *Server) gitStatus(writer http.ResponseWriter, request *http.Request) {
	result, err := s.service.GitStatus(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, gitJSON{Content: result.Content, Truncated: result.Truncated})
}

func (s *Server) gitDiff(writer http.ResponseWriter, request *http.Request) {
	result, err := s.service.GitDiff(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, gitJSON{Content: result.Content, Truncated: result.Truncated})
}

func (s *Server) listCapsuleFiles(writer http.ResponseWriter, request *http.Request) {
	if !s.capabilities.Browse {
		writeError(writer, domain.ErrUnsupported)
		return
	}
	limit := 0
	if value := request.URL.Query().Get("limit"); value != "" {
		var err error
		limit, err = strconv.Atoi(value)
		if err != nil || limit < 1 || limit > 512 {
			writeError(writer, fmt.Errorf("%w: file limit must be between 1 and 512", domain.ErrInvalid))
			return
		}
	}
	result, err := s.service.ListWorkspaceFiles(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")),
		request.URL.Query().Get("path"), request.URL.Query().Get("after"), limit,
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	items := make([]workspaceFileEntryJSON, len(result.Items))
	for index, item := range result.Items {
		items[index] = workspaceFileEntryJSON{
			Name: item.Name, Type: item.Type, Size: item.Size, Executable: item.Executable,
		}
	}
	writeJSON(writer, http.StatusOK, workspaceFilePageJSON{
		Path: result.Path, Items: items, NextAfter: result.NextAfter,
	})
}

func (s *Server) readCapsuleFile(writer http.ResponseWriter, request *http.Request) {
	if !s.capabilities.Browse {
		writeError(writer, domain.ErrUnsupported)
		return
	}
	result, err := s.service.ReadWorkspaceFile(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")),
		request.URL.Query().Get("path"),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, workspaceFileJSON{
		Path: result.Path, Content: result.Content, Size: result.Size,
		Executable: result.Executable,
	})
}

func (s *Server) exportWorkspace(writer http.ResponseWriter, request *http.Request) {
	if !s.capabilities.Snapshot {
		writeError(writer, domain.ErrUnsupported)
		return
	}
	result, err := s.service.ExportWorkspace(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	defer result.Archive.Close()
	encode := func(value string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(value))
	}
	writer.Header().Set("Content-Type", "application/x-tar")
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Meridian-Repository-URL", encode(result.RepositoryURL))
	writer.Header().Set("Meridian-Git-Branch", encode(result.Metadata.GitBranch))
	writer.Header().Set("Meridian-Git-Head", encode(result.Metadata.GitHEAD))
	writer.Header().Set("Meridian-Git-Dirty", encode(result.Metadata.GitDirtySummary))
	writer.WriteHeader(http.StatusOK)
	_, _ = io.Copy(writer, result.Archive)
}

func (s *Server) inspectDelivery(writer http.ResponseWriter, request *http.Request) {
	if !s.capabilities.Delivery {
		writeError(writer, domain.ErrUnsupported)
		return
	}
	result, err := s.service.InspectDelivery(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, deliveryInspectionJSON{
		CapsuleResourceVersion: int64(result.CapsuleResourceVersion),
		HEAD:                   result.HEAD, Branch: result.Branch, Dirty: result.Dirty,
		OriginURL: result.OriginURL, DefaultBranch: result.DefaultBranch, Tree: result.Tree,
		AheadCount: result.AheadCount, UnpushedCount: result.UnpushedCount,
		HasDeliverableChanges: result.HasDeliverableChanges,
	})
}

func (s *Server) createDelivery(writer http.ResponseWriter, request *http.Request) {
	if !s.capabilities.Delivery {
		writeError(writer, domain.ErrUnsupported)
		return
	}
	var input createDeliveryRequest
	if !decode(writer, request, &input) {
		return
	}
	result, err := s.service.CreateDelivery(request.Context(), app.CreateDeliveryInput{
		CapsuleID: domain.CapsuleID(request.PathValue("capsuleId")),
		Action:    domain.DeliveryAction(input.Action), Approved: input.Approved,
		ExpectedCapsuleVersion: domain.ResourceVersion(input.ExpectedResourceVersion),
		ExpectedHEAD:           input.ExpectedHead, ExpectedTree: input.ExpectedTree,
		RemoteBranch: input.RemoteBranch, CommitMessage: input.CommitMessage,
		PullRequestTitle: input.PullRequestTitle, PullRequestBody: input.PullRequestBody,
		BaseBranch: input.BaseBranch, IdempotencyKey: request.Header.Get("Idempotency-Key"),
	})
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(result.ResourceVersion))
	writeJSON(writer, http.StatusCreated, deliveryResponse(result))
}

func (s *Server) approveDelivery(writer http.ResponseWriter, request *http.Request) {
	if !s.capabilities.Delivery {
		writeError(writer, domain.ErrUnsupported)
		return
	}
	var input approveDeliveryRequest
	if !decode(writer, request, &input) {
		return
	}
	result, err := s.service.ApproveDelivery(
		request.Context(),
		domain.DeliveryID(request.PathValue("deliveryId")),
		domain.ResourceVersion(input.ExpectedResourceVersion),
		app.ApproveDeliveryInput{
			ExpectedCapsuleVersion: domain.ResourceVersion(input.ExpectedCapsuleVersion),
			ExpectedHEAD:           input.ExpectedHead, ExpectedTree: input.ExpectedTree,
			RemoteBranch: input.RemoteBranch, CommitMessage: input.CommitMessage,
			PullRequestTitle: input.PullRequestTitle, PullRequestBody: input.PullRequestBody,
			BaseBranch: input.BaseBranch, IdempotencyKey: request.Header.Get("Idempotency-Key"),
		},
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(result.ResourceVersion))
	writeJSON(writer, http.StatusOK, deliveryResponse(result))
}

func (s *Server) rejectDelivery(writer http.ResponseWriter, request *http.Request) {
	var input rejectDeliveryRequest
	if !decode(writer, request, &input) {
		return
	}
	result, err := s.service.RejectDelivery(
		request.Context(),
		domain.DeliveryID(request.PathValue("deliveryId")),
		domain.ResourceVersion(input.ExpectedResourceVersion),
		request.Header.Get("Idempotency-Key"),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(result.ResourceVersion))
	writeJSON(writer, http.StatusOK, deliveryResponse(result))
}

func (s *Server) getDelivery(writer http.ResponseWriter, request *http.Request) {
	result, err := s.service.GetDelivery(
		request.Context(), domain.DeliveryID(request.PathValue("deliveryId")),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	if checkETag(writer, request, etag(result.ResourceVersion)) {
		return
	}
	writeJSON(writer, http.StatusOK, deliveryResponse(result))
}

func (s *Server) listDeliveries(writer http.ResponseWriter, request *http.Request) {
	offset, limit, err := pagination(request)
	if err != nil {
		writeError(writer, err)
		return
	}
	page, err := s.service.ListDeliveries(
		request.Context(), domain.CapsuleID(request.PathValue("capsuleId")), offset, limit,
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	items := make([]deliveryJSON, len(page.Items))
	for index, item := range page.Items {
		items[index] = deliveryResponse(item)
	}
	response := deliveryPageJSON{Items: items}
	if page.NextOffset > 0 {
		response.NextCursor = encodeCursor(page.NextOffset)
	}
	writeJSON(writer, http.StatusOK, response)
}

type attachTicket struct {
	RunID          domain.RunID
	CapsuleID      domain.CapsuleID
	Shell          bool
	Screen         bool
	ScreenMode     domain.ScreenMode
	ScreenTakeover bool
	ExpiresAt      time.Time
	After          uint64
	// Principal minted the ticket; redemption is unauthenticated and acts
	// as this principal.
	Principal principal.Principal
}

func (s *Server) createAttachTicket(writer http.ResponseWriter, request *http.Request) {
	runID := domain.RunID(request.PathValue("runId"))
	if _, err := s.service.GetRun(request.Context(), runID); err != nil {
		writeError(writer, err)
		return
	}
	after, err := strconv.ParseUint(defaultQuery(request.URL.Query().Get("after"), "0"), 10, 64)
	if err != nil {
		writeError(writer, fmt.Errorf("%w: invalid attach cursor", domain.ErrInvalid))
		return
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		writeError(writer, err)
		return
	}
	value := base64.RawURLEncoding.EncodeToString(random)
	expiry := time.Now().UTC().Add(30 * time.Second)
	caller, _ := principal.From(request.Context())
	if err := s.tickets.mint(
		value, attachTicket{RunID: runID, ExpiresAt: expiry, After: after, Principal: caller}, time.Now().UTC(),
	); err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusCreated, attachTicketJSON{
		Ticket: value, ExpiresAt: expiry.Format(time.RFC3339Nano),
		WebSocketPath: "/runs/" + url.PathEscape(string(runID)) + "/attach",
	})
}

func (s *Server) attachRun(writer http.ResponseWriter, request *http.Request) {
	if !attachOriginAllowed(request) {
		writeError(writer, fmt.Errorf("%w: WebSocket origin is not allowed", domain.ErrInvalid))
		return
	}
	ticketValue := request.URL.Query().Get("ticket")
	ticket, found := s.tickets.take(ticketValue, time.Now().UTC())
	if !found {
		writeError(writer, fmt.Errorf("%w: attach ticket is invalid", domain.ErrInvalid))
		return
	}
	if ticket.RunID != domain.RunID(request.PathValue("runId")) {
		writeError(writer, fmt.Errorf("%w: attach ticket is expired or out of scope", domain.ErrInvalid))
		return
	}
	if !s.identity.MemberActive(request.Context(), ticket.Principal) {
		writeError(writer, fmt.Errorf("%w: attach ticket is expired or out of scope", domain.ErrInvalid))
		return
	}
	request = request.WithContext(principal.With(request.Context(), ticket.Principal))
	if ticket.Shell || ticket.Screen {
		writeError(writer, fmt.Errorf("%w: attach ticket is expired or out of scope", domain.ErrInvalid))
		return
	}
	upstream, err := s.service.AttachRun(request.Context(), ticket.RunID, ticket.After)
	if err != nil {
		writeError(writer, err)
		return
	}
	s.proxyAttachment(writer, request, upstream)
}

func (s *Server) createShellTicket(writer http.ResponseWriter, request *http.Request) {
	capsuleID := domain.CapsuleID(request.PathValue("capsuleId"))
	columns, rows := uint16(80), uint16(24)
	if raw := request.URL.Query().Get("columns"); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || parsed == 0 {
			writeError(writer, fmt.Errorf("%w: invalid shell size", domain.ErrInvalid))
			return
		}
		columns = uint16(parsed)
	}
	if raw := request.URL.Query().Get("rows"); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || parsed == 0 {
			writeError(writer, fmt.Errorf("%w: invalid shell size", domain.ErrInvalid))
			return
		}
		rows = uint16(parsed)
	}
	if err := s.service.OpenShell(request.Context(), capsuleID, columns, rows); err != nil {
		writeError(writer, err)
		return
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		writeError(writer, err)
		return
	}
	value := base64.RawURLEncoding.EncodeToString(random)
	expiry := time.Now().UTC().Add(30 * time.Second)
	caller, _ := principal.From(request.Context())
	if err := s.tickets.mint(value, attachTicket{
		CapsuleID: capsuleID, Shell: true, ExpiresAt: expiry, Principal: caller,
	}, time.Now().UTC()); err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusCreated, attachTicketJSON{
		Ticket: value, ExpiresAt: expiry.Format(time.RFC3339Nano),
		WebSocketPath: "/capsules/" + url.PathEscape(string(capsuleID)) + "/shell/attach",
	})
}

func (s *Server) attachShell(writer http.ResponseWriter, request *http.Request) {
	if !attachOriginAllowed(request) {
		writeError(writer, fmt.Errorf("%w: WebSocket origin is not allowed", domain.ErrInvalid))
		return
	}
	ticketValue := request.URL.Query().Get("ticket")
	ticket, found := s.tickets.take(ticketValue, time.Now().UTC())
	if !found || !ticket.Shell || ticket.Screen || ticket.CapsuleID != domain.CapsuleID(request.PathValue("capsuleId")) {
		writeError(writer, fmt.Errorf("%w: attach ticket is invalid", domain.ErrInvalid))
		return
	}
	if !s.identity.MemberActive(request.Context(), ticket.Principal) {
		writeError(writer, fmt.Errorf("%w: attach ticket is expired or out of scope", domain.ErrInvalid))
		return
	}
	request = request.WithContext(principal.With(request.Context(), ticket.Principal))
	upstream, err := s.service.AttachShell(request.Context(), ticket.CapsuleID)
	if err != nil {
		writeError(writer, err)
		return
	}
	s.proxyAttachment(writer, request, newShellActivity(request.Context(), upstream, func(ctx context.Context) {
		_ = s.service.TouchCapsuleActivity(ctx, ticket.CapsuleID)
	}))
}

// shellActivityInterval bounds how often typing in a shell is recorded as
// Capsule activity.
const shellActivityInterval = 30 * time.Second

// shellActivity records typed input as Capsule activity. A shell is not a
// Run or Thread, so without this the idle scan pauses a Capsule while
// someone is working in its terminal. An open terminal nobody types into
// does not keep the Capsule awake.
type shellActivity struct {
	ports.RuntimeAttachment
	ctx   context.Context
	touch func(context.Context)
	last  atomic.Int64
}

func newShellActivity(ctx context.Context, upstream ports.RuntimeAttachment, touch func(context.Context)) *shellActivity {
	activity := &shellActivity{RuntimeAttachment: upstream, ctx: context.WithoutCancel(ctx), touch: touch}
	activity.last.Store(time.Now().UnixNano())
	return activity
}

func (a *shellActivity) Write(ctx context.Context, binary bool, value []byte) error {
	if binary && len(value) > 0 {
		now := time.Now().UnixNano()
		last := a.last.Load()
		if now-last >= int64(shellActivityInterval) && a.last.CompareAndSwap(last, now) {
			go a.touch(a.ctx)
		}
	}
	return a.RuntimeAttachment.Write(ctx, binary, value)
}

func (s *Server) proxyAttachment(writer http.ResponseWriter, request *http.Request, upstream ports.RuntimeAttachment) {
	defer upstream.Close()
	if s.metrics != nil {
		s.metrics.PTY(1)
		defer s.metrics.PTY(-1)
	}
	connection, err := websocket.Accept(writer, request, &websocket.AcceptOptions{
		OriginPatterns:  []string{"localhost", "127.0.0.1", "[::1]"},
		CompressionMode: websocket.CompressionContextTakeover,
	})
	if err != nil {
		return
	}
	defer connection.CloseNow()
	connection.SetReadLimit(64 << 10)
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	errorsChannel := make(chan error, 3)
	go func() {
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				pingCtx, pingCancel := context.WithTimeout(ctx, 10*time.Second)
				err := connection.Ping(pingCtx)
				pingCancel()
				if err != nil {
					errorsChannel <- err
					return
				}
			}
		}
	}()
	go func() {
		for {
			binary, value, err := upstream.Read(ctx)
			if err != nil {
				errorsChannel <- err
				return
			}
			messageType := websocket.MessageText
			if binary {
				messageType = websocket.MessageBinary
			}
			if err := connection.Write(ctx, messageType, value); err != nil {
				errorsChannel <- err
				return
			}
		}
	}()
	go func() {
		for {
			messageType, value, err := connection.Read(ctx)
			if err != nil {
				errorsChannel <- err
				return
			}
			if err := upstream.Write(ctx, messageType == websocket.MessageBinary, value); err != nil {
				errorsChannel <- err
				return
			}
		}
	}()
	<-errorsChannel
}

// attachOriginAllowed admits a PTY WebSocket from a loopback origin, from a
// client that sends no Origin, or from the page the daemon itself served:
// a Station reached through an operator's TLS proxy opens its terminals from
// that proxy's origin, which matches the request Host it forwards. Redemption
// still requires a single-use, scoped attach ticket.
func attachOriginAllowed(request *http.Request) bool {
	return allowedOrigin(request.Header.Get("Origin")) || sameOrigin(request)
}

func allowedOrigin(origin string) bool {
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := parsed.Hostname()
	return (parsed.Scheme == "http" || parsed.Scheme == "https") &&
		(host == "localhost" || host == "127.0.0.1" || host == "::1")
}

func defaultQuery(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func writeRun(writer http.ResponseWriter, status int, run domain.Run) {
	writer.Header().Set("ETag", etag(run.ResourceVersion))
	writeJSON(writer, status, runResponse(run))
}

func (s *Server) writeCapsule(writer http.ResponseWriter, request *http.Request, status int, capsule domain.Capsule) {
	item, err := s.capsuleJSON(request.Context(), capsule)
	if err != nil {
		writeError(writer, err)
		return
	}
	writer.Header().Set("ETag", etag(capsule.ResourceVersion))
	writeJSON(writer, status, item)
}

func (s *Server) writeDescendant(writer http.ResponseWriter, request *http.Request, status int, result app.DescendantResult) {
	capsule, err := s.capsuleJSON(request.Context(), result.Capsule)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, status, descendantJSON{
		Capsule: capsule, Timeline: timelineResponse(result.Timeline), Reason: string(result.Reason),
	})
}

func (s *Server) writeSeal(writer http.ResponseWriter, request *http.Request, status int, result app.SealResult) {
	capsule, err := s.capsuleJSON(request.Context(), result.Capsule)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, status, sealJSON{Capsule: capsule, Moment: momentResponse(result.Moment)})
}

func (s *Server) capsulesJSON(ctx context.Context, capsules []domain.Capsule) ([]capsuleJSON, error) {
	return s.capsulesJSONWithChecks(ctx, capsules, nil)
}

func (s *Server) capsulesJSONWithChecks(
	ctx context.Context,
	capsules []domain.Capsule,
	preloadedChecks map[domain.CapsuleID]app.ChecksSummaryView,
) ([]capsuleJSON, error) {
	ids := make([]domain.CapsuleID, len(capsules))
	for i, capsule := range capsules {
		ids[i] = capsule.ID
	}
	pins, err := s.service.PinnedHarnessSetups(ctx, ids)
	if err != nil {
		return nil, err
	}
	summaries := preloadedChecks
	if summaries == nil {
		summaries, err = s.service.CheckSummaries(ctx, ids)
		if err != nil {
			return nil, err
		}
	}
	routines, err := s.service.CapsuleRoutines(ctx, ids)
	if err != nil {
		return nil, err
	}
	githubIssues, err := s.service.CapsuleGitHubAccessIssues(ctx, ids)
	if err != nil {
		return nil, err
	}
	items := make([]capsuleJSON, len(capsules))
	for i, capsule := range capsules {
		items[i] = capsuleResponse(capsule, pins[capsule.ID])
		if summary, ok := summaries[capsule.ID]; ok {
			copied := summary
			items[i].Checks = &copied
		}
		if note, ok := routines[capsule.ID]; ok {
			copied := note
			items[i].Routine = &copied
		}
		if issue, ok := githubIssues[capsule.ID]; ok {
			copied := issue
			items[i].GitHubAccess = &copied
		}
	}
	return items, nil
}

func (s *Server) capsuleJSON(ctx context.Context, capsule domain.Capsule) (capsuleJSON, error) {
	items, err := s.capsulesJSON(ctx, []domain.Capsule{capsule})
	if err != nil || len(items) != 1 {
		return capsuleJSON{}, err
	}
	return items[0], nil
}

func decode(writer http.ResponseWriter, request *http.Request, output any) bool {
	return decodeLimit(writer, request, output, 1<<20)
}

// decodeMessage allows a message plus its attachments. Eight files at the
// 4 MiB cap expand under base64, so this route's body limit is larger than
// the default and a truncated body is reported as a size error.
func decodeMessage(writer http.ResponseWriter, request *http.Request, output any) bool {
	const limit = 12 << 20
	controller := http.NewResponseController(writer)
	_ = controller.SetReadDeadline(time.Now().Add(120 * time.Second))
	defer func() { _ = controller.SetReadDeadline(time.Time{}) }()
	request.Body = http.MaxBytesReader(writer, request.Body, limit)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(output); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(writer, app.InvalidInput("These attachments are too large."))
			return false
		}
		writeError(writer, fmt.Errorf("%w: invalid JSON body", domain.ErrInvalid))
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(writer, fmt.Errorf("%w: request body must contain one JSON value", domain.ErrInvalid))
		return false
	}
	return true
}

func decodeAttachmentData(items []threadAttachmentRequest) ([]app.ThreadAttachmentInput, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make([]app.ThreadAttachmentInput, 0, len(items))
	for _, item := range items {
		if item.Data == "" {
			return nil, app.InvalidInput("This file is empty.")
		}
		decoded, err := base64.StdEncoding.DecodeString(item.Data)
		if err != nil {
			return nil, app.InvalidInput("This attachment could not be read.")
		}
		out = append(out, app.ThreadAttachmentInput{
			Name: item.Name, MediaType: item.MediaType, Data: decoded,
		})
	}
	return out, nil
}
func decodeLimit(writer http.ResponseWriter, request *http.Request, output any, limit int64) bool {
	controller := http.NewResponseController(writer)
	_ = controller.SetReadDeadline(time.Now().Add(15 * time.Second))
	defer func() { _ = controller.SetReadDeadline(time.Time{}) }()
	request.Body = http.MaxBytesReader(writer, request.Body, limit)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(output); err != nil {
		writeError(writer, fmt.Errorf("%w: invalid JSON body", domain.ErrInvalid))
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(writer, fmt.Errorf("%w: request body must contain one JSON value", domain.ErrInvalid))
		return false
	}
	return true
}

func pagination(request *http.Request) (int, int, error) {
	offset := 0
	if raw := request.URL.Query().Get("cursor"); raw != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil {
			return 0, 0, fmt.Errorf("%w: invalid cursor", domain.ErrInvalid)
		}
		offset, err = strconv.Atoi(string(decoded))
		if err != nil || offset < 0 {
			return 0, 0, fmt.Errorf("%w: invalid cursor", domain.ErrInvalid)
		}
	}
	limit := 50
	if raw := request.URL.Query().Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 100 {
			return 0, 0, fmt.Errorf("%w: limit must be between 1 and 100", domain.ErrInvalid)
		}
	}
	return offset, limit, nil
}

func encodeCursor(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

func etag(version domain.ResourceVersion) string {
	return `"` + strconv.FormatInt(int64(version), 10) + `"`
}

func writeError(writer http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	code := "internal_error"
	message := "internal server error"
	switch {
	case errors.Is(err, domain.ErrInvalid):
		status, code, message = http.StatusBadRequest, "invalid_request", err.Error()
	case errors.Is(err, domain.ErrNotFound):
		status, code, message = http.StatusNotFound, "not_found", "resource not found"
	case errors.Is(err, domain.ErrHarnessUnresponsive):
		status, code, message = http.StatusConflict, "harness_unresponsive", err.Error()
	case errors.Is(err, domain.ErrConflict):
		status, code, message = http.StatusConflict, "conflict", err.Error()
	case errors.Is(err, domain.ErrCorrupt):
		status, code, message = http.StatusConflict, "artifact_corrupt", err.Error()
	case errors.Is(err, domain.ErrTranscriptCorrupt):
		status, code, message = http.StatusConflict, "transcript_corrupt", "encrypted transcript is corrupt"
	case errors.Is(err, domain.ErrKeyMismatch):
		status, code, message = http.StatusLocked, "transcript_locked", "transcript key is missing or does not match"
	case errors.Is(err, domain.ErrIllegalTransition):
		status, code, message = http.StatusUnprocessableEntity, "illegal_transition", err.Error()
	case errors.Is(err, domain.ErrWorkspaceNoRepository):
		status, code, message = http.StatusUnprocessableEntity, "no_repository", "this Capsule's workspace has no Git repository"
	case errors.Is(err, domain.ErrWorkspaceGit):
		status, code, message = http.StatusUnprocessableEntity, "git_failed", err.Error()
	case errors.Is(err, domain.ErrRepositoryAccess):
		status, code, message = http.StatusUnprocessableEntity, "repository_access", repositoryAccessMessage(err)
	case errors.Is(err, domain.ErrUnsupported):
		status, code, message = http.StatusUnprocessableEntity, "unsupported", err.Error()
	case errors.Is(err, domain.ErrForbidden):
		status, code, message = http.StatusForbidden, "forbidden", "an administrator has to do this"
	case errors.Is(err, domain.ErrResourceExhausted):
		status, code, message = http.StatusTooManyRequests, "capacity_exhausted", err.Error()
	}
	writeJSON(writer, status, errorEnvelope{
		Error: apiError{Code: code, Message: message},
	})
}

func repositoryAccessMessage(err error) string {
	var access *domain.RepositoryAccessError
	if errors.As(err, &access) {
		return access.Error()
	}
	return domain.RepositoryAccess.Message()
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}

type probeResponse struct {
	Status string `json:"status"`
}

type buildInfoJSON struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
}

type capabilitiesJSON struct {
	Build              buildInfoJSON               `json:"build"`
	ProviderVersion    string                      `json:"providerVersion"`
	Attach             bool                        `json:"attach"`
	Run                bool                        `json:"run"`
	Structured         bool                        `json:"structured"`
	StructuredProtocol string                      `json:"structuredProtocol,omitempty"`
	PTYFallback        bool                        `json:"ptyFallback"`
	Git                bool                        `json:"git"`
	Pause              bool                        `json:"pause"`
	Snapshot           bool                        `json:"snapshot"`
	Clone              bool                        `json:"clone"`
	Preview            bool                        `json:"preview"`
	Screen             bool                        `json:"screen"`
	Browse             bool                        `json:"browse"`
	Delivery           bool                        `json:"delivery"`
	UpgradeImage       bool                        `json:"upgradeImage,omitempty"`
	ResourceMetrics    bool                        `json:"resourceMetrics"`
	Isolation          string                      `json:"isolation"`
	Coordination       *coordinationCapabilityJSON `json:"coordination,omitempty"`
	HarnessImages      []harnessImageJSON          `json:"harnessImages,omitempty"`
}

type createRequest struct {
	Setup        string    `json:"setup,omitempty"`
	Name         string    `json:"name"`
	Harness      string    `json:"harness,omitempty"`
	MCPServerIDs *[]string `json:"mcpServerIds,omitempty"`
	ServiceNames *[]string `json:"serviceNames,omitempty"`
}

type createProjectRequest struct {
	Name                string             `json:"name"`
	RepositoryURL       string             `json:"repositoryUrl,omitempty"`
	Setup               []string           `json:"setup,omitempty"`
	ImageReference      string             `json:"imageReference,omitempty"`
	HarnessImages       []harnessImageJSON `json:"harnessImages,omitempty"`
	GitSecretName       string             `json:"gitSecretName,omitempty"`
	HarnessSecretNames  []string           `json:"harnessSecretNames,omitempty"`
	GitPushSecretName   string             `json:"gitPushSecretName,omitempty"`
	GitHubAPISecretName string             `json:"githubAPISecretName,omitempty"`
	CommitAuthorName    string             `json:"commitAuthorName,omitempty"`
	CommitAuthorEmail   string             `json:"commitAuthorEmail,omitempty"`
	DefaultBaseBranch   string             `json:"defaultBaseBranch,omitempty"`
	RequiredIsolation   string             `json:"requiredIsolation,omitempty"`
}

type harnessImageJSON struct {
	Name           string `json:"name"`
	ImageReference string `json:"imageReference"`
	// InteractionModes is read-only catalog metadata. Requests may echo a
	// catalog entry, so it is accepted there and ignored.
	InteractionModes []string `json:"interactionModes,omitempty"`
}

type patchProjectRequest struct {
	ExpectedResourceVersion int64              `json:"expectedResourceVersion"`
	HarnessImages           []harnessImageJSON `json:"harnessImages"`
}

type createDeliveryRequest struct {
	Action                  string `json:"action"`
	Approved                bool   `json:"approved"`
	ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
	ExpectedHead            string `json:"expectedHead"`
	ExpectedTree            string `json:"expectedTree"`
	RemoteBranch            string `json:"remoteBranch"`
	CommitMessage           string `json:"commitMessage,omitempty"`
	PullRequestTitle        string `json:"pullRequestTitle,omitempty"`
	PullRequestBody         string `json:"pullRequestBody,omitempty"`
	BaseBranch              string `json:"baseBranch,omitempty"`
}

type approveDeliveryRequest struct {
	ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
	ExpectedCapsuleVersion  int64  `json:"expectedCapsuleVersion"`
	ExpectedHead            string `json:"expectedHead"`
	ExpectedTree            string `json:"expectedTree"`
	RemoteBranch            string `json:"remoteBranch,omitempty"`
	CommitMessage           string `json:"commitMessage,omitempty"`
	PullRequestTitle        string `json:"pullRequestTitle,omitempty"`
	PullRequestBody         string `json:"pullRequestBody,omitempty"`
	BaseBranch              string `json:"baseBranch,omitempty"`
}

type rejectDeliveryRequest struct {
	ExpectedResourceVersion int64 `json:"expectedResourceVersion"`
}

type putSecretRequest struct {
	Purpose                 string `json:"purpose"`
	Value                   string `json:"value,omitempty"`
	Username                string `json:"username,omitempty"`
	Password                string `json:"password,omitempty"`
	ExpectedResourceVersion int64  `json:"expectedResourceVersion,omitempty"`
}

type deleteSecretRequest struct {
	ExpectedResourceVersion int64 `json:"expectedResourceVersion"`
}

type lifecycleRequest struct {
	ExpectedResourceVersion int64 `json:"expectedResourceVersion"`
	// Force stops active sessions, then deletes. It does not wait on a harness
	// that never answers.
	Force bool `json:"force,omitempty"`
}

type renameCapsuleRequest struct {
	Name                    string `json:"name"`
	ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
}

type captureMomentRequest struct {
	Name                    string `json:"name"`
	ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
}

type rewindRequest struct {
	MomentID string `json:"momentId"`
	Name     string `json:"name"`
}

type startRunRequest struct {
	Harness string `json:"harness"`
	Prompt  string `json:"prompt"`
	Columns uint16 `json:"columns,omitempty"`
	Rows    uint16 `json:"rows,omitempty"`
}

type createThreadRequest struct {
	Harness             string `json:"harness"`
	FirstMessage        string `json:"firstMessage,omitempty"`
	Start               bool   `json:"start,omitempty"`
	IncludeProjectNotes *bool  `json:"includeProjectNotes,omitempty"`
}

type createProjectThreadRequest struct {
	Name                string                  `json:"name,omitempty"`
	Harness             string                  `json:"harness"`
	Prompt              string                  `json:"prompt"`
	Coordination        *coordinationPolicyJSON `json:"coordination,omitempty"`
	IncludeProjectNotes *bool                   `json:"includeProjectNotes,omitempty"`
	MCPServerIDs        *[]string               `json:"mcpServerIds,omitempty"`
	ServiceNames        *[]string               `json:"serviceNames,omitempty"`
}

type harnessProfileJSON struct {
	Name        string `json:"name"`
	Structured  bool   `json:"structured"`
	AdapterKind string `json:"adapterKind,omitempty"`
	Protocol    string `json:"protocol,omitempty"`
	PTY         bool   `json:"pty"`
}

type deleteThreadRequest struct {
	ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
	Confirmation            string `json:"confirmation"`
}

type sendThreadMessageRequest struct {
	ExpectedResourceVersion int64                     `json:"expectedResourceVersion"`
	Content                 string                    `json:"content"`
	Delivery                string                    `json:"delivery,omitempty"`
	Attachments             []threadAttachmentRequest `json:"attachments,omitempty"`
}

type threadAttachmentRequest struct {
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
	Data      string `json:"data"`
}

type threadResponseRequest struct {
	ExpectedResourceVersion int64   `json:"expectedResourceVersion"`
	ResponseTo              string  `json:"responseTo"`
	Choice                  *string `json:"choice,omitempty"`
	Input                   *string `json:"input,omitempty"`
}

type threadModelRequest struct {
	ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
	Model                   string `json:"model"`
}

type threadEffortRequest struct {
	ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
	Effort                  string `json:"effort"`
}

type projectJSON struct {
	ID                  string             `json:"id"`
	Name                string             `json:"name"`
	RepositoryURL       string             `json:"repositoryUrl,omitempty"`
	Setup               []string           `json:"setup,omitempty"`
	ImageReference      string             `json:"imageReference,omitempty"`
	HarnessImages       []harnessImageJSON `json:"harnessImages,omitempty"`
	GitSecretName       string             `json:"gitSecretName,omitempty"`
	HarnessSecretNames  []string           `json:"harnessSecretNames,omitempty"`
	GitPushSecretName   string             `json:"gitPushSecretName,omitempty"`
	GitHubAPISecretName string             `json:"githubAPISecretName,omitempty"`
	CommitAuthorName    string             `json:"commitAuthorName,omitempty"`
	CommitAuthorEmail   string             `json:"commitAuthorEmail,omitempty"`
	DefaultBaseBranch   string             `json:"defaultBaseBranch,omitempty"`
	RequiredIsolation   string             `json:"requiredIsolation,omitempty"`
	LazyNpxMCP          bool               `json:"lazyNpxMcp"`
	State               string             `json:"state,omitempty"`
	Failure             string             `json:"failure,omitempty"`
	CreatedAt           string             `json:"createdAt"`
	UpdatedAt           string             `json:"updatedAt"`
	ResourceVersion     int64              `json:"resourceVersion"`
}

type secretJSON struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Purpose         string `json:"purpose"`
	CreatedAt       string `json:"createdAt"`
	UpdatedAt       string `json:"updatedAt"`
	ResourceVersion int64  `json:"resourceVersion"`
}

type secretPageJSON struct {
	Items      []secretJSON `json:"items"`
	NextCursor string       `json:"nextCursor,omitempty"`
}

type capsuleJSON struct {
	Preparation         *domain.PreparationProgress  `json:"preparation,omitempty"`
	Startup             *domain.StartupProgress      `json:"startup,omitempty"`
	FailureCode         domain.PullFailureCode       `json:"failureCode,omitempty"`
	ID                  string                       `json:"id"`
	ProjectID           string                       `json:"projectId"`
	TimelineID          string                       `json:"timelineId"`
	OriginMomentID      string                       `json:"originMomentId,omitempty"`
	Name                string                       `json:"name"`
	Harness             string                       `json:"harness,omitempty"`
	ImageReference      string                       `json:"imageReference,omitempty"`
	State               string                       `json:"state"`
	DesiredState        string                       `json:"desiredState"`
	Failure             string                       `json:"failure,omitempty"`
	RestoreComplete     bool                         `json:"restoreComplete"`
	Maintenance         string                       `json:"maintenance,omitempty"`
	Role                string                       `json:"role,omitempty"`
	LeadThreadID        string                       `json:"leadThreadId,omitempty"`
	LinkID              string                       `json:"linkId,omitempty"`
	PromotedAt          string                       `json:"promotedAt,omitempty"`
	ExpiresAt           string                       `json:"expiresAt,omitempty"`
	PinnedHarnessSetups []pinnedHarnessSetupJSON     `json:"pinnedHarnessSetups,omitempty"`
	Checks              *app.ChecksSummaryView       `json:"checks,omitempty"`
	Routine             *app.CapsuleRoutineView      `json:"routine,omitempty"`
	GitHubAccess        *app.CapsuleGitHubAccessView `json:"githubAccess,omitempty"`
	CreatedAt           string                       `json:"createdAt"`
	UpdatedAt           string                       `json:"updatedAt"`
	ResourceVersion     int64                        `json:"resourceVersion"`
}

type momentJSON struct {
	ID               string `json:"id"`
	ProjectID        string `json:"projectId"`
	CapsuleID        string `json:"capsuleId"`
	TimelineID       string `json:"timelineId"`
	ParentMomentID   string `json:"parentMomentId,omitempty"`
	Name             string `json:"name"`
	ArchiveSHA256    string `json:"archiveSha256"`
	ArchiveSize      int64  `json:"archiveSize"`
	ManifestSHA256   string `json:"manifestSha256"`
	ImageDigest      string `json:"imageDigest"`
	ProjectSetupHash string `json:"projectSetupHash"`
	GitBranch        string `json:"gitBranch,omitempty"`
	GitHEAD          string `json:"gitHead,omitempty"`
	GitDirtySummary  string `json:"gitDirtySummary,omitempty"`
	CreatedAt        string `json:"createdAt"`
	Final            bool   `json:"final"`
}

type momentPageJSON struct {
	Items      []momentJSON `json:"items"`
	NextCursor string       `json:"nextCursor,omitempty"`
}

type timelineJSON struct {
	ID                 string `json:"id"`
	ProjectID          string `json:"projectId"`
	CapsuleID          string `json:"capsuleId"`
	ForkedFromMomentID string `json:"forkedFromMomentId,omitempty"`
	Reason             string `json:"reason"`
	CreatedAt          string `json:"createdAt"`
}

type timelineViewJSON struct {
	Timeline timelineJSON   `json:"timeline"`
	Ancestry []timelineJSON `json:"ancestry"`
}

type descendantJSON struct {
	Capsule  capsuleJSON  `json:"capsule"`
	Timeline timelineJSON `json:"timeline"`
	Reason   string       `json:"reason"`
}

type sealJSON struct {
	Capsule capsuleJSON `json:"capsule"`
	Moment  momentJSON  `json:"moment"`
}

type projectPageJSON struct {
	Items      []projectJSON `json:"items"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

type capsulePageJSON struct {
	Items      []capsuleJSON `json:"items"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

type runJSON struct {
	ID              string `json:"id"`
	CapsuleID       string `json:"capsuleId"`
	Harness         string `json:"harness"`
	State           string `json:"state"`
	ExitStatus      *int   `json:"exitStatus,omitempty"`
	Failure         string `json:"failure,omitempty"`
	CreatedAt       string `json:"createdAt"`
	StartedAt       string `json:"startedAt,omitempty"`
	FinishedAt      string `json:"finishedAt,omitempty"`
	UpdatedAt       string `json:"updatedAt"`
	ResourceVersion int64  `json:"resourceVersion"`
}

type runPageJSON struct {
	Items      []runJSON `json:"items"`
	NextCursor string    `json:"nextCursor,omitempty"`
}

type threadJSON struct {
	ID                  string              `json:"id"`
	CapsuleID           string              `json:"capsuleId"`
	State               string              `json:"state"`
	Harness             string              `json:"harness"`
	CurrentRunID        string              `json:"currentRunId,omitempty"`
	CurrentRunState     string              `json:"currentRunState,omitempty"`
	Awaiting            *threadAwaitingJSON `json:"awaiting,omitempty"`
	Turn                string              `json:"turn,omitempty"`
	ContextUsage        *threadContextJSON  `json:"contextUsage,omitempty"`
	Protocol            string              `json:"protocol,omitempty"`
	StructuredSupported bool                `json:"structuredSupported"`
	CoordinationGrantID string              `json:"coordinationGrantId,omitempty"`
	ParentThreadID      string              `json:"parentThreadId,omitempty"`
	RootThreadID        string              `json:"rootThreadId,omitempty"`
	LinkID              string              `json:"linkId,omitempty"`
	Depth               *int                `json:"depth,omitempty"`
	EncryptedAtRest     bool                `json:"encryptedAtRest"`
	MessageCount        int64               `json:"messageCount"`
	EncryptedBytes      int64               `json:"encryptedBytes"`
	CreatedAt           string              `json:"createdAt"`
	UpdatedAt           string              `json:"updatedAt"`
	DeletedAt           string              `json:"deletedAt,omitempty"`
	PinnedAt            string              `json:"pinnedAt,omitempty"`
	ResourceVersion     int64               `json:"resourceVersion"`
}

// threadContextJSON is the context fill the live session last reported:
// counts only, held in memory and never persisted.
type threadContextJSON struct {
	Tokens int64 `json:"tokens"`
	Window int64 `json:"window"`
}

type threadAwaitingJSON struct {
	Kind  string `json:"kind"`
	Since string `json:"since"`
}

type projectThreadIntentJSON struct {
	ID              string      `json:"id"`
	ProjectID       string      `json:"projectId"`
	CapsuleID       string      `json:"capsuleId"`
	CapsuleName     string      `json:"capsuleName"`
	ThreadID        string      `json:"threadId"`
	RunID           string      `json:"runId"`
	MessageID       string      `json:"messageId"`
	Harness         string      `json:"harness"`
	State           string      `json:"state"`
	FailureCode     string      `json:"failureCode,omitempty"`
	FailureMessage  string      `json:"failureMessage,omitempty"`
	Thread          *threadJSON `json:"thread,omitempty"`
	CurrentRun      *runJSON    `json:"currentRun,omitempty"`
	CreatedAt       string      `json:"createdAt"`
	UpdatedAt       string      `json:"updatedAt"`
	ResourceVersion int64       `json:"resourceVersion"`
}

type threadPageJSON struct {
	Items      []threadJSON `json:"items"`
	NextCursor string       `json:"nextCursor,omitempty"`
}

type threadMutationJSON struct {
	Thread     threadJSON `json:"thread"`
	CurrentRun *runJSON   `json:"currentRun,omitempty"`
	MessageID  string     `json:"messageId,omitempty"`
}

type runEventJSON struct {
	Sequence  int64           `json:"sequence"`
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Metadata  json.RawMessage `json:"metadata,omitempty"`
}

type runEventPageJSON struct {
	Items      []runEventJSON `json:"items"`
	NextCursor int64          `json:"nextCursor"`
	More       bool           `json:"more"`
}

type gitJSON struct {
	Content   string `json:"content"`
	Truncated bool   `json:"truncated"`
}

type workspaceFileEntryJSON struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	Size       int64  `json:"size"`
	Executable bool   `json:"executable"`
}

type workspaceFilePageJSON struct {
	Path      string                   `json:"path,omitempty"`
	Items     []workspaceFileEntryJSON `json:"items"`
	NextAfter string                   `json:"nextAfter,omitempty"`
}

type workspaceFileJSON struct {
	Path       string `json:"path"`
	Content    []byte `json:"content"`
	Size       int64  `json:"size"`
	Executable bool   `json:"executable"`
}

type deliveryInspectionJSON struct {
	CapsuleResourceVersion int64  `json:"capsuleResourceVersion"`
	HEAD                   string `json:"head"`
	Branch                 string `json:"branch,omitempty"`
	Dirty                  bool   `json:"dirty"`
	OriginURL              string `json:"originUrl,omitempty"`
	DefaultBranch          string `json:"defaultBranch,omitempty"`
	Tree                   string `json:"tree"`
	AheadCount             int    `json:"aheadCount"`
	UnpushedCount          int    `json:"unpushedCount"`
	HasDeliverableChanges  bool   `json:"hasDeliverableChanges"`
}

type deliveryJSON struct {
	ID                      string `json:"id"`
	CapsuleID               string `json:"capsuleId"`
	ProjectID               string `json:"projectId"`
	State                   string `json:"state"`
	Action                  string `json:"action"`
	ProposedBy              string `json:"proposedBy"`
	Approved                bool   `json:"approved"`
	ApprovedAt              string `json:"approvedAt,omitempty"`
	ExpectedResourceVersion int64  `json:"expectedResourceVersion,omitempty"`
	ExpectedHead            string `json:"expectedHead,omitempty"`
	ExpectedTree            string `json:"expectedTree,omitempty"`
	RemoteBranch            string `json:"remoteBranch"`
	DestinationRef          string `json:"destinationRef"`
	BaseBranch              string `json:"baseBranch,omitempty"`
	CommitMessage           string `json:"commitMessage,omitempty"`
	PullRequestTitle        string `json:"pullRequestTitle,omitempty"`
	PullRequestBody         string `json:"pullRequestBody,omitempty"`
	ResultCommitSHA         string `json:"resultCommitSha,omitempty"`
	ResultPullRequestURL    string `json:"resultPullRequestUrl,omitempty"`
	ResultPullRequestNumber int64  `json:"resultPullRequestNumber,omitempty"`
	Failure                 string `json:"failure,omitempty"`
	CreatedAt               string `json:"createdAt"`
	UpdatedAt               string `json:"updatedAt"`
	ResourceVersion         int64  `json:"resourceVersion"`
}

type deliveryPageJSON struct {
	Items      []deliveryJSON `json:"items"`
	NextCursor string         `json:"nextCursor,omitempty"`
}

type attachTicketJSON struct {
	Ticket        string `json:"ticket"`
	ExpiresAt     string `json:"expiresAt"`
	WebSocketPath string `json:"webSocketPath"`
}

type previewPortJSON struct {
	Port uint16 `json:"port"`
}

type previewPortPageJSON struct {
	Items []previewPortJSON `json:"items"`
}

type previewTicketJSON struct {
	URL         string `json:"url"`
	ExpiresAt   string `json:"expiresAt"`
	ReusePolicy string `json:"reusePolicy"`
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type errorEnvelope struct {
	Error apiError `json:"error"`
}

func projectStateJSON(state domain.ProjectState) string {
	if state == "" {
		return string(domain.ProjectActive)
	}
	return string(state)
}

func projectResponse(project domain.Project) projectJSON {
	return projectJSON{
		ID:                  string(project.ID),
		Name:                project.Name,
		RepositoryURL:       project.RepositoryURL,
		Setup:               project.Setup,
		ImageReference:      project.ImageReference,
		HarnessImages:       harnessImagesToJSON(project.HarnessImages),
		GitSecretName:       project.GitSecretName,
		HarnessSecretNames:  project.HarnessSecretNames,
		GitPushSecretName:   project.GitPushSecretName,
		GitHubAPISecretName: project.GitHubAPISecretName,
		CommitAuthorName:    project.CommitAuthorName,
		CommitAuthorEmail:   project.CommitAuthorEmail,
		DefaultBaseBranch:   project.DefaultBaseBranch,
		RequiredIsolation:   string(project.RequiredIsolation),
		LazyNpxMCP:          project.LazyNpxMCP,
		State:               projectStateJSON(project.State),
		Failure:             project.Failure,
		CreatedAt:           project.CreatedAt.UTC().Format(time.RFC3339Nano),
		UpdatedAt:           project.UpdatedAt.UTC().Format(time.RFC3339Nano),
		ResourceVersion:     int64(project.ResourceVersion),
	}
}

func deliveryResponse(delivery domain.Delivery) deliveryJSON {
	return deliveryJSON{
		ID: string(delivery.ID), CapsuleID: string(delivery.CapsuleID),
		ProjectID: string(delivery.ProjectID), State: string(delivery.State),
		Action: string(delivery.Action), ProposedBy: string(delivery.ProposedBy),
		Approved: delivery.Approved, ApprovedAt: formatOptionalTime(delivery.ApprovedAt),
		ExpectedResourceVersion: int64(delivery.ExpectedCapsuleVersion),
		ExpectedHead:            delivery.ExpectedHEAD, ExpectedTree: delivery.ExpectedTree,
		RemoteBranch: delivery.RemoteBranch, DestinationRef: delivery.DestinationRef,
		BaseBranch: delivery.BaseBranch, CommitMessage: delivery.CommitMessage,
		PullRequestTitle: delivery.PullRequestTitle, PullRequestBody: delivery.PullRequestBody,
		ResultCommitSHA:         delivery.ResultCommitSHA,
		ResultPullRequestURL:    delivery.ResultPullRequestURL,
		ResultPullRequestNumber: delivery.ResultPullRequestNumber,
		Failure:                 delivery.Failure, CreatedAt: delivery.CreatedAt.UTC().Format(time.RFC3339Nano),
		UpdatedAt:       delivery.UpdatedAt.UTC().Format(time.RFC3339Nano),
		ResourceVersion: int64(delivery.ResourceVersion),
	}
}

func secretResponse(secret domain.Secret) secretJSON {
	return secretJSON{
		ID: string(secret.ID), Name: secret.Name, Purpose: string(secret.Purpose),
		CreatedAt:       secret.CreatedAt.UTC().Format(time.RFC3339Nano),
		UpdatedAt:       secret.UpdatedAt.UTC().Format(time.RFC3339Nano),
		ResourceVersion: int64(secret.ResourceVersion),
	}
}

type pinnedHarnessSetupJSON struct {
	Harness   string `json:"harness"`
	SetupID   string `json:"setupId"`
	Name      string `json:"name"`
	Revision  string `json:"revision"`
	RevisedAt string `json:"revisedAt"`
}

func capsuleResponse(capsule domain.Capsule, pins []domain.PinnedHarnessSetup) capsuleJSON {
	item := capsuleJSON{
		Preparation:     capsule.Preparation,
		Startup:         capsule.Startup,
		FailureCode:     capsule.FailureCode,
		ID:              string(capsule.ID),
		ProjectID:       string(capsule.ProjectID),
		TimelineID:      string(capsule.TimelineID),
		OriginMomentID:  string(capsule.OriginMomentID),
		Name:            capsule.Name,
		Harness:         capsule.LauncherHarness,
		ImageReference:  capsule.ImageReference,
		State:           string(capsule.State),
		DesiredState:    string(capsule.DesiredState),
		Failure:         capsule.Failure,
		RestoreComplete: capsule.RestoreComplete,
		Maintenance:     capsule.Maintenance,
		Role:            string(capsule.Role),
		LeadThreadID:    string(capsule.LeadThreadID),
		LinkID:          string(capsule.LinkID),
		PromotedAt:      formatOptionalTime(capsule.PromotedAt),
		ExpiresAt:       formatOptionalTime(capsule.ExpiresAt),
		CreatedAt:       capsule.CreatedAt.UTC().Format(time.RFC3339Nano),
		UpdatedAt:       capsule.UpdatedAt.UTC().Format(time.RFC3339Nano),
		ResourceVersion: int64(capsule.ResourceVersion),
	}
	if len(pins) == 0 {
		return item
	}
	item.PinnedHarnessSetups = make([]pinnedHarnessSetupJSON, len(pins))
	for i, pin := range pins {
		item.PinnedHarnessSetups[i] = pinnedHarnessSetupJSON{
			Harness: pin.Harness, SetupID: pin.SetupID, Name: pin.Name, Revision: pin.Revision,
			RevisedAt: pin.RevisedAt.UTC().Format(time.RFC3339Nano),
		}
	}
	return item
}

func momentResponse(moment domain.Moment) momentJSON {
	return momentJSON{
		ID: string(moment.ID), ProjectID: string(moment.ProjectID),
		CapsuleID: string(moment.CapsuleID), TimelineID: string(moment.TimelineID),
		ParentMomentID: string(moment.ParentMomentID), Name: moment.Name,
		ArchiveSHA256: moment.ArchiveSHA256, ArchiveSize: moment.ArchiveSize,
		ManifestSHA256: moment.ManifestSHA256, ImageDigest: moment.ImageDigest,
		ProjectSetupHash: moment.ProjectSetupHash, GitBranch: moment.GitBranch,
		GitHEAD: moment.GitHEAD, GitDirtySummary: moment.GitDirtySummary,
		CreatedAt: moment.CreatedAt.UTC().Format(time.RFC3339Nano), Final: moment.Final,
	}
}

func timelineResponse(timeline domain.Timeline) timelineJSON {
	return timelineJSON{
		ID: string(timeline.ID), ProjectID: string(timeline.ProjectID),
		CapsuleID:          string(timeline.CapsuleID),
		ForkedFromMomentID: string(timeline.ForkedFromMomentID),
		Reason:             string(timeline.Reason), CreatedAt: timeline.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func runResponse(run domain.Run) runJSON {
	result := runJSON{
		ID: string(run.ID), CapsuleID: string(run.CapsuleID), Harness: run.Harness,
		State: string(run.State), Failure: run.Failure,
		CreatedAt:       run.CreatedAt.UTC().Format(time.RFC3339Nano),
		UpdatedAt:       run.UpdatedAt.UTC().Format(time.RFC3339Nano),
		ResourceVersion: int64(run.ResourceVersion),
	}
	if run.HasExitStatus {
		result.ExitStatus = &run.ExitStatus
	}
	if !run.StartedAt.IsZero() {
		result.StartedAt = run.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	if !run.FinishedAt.IsZero() {
		result.FinishedAt = run.FinishedAt.UTC().Format(time.RFC3339Nano)
	}
	return result
}

func (s *Server) threadResponse(ctx context.Context, thread domain.Thread) threadJSON {
	return s.threadResponsePreloaded(ctx, thread, nil, nil)
}

func (s *Server) threadResponsePreloaded(
	ctx context.Context,
	thread domain.Thread,
	preloadedRun *domain.Run,
	preloadedAttention *app.ThreadAttention,
) threadJSON {
	result := threadJSON{
		ID: string(thread.ID), CapsuleID: string(thread.CapsuleID), State: string(thread.State),
		Harness: thread.AdapterID, CurrentRunID: string(thread.CurrentRunID),
		StructuredSupported: s.capabilities.Structured,
		EncryptedAtRest:     true, MessageCount: thread.MessageCount,
		EncryptedBytes:  thread.EncryptedBytes,
		CreatedAt:       thread.CreatedAt.UTC().Format(time.RFC3339Nano),
		UpdatedAt:       thread.UpdatedAt.UTC().Format(time.RFC3339Nano),
		ResourceVersion: int64(thread.ResourceVersion),
	}
	if s.capabilities.Structured {
		result.Protocol = "meridian.adapter.v1"
	}
	if !thread.DeletedAt.IsZero() {
		result.DeletedAt = thread.DeletedAt.UTC().Format(time.RFC3339Nano)
	}
	if !thread.PinnedAt.IsZero() {
		result.PinnedAt = thread.PinnedAt.UTC().Format(time.RFC3339Nano)
	}
	if position, err := s.service.ThreadCoordinationOf(ctx, thread.ID); err == nil && position.RootThreadID != "" {
		depth := position.Depth
		result.CoordinationGrantID = string(position.GrantID)
		result.ParentThreadID, result.LinkID = string(position.ParentThreadID), string(position.LinkID)
		result.RootThreadID, result.Depth = string(position.RootThreadID), &depth
	}
	if thread.CurrentRunID != "" {
		if preloadedRun != nil && preloadedRun.ID == thread.CurrentRunID {
			result.CurrentRunState = string(preloadedRun.State)
		} else if run, err := s.service.GetRunStored(ctx, thread.CurrentRunID); err == nil {
			result.CurrentRunState = string(run.State)
		}
		var attention app.ThreadAttention
		hasAttention := false
		if preloadedAttention != nil {
			attention = *preloadedAttention
			hasAttention = true
		} else if loaded, err := s.service.ThreadAttention(ctx, thread); err == nil {
			attention = loaded
			hasAttention = true
		}
		if hasAttention {
			result.Turn = string(attention.Turn)
			if awaiting := attention.Awaiting; awaiting != nil {
				result.Awaiting = &threadAwaitingJSON{
					Kind:  string(awaiting.Kind),
					Since: awaiting.Since.UTC().Format(time.RFC3339Nano),
				}
			}
		}
		if usage, ok := s.service.ThreadContextUsage(ctx, thread); ok {
			result.ContextUsage = &threadContextJSON{Tokens: usage.Tokens, Window: usage.Window}
		}
	}
	return result
}

func (s *Server) threadMutationResponse(
	ctx context.Context,
	result app.ThreadMutationResult,
) threadMutationJSON {
	response := threadMutationJSON{
		Thread: s.threadResponse(ctx, result.Thread), MessageID: string(result.MessageID),
	}
	if result.Run != nil {
		run := runResponse(*result.Run)
		response.CurrentRun = &run
	}
	return response
}

func (s *Server) projectThreadIntentResponse(
	ctx context.Context,
	result app.ProjectThreadResult,
) projectThreadIntentJSON {
	intent := result.Intent
	response := projectThreadIntentJSON{
		ID: string(intent.ID), ProjectID: string(intent.ProjectID),
		CapsuleID: string(intent.CapsuleID), CapsuleName: intent.CapsuleName,
		ThreadID: string(intent.ThreadID), RunID: string(intent.RunID),
		MessageID: string(intent.MessageID), Harness: intent.Harness,
		State: string(intent.State), FailureCode: intent.FailureCode,
		FailureMessage:  intent.FailureMessage,
		CreatedAt:       intent.CreatedAt.UTC().Format(time.RFC3339Nano),
		UpdatedAt:       intent.UpdatedAt.UTC().Format(time.RFC3339Nano),
		ResourceVersion: int64(intent.ResourceVersion),
	}
	if result.Thread != nil {
		thread := s.threadResponse(ctx, *result.Thread)
		response.Thread = &thread
	}
	if result.Run != nil {
		run := runResponse(*result.Run)
		response.CurrentRun = &run
	}
	return response
}

func harnessImagesFromRequest(items []harnessImageJSON) []domain.HarnessImage {
	if len(items) == 0 {
		return nil
	}
	result := make([]domain.HarnessImage, 0, len(items))
	for _, item := range items {
		result = append(result, domain.HarnessImage{
			Name: item.Name, ImageReference: item.ImageReference,
		})
	}
	return result
}

func harnessPacksToJSON(items []domain.HarnessPack) []harnessImageJSON {
	if len(items) == 0 {
		return nil
	}
	result := make([]harnessImageJSON, 0, len(items))
	for _, item := range items {
		var modes []string
		for _, mode := range item.InteractionModes {
			modes = append(modes, string(mode))
		}
		result = append(result, harnessImageJSON{
			Name: item.Name, ImageReference: item.ImageReference, InteractionModes: modes,
		})
	}
	return result
}

func harnessImagesToJSON(items []domain.HarnessImage) []harnessImageJSON {
	if len(items) == 0 {
		return nil
	}
	result := make([]harnessImageJSON, 0, len(items))
	for _, item := range items {
		result = append(result, harnessImageJSON{
			Name: item.Name, ImageReference: item.ImageReference,
		})
	}
	return result
}
