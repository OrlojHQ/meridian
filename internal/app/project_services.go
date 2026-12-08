package app

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

// ProjectServiceInput creates or updates one ephemeral companion service on a Project (ADR 0077).
type ProjectServiceInput struct {
	Name           string
	Preset         domain.ServicePreset
	Image          string
	Port           uint16
	Env            map[string]string
	CapsuleEnv     map[string]string
	SecretEnv      map[string]string
	ReplaceSecrets bool
	MemoryMB       int
	TmpfsPaths     []string
	// InitSQL is nil to leave the stored text unchanged on update; an empty
	// string clears it.
	InitSQL         *string
	Enabled         *bool
	RefreshDigest   bool
	ExpectedVersion domain.ResourceVersion
}

// ProjectServiceView is safe to return from the API. It never returns secret values.
type ProjectServiceView struct {
	Service         domain.ProjectService
	SecretEnvKeys   []string
	InjectedEnvVars []string
}

// ConfigureServices attaches the Station companion service runtime and per-Project cap.
func (s *Service) ConfigureServices(runtime ports.ServiceRuntime, maxPerProject int) {
	s.serviceRuntime = runtime
	if maxPerProject <= 0 {
		maxPerProject = domain.DefaultMaxCapsuleServices
	}
	s.maxCapsuleServices = maxPerProject
}

func (s *Service) maxProjectServicesLimit() int {
	if s.maxCapsuleServices > 0 {
		return s.maxCapsuleServices
	}
	return domain.DefaultMaxCapsuleServices
}

// ListProjectServices returns all companion services declared on projectID.
func (s *Service) ListProjectServices(ctx context.Context, projectID domain.ProjectID) ([]ProjectServiceView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	var items []domain.ProjectService
	err := s.store.View(ctx, func(reader ports.Reader) error {
		if _, err := reader.GetProject(ctx, projectID); err != nil {
			return err
		}
		var err error
		items, err = reader.ListProjectServices(ctx, projectID)
		return err
	})
	if err != nil {
		return nil, err
	}
	first := projectServicesFirstOfPreset(items)
	views := make([]ProjectServiceView, 0, len(items))
	for _, item := range items {
		views = append(views, s.projectServiceView(item, first[item.Name]))
	}
	return views, nil
}

// CreateProjectService resolves the image tag to a digest, seals optional custom
// secrets, and registers one companion service on projectID.
func (s *Service) CreateProjectService(ctx context.Context, projectID domain.ProjectID, input ProjectServiceInput) (ProjectServiceView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ProjectServiceView{}, err
	}
	preset := input.Preset
	if preset == "" {
		preset = domain.ServicePresetCustom
	}
	spec, ok := domain.ServicePresetInfo(preset)
	if !ok {
		return ProjectServiceView{}, fmt.Errorf("%w: unsupported service preset %q", domain.ErrInvalid, preset)
	}

	name := strings.TrimSpace(input.Name)
	if name == "" {
		name = spec.DefaultName
	}
	image := strings.TrimSpace(input.Image)
	if image == "" {
		image = spec.DefaultImage
	}
	port := input.Port
	if port == 0 {
		port = spec.DefaultPort
	}
	memoryMB := input.MemoryMB
	if memoryMB == 0 {
		memoryMB = spec.DefaultMemMB
	}
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	initSQL := ""
	if input.InitSQL != nil {
		initSQL = *input.InitSQL
	}

	now := s.clock.Now().UTC()
	svc := domain.ProjectService{
		ID:              domain.ProjectServiceID(s.ids.NewID()),
		ProjectID:       projectID,
		Name:            name,
		Preset:          preset,
		Image:           image,
		Port:            port,
		Env:             copyStringMap(input.Env),
		CapsuleEnv:      copyStringMap(input.CapsuleEnv),
		MemoryMB:        memoryMB,
		TmpfsPaths:      append([]string(nil), input.TmpfsPaths...),
		InitSQL:         initSQL,
		Enabled:         enabled,
		ResourceVersion: 1,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	// Reject a malformed request before any registry round trip.
	if err := svc.ValidateSpec(); err != nil {
		return ProjectServiceView{}, err
	}
	if len(input.SecretEnv) > 0 && s.secretKey == nil {
		return ProjectServiceView{}, fmt.Errorf("%w: installation credential key is unavailable", domain.ErrUnsupported)
	}

	// Verify Project state, the cap, and name/port uniqueness before resolving
	// the image. The write transaction checks all of them again.
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		return checkProjectServiceInsert(ctx, reader, projectID, svc, s.maxProjectServicesLimit())
	}); err != nil {
		return ProjectServiceView{}, err
	}

	resolvedImage, err := s.resolveServiceImage(ctx, image, false)
	if err != nil {
		return ProjectServiceView{}, err
	}
	svc.ResolvedImage = resolvedImage

	if len(input.SecretEnv) > 0 {
		nonce, cipher, ver, err := s.secretKey.SealProjectServiceEnv(projectID, svc.ID, svc.Name, input.SecretEnv)
		if err != nil {
			return ProjectServiceView{}, err
		}
		svc.EnvelopeVersion = ver
		svc.KEKID = s.secretKey.ID
		svc.KEKVersion = s.secretKey.Version
		svc.EnvNonce = nonce
		svc.EnvCiphertext = cipher
	}

	if err := svc.Validate(); err != nil {
		return ProjectServiceView{}, err
	}

	var all []domain.ProjectService
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		if err := checkProjectServiceInsert(ctx, tx, projectID, svc, s.maxProjectServicesLimit()); err != nil {
			return err
		}
		if err := tx.InsertProjectService(ctx, svc); err != nil {
			return err
		}
		if err := s.audit(ctx, tx, domain.AuditProjectServiceCreate, "project_service", string(svc.ID)); err != nil {
			return err
		}
		var err error
		all, err = tx.ListProjectServices(ctx, projectID)
		return err
	})
	if err != nil {
		return ProjectServiceView{}, err
	}
	return s.projectServiceView(svc, projectServicesFirstOfPreset(all)[svc.Name]), nil
}

