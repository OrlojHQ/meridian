package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/principal"
)

func (s *Server) listMCPServers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	views, err := s.service.ListMCPServers(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]mcpServerJSON, 0, len(views))
	for _, view := range views {
		items = append(items, mcpJSON(view))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) createMCPServer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var input mcpServerWriteJSON
	if !decode(w, r, &input) {
		return
	}
	view, err := s.service.CreateMCPServer(r.Context(), input.model())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, mcpJSON(view))
}

func (s *Server) getMCPServer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	view, err := s.service.GetMCPServer(r.Context(), domain.MCPServerID(r.PathValue("serverId")))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mcpJSON(view))
}

func (s *Server) updateMCPServer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var input mcpServerWriteJSON
	if !decode(w, r, &input) {
		return
	}
	view, err := s.service.UpdateMCPServer(r.Context(), domain.MCPServerID(r.PathValue("serverId")), input.model())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mcpJSON(view))
}

func (s *Server) deleteMCPServer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var input struct {
		ExpectedResourceVersion int64 `json:"expectedResourceVersion"`
	}
	if !decode(w, r, &input) {
		return
	}
	if err := s.service.DeleteMCPServer(r.Context(), domain.MCPServerID(r.PathValue("serverId")), domain.ResourceVersion(input.ExpectedResourceVersion)); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) probeMCPServer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var input struct {
		RefreshDigest           bool  `json:"refreshDigest"`
		ExpectedResourceVersion int64 `json:"expectedResourceVersion"`
	}
	if !decode(w, r, &input) {
		return
	}
	view, err := s.service.ProbeMCPServer(r.Context(), domain.MCPServerID(r.PathValue("serverId")), input.RefreshDigest, domain.ResourceVersion(input.ExpectedResourceVersion))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mcpJSON(view))
}

func (s *Server) stopMCPServer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if err := s.service.StopMCPServer(r.Context(), domain.MCPServerID(r.PathValue("serverId"))); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) stopAllMCPServers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if err := s.service.StopAllMCPServers(r.Context()); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) putProjectLazyNpx(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var input struct {
		Enabled                 bool  `json:"enabled"`
		ExpectedResourceVersion int64 `json:"expectedResourceVersion"`
	}
	if !decode(w, r, &input) {
		return
	}
	project, err := s.service.SetProjectLazyNpx(r.Context(), domain.ProjectID(r.PathValue("projectId")), input.Enabled, domain.ResourceVersion(input.ExpectedResourceVersion))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, projectResponse(project))
}

