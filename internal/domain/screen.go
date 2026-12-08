package domain

import (
	"bytes"
	"fmt"
	"strings"
	"time"
)

// MediaArtifactID identifies one proof-of-work screenshot or WebM clip (ADR 0078).
type MediaArtifactID string

// ScreenState is the live lifecycle state of a Capsule's ephemeral browser screen.
type ScreenState string

const (
	ScreenSleeping ScreenState = "sleeping"
	ScreenStarting ScreenState = "starting"
	ScreenActive   ScreenState = "active"
	ScreenError    ScreenState = "error"
)

func (s ScreenState) Valid() bool {
	switch s {
	case ScreenSleeping, ScreenStarting, ScreenActive, ScreenError:
		return true
	default:
		return false
	}
}

// ScreenMode selects read-only Watch or interactive Take Over on a live screen.
type ScreenMode string

const (
	ScreenModeView    ScreenMode = "view"
	ScreenModeControl ScreenMode = "control"
)

func (m ScreenMode) Valid() bool {
	return m == ScreenModeView || m == ScreenModeControl
}

// ScreenEgress controls whether the ephemeral browser may reach SSRF-guarded
// public hosts or only the Capsule's own discovered preview ports.
type ScreenEgress string

const (
	ScreenEgressPublic      ScreenEgress = "public"
	ScreenEgressCapsuleOnly ScreenEgress = "capsule_only"
)

func (e ScreenEgress) Valid() bool {
	return e == ScreenEgressPublic || e == ScreenEgressCapsuleOnly
}

// ProjectScreenSettings is the per-Project Browser Screen configuration.
type ProjectScreenSettings struct {
	Enabled bool
	Egress  ScreenEgress
}

func (s ProjectScreenSettings) Validate() error {
	if !s.Egress.Valid() {
		return fmt.Errorf("%w: invalid screen egress mode %q", ErrInvalid, s.Egress)
	}
	return nil
}

// MediaKind distinguishes still screenshots from bounded WebM recordings.
type MediaKind string

const (
	MediaKindScreenshot MediaKind = "screenshot"
	MediaKindRecording  MediaKind = "recording"
)

func (k MediaKind) Valid() bool {
	return k == MediaKindScreenshot || k == MediaKindRecording
}

// MediaCreator identifies whether the agent or operator captured an artifact.
type MediaCreator string

const (
	MediaCreatorAgent    MediaCreator = "agent"
	MediaCreatorOperator MediaCreator = "operator"
)

func (c MediaCreator) Valid() bool {
	return c == MediaCreatorAgent || c == MediaCreatorOperator
}

const (
	DefaultMaxWarmScreens        = 4
	DefaultScreenIdleTimeout     = 10 * time.Minute
	MaxScreenViewersPerCapsule   = 4
	MaxScreenshotBytes           = 4 << 20  // 4 MiB
	MaxRecordingBytes            = 15 << 20 // 15 MiB
	MaxRecordingDurationMs       = 60_000   // 60 seconds
	MaxMediaItemsPerCapsule      = 32
	MaxMediaTotalBytesPerCapsule = 64 << 20 // 64 MiB
	MaxMediaCaptionBytes         = 240
	MaxMediaURLPathBytes         = 512

	ScreenMCPServerName = "meridian-browser"
)

// CapsuleMediaArtifact is one proof-of-work screenshot or WebM clip backed by
// internal/artifacts CAS (ADR 0078).
type CapsuleMediaArtifact struct {
	ID             MediaArtifactID
	CapsuleID      CapsuleID
	OwnerUserID    UserID
	ThreadID       ThreadID
	Kind           MediaKind
	MediaType      string
	Caption        string
	URLPath        string
	ArtifactDigest string
	SizeBytes      int64
	DurationMs     int64
	Width          int
	Height         int
	CreatedBy      MediaCreator
	CreatedAt      time.Time
}

