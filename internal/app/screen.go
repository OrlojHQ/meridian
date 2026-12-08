package app

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/screend"
	"github.com/OrlojHQ/meridian/internal/screengateway"
	"github.com/coder/websocket"
)

// ConfigureScreen attaches the ephemeral VM screen manager at daemon startup
// (ADR 0078). The manager serves each screen's preview bridge over that
// screen's own tunnel.
func (s *Service) ConfigureScreen(manager *screengateway.Manager) {
	s.screenManager = manager
}

// ScreenAvailable reports whether this Station has an ephemeral screen runtime configured.
func (s *Service) ScreenAvailable() bool {
	return s.screenManager != nil && s.screenManager.Enabled()
}

// RevokeCapsuleScreen stops any warm or starting screen and disconnects live viewers for capsuleID.
func (s *Service) RevokeCapsuleScreen(capsuleID domain.CapsuleID) {
	if s.screenManager != nil {
		s.screenManager.Stop(capsuleID)
	}
}

// RevokeOwnerScreens stops every screen of a disabled member (ADR 0046).
func (s *Service) RevokeOwnerScreens(owner domain.UserID) {
	if s.screenManager != nil {
		s.screenManager.StopByOwner(owner)
	}
}

// revokeProjectScreens stops screens a Project's new settings no longer permit.
func (s *Service) revokeProjectScreens(ctx context.Context) {
	if s.screenManager != nil {
		s.screenManager.Revalidate(principal.WithSystem(context.WithoutCancel(ctx)))
	}
}

// CloseScreen stops every warm screen and cleans up orphans on daemon shutdown.
func (s *Service) CloseScreen() {
	if s.screenManager != nil {
		s.screenManager.StopAll()
	}
}

// ScreenCapsuleContext resolves a Capsule's live screen settings and discovered
// preview ports for the internal screengateway.Manager (system principal only).
func (s *Service) ScreenCapsuleContext(ctx context.Context, capsuleID domain.CapsuleID) (screengateway.CapsuleContext, error) {
	if err := requireSystem(ctx); err != nil {
		return screengateway.CapsuleContext{}, err
	}
	var capsule domain.Capsule
	var settings domain.ProjectScreenSettings
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		capsule, err = reader.GetCapsule(ctx, capsuleID)
		if err != nil {
			return err
		}
		settings, err = reader.GetProjectScreenSettings(ctx, capsule.ProjectID)
		return err
	}); err != nil {
		return screengateway.CapsuleContext{}, err
	}

	var previewPorts []uint16
	if s.preview != nil && capsule.State == domain.CapsuleReady && capsule.ProviderResourceID != "" {
		if portsList, err := s.preview.DiscoverPreviewPorts(ctx, capsule.ProviderResourceID); err == nil {
			for _, p := range portsList {
				if p.Port >= 1024 && p.Port != 7777 && p.Port != 7778 {
					previewPorts = append(previewPorts, p.Port)
				}
			}
		}
	}

	return screengateway.CapsuleContext{
		CapsuleID:      capsule.ID,
		OwnerUserID:    capsule.OwnerUserID,
		ResourceID:     capsule.ProviderResourceID,
		EgressMode:     settings.Egress,
		PreviewPorts:   previewPorts,
		ScreenEnabled:  settings.Enabled,
		CapsuleIsReady: capsule.State == domain.CapsuleReady && capsule.ProviderResourceID != "",
	}, nil
}

// GetProjectScreenSettings returns a Project's Browser Screen configuration.
func (s *Service) GetProjectScreenSettings(ctx context.Context, projectID domain.ProjectID) (domain.ProjectScreenSettings, domain.ResourceVersion, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.ProjectScreenSettings{}, 0, err
	}
	var settings domain.ProjectScreenSettings
	var version domain.ResourceVersion
	err := s.store.View(ctx, func(reader ports.Reader) error {
		project, err := reader.GetProject(ctx, projectID)
		if err != nil {
			return err
		}
		version = project.ResourceVersion
		settings, err = reader.GetProjectScreenSettings(ctx, projectID)
		return err
	})
	return settings, version, err
}

