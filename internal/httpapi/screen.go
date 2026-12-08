package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/screengateway"
	"github.com/coder/websocket"
)

type projectScreenSettingsJSON struct {
	Enabled         bool   `json:"enabled"`
	Egress          string `json:"egress"`
	ResourceVersion int64  `json:"resourceVersion"`
}

type putProjectScreenRequest struct {
	Enabled                 bool   `json:"enabled"`
	Egress                  string `json:"egress"`
	ExpectedResourceVersion int64  `json:"expectedResourceVersion"`
}

type startScreenRequest struct {
	InitialURL string `json:"initialUrl,omitempty"`
}

type screenTicketRequest struct {
	Mode     string `json:"mode,omitempty"`
	Takeover bool   `json:"takeover,omitempty"`
}

type captureScreenshotRequest struct {
	Caption  string `json:"caption,omitempty"`
	FullPage bool   `json:"fullPage,omitempty"`
}

type stopRecordingRequest struct {
	Caption string `json:"caption,omitempty"`
}

type screenStatusJSON struct {
	CapsuleID     string `json:"capsuleId"`
	State         string `json:"state"`
	CurrentURL    string `json:"currentUrl,omitempty"`
	ActiveViewers int    `json:"activeViewers"`
	HasController bool   `json:"hasController"`
	AgentDriving  bool   `json:"agentDriving"`
	Recording     bool   `json:"recording"`
	LastError     string `json:"lastError,omitempty"`
}

type capsuleMediaArtifactJSON struct {
	ID         string `json:"id"`
	CapsuleID  string `json:"capsuleId"`
	ThreadID   string `json:"threadId,omitempty"`
	Kind       string `json:"kind"`
	MediaType  string `json:"mediaType"`
	Caption    string `json:"caption,omitempty"`
	URLPath    string `json:"urlPath,omitempty"`
	SizeBytes  int64  `json:"sizeBytes"`
	DurationMs int64  `json:"durationMs,omitempty"`
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	CreatedBy  string `json:"createdBy"`
	CreatedAt  string `json:"createdAt"`
	ContentURL string `json:"contentUrl"`
}

type capsuleMediaListJSON struct {
	Items []capsuleMediaArtifactJSON `json:"items"`
}

func screenStatusResponse(st screengateway.ScreenStatus) screenStatusJSON {
	return screenStatusJSON{
		CapsuleID:     string(st.CapsuleID),
		State:         string(st.State),
		CurrentURL:    st.CurrentURL,
		ActiveViewers: st.ActiveViewers,
		HasController: st.HasController,
		AgentDriving:  st.AgentDriving,
		Recording:     st.Recording,
		LastError:     st.LastError,
	}
}

func mediaArtifactResponse(item domain.CapsuleMediaArtifact) capsuleMediaArtifactJSON {
	return capsuleMediaArtifactJSON{
		ID:         string(item.ID),
		CapsuleID:  string(item.CapsuleID),
		ThreadID:   string(item.ThreadID),
		Kind:       string(item.Kind),
		MediaType:  item.MediaType,
		Caption:    item.Caption,
		URLPath:    item.URLPath,
		SizeBytes:  item.SizeBytes,
		DurationMs: item.DurationMs,
		Width:      item.Width,
		Height:     item.Height,
		CreatedBy:  string(item.CreatedBy),
		CreatedAt:  item.CreatedAt.UTC().Format(time.RFC3339Nano),
		ContentURL: "/capsules/" + url.PathEscape(string(item.CapsuleID)) + "/media/" + url.PathEscape(string(item.ID)),
	}
}

func (s *Server) getProjectScreen(writer http.ResponseWriter, request *http.Request) {
	projectID := domain.ProjectID(request.PathValue("projectId"))
	settings, version, err := s.service.GetProjectScreenSettings(request.Context(), projectID)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, projectScreenSettingsJSON{
		Enabled:         settings.Enabled,
		Egress:          string(settings.Egress),
		ResourceVersion: int64(version),
	})
}

