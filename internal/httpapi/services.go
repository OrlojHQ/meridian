package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
)

type projectServiceJSON struct {
	ID              string            `json:"id"`
	ProjectID       string            `json:"projectId"`
	Name            string            `json:"name"`
	Preset          string            `json:"preset"`
	Image           string            `json:"image"`
	ResolvedImage   string            `json:"resolvedImage"`
	Port            int               `json:"port"`
	Env             map[string]string `json:"env,omitempty"`
	CapsuleEnv      map[string]string `json:"capsuleEnv,omitempty"`
	SecretEnvKeys   []string          `json:"secretEnvKeys,omitempty"`
	InjectedEnvVars []string          `json:"injectedEnvVars,omitempty"`
	MemoryMB        int               `json:"memoryMb"`
	TmpfsPaths      []string          `json:"tmpfsPaths,omitempty"`
	InitSQL         string            `json:"initSql,omitempty"`
	Enabled         bool              `json:"enabled"`
	ResourceVersion int64             `json:"resourceVersion"`
	CreatedAt       time.Time         `json:"createdAt"`
	UpdatedAt       time.Time         `json:"updatedAt"`
}

type capsuleServiceJSON struct {
	CapsuleID       string    `json:"capsuleId"`
	Name            string    `json:"name"`
	Preset          string    `json:"preset"`
	ResolvedImage   string    `json:"resolvedImage"`
	Port            int       `json:"port"`
	MemoryMB        int       `json:"memoryMb"`
	State           string    `json:"state"`
	FailureMessage  string    `json:"failureMessage,omitempty"`
	InjectedEnvVars []string  `json:"injectedEnvVars,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

func toProjectServiceJSON(view app.ProjectServiceView) projectServiceJSON {
	svc := view.Service
	return projectServiceJSON{
		ID:              string(svc.ID),
		ProjectID:       string(svc.ProjectID),
		Name:            svc.Name,
		Preset:          string(svc.Preset),
		Image:           svc.Image,
		ResolvedImage:   svc.ResolvedImage,
		Port:            int(svc.Port),
		Env:             svc.Env,
		CapsuleEnv:      svc.CapsuleEnv,
		SecretEnvKeys:   view.SecretEnvKeys,
		InjectedEnvVars: view.InjectedEnvVars,
		MemoryMB:        svc.MemoryMB,
		TmpfsPaths:      svc.TmpfsPaths,
		InitSQL:         svc.InitSQL,
		Enabled:         svc.Enabled,
		ResourceVersion: int64(svc.ResourceVersion),
		CreatedAt:       svc.CreatedAt,
		UpdatedAt:       svc.UpdatedAt,
	}
}

func toCapsuleServiceJSON(view app.CapsuleServiceView) capsuleServiceJSON {
	svc := view.Service
	return capsuleServiceJSON{
		CapsuleID:       string(svc.CapsuleID),
		Name:            svc.Name,
		Preset:          string(svc.Preset),
		ResolvedImage:   svc.ResolvedImage,
		Port:            int(svc.Port),
		MemoryMB:        svc.MemoryMB,
		State:           string(svc.State),
		FailureMessage:  svc.FailureMessage,
		InjectedEnvVars: view.InjectedEnvVars,
		CreatedAt:       svc.CreatedAt,
		UpdatedAt:       svc.UpdatedAt,
	}
}

func (s *Server) listProjectServices(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	views, err := s.service.ListProjectServices(r.Context(), domain.ProjectID(r.PathValue("projectId")))
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]projectServiceJSON, 0, len(views))
	for _, view := range views {
		items = append(items, toProjectServiceJSON(view))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) createProjectService(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var input struct {
		Name       string            `json:"name"`
		Preset     string            `json:"preset"`
		Image      string            `json:"image"`
		Port       uint16            `json:"port"`
		Env        map[string]string `json:"env"`
		CapsuleEnv map[string]string `json:"capsuleEnv"`
		SecretEnv  map[string]string `json:"secretEnv"`
		MemoryMB   int               `json:"memoryMb"`
		TmpfsPaths []string          `json:"tmpfsPaths"`
		InitSQL    *string           `json:"initSql"`
		Enabled    *bool             `json:"enabled"`
	}
	if !decode(w, r, &input) {
		return
	}
	view, err := s.service.CreateProjectService(r.Context(), domain.ProjectID(r.PathValue("projectId")), app.ProjectServiceInput{
		Name:       input.Name,
		Preset:     domain.ServicePreset(input.Preset),
		Image:      input.Image,
		Port:       input.Port,
		Env:        input.Env,
		CapsuleEnv: input.CapsuleEnv,
		SecretEnv:  input.SecretEnv,
		MemoryMB:   input.MemoryMB,
		TmpfsPaths: input.TmpfsPaths,
		InitSQL:    input.InitSQL,
		Enabled:    input.Enabled,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toProjectServiceJSON(view))
}

func (s *Server) updateProjectService(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var input struct {
		Image                   string            `json:"image"`
		Port                    uint16            `json:"port"`
		Env                     map[string]string `json:"env"`
		CapsuleEnv              map[string]string `json:"capsuleEnv"`
		SecretEnv               map[string]string `json:"secretEnv"`
		ReplaceSecrets          bool              `json:"replaceSecrets"`
		MemoryMB                int               `json:"memoryMb"`
		TmpfsPaths              []string          `json:"tmpfsPaths"`
		InitSQL                 *string           `json:"initSql"`
		Enabled                 *bool             `json:"enabled"`
		RefreshDigest           bool              `json:"refreshDigest"`
		ExpectedResourceVersion int64             `json:"expectedResourceVersion"`
	}
	if !decode(w, r, &input) {
		return
	}
	view, err := s.service.UpdateProjectService(
		r.Context(),
		domain.ProjectID(r.PathValue("projectId")),
		domain.ProjectServiceID(r.PathValue("serviceId")),
		app.ProjectServiceInput{
			Image:           input.Image,
			Port:            input.Port,
			Env:             input.Env,
			CapsuleEnv:      input.CapsuleEnv,
			SecretEnv:       input.SecretEnv,
			ReplaceSecrets:  input.ReplaceSecrets,
			MemoryMB:        input.MemoryMB,
			TmpfsPaths:      input.TmpfsPaths,
			InitSQL:         input.InitSQL,
			Enabled:         input.Enabled,
			RefreshDigest:   input.RefreshDigest,
			ExpectedVersion: domain.ResourceVersion(input.ExpectedResourceVersion),
		},
	)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toProjectServiceJSON(view))
}

func (s *Server) deleteProjectService(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var expected int64
	if r.Body != nil {
		var input struct {
			ExpectedResourceVersion int64 `json:"expectedResourceVersion"`
		}
		if err := decodeOptional(r, &input); err != nil {
			writeError(w, domain.ErrInvalid)
			return
		}
		expected = input.ExpectedResourceVersion
	}
	if err := s.service.DeleteProjectService(
		r.Context(),
		domain.ProjectID(r.PathValue("projectId")),
		domain.ProjectServiceID(r.PathValue("serviceId")),
		domain.ResourceVersion(expected),
	); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listCapsuleServices(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	views, err := s.service.ListCapsuleServices(r.Context(), domain.CapsuleID(r.PathValue("capsuleId")))
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]capsuleServiceJSON, 0, len(views))
	for _, view := range views {
		items = append(items, toCapsuleServiceJSON(view))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) resetCapsuleService(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	view, err := s.service.ResetCapsuleService(
		r.Context(),
		domain.CapsuleID(r.PathValue("capsuleId")),
		r.PathValue("name"),
	)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toCapsuleServiceJSON(view))
}

func decodeOptional(r *http.Request, dest any) error {
	if r.Body == nil || r.ContentLength == 0 {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dest); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("request body has trailing data")
	}
	return nil
}