func (a CapsuleMediaArtifact) Validate() error {
	if a.ID == "" || a.CapsuleID == "" || a.OwnerUserID == "" || !a.Kind.Valid() || !a.CreatedBy.Valid() {
		return fmt.Errorf("%w: invalid media artifact metadata", ErrInvalid)
	}
	if !ValidMediaTypeForKind(a.Kind, a.MediaType) {
		return fmt.Errorf("%w: unsupported media type %q for kind %q", ErrInvalid, a.MediaType, a.Kind)
	}
	if a.ArtifactDigest == "" || len(a.ArtifactDigest) != 64 || strings.Trim(a.ArtifactDigest, "0123456789abcdef") != "" {
		return fmt.Errorf("%w: invalid artifact digest", ErrInvalid)
	}
	if a.SizeBytes <= 0 {
		return fmt.Errorf("%w: media size must be positive", ErrInvalid)
	}
	if a.Kind == MediaKindScreenshot && a.SizeBytes > MaxScreenshotBytes {
		return fmt.Errorf("%w: screenshot exceeds %d bytes", ErrInvalid, MaxScreenshotBytes)
	}
	if a.Kind == MediaKindRecording {
		if a.SizeBytes > MaxRecordingBytes {
			return fmt.Errorf("%w: recording exceeds %d bytes", ErrInvalid, MaxRecordingBytes)
		}
		if a.DurationMs < 0 || a.DurationMs > MaxRecordingDurationMs {
			return fmt.Errorf("%w: recording duration exceeds %d ms", ErrInvalid, MaxRecordingDurationMs)
		}
	}
	if len(a.Caption) > MaxMediaCaptionBytes || strings.ContainsAny(a.Caption, "\x00\r\n") {
		return fmt.Errorf("%w: invalid media caption", ErrInvalid)
	}
	if len(a.URLPath) > MaxMediaURLPathBytes || strings.ContainsAny(a.URLPath, "\x00\r\n") {
		return fmt.Errorf("%w: invalid media url path", ErrInvalid)
	}
	if a.Width < 0 || a.Height < 0 || a.Width > 8192 || a.Height > 8192 || a.CreatedAt.IsZero() {
		return fmt.Errorf("%w: invalid media dimensions or timestamp", ErrInvalid)
	}
	return nil
}

// ValidMediaTypeForKind restricts proof-of-work artifacts strictly to PNG, WebP,
// and WebM — never SVG, HTML, or arbitrary binary formats.
func ValidMediaTypeForKind(kind MediaKind, mediaType string) bool {
	switch kind {
	case MediaKindScreenshot:
		return mediaType == "image/png" || mediaType == "image/webp"
	case MediaKindRecording:
		return mediaType == "video/webm"
	default:
		return false
	}
}

var (
	pngMagic  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	riffMagic = []byte{'R', 'I', 'F', 'F'}
	webpMagic = []byte{'W', 'E', 'B', 'P'}
	ebmlMagic = []byte{0x1a, 0x45, 0xdf, 0xa3}
)

// ValidateMediaMagicBytes verifies the leading bytes of a screenshot or
// recording strictly match the declared MIME type (ADR 0078).
func ValidateMediaMagicBytes(mediaType string, header []byte) error {
	switch mediaType {
	case "image/png":
		if len(header) >= len(pngMagic) && bytes.Equal(header[:len(pngMagic)], pngMagic) {
			return nil
		}
	case "image/webp":
		if len(header) >= 12 && bytes.Equal(header[:4], riffMagic) && bytes.Equal(header[8:12], webpMagic) {
			return nil
		}
	case "video/webm":
		if len(header) >= len(ebmlMagic) && bytes.Equal(header[:len(ebmlMagic)], ebmlMagic) {
			return nil
		}
	default:
		return fmt.Errorf("%w: unsupported media type %q", ErrInvalid, mediaType)
	}
	return fmt.Errorf("%w: media bytes do not match declared content type %q", ErrInvalid, mediaType)
}

// SanitizeMediaCaption strips control characters and caps length for safe display.
func SanitizeMediaCaption(raw string) string {
	clean := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, strings.TrimSpace(raw))
	if len(clean) > MaxMediaCaptionBytes {
		clean = clean[:MaxMediaCaptionBytes]
	}
	return strings.TrimSpace(clean)
}