// UpdateProjectScreenSettings updates a Project's Browser Screen toggle and egress policy.
func (s *Service) UpdateProjectScreenSettings(
	ctx context.Context,
	projectID domain.ProjectID,
	settings domain.ProjectScreenSettings,
	expected domain.ResourceVersion,
) (domain.ProjectScreenSettings, domain.ResourceVersion, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.ProjectScreenSettings{}, 0, err
	}
	if _, err := ownerOf(ctx); err != nil {
		return domain.ProjectScreenSettings{}, 0, err
	}
	if err := settings.Validate(); err != nil {
		return domain.ProjectScreenSettings{}, 0, err
	}
	if expected <= 0 {
		return domain.ProjectScreenSettings{}, 0, fmt.Errorf("%w: expected resource version is required", domain.ErrInvalid)
	}
	var updatedVersion domain.ResourceVersion
	err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		project, err := tx.GetProject(ctx, projectID)
		if err != nil {
			return err
		}
		if err := projectAcceptsWork(project); err != nil {
			return err
		}
		now := s.clock.Now().UTC()
		if err := tx.UpdateProjectScreenSettings(ctx, projectID, settings, expected, now); err != nil {
			return err
		}
		updatedVersion = expected + 1
		return s.audit(ctx, tx, domain.AuditProjectScreenUpdate, "project", string(projectID))
	})
	if err != nil {
		return domain.ProjectScreenSettings{}, 0, err
	}
	// Disabling Browser Screen or changing its egress ends screens that
	// started under the old policy.
	s.revokeProjectScreens(ctx)
	return settings, updatedVersion, nil
}

// GetCapsuleScreenStatus returns the live screen status for a Capsule.
func (s *Service) GetCapsuleScreenStatus(ctx context.Context, capsuleID domain.CapsuleID) (screengateway.ScreenStatus, error) {
	if err := requirePrincipal(ctx); err != nil {
		return screengateway.ScreenStatus{}, err
	}
	if err := s.requireOwnedCapsule(ctx, capsuleID); err != nil {
		return screengateway.ScreenStatus{}, err
	}
	if !s.ScreenAvailable() {
		return screengateway.ScreenStatus{CapsuleID: capsuleID, State: domain.ScreenSleeping}, nil
	}
	return s.screenManager.Status(capsuleID), nil
}

// StartCapsuleScreen wakes a Capsule's ephemeral browser screen and optionally opens initialURL.
func (s *Service) StartCapsuleScreen(ctx context.Context, capsuleID domain.CapsuleID, initialURL string) (screengateway.ScreenStatus, error) {
	if err := requirePrincipal(ctx); err != nil {
		return screengateway.ScreenStatus{}, err
	}
	if err := s.requireReadyScreenCapsule(ctx, capsuleID); err != nil {
		return screengateway.ScreenStatus{}, err
	}
	status, err := s.screenManager.Start(ctx, capsuleID, initialURL)
	if err != nil {
		return status, err
	}
	_ = s.store.Transact(ctx, func(tx ports.Transaction) error {
		return s.audit(ctx, tx, domain.AuditCapsuleScreenStart, "capsule", string(capsuleID))
	})
	return status, nil
}

// StopCapsuleScreen puts a Capsule's ephemeral browser screen to sleep and disconnects viewers.
func (s *Service) StopCapsuleScreen(ctx context.Context, capsuleID domain.CapsuleID) (screengateway.ScreenStatus, error) {
	if err := requirePrincipal(ctx); err != nil {
		return screengateway.ScreenStatus{}, err
	}
	if err := s.requireOwnedCapsule(ctx, capsuleID); err != nil {
		return screengateway.ScreenStatus{}, err
	}
	if s.screenManager != nil {
		s.screenManager.Stop(capsuleID)
	}
	_ = s.store.Transact(ctx, func(tx ports.Transaction) error {
		return s.audit(ctx, tx, domain.AuditCapsuleScreenStop, "capsule", string(capsuleID))
	})
	return screengateway.ScreenStatus{CapsuleID: capsuleID, State: domain.ScreenSleeping}, nil
}

// AuthorizeCapsuleScreenAttach checks ownership, readiness, and Project settings
// before minting a single-use RFB attach ticket.
func (s *Service) AuthorizeCapsuleScreenAttach(ctx context.Context, capsuleID domain.CapsuleID, mode domain.ScreenMode) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	if !mode.Valid() {
		return domain.ErrInvalid
	}
	if err := s.requireReadyScreenCapsule(ctx, capsuleID); err != nil {
		return err
	}
	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		return s.audit(ctx, tx, domain.AuditCapsuleScreenAttach, "capsule", string(capsuleID))
	})
}