func (s *Server) listProjectMCPServers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	items, err := s.service.ListProjectMCPServers(r.Context(), domain.ProjectID(r.PathValue("projectId")))
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]projectMCPJSON, 0, len(items))
	for _, item := range items {
		out = append(out, projectMCPJSON{ServerID: string(item.MCPServerID), PolicyOverrides: policiesJSON(item.PolicyOverrides)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

func (s *Server) putProjectMCPServers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var input struct {
		Items []projectMCPJSON `json:"items"`
	}
	if !decode(w, r, &input) {
		return
	}
	servers := make([]domain.ProjectMCPServer, 0, len(input.Items))
	for _, item := range input.Items {
		servers = append(servers, domain.ProjectMCPServer{
			MCPServerID: domain.MCPServerID(item.ServerID), PolicyOverrides: policiesModel(item.PolicyOverrides),
		})
	}
	if err := s.service.SetProjectMCPServers(r.Context(), domain.ProjectID(r.PathValue("projectId")), servers); err != nil {
		writeError(w, err)
		return
	}
	s.listProjectMCPServers(w, r)
}

func (s *Server) streamMCPServers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	caller, ok := principal.From(r.Context())
	if !ok || caller.UserID() == "" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	gateway := s.service.MCPGateway()
	if gateway == nil {
		writeError(w, domain.ErrUnsupported)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming is unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	events, cancel := gateway.Broker().Subscribe()
	defer cancel()
	for {
		select {
		case <-r.Context().Done():
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			if event.Owner != caller.UserID() {
				continue
			}
			payload, err := json.Marshal(map[string]any{
				"serverId": string(event.ServerID), "name": event.Name,
				"capsuleId": string(event.CapsuleID),
				"status":    string(event.State), "message": event.Message,
				"expiresAt": formatOptionalTime(event.ExpiresAt),
			})
			if err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "event: status\ndata: %s\n\n", payload); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

type mcpServerJSON struct {
	ID                 string            `json:"id"`
	Name               string            `json:"name"`
	Image              string            `json:"image"`
	ResolvedImage      string            `json:"resolvedImage"`
	Command            []string          `json:"command"`
	Args               []string          `json:"args"`
	IdleTimeoutSeconds int               `json:"idleTimeoutSeconds"`
	EnvKeys            []string          `json:"envKeys"`
	FilePaths          []string          `json:"filePaths"`
	Tools              []mcpToolJSON     `json:"tools"`
	ToolPolicies       map[string]string `json:"toolPolicies"`
	Projects           []string          `json:"projects"`
	Status             string            `json:"status"`
	ExpiresAt          string            `json:"expiresAt,omitempty"`
	CatalogProbedAt    string            `json:"catalogProbedAt,omitempty"`
	OAuthStatus        string            `json:"oauthStatus"`
	OAuthInjection     string            `json:"oauthInjection,omitempty"`
	OAuthClientID      string            `json:"oauthClientId,omitempty"`
	ResourceVersion    int64             `json:"resourceVersion"`
	CreatedAt          time.Time         `json:"createdAt"`
	UpdatedAt          time.Time         `json:"updatedAt"`
}

type mcpToolJSON struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

type mcpServerWriteJSON struct {
	Name                    string            `json:"name"`
	Image                   string            `json:"image"`
	Command                 []string          `json:"command"`
	Args                    []string          `json:"args"`
	IdleTimeoutSeconds      *int              `json:"idleTimeoutSeconds"`
	Env                     map[string]string `json:"env"`
	Files                   map[string]string `json:"files"`
	ToolPolicies            map[string]string `json:"toolPolicies"`
	ReplaceEnv              bool              `json:"replaceEnv"`
	ReplaceFiles            bool              `json:"replaceFiles"`
	ExpectedResourceVersion int64             `json:"expectedResourceVersion"`
}

func (input mcpServerWriteJSON) model() app.MCPServerInput {
	files := map[string][]byte{}
	for path, content := range input.Files {
		files[path] = []byte(content)
	}
	idle := time.Duration(-1)
	if input.IdleTimeoutSeconds != nil {
		idle = time.Duration(*input.IdleTimeoutSeconds) * time.Second
	}
	var policies map[string]domain.MCPToolPolicy
	if input.ToolPolicies != nil {
		policies = policiesModel(input.ToolPolicies)
	}
	return app.MCPServerInput{
		Name: input.Name, Image: input.Image, Command: input.Command, Args: input.Args,
		IdleTimeout: idle, Env: input.Env, Files: files, ToolPolicies: policies,
		ReplaceEnv: input.ReplaceEnv, ReplaceFiles: input.ReplaceFiles,
		ExpectedVersion: domain.ResourceVersion(input.ExpectedResourceVersion),
	}
}

type projectMCPJSON struct {
	ServerID        string            `json:"serverId"`
	PolicyOverrides map[string]string `json:"policyOverrides,omitempty"`
}

func mcpJSON(view app.MCPServerView) mcpServerJSON {
	server := view.Server
	tools := make([]mcpToolJSON, 0, len(server.Catalog.Tools))
	for _, tool := range server.Catalog.Tools {
		tools = append(tools, mcpToolJSON{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema})
	}
	projects := make([]string, 0, len(view.Projects))
	for _, id := range view.Projects {
		projects = append(projects, string(id))
	}
	if view.EnvKeys == nil {
		view.EnvKeys = []string{}
	}
	if view.FilePaths == nil {
		view.FilePaths = []string{}
	}
	item := mcpServerJSON{
		ID: string(server.ID), Name: server.Name, Image: server.Image, ResolvedImage: server.ResolvedImage,
		Command: nonNil(server.Command), Args: nonNil(server.Args),
		IdleTimeoutSeconds: int(server.IdleTimeout / time.Second),
		EnvKeys:            view.EnvKeys, FilePaths: view.FilePaths, Tools: tools,
		ToolPolicies: policiesJSON(server.ToolPolicies), Projects: projects,
		Status: string(view.Status), ResourceVersion: int64(server.ResourceVersion),
		CreatedAt: server.CreatedAt, UpdatedAt: server.UpdatedAt,
		OAuthStatus: oauthStatusJSON(server.OAuthStatus), OAuthInjection: server.OAuthInjection,
		OAuthClientID: server.OAuthClientID,
	}
	if !server.CatalogProbedAt.IsZero() {
		item.CatalogProbedAt = server.CatalogProbedAt.UTC().Format(time.RFC3339Nano)
	}
	if !view.ExpiresAt.IsZero() {
		item.ExpiresAt = view.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	return item
}

func oauthStatusJSON(status string) string {
	if status == "" {
		return "disconnected"
	}
	return status
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func policiesJSON(policies map[string]domain.MCPToolPolicy) map[string]string {
	out := map[string]string{}
	for name, policy := range policies {
		out[name] = string(policy)
	}
	return out
}

func policiesModel(policies map[string]string) map[string]domain.MCPToolPolicy {
	out := map[string]domain.MCPToolPolicy{}
	for name, policy := range policies {
		out[name] = domain.MCPToolPolicy(policy)
	}
	return out
}
