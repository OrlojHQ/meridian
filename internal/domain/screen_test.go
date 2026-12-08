package domain

import (
	"strings"
	"testing"
	"time"
)

func TestValidateMediaMagicBytes(t *testing.T) {
	if err := ValidateMediaMagicBytes("image/png", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0}); err != nil {
		t.Fatalf("valid PNG rejected: %v", err)
	}
	if err := ValidateMediaMagicBytes("image/webp", []byte("RIFF\x20\x00\x00\x00WEBPVP8 ")); err != nil {
		t.Fatalf("valid WebP rejected: %v", err)
	}
	if err := ValidateMediaMagicBytes("video/webm", []byte{0x1a, 0x45, 0xdf, 0xa3, 0x9f}); err != nil {
		t.Fatalf("valid WebM rejected: %v", err)
	}
	// Reject SVG/HTML masquerading as PNG or unsupported types.
	if err := ValidateMediaMagicBytes("image/png", []byte("<svg onload=alert(1)>")); err == nil {
		t.Fatal("SVG masquerading as PNG was accepted")
	}
	if err := ValidateMediaMagicBytes("image/svg+xml", []byte("<svg></svg>")); err == nil {
		t.Fatal("SVG media type was accepted")
	}
	if err := ValidateMediaMagicBytes("text/html", []byte("<html></html>")); err == nil {
		t.Fatal("HTML media type was accepted")
	}
}

func TestCapsuleMediaArtifactValidate(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	digest := strings.Repeat("a", 64)
	shot := CapsuleMediaArtifact{
		ID:             "med-1",
		CapsuleID:      "cap-1",
		OwnerUserID:    BootstrapOwnerID,
		Kind:           MediaKindScreenshot,
		MediaType:      "image/png",
		Caption:        "Login page verified",
		URLPath:        "/login",
		ArtifactDigest: digest,
		SizeBytes:      1024,
		Width:          1280,
		Height:         800,
		CreatedBy:      MediaCreatorAgent,
		CreatedAt:      now,
	}
	if err := shot.Validate(); err != nil {
		t.Fatalf("valid screenshot failed: %v", err)
	}

	oversized := shot
	oversized.SizeBytes = MaxScreenshotBytes + 1
	if err := oversized.Validate(); err == nil {
		t.Fatal("oversized screenshot was accepted")
	}

	rec := shot
	rec.Kind = MediaKindRecording
	rec.MediaType = "video/webm"
	rec.DurationMs = MaxRecordingDurationMs + 1
	if err := rec.Validate(); err == nil {
		t.Fatal("overlong recording was accepted")
	}
}
