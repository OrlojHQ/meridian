package domain

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// ebmlHeader builds an EBML header like ffmpeg's, with sizeBytes-long sizes.
func ebmlHeader(docType string, sizeBytes int) []byte {
	vint := func(n int) []byte {
		out := make([]byte, sizeBytes)
		out[0] = 0x80 >> (sizeBytes - 1)
		for i := sizeBytes - 1; i > 0; i-- {
			out[i] = byte(n)
			n >>= 8
		}
		out[0] |= byte(n)
		return out
	}
	element := func(id []byte, payload []byte) []byte {
		return append(append(append([]byte{}, id...), vint(len(payload))...), payload...)
	}
	var body []byte
	body = append(body, element([]byte{0x42, 0x86}, []byte{1})...) // EBMLVersion
	body = append(body, element([]byte{0x42, 0xf7}, []byte{1})...) // EBMLReadVersion
	body = append(body, element([]byte{0x42, 0xf2}, []byte{4})...) // EBMLMaxIDLength
	body = append(body, element([]byte{0x42, 0xf3}, []byte{8})...) // EBMLMaxSizeLength
	body = append(body, element([]byte{0x42, 0x82}, []byte(docType))...)
	body = append(body, element([]byte{0x42, 0x87}, []byte{4})...) // DocTypeVersion
	return append(append([]byte{0x1a, 0x45, 0xdf, 0xa3}, vint(len(body))...), body...)
}

func TestValidateMediaMagicBytes(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0x0d, 'I', 'H', 'D', 'R'}
	if err := ValidateMediaMagicBytes("image/png", png); err != nil {
		t.Fatalf("valid PNG rejected: %v", err)
	}
	if err := ValidateMediaMagicBytes("image/png", png[:10]); err == nil {
		t.Fatal("truncated PNG header was accepted")
	}
	if err := ValidateMediaMagicBytes("image/webp", []byte("RIFF\x20\x00\x00\x00WEBPVP8 ")); err != nil {
		t.Fatalf("valid WebP rejected: %v", err)
	}
	if err := ValidateMediaMagicBytes("image/webp", []byte("RIFF\x20\x00\x00\x00WEBP")); err == nil {
		t.Fatal("truncated WebP header was accepted")
	}
	for _, sizeBytes := range []int{1, 8} {
		if err := ValidateMediaMagicBytes("video/webm", ebmlHeader("webm", sizeBytes)); err != nil {
			t.Fatalf("valid WebM (%d-byte sizes) rejected: %v", sizeBytes, err)
		}
		if err := ValidateMediaMagicBytes("video/webm", ebmlHeader("matroska", sizeBytes)); err == nil {
			t.Fatalf("Matroska (%d-byte sizes) accepted as WebM", sizeBytes)
		}
	}
	if err := ValidateMediaMagicBytes("video/webm", []byte{0x1a, 0x45, 0xdf, 0xa3, 0x9f}); err == nil {
		t.Fatal("truncated EBML header was accepted")
	}
	if err := ValidateMediaMagicBytes("video/webm", ebmlHeader("webm", 1)[:20]); err == nil {
		t.Fatal("EBML header cut before its DocType was accepted")
	}
	// 8-byte VINTs push DocType past the old 64-byte read. OpenCapsuleMedia
	// only feeds ValidateMediaMagicBytes the header window, so that window
	// has to be enough on its own.
	wide := ebmlHeader("webm", 8)
	if len(wide) <= 64 {
		t.Fatalf("8-byte VINT WebM header is %d bytes; expected it to exceed 64", len(wide))
	}
	if err := ValidateMediaMagicBytes("video/webm", wide[:64]); err == nil {
		t.Fatal("64-byte window accepted a WebM header whose DocType sits past byte 64")
	}
	window := wide
	if len(window) > MediaMagicHeaderBytes {
		window = window[:MediaMagicHeaderBytes]
	}
	if err := ValidateMediaMagicBytes("video/webm", window); err != nil {
		t.Fatalf("WebM header window of %d bytes rejected: %v", len(window), err)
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

	timedShot := shot
	timedShot.DurationMs = -5
	if err := timedShot.Validate(); err == nil {
		t.Fatal("screenshot with a duration was accepted")
	}

	badCaption := shot
	badCaption.Caption = "ok\xff"
	if err := badCaption.Validate(); err == nil {
		t.Fatal("caption with invalid UTF-8 was accepted")
	}
}

func TestTruncateUTF8KeepsRunesWhole(t *testing.T) {
	if got := TruncateUTF8("héllo", 2); got != "h" {
		t.Fatalf("TruncateUTF8 split a rune: %q", got)
	}
	if got := TruncateUTF8("héllo", 3); got != "hé" {
		t.Fatalf("TruncateUTF8 = %q", got)
	}
	if got := TruncateUTF8("abc", 10); got != "abc" {
		t.Fatalf("TruncateUTF8 = %q", got)
	}
	long := strings.Repeat("界", 100)
	if got := SanitizeMediaCaption(long); len(got) > MaxMediaCaptionBytes || !strings.HasPrefix(long, got) {
		t.Fatalf("SanitizeMediaCaption produced %d bytes", len(got))
	}
	if got := SanitizeMediaCaption("a\x00b\n"); got != "a b" {
		t.Fatalf("SanitizeMediaCaption = %q", got)
	}
	if got := SanitizeMediaURLPath("/a\x00b\n/界"); got != "/ab/界" || !utf8.ValidString(got) {
		t.Fatalf("SanitizeMediaURLPath = %q", got)
	}
}