func (s *Server) putProjectScreen(writer http.ResponseWriter, request *http.Request) {
	projectID := domain.ProjectID(request.PathValue("projectId"))
	var input putProjectScreenRequest
	if !decode(writer, request, &input) {
		return
	}
	egress := domain.ScreenEgress(strings.TrimSpace(input.Egress))
	if egress == "" {
		egress = domain.ScreenEgressPublic
	}
	settings, version, err := s.service.UpdateProjectScreenSettings(
		request.Context(),
		projectID,
		domain.ProjectScreenSettings{Enabled: input.Enabled, Egress: egress},
		domain.ResourceVersion(input.ExpectedResourceVersion),
	)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, projectScreenSettingsJSON{
		Enabled:         settings.Enabled,
		Egress:          string(settings.Egress),
		ResourceVersion: int64(version),
	})
}

func (s *Server) getCapsuleScreen(writer http.ResponseWriter, request *http.Request) {
	capsuleID := domain.CapsuleID(request.PathValue("capsuleId"))
	status, err := s.service.GetCapsuleScreenStatus(request.Context(), capsuleID)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, screenStatusResponse(status))
}

func (s *Server) startCapsuleScreen(writer http.ResponseWriter, request *http.Request) {
	capsuleID := domain.CapsuleID(request.PathValue("capsuleId"))
	var input startScreenRequest
	if err := decodeOptional(request, &input); err != nil {
		writeError(writer, err)
		return
	}
	status, err := s.service.StartCapsuleScreen(request.Context(), capsuleID, input.InitialURL)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, screenStatusResponse(status))
}

func (s *Server) stopCapsuleScreen(writer http.ResponseWriter, request *http.Request) {
	capsuleID := domain.CapsuleID(request.PathValue("capsuleId"))
	status, err := s.service.StopCapsuleScreen(request.Context(), capsuleID)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, screenStatusResponse(status))
}

func (s *Server) createScreenTicket(writer http.ResponseWriter, request *http.Request) {
	capsuleID := domain.CapsuleID(request.PathValue("capsuleId"))
	var input screenTicketRequest
	if err := decodeOptional(request, &input); err != nil {
		writeError(writer, err)
		return
	}
	mode := domain.ScreenMode(strings.TrimSpace(input.Mode))
	if mode == "" {
		mode = domain.ScreenModeView
	}
	if err := s.service.AuthorizeCapsuleScreenAttach(request.Context(), capsuleID, mode); err != nil {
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
		CapsuleID:      capsuleID,
		Screen:         true,
		ScreenMode:     mode,
		ScreenTakeover: input.Takeover,
		ExpiresAt:      expiry,
		Principal:      caller,
	}, time.Now().UTC()); err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusCreated, attachTicketJSON{
		Ticket:        value,
		ExpiresAt:     expiry.Format(time.RFC3339Nano),
		WebSocketPath: "/capsules/" + url.PathEscape(string(capsuleID)) + "/screen/attach",
	})
}

func (s *Server) attachScreen(writer http.ResponseWriter, request *http.Request) {
	if !attachOriginAllowed(request) {
		writeError(writer, fmt.Errorf("%w: WebSocket origin is not allowed", domain.ErrInvalid))
		return
	}
	ticketValue := request.URL.Query().Get("ticket")
	ticket, found := s.tickets.take(ticketValue, time.Now().UTC())
	if !found || !ticket.Screen || ticket.CapsuleID != domain.CapsuleID(request.PathValue("capsuleId")) {
		writeError(writer, fmt.Errorf("%w: attach ticket is invalid", domain.ErrInvalid))
		return
	}
	if !s.identity.MemberActive(request.Context(), ticket.Principal) {
		writeError(writer, fmt.Errorf("%w: attach ticket is expired or out of scope", domain.ErrInvalid))
		return
	}
	ctx := principal.With(request.Context(), ticket.Principal)
	conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{
		Subprotocols:       []string{"binary"},
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()

	err = s.service.AttachCapsuleScreenRFB(ctx, ticket.CapsuleID, ticket.ScreenMode, ticket.ScreenTakeover, conn)
	code, reason := screenCloseReason(err)
	_ = conn.Close(code, reason)
}

// screenCloseReason maps how a screen session ended to a WebSocket close
// code and a short, fixed reason the viewer can show.
func screenCloseReason(err error) (websocket.StatusCode, string) {
	switch {
	case err == nil, errors.Is(err, context.Canceled):
		return websocket.StatusNormalClosure, ""
	case errors.Is(err, domain.ErrConflict):
		return websocket.StatusPolicyViolation, "another viewer controls this screen, or the screen stopped"
	case errors.Is(err, domain.ErrResourceExhausted):
		return websocket.StatusTryAgainLater, "maximum viewers reached"
	case errors.Is(err, domain.ErrNotFound):
		return websocket.StatusPolicyViolation, "screen not found"
	case errors.Is(err, domain.ErrUnsupported):
		return websocket.StatusPolicyViolation, "browser screen is unavailable"
	default:
		return websocket.StatusInternalError, "screen stream ended unexpectedly"
	}
}

func (s *Server) captureCapsuleScreenshot(writer http.ResponseWriter, request *http.Request) {
	capsuleID := domain.CapsuleID(request.PathValue("capsuleId"))
	var input captureScreenshotRequest
	if err := decodeOptional(request, &input); err != nil {
		writeError(writer, err)
		return
	}
	artifact, err := s.service.CaptureCapsuleScreenshot(request.Context(), capsuleID, input.Caption, input.FullPage)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusCreated, mediaArtifactResponse(artifact))
}

