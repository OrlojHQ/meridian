package domain

import (
	"bytes"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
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
	if a.Kind == MediaKindScreenshot {
		if a.SizeBytes > MaxScreenshotBytes {
			return fmt.Errorf("%w: screenshot exceeds %d bytes", ErrInvalid, MaxScreenshotBytes)
		}
		if a.DurationMs != 0 {
			return fmt.Errorf("%w: a screenshot has no duration", ErrInvalid)
		}
	}
	if a.Kind == MediaKindRecording {
		if a.SizeBytes > MaxRecordingBytes {
			return fmt.Errorf("%w: recording exceeds %d bytes", ErrInvalid, MaxRecordingBytes)
		}
		if a.DurationMs < 0 || a.DurationMs > MaxRecordingDurationMs {
			return fmt.Errorf("%w: recording duration exceeds %d ms", ErrInvalid, MaxRecordingDurationMs)
		}
	}
	if len(a.Caption) > MaxMediaCaptionBytes || !utf8.ValidString(a.Caption) || strings.ContainsAny(a.Caption, "\x00\r\n") {
		return fmt.Errorf("%w: invalid media caption", ErrInvalid)
	}
	if len(a.URLPath) > MaxMediaURLPathBytes || !utf8.ValidString(a.URLPath) || strings.ContainsAny(a.URLPath, "\x00\r\n") {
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

// MediaMagicHeaderBytes is how many leading bytes OpenCapsuleMedia reads
// before ValidateMediaMagicBytes. An EBML header with 8-byte VINTs or a
// leading Void element does not fit in a short prefix; ebmlVint refuses a
// size above this cap, so the window is large enough to reach DocType.
const MediaMagicHeaderBytes = 4096

// ValidateMediaMagicBytes verifies the leading bytes of a screenshot or
// recording strictly match the declared MIME type (ADR 0078). A PNG must
// open with its IHDR chunk, a WebP with a VP8 chunk, and an EBML document
// must declare DocType webm: Matroska (.mkv) and truncated headers fail.
func ValidateMediaMagicBytes(mediaType string, header []byte) error {
	switch mediaType {
	case "image/png":
		if len(header) >= 16 && bytes.Equal(header[:len(pngMagic)], pngMagic) &&
			string(header[12:16]) == "IHDR" {
			return nil
		}
	case "image/webp":
		if len(header) >= 16 && bytes.Equal(header[:4], riffMagic) && bytes.Equal(header[8:12], webpMagic) &&
			string(header[12:15]) == "VP8" {
			return nil
		}
	case "video/webm":
		if len(header) >= len(ebmlMagic) && bytes.Equal(header[:len(ebmlMagic)], ebmlMagic) &&
			ebmlDocType(header) == "webm" {
			return nil
		}
	default:
		return fmt.Errorf("%w: unsupported media type %q", ErrInvalid, mediaType)
	}
	return fmt.Errorf("%w: media bytes do not match declared content type %q", ErrInvalid, mediaType)
}

// ebmlDocType returns the DocType of the EBML header that opens data, or ""
// when the header is malformed or does not fit in data.
func ebmlDocType(data []byte) string {
	pos := len(ebmlMagic)
	headerSize, n := ebmlVint(data[pos:])
	if n == 0 {
		return ""
	}
	pos += n
	// DocType usually comes early; scan as much of the header as data holds.
	end := min(pos+headerSize, len(data))
	for pos < end {
		// Element IDs in the EBML header are two bytes (0x42xx) or one
		// byte for Void/CRC-32.
		var id int
		switch {
		case data[pos]&0x80 != 0:
			id = int(data[pos])
			pos++
		case data[pos]&0x40 != 0 && pos+1 < end:
			id = int(data[pos])<<8 | int(data[pos+1])
			pos += 2
		default:
			return ""
		}
		size, n := ebmlVint(data[pos:end])
		if n == 0 || size < 0 || pos+n+size > end {
			return ""
		}
		pos += n
		if id == 0x4282 {
			return string(data[pos : pos+size])
		}
		pos += size
	}
	return ""
}

// ebmlVint decodes an EBML variable-length size and returns it with its
// length; n is 0 when data holds no valid, known, header-sized value.
func ebmlVint(data []byte) (int, int) {
	if len(data) == 0 {
		return 0, 0
	}
	first := data[0]
	length := 0
	for bit := range 8 {
		if first&(0x80>>bit) != 0 {
			length = bit + 1
			break
		}
	}
	if length == 0 || len(data) < length {
		return 0, 0
	}
	value := uint64(first & (0xff >> length))
	for i := 1; i < length; i++ {
		value = value<<8 | uint64(data[i])
	}
	// An EBML header is small; a larger size is malformed or "unknown size".
	if value > 4096 {
		return 0, 0
	}
	return int(value), length
}

// TruncateUTF8 shortens s to at most maxBytes without splitting a rune.
func TruncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// SanitizeMediaCaption strips control characters and caps length for safe display.
func SanitizeMediaCaption(raw string) string {
	clean := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, strings.TrimSpace(raw))
	return strings.TrimSpace(TruncateUTF8(clean, MaxMediaCaptionBytes))
}

// SanitizeMediaURLPath strips control characters and caps length for a stored route path.
func SanitizeMediaURLPath(raw string) string {
	clean := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(raw))
	return TruncateUTF8(clean, MaxMediaURLPathBytes)
}
