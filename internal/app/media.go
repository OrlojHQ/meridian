package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/screengateway"
)

// SaveAgentMediaArtifact persists a screenshot or WebM recording captured by the
// built-in meridian-browser MCP adapter (system principal only).
func (s *Service) SaveAgentMediaArtifact(ctx context.Context, in screengateway.MediaSaveInput) (domain.CapsuleMediaArtifact, error) {
	if err := requireSystem(ctx); err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}
	return s.saveCapsuleMedia(ctx, in)
}

func (s *Service) saveCapsuleMedia(ctx context.Context, in screengateway.MediaSaveInput) (domain.CapsuleMediaArtifact, error) {
	if s.artifacts == nil {
		return domain.CapsuleMediaArtifact{}, domain.ErrUnsupported
	}
	if !domain.ValidMediaTypeForKind(in.Kind, in.MediaType) {
		return domain.CapsuleMediaArtifact{}, fmt.Errorf("%w: unsupported media type %q", domain.ErrInvalid, in.MediaType)
	}
	if err := domain.ValidateMediaMagicBytes(in.MediaType, in.Data); err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}
	size := int64(len(in.Data))
	if in.Kind == domain.MediaKindScreenshot && size > domain.MaxScreenshotBytes {
		return domain.CapsuleMediaArtifact{}, fmt.Errorf("%w: screenshot exceeds %d bytes", domain.ErrInvalid, domain.MaxScreenshotBytes)
	}
	if in.Kind == domain.MediaKindRecording {
		if size > domain.MaxRecordingBytes {
			return domain.CapsuleMediaArtifact{}, fmt.Errorf("%w: recording exceeds %d bytes", domain.ErrInvalid, domain.MaxRecordingBytes)
		}
		if in.DurationMs < 0 || in.DurationMs > domain.MaxRecordingDurationMs {
			return domain.CapsuleMediaArtifact{}, fmt.Errorf("%w: recording exceeds %d ms", domain.ErrInvalid, domain.MaxRecordingDurationMs)
		}
	}

	// An early check refuses an over-quota capture before it is published;
	// the insert transaction checks again, so concurrent saves cannot both
	// pass it.
	var capsule domain.Capsule
	var threadID domain.ThreadID
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		capsule, err = reader.GetCapsule(ctx, in.CapsuleID)
		if err != nil {
			return err
		}
		if err := checkMediaQuota(ctx, reader, in.CapsuleID, size); err != nil {
			return err
		}
		if thread, err := reader.GetActiveThread(ctx, in.CapsuleID); err == nil {
			threadID = thread.ID
		}
		return nil
	}); err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}

	caption := domain.SanitizeMediaCaption(in.Caption)
	urlPath := domain.SanitizeMediaURLPath(in.URLPath)
	now := s.clock.Now().UTC()
	// Validate everything except the digest before publishing, so a rejection
	// does not leave an orphan blob in CAS.
	artifact := domain.CapsuleMediaArtifact{
		ID:             domain.MediaArtifactID("med_" + s.ids.NewID()),
		CapsuleID:      capsule.ID,
		OwnerUserID:    capsule.OwnerUserID,
		ThreadID:       threadID,
		Kind:           in.Kind,
		MediaType:      in.MediaType,
		Caption:        caption,
		URLPath:        urlPath,
		ArtifactDigest: strings.Repeat("0", 64),
		SizeBytes:      size,
		DurationMs:     in.DurationMs,
		Width:          in.Width,
		Height:         in.Height,
		CreatedBy:      in.CreatedBy,
		CreatedAt:      now,
	}
	if err := artifact.Validate(); err != nil {
		return domain.CapsuleMediaArtifact{}, err
	}

	artifactGC.RLock()
	held := true
	unlock := func() {
		if held {
			held = false
			artifactGC.RUnlock()
		}
	}
	defer unlock()

	published, err := s.artifacts.Publish(ctx, bytes.NewReader(in.Data))
	if err != nil {
		return domain.CapsuleMediaArtifact{}, fmt.Errorf("publish media artifact: %w", err)
	}
	artifact.ArtifactDigest = published.Digest
	artifact.SizeBytes = published.Size
	if err := artifact.Validate(); err != nil {
		unlock()
		_ = s.releaseArtifacts(ctx, []string{published.Digest})
		return domain.CapsuleMediaArtifact{}, err
	}

	if err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		current, err := tx.GetCapsule(ctx, in.CapsuleID)
		if err != nil {
			return err
		}
		if capsuleRemoved(current) {
			return fmt.Errorf("%w: capsule is being deleted", domain.ErrConflict)
		}
		if err := checkMediaQuota(ctx, tx, in.CapsuleID, published.Size); err != nil {
			return err
		}
		if err := tx.InsertCapsuleMediaArtifact(ctx, artifact); err != nil {
			return err
		}
		return s.audit(ctx, tx, domain.AuditCapsuleMediaCreate, "capsule", string(capsule.ID))
	}); err != nil {
		unlock()
		_ = s.releaseArtifacts(ctx, []string{published.Digest})
		return domain.CapsuleMediaArtifact{}, err
	}
	return artifact, nil
}