func (s *Server) startCapsuleRecording(writer http.ResponseWriter, request *http.Request) {
	capsuleID := domain.CapsuleID(request.PathValue("capsuleId"))
	status, err := s.service.StartCapsuleRecording(request.Context(), capsuleID)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusOK, screenStatusResponse(status))
}

func (s *Server) stopCapsuleRecording(writer http.ResponseWriter, request *http.Request) {
	capsuleID := domain.CapsuleID(request.PathValue("capsuleId"))
	var input stopRecordingRequest
	if err := decodeOptional(request, &input); err != nil {
		writeError(writer, err)
		return
	}
	artifact, err := s.service.StopCapsuleRecording(request.Context(), capsuleID, input.Caption)
	if err != nil {
		writeError(writer, err)
		return
	}
	writeJSON(writer, http.StatusCreated, mediaArtifactResponse(artifact))
}

func (s *Server) listCapsuleMedia(writer http.ResponseWriter, request *http.Request) {
	capsuleID := domain.CapsuleID(request.PathValue("capsuleId"))
	items, err := s.service.ListCapsuleMedia(request.Context(), capsuleID)
	if err != nil {
		writeError(writer, err)
		return
	}
	out := make([]capsuleMediaArtifactJSON, len(items))
	for i, item := range items {
		out[i] = mediaArtifactResponse(item)
	}
	writeJSON(writer, http.StatusOK, capsuleMediaListJSON{Items: out})
}

func (s *Server) getCapsuleMedia(writer http.ResponseWriter, request *http.Request) {
	capsuleID := domain.CapsuleID(request.PathValue("capsuleId"))
	mediaID := domain.MediaArtifactID(request.PathValue("mediaId"))
	meta, rc, err := s.service.OpenCapsuleMedia(request.Context(), capsuleID, mediaID)
	if err != nil {
		writeError(writer, err)
		return
	}
	defer rc.Close()

	header := writer.Header()
	header.Set("Content-Type", meta.MediaType)
	header.Set("Content-Security-Policy", "default-src 'none'")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "private, no-store")
	header.Set("Content-Disposition", "inline")
	// A seekable blob answers Range requests, which browsers need to seek
	// within a recording.
	if seeker, ok := rc.(io.ReadSeeker); ok {
		http.ServeContent(writer, request, "", meta.CreatedAt, seeker)
		return
	}
	header.Set("Content-Length", strconv.FormatInt(meta.SizeBytes, 10))
	writer.WriteHeader(http.StatusOK)
	_, _ = io.Copy(writer, rc)
}

func (s *Server) deleteCapsuleMedia(writer http.ResponseWriter, request *http.Request) {
	capsuleID := domain.CapsuleID(request.PathValue("capsuleId"))
	mediaID := domain.MediaArtifactID(request.PathValue("mediaId"))
	if err := s.service.DeleteCapsuleMedia(request.Context(), capsuleID, mediaID); err != nil {
		writeError(writer, err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}
