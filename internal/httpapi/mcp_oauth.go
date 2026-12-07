package httpapi

import (
	"net/http"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
)

func (s *Server) beginMCPOAuth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var body struct {
		AuthorizeURL            string `json:"authorizeUrl"`
		TokenURL                string `json:"tokenUrl"`
		ClientID                string `json:"clientId"`
		Scopes                  string `json:"scopes"`
		Mode                    string `json:"mode"`
		Target                  string `json:"target"`
		ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
	}
	if !decode(w, r, &body) {
		return
	}
	started, err := s.service.BeginMCPOAuth(r.Context(), domain.MCPServerID(r.PathValue("serverId")), r.Host, r.TLS != nil, app.MCPOAuthInput{
		AuthorizeURL: body.AuthorizeURL, TokenURL: body.TokenURL, ClientID: body.ClientID, Scopes: body.Scopes,
		Mode: body.Mode, Target: body.Target, ExpectedVersion: domain.ResourceVersion(body.ExpectedResourceVersion),
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"loginId": started.LoginID, "authorizeUrl": started.AuthorizeURL,
		"expiresAt": started.ExpiresAt, "manual": started.Manual,
	})
}

func (s *Server) completeMCPOAuth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var body struct {
		LoginID string `json:"loginId"`
		Code    string `json:"code"`
	}
	if !decode(w, r, &body) {
		return
	}
	view, err := s.service.CompleteMCPOAuth(r.Context(), domain.MCPServerID(r.PathValue("serverId")), body.LoginID, body.Code)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mcpJSON(view))
}

func (s *Server) disconnectMCPOAuth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var body struct {
		ExpectedResourceVersion int64 `json:"expectedResourceVersion"`
	}
	if !decode(w, r, &body) {
		return
	}
	view, err := s.service.DisconnectMCPOAuth(r.Context(), domain.MCPServerID(r.PathValue("serverId")), domain.ResourceVersion(body.ExpectedResourceVersion))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mcpJSON(view))
}

func (s *Server) mcpOAuthCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// The page is fixed. It does not echo the code, the state, or a token.
	result := "ok"
	if err := s.service.FinishMCPOAuthCallback(r.Context(), r.URL.Query().Get("state"), r.URL.Query().Get("code")); err != nil {
		result = "error"
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Meridian</title></head><body><p>Returning to Meridian.</p><script>location.replace("/mcp-oauth/finished?result=` + result + `");</script></body></html>`))
}

func (s *Server) mcpOAuthFinished(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	result := "Could not connect."
	if r.URL.Query().Get("result") == "ok" {
		result = "Connected."
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("<!DOCTYPE html><html><head><title>Meridian</title></head><body><p>" + result + "</p></body></html>"))
}
