package httpapi

import (
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"net/http"
)

func (s *Server) listProviderConnections(w http.ResponseWriter, r *http.Request) {
	items, err := s.service.ListProviderConnections(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	for index := range items {
		items[index] = publicConnection(items[index])
	}
	writeJSON(w, 200, map[string]any{
		"items": items, "enabled": s.service.ProviderGatewayEnabled(),
		"privateHttpAllowed":   s.service.ProviderGatewayAllowsPrivateHTTP(),
		"chatgptAvailable":     s.service.ChatGPTAvailable(),
		"grokAvailable":        s.service.GrokAvailable(),
		"cursorAvailable":      s.service.CursorAvailable(),
		"antigravityAvailable": s.service.AntigravityAvailable(),
	})
}

// publicConnection drops persisted credential bookkeeping from responses.
func publicConnection(item domain.ProviderConnection) domain.ProviderConnection {
	item.CredentialGeneration = 0
	return item
}
func (s *Server) listEndpointModels(w http.ResponseWriter, r *http.Request) {
	var input app.ListEndpointModelsInput
	if !decode(w, r, &input) {
		return
	}
	list, err := s.service.ListEndpointModels(r.Context(), input)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) putProviderConnection(w http.ResponseWriter, r *http.Request) {
	var input app.ConnectionInput
	if !decode(w, r, &input) {
		return
	}
	item, err := s.service.PutProviderConnection(r.Context(), r.PathValue("connectionId"), input)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, 200, publicConnection(item))
}

func (s *Server) deleteProviderConnection(w http.ResponseWriter, r *http.Request) {
	if err := s.service.DeleteProviderConnection(r.Context(), r.PathValue("connectionId")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ChatGPT sign-in responses carry an authorization URL but never a token,
// and are not cached.
func (s *Server) startChatGPTSignIn(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ConnectionID string `json:"connectionId"`
		Listen       bool   `json:"listen"`
	}
	if !decode(w, r, &input) {
		return
	}
	view, err := s.service.StartChatGPTSignIn(r.Context(), input.ConnectionID, input.Listen)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, view)
}
func (s *Server) chatGPTSignIn(w http.ResponseWriter, r *http.Request) {
	view, err := s.service.ChatGPTSignInStatus(r.Context(), r.PathValue("signInId"))
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, view)
}
func (s *Server) completeChatGPTSignIn(w http.ResponseWriter, r *http.Request) {
	var input struct {
		CallbackURL string `json:"callbackUrl"`
	}
	if !decode(w, r, &input) {
		return
	}
	view, err := s.service.CompleteChatGPTSignIn(r.Context(), r.PathValue("signInId"), input.CallbackURL)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, view)
}

// Grok sign-in responses carry the device-code verification link and user code
// but never device_code or OAuth tokens, and are not cached (ADR 0072).
func (s *Server) startGrokSignIn(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ConnectionID string `json:"connectionId"`
		Surface      string `json:"surface"`
	}
	if !decode(w, r, &input) {
		return
	}
	view, err := s.service.StartGrokSignIn(r.Context(), input.ConnectionID, input.Surface)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, view)
}
func (s *Server) grokSignIn(w http.ResponseWriter, r *http.Request) {
	view, err := s.service.GrokSignInStatus(r.Context(), r.PathValue("signInId"))
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, view)
}
func (s *Server) cancelGrokSignIn(w http.ResponseWriter, r *http.Request) {
	if err := s.service.CancelGrokSignIn(r.Context(), r.PathValue("signInId")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Cursor sign-in responses carry the standalone Cursor authorization URL but
// never the PKCE verifier or OAuth tokens, and are not cached (ADR 0073).
func (s *Server) startCursorSignIn(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ConnectionID string `json:"connectionId"`
	}
	if !decode(w, r, &input) {
		return
	}
	view, err := s.service.StartCursorSignIn(r.Context(), input.ConnectionID)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, view)
}
func (s *Server) cursorSignIn(w http.ResponseWriter, r *http.Request) {
	view, err := s.service.CursorSignInStatus(r.Context(), r.PathValue("signInId"))
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, view)
}
func (s *Server) cancelCursorSignIn(w http.ResponseWriter, r *http.Request) {
	if err := s.service.CancelCursorSignIn(r.Context(), r.PathValue("signInId")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Antigravity sign-in responses carry Google's sign-in page address but
// never the code or the profile, and are not cached (ADR 0062).
func (s *Server) startAntigravitySignIn(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ConnectionID string `json:"connectionId"`
	}
	if !decode(w, r, &input) {
		return
	}
	view, err := s.service.StartAntigravitySignIn(r.Context(), input.ConnectionID)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, view)
}
func (s *Server) antigravitySignIn(w http.ResponseWriter, r *http.Request) {
	view, err := s.service.AntigravitySignInStatus(r.Context(), r.PathValue("signInId"))
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, view)
}
func (s *Server) cancelAntigravitySignIn(w http.ResponseWriter, r *http.Request) {
	if err := s.service.CancelAntigravitySignIn(r.Context(), r.PathValue("signInId")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (s *Server) sendAntigravitySignInCode(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &input) {
		return
	}
	view, err := s.service.SendAntigravitySignInCode(r.Context(), r.PathValue("signInId"), input.Code)
	input.Code = ""
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, view)
}
func (s *Server) projectProviderConnection(w http.ResponseWriter, r *http.Request) {
	project := domain.ProjectID(r.PathValue("projectId"))
	harness := r.PathValue("harness")
	if r.Method == http.MethodPut {
		var input struct {
			ConnectionID string `json:"connectionId"`
		}
		if !decode(w, r, &input) {
			return
		}
		if err := s.service.GrantProviderConnection(r.Context(), project, harness, input.ConnectionID); err != nil {
			writeError(w, err)
			return
		}
	}
	id, err := s.service.ProjectProviderConnection(r.Context(), project, harness)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"connectionId": id})
}