// checkProjectServiceInsert verifies the Project is active, under its service
// cap, and has no service with svc's name or port.
func checkProjectServiceInsert(
	ctx context.Context,
	reader ports.Reader,
	projectID domain.ProjectID,
	svc domain.ProjectService,
	limit int,
) error {
	project, err := reader.GetProject(ctx, projectID)
	if err != nil {
		return err
	}
	if project.State != domain.ProjectActive {
		return fmt.Errorf("%w: project is not active", domain.ErrConflict)
	}
	existing, err := reader.ListProjectServices(ctx, projectID)
	if err != nil {
		return err
	}
	if len(existing) >= limit {
		return fmt.Errorf("%w: project service limit (%d) reached", domain.ErrResourceExhausted, limit)
	}
	return checkProjectServiceUnique(existing, svc)
}

func checkProjectServiceUnique(existing []domain.ProjectService, svc domain.ProjectService) error {
	for _, item := range existing {
		if item.ID == svc.ID {
			continue
		}
		if item.Name == svc.Name {
			return fmt.Errorf("%w: a service named %q already exists on this Project", domain.ErrConflict, svc.Name)
		}
		if item.Port == svc.Port {
			return fmt.Errorf("%w: service %q already uses port %d", domain.ErrConflict, item.Name, svc.Port)
		}
	}
	return nil
}