// AttachCapsuleScreenRFB connects an authorized WebSocket to the Capsule's screen RFB stream.
func (s *Service) AttachCapsuleScreenRFB(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	mode domain.ScreenMode,
	takeover bool,
	conn *websocket.Conn,
) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	if err := s.requireReadyScreenCapsule(ctx, capsuleID); err != nil {
		return err
	}
	return s.screenManager.AttachRFB(ctx, capsuleID, mode, takeover, conn)
}

// CaptureCapsuleScreenshot captures a PNG screenshot of the Capsule's screen
// and persists it as a proof-of-work artifact created by the operator.
func (s *Service) CaptureCapsuleScreenshot(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	caption string,
	fullPage bool,
) (domain.CapsuleMediaArtifact, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}
	owner, err := ownerOf(ctx)
	if err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}
	if err := s.requireReadyScreenCapsule(ctx, capsuleID); err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}
	resp, err := s.screenManager.Action(ctx, capsuleID, screend.ActionRequest{
		Action:   "screenshot",
		FullPage: fullPage,
		Format:   "png",
	}, false, nil)
	if err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}
	raw, err := base64.StdEncoding.DecodeString(resp.ImageBase64)
	if err != nil {
		return domain.CapsuleMediaArtifact{}, fmt.Errorf("decode screenshot: %w", err)
	}
	mediaType := resp.MediaType
	if mediaType == "" {
		mediaType = "image/png"
	}
	return s.saveCapsuleMedia(ctx, screengateway.MediaSaveInput{
		OwnerUserID: owner,
		CapsuleID:   capsuleID,
		Kind:        domain.MediaKindScreenshot,
		MediaType:   mediaType,
		Caption:     strings.TrimSpace(caption),
		URLPath:     screengateway.ExtractURLPath(resp.URL),
		Data:        raw,
		Width:       resp.Width,
		Height:      resp.Height,
		CreatedBy:   domain.MediaCreatorOperator,
	})
}

// StartCapsuleRecording begins a bounded WebM recording on the Capsule's screen.
func (s *Service) StartCapsuleRecording(ctx context.Context, capsuleID domain.CapsuleID) (screengateway.ScreenStatus, error) {
	if err := requirePrincipal(ctx); err != nil {
		return screengateway.ScreenStatus{}, err
	}
	if err := s.requireReadyScreenCapsule(ctx, capsuleID); err != nil {
		return screengateway.ScreenStatus{}, err
	}
	return s.screenManager.StartRecording(ctx, capsuleID, nil)
}

// StopCapsuleRecording stops the active WebM recording and saves it as a proof-of-work artifact.
func (s *Service) StopCapsuleRecording(ctx context.Context, capsuleID domain.CapsuleID, caption string) (domain.CapsuleMediaArtifact, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}
	owner, err := ownerOf(ctx)
	if err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}
	if err := s.requireReadyScreenCapsule(ctx, capsuleID); err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}
	rec, err := s.screenManager.StopRecording(ctx, capsuleID)
	if err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}
	return s.saveCapsuleMedia(ctx, screengateway.MediaSaveInput{
		OwnerUserID: owner,
		CapsuleID:   capsuleID,
		Kind:        domain.MediaKindRecording,
		MediaType:   "video/webm",
		Caption:     strings.TrimSpace(caption),
		URLPath:     screengateway.ExtractURLPath(rec.URL),
		Data:        rec.Data,
		DurationMs:  rec.DurationMs,
		Width:       rec.Width,
		Height:      rec.Height,
		CreatedBy:   domain.MediaCreatorOperator,
	})
}

func (s *Service) requireOwnedCapsule(ctx context.Context, capsuleID domain.CapsuleID) error {
	return s.store.View(ctx, func(reader ports.Reader) error {
		_, err := reader.GetCapsule(ctx, capsuleID)
		return err
	})
}

func (s *Service) requireReadyScreenCapsule(ctx context.Context, capsuleID domain.CapsuleID) error {
	if !s.ScreenAvailable() {
		return domain.ErrUnsupported
	}
	return s.store.View(ctx, func(reader ports.Reader) error {
		capsule, err := reader.GetCapsule(ctx, capsuleID)
		if err != nil {
			return err
		}
		if capsule.State != domain.CapsuleReady || capsule.ProviderResourceID == "" {
			return fmt.Errorf("%w: capsule must be ready to use the browser screen", domain.ErrConflict)
		}
		settings, err := reader.GetProjectScreenSettings(ctx, capsule.ProjectID)
		if err != nil {
			return err
		}
		if !settings.Enabled {
			return fmt.Errorf("%w: browser screen is disabled for this project", domain.ErrConflict)
		}
		return nil
	})
}