// checkMediaQuota refuses a capture that would exceed a Capsule's media
// item count or byte cap.
func checkMediaQuota(ctx context.Context, reader ports.Reader, capsuleID domain.CapsuleID, size int64) error {
	existing, err := reader.ListCapsuleMediaArtifacts(ctx, capsuleID)
	if err != nil {
		return err
	}
	if len(existing) >= domain.MaxMediaItemsPerCapsule {
		return fmt.Errorf("%w: capsule reached maximum %d media artifacts", domain.ErrResourceExhausted, domain.MaxMediaItemsPerCapsule)
	}
	var total int64
	for _, item := range existing {
		total += item.SizeBytes
	}
	if total+size > domain.MaxMediaTotalBytesPerCapsule {
		return fmt.Errorf("%w: capsule media storage cap (%d bytes) exceeded", domain.ErrResourceExhausted, domain.MaxMediaTotalBytesPerCapsule)
	}
	return nil
}

// ListCapsuleMedia returns proof-of-work screenshots and recordings for a Capsule.
func (s *Service) ListCapsuleMedia(ctx context.Context, capsuleID domain.CapsuleID) ([]domain.CapsuleMediaArtifact, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	var items []domain.CapsuleMediaArtifact
	err := s.store.View(ctx, func(reader ports.Reader) error {
		if _, err := reader.GetCapsule(ctx, capsuleID); err != nil {
			return err
		}
		var err error
		items, err = reader.ListCapsuleMediaArtifacts(ctx, capsuleID)
		return err
	})
	return items, err
}

// OpenCapsuleMedia opens a proof-of-work media blob after checking ownership
// and validating its magic bytes against its recorded media type.
func (s *Service) OpenCapsuleMedia(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	mediaID domain.MediaArtifactID,
) (domain.CapsuleMediaArtifact, io.ReadCloser, error) {
	if err := requirePrincipal(ctx); err != nil {
		return domain.CapsuleMediaArtifact{}, nil, err
	}
	if s.artifacts == nil {
		return domain.CapsuleMediaArtifact{}, nil, domain.ErrUnsupported
	}
	var item domain.CapsuleMediaArtifact
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		if _, err := reader.GetCapsule(ctx, capsuleID); err != nil {
			return err
		}
		var err error
		item, err = reader.GetCapsuleMediaArtifact(ctx, mediaID)
		if err != nil {
			return err
		}
		if item.CapsuleID != capsuleID {
			return domain.ErrNotFound
		}
		return nil
	}); err != nil {
		return domain.CapsuleMediaArtifact{}, nil, err
	}

	reader, _, err := s.artifacts.Open(ctx, item.ArtifactDigest)
	if err != nil {
		return domain.CapsuleMediaArtifact{}, nil, err
	}
	header := make([]byte, domain.MediaMagicHeaderBytes)
	n, readErr := io.ReadFull(reader, header)
	if readErr != nil && readErr != io.ErrUnexpectedEOF {
		_ = reader.Close()
		return domain.CapsuleMediaArtifact{}, nil, readErr
	}
	header = header[:n]
	if err := domain.ValidateMediaMagicBytes(item.MediaType, header); err != nil {
		_ = reader.Close()
		return domain.CapsuleMediaArtifact{}, nil, fmt.Errorf("%w: stored media magic-byte mismatch", domain.ErrCorrupt)
	}

	// A seekable blob is rewound and returned whole, so callers can serve
	// byte ranges (video seeking).
	if seeker, ok := reader.(io.ReadSeekCloser); ok {
		if _, err := seeker.Seek(0, io.SeekStart); err != nil {
			_ = reader.Close()
			return domain.CapsuleMediaArtifact{}, nil, err
		}
		return item, seeker, nil
	}
	combined := struct {
		io.Reader
		io.Closer
	}{
		Reader: io.MultiReader(bytes.NewReader(header), reader),
		Closer: reader,
	}
	return item, combined, nil
}

// DeleteCapsuleMedia deletes one proof-of-work artifact row and GCs its CAS blob
// if no longer referenced.
func (s *Service) DeleteCapsuleMedia(ctx context.Context, capsuleID domain.CapsuleID, mediaID domain.MediaArtifactID) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	if _, err := ownerOf(ctx); err != nil {
		return err
	}
	var digest string
	if err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		if _, err := tx.GetCapsule(ctx, capsuleID); err != nil {
			return err
		}
		item, err := tx.GetCapsuleMediaArtifact(ctx, mediaID)
		if err != nil {
			return err
		}
		if item.CapsuleID != capsuleID {
			return domain.ErrNotFound
		}
		digest, err = tx.DeleteCapsuleMediaArtifact(ctx, mediaID)
		if err != nil {
			return err
		}
		return s.audit(ctx, tx, domain.AuditCapsuleMediaDelete, "capsule", string(capsuleID))
	}); err != nil {
		return err
	}
	if digest != "" {
		_ = s.releaseArtifacts(ctx, []string{digest})
	}
	return nil
}