// UpdateProjectService updates a companion service on projectID with optimistic concurrency.
func (s *Service) UpdateProjectService(
	ctx context.Context,
	projectID domain.ProjectID,
	serviceID domain.ProjectServiceID,
	input ProjectServiceInput,
) (ProjectServiceView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return ProjectServiceView{}, err
	}
	var current domain.ProjectService
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		project, err := reader.GetProject(ctx, projectID)
		if err != nil {
			return err
		}
		if project.State != domain.ProjectActive {
			return fmt.Errorf("%w: project is not active", domain.ErrConflict)
		}
		current, err = reader.GetProjectService(ctx, serviceID)
		return err
	}); err != nil {
		return ProjectServiceView{}, err
	}
	if current.ProjectID != projectID {
		return ProjectServiceView{}, domain.ErrNotFound
	}
	expected := input.ExpectedVersion
	if expected == 0 {
		expected = current.ResourceVersion
	}
	if expected != current.ResourceVersion {
		return ProjectServiceView{}, domain.ErrConflict
	}

	updated := current
	if input.Image != "" {
		updated.Image = strings.TrimSpace(input.Image)
	}
	if input.Port != 0 {
		updated.Port = input.Port
	}
	if input.MemoryMB != 0 {
		updated.MemoryMB = input.MemoryMB
	}
	if input.Env != nil {
		updated.Env = copyStringMap(input.Env)
	}
	if input.CapsuleEnv != nil {
		updated.CapsuleEnv = copyStringMap(input.CapsuleEnv)
	}
	if input.TmpfsPaths != nil {
		updated.TmpfsPaths = append([]string(nil), input.TmpfsPaths...)
	}
	// A present initSql replaces the stored text; an empty string clears it.
	if input.InitSQL != nil {
		updated.InitSQL = *input.InitSQL
	}
	if input.Enabled != nil {
		updated.Enabled = *input.Enabled
	}
	if err := updated.ValidateSpec(); err != nil {
		return ProjectServiceView{}, err
	}
	if len(input.SecretEnv) > 0 && s.secretKey == nil {
		return ProjectServiceView{}, fmt.Errorf("%w: installation credential key is unavailable", domain.ErrUnsupported)
	}

	if updated.Image != current.Image || input.RefreshDigest {
		resolved, err := s.resolveServiceImage(ctx, updated.Image, input.RefreshDigest)
		if err != nil {
			return ProjectServiceView{}, err
		}
		updated.ResolvedImage = resolved
	}

	switch {
	case input.ReplaceSecrets && len(input.SecretEnv) == 0:
		updated.EnvelopeVersion = 0
		updated.KEKID = ""
		updated.KEKVersion = 0
		updated.EnvNonce = nil
		updated.EnvCiphertext = nil
	case len(input.SecretEnv) > 0:
		// Without replaceSecrets the new values merge over the stored ones.
		merged := make(map[string]string, len(input.SecretEnv))
		if !input.ReplaceSecrets && len(current.EnvCiphertext) > 0 {
			opened, err := s.secretKey.OpenProjectServiceEnv(current)
			if err != nil {
				return ProjectServiceView{}, fmt.Errorf("open project service secrets: %w", err)
			}
			for k, v := range opened {
				merged[k] = v
			}
		}
		for k, v := range input.SecretEnv {
			merged[k] = v
		}
		nonce, cipher, ver, err := s.secretKey.SealProjectServiceEnv(projectID, updated.ID, updated.Name, merged)
		clear(merged)
		if err != nil {
			return ProjectServiceView{}, err
		}
		updated.EnvelopeVersion = ver
		updated.KEKID = s.secretKey.ID
		updated.KEKVersion = s.secretKey.Version
		updated.EnvNonce = nonce
		updated.EnvCiphertext = cipher
	}

	updated.ResourceVersion = expected + 1
	updated.UpdatedAt = s.clock.Now().UTC()
	if err := updated.Validate(); err != nil {
		return ProjectServiceView{}, err
	}

	var all []domain.ProjectService
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		project, err := tx.GetProject(ctx, projectID)
		if err != nil {
			return err
		}
		if project.State != domain.ProjectActive {
			return fmt.Errorf("%w: project is not active", domain.ErrConflict)
		}
		existing, err := tx.ListProjectServices(ctx, projectID)
		if err != nil {
			return err
		}
		if err := checkProjectServiceUnique(existing, updated); err != nil {
			return err
		}
		if err := tx.UpdateProjectService(ctx, updated, expected); err != nil {
			return err
		}
		if err := s.audit(ctx, tx, domain.AuditProjectServiceUpdate, "project_service", string(updated.ID)); err != nil {
			return err
		}
		all, err = tx.ListProjectServices(ctx, projectID)
		return err
	})
	if err != nil {
		return ProjectServiceView{}, err
	}
	return s.projectServiceView(updated, projectServicesFirstOfPreset(all)[updated.Name]), nil
}

// DeleteProjectService removes a companion service from projectID.
func (s *Service) DeleteProjectService(
	ctx context.Context,
	projectID domain.ProjectID,
	serviceID domain.ProjectServiceID,
	expected domain.ResourceVersion,
) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		current, err := tx.GetProjectService(ctx, serviceID)
		if err != nil {
			return err
		}
		if current.ProjectID != projectID {
			return domain.ErrNotFound
		}
		version := expected
		if version == 0 {
			version = current.ResourceVersion
		}
		if err := tx.DeleteProjectService(ctx, serviceID, version); err != nil {
			return err
		}
		return s.audit(ctx, tx, domain.AuditProjectServiceDelete, "project_service", string(serviceID))
	})
}

func (s *Service) resolveServiceImage(ctx context.Context, ref string, forcePull bool) (string, error) {
	if s.serviceRuntime != nil {
		return s.serviceRuntime.ResolveImage(ctx, ref, forcePull)
	}
	if domain.ValidPinnedImage(ref) {
		return ref, nil
	}
	return "", fmt.Errorf("%w: companion service runtime is unavailable to resolve image tags; supply a name@sha256:… digest", domain.ErrUnsupported)
}

func (s *Service) projectServiceView(svc domain.ProjectService, firstOfPreset bool) ProjectServiceView {
	var secretKeys []string
	if len(svc.EnvCiphertext) > 0 && s.secretKey != nil {
		opened, err := s.secretKey.OpenProjectServiceEnv(svc)
		if err == nil {
			for k := range opened {
				secretKeys = append(secretKeys, k)
			}
			clear(opened)
			sort.Strings(secretKeys)
		}
	}
	return ProjectServiceView{
		Service:         svc,
		SecretEnvKeys:   secretKeys,
		InjectedEnvVars: domain.ServiceInjectedEnvNames(svc.Preset, svc.Name, svc.CapsuleEnv, firstOfPreset),
	}
}

func projectServicesFirstOfPreset(items []domain.ProjectService) map[string]bool {
	presets := make(map[string]domain.ServicePreset, len(items))
	for _, item := range items {
		presets[item.Name] = item.Preset
	}
	return domain.FirstOfPreset(presets)
}

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
