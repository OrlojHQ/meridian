package app_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/artifacts"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/screengateway"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

func TestScreenSettingsAndMediaArtifactLifecycle(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := sqlite.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	artStore, err := artifacts.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := &fixedClock{now: now}
	ids := &seqIDs{}
	svc := app.NewService(store, clock, ids, noopQueue{})
	svc.ConfigureTemporal(nil, artStore)

	pOwner, _ := principal.User(domain.BootstrapOwnerID)
	ownerCtx := principal.With(ctx, pOwner)
	otherUser := domain.User{
		ID: "usr_other", Issuer: "https://issuer.example", Subject: "sub-other",
		Role: domain.UserMember, CreatedAt: now,
	}
	sysCtx := principal.WithSystem(ctx)
	if err := store.Transact(sysCtx, func(tx ports.Transaction) error {
		return tx.InsertUser(ctx, otherUser)
	}); err != nil {
		t.Fatal(err)
	}
	pOther, _ := principal.User(otherUser.ID)
	otherCtx := principal.With(ctx, pOther)

	project, err := svc.CreateProject(ownerCtx, "ScreenApp", "idem-screen-proj-1")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	settings, ver, err := svc.GetProjectScreenSettings(ownerCtx, project.ID)
	if err != nil {
		t.Fatalf("get screen settings: %v", err)
	}
	if settings.Enabled || settings.Egress != domain.ScreenEgressPublic {
		t.Fatalf("unexpected defaults: %+v", settings)
	}

	// Another user cannot read or modify the project's screen settings.
	if _, _, err := svc.GetProjectScreenSettings(otherCtx, project.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for other user, got %v", err)
	}

	updated, newVer, err := svc.UpdateProjectScreenSettings(ownerCtx, project.ID, domain.ProjectScreenSettings{
		Enabled: true,
		Egress:  domain.ScreenEgressCapsuleOnly,
	}, ver)
	if err != nil {
		t.Fatalf("update screen settings: %v", err)
	}
	if !updated.Enabled || updated.Egress != domain.ScreenEgressCapsuleOnly || newVer != ver+1 {
		t.Fatalf("unexpected updated settings: %+v ver=%d", updated, newVer)
	}

	// Create a Capsule so we can test proof-of-work media lifecycle.
	capObj, err := svc.CreateCapsule(ownerCtx, project.ID, "screen-cap", "idem-screen-cap-1")
	if err != nil {
		t.Fatalf("create capsule: %v", err)
	}

	// SVG payload masquerading as image/png must be rejected.
	if _, err := svc.SaveAgentMediaArtifact(sysCtx, screengateway.MediaSaveInput{
		OwnerUserID: capObj.OwnerUserID,
		CapsuleID:   capObj.ID,
		Kind:        domain.MediaKindScreenshot,
		MediaType:   "image/png",
		Data:        []byte("<svg><script>alert(1)</script></svg>"),
		CreatedBy:   domain.MediaCreatorAgent,
	}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for SVG disguised as PNG, got %v", err)
	}

	// Valid PNG persists to CAS and SQLite.
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R'}
	saved, err := svc.SaveAgentMediaArtifact(sysCtx, screengateway.MediaSaveInput{
		OwnerUserID: capObj.OwnerUserID,
		CapsuleID:   capObj.ID,
		Kind:        domain.MediaKindScreenshot,
		MediaType:   "image/png",
		Caption:     "Settings saved",
		URLPath:     "/settings",
		Data:        png,
		Width:       1280,
		Height:      800,
		CreatedBy:   domain.MediaCreatorAgent,
	})
	if err != nil {
		t.Fatalf("save valid png: %v", err)
	}

	items, err := svc.ListCapsuleMedia(ownerCtx, capObj.ID)
	if err != nil || len(items) != 1 || items[0].ID != saved.ID {
		t.Fatalf("list media: err=%v items=%+v", err, items)
	}

	// Cross-user read is rejected as ErrNotFound.
	if _, _, err := svc.OpenCapsuleMedia(otherCtx, capObj.ID, saved.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for other user media open, got %v", err)
	}

	meta, rc, err := svc.OpenCapsuleMedia(ownerCtx, capObj.ID, saved.ID)
	if err != nil {
		t.Fatalf("open media: %v", err)
	}
	gotBytes, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(gotBytes) != string(png) || meta.Caption != "Settings saved" {
		t.Fatalf("opened media mismatch: meta=%+v len=%d err=%v", meta, len(gotBytes), err)
	}

	// Deleting the artifact removes the DB row and GCs the CAS blob.
	if err := svc.DeleteCapsuleMedia(ownerCtx, capObj.ID, saved.ID); err != nil {
		t.Fatalf("delete media: %v", err)
	}
	itemsAfter, err := svc.ListCapsuleMedia(ownerCtx, capObj.ID)
	if err != nil || len(itemsAfter) != 0 {
		t.Fatalf("expected 0 media after delete, got %d err=%v", len(itemsAfter), err)
	}
	if _, _, err := artStore.Open(ctx, saved.ArtifactDigest); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected CAS blob GC'd after delete, got %v", err)
	}

	// An 8-byte-VINT WebM header is longer than 64 bytes through DocType.
	// Saving validates the whole buffer; opening must accept the same bytes.
	webm := ebmlHeaderWide("webm")
	if len(webm) <= 64 {
		t.Fatalf("wide WebM header is %d bytes", len(webm))
	}
	savedWebM, err := svc.SaveAgentMediaArtifact(sysCtx, screengateway.MediaSaveInput{
		OwnerUserID: capObj.OwnerUserID,
		CapsuleID:   capObj.ID,
		Kind:        domain.MediaKindRecording,
		MediaType:   "video/webm",
		Caption:     "clip\x00ok",
		URLPath:     "/a\x00b",
		Data:        webm,
		DurationMs:  1000,
		Width:       1280,
		Height:      800,
		CreatedBy:   domain.MediaCreatorAgent,
	})
	if err != nil {
		t.Fatalf("save wide webm: %v", err)
	}
	if savedWebM.Caption != "clip ok" || savedWebM.URLPath != "/ab" {
		t.Fatalf("control characters survived: caption=%q path=%q", savedWebM.Caption, savedWebM.URLPath)
	}
	meta, rc, err = svc.OpenCapsuleMedia(ownerCtx, capObj.ID, savedWebM.ID)
	if err != nil {
		t.Fatalf("open wide webm: %v", err)
	}
	gotBytes, err = io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(gotBytes) != string(webm) {
		t.Fatalf("opened webm mismatch: len=%d err=%v", len(gotBytes), err)
	}

	before := blobCount(t, dir)
	if _, err := svc.SaveAgentMediaArtifact(sysCtx, screengateway.MediaSaveInput{
		OwnerUserID: capObj.OwnerUserID,
		CapsuleID:   capObj.ID,
		Kind:        domain.MediaKindScreenshot,
		MediaType:   "image/png",
		Caption:     "too wide\x00",
		Data:        png,
		Width:       9000,
		Height:      800,
		CreatedBy:   domain.MediaCreatorAgent,
	}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for an out-of-range screenshot, got %v", err)
	}
	if after := blobCount(t, dir); after != before {
		t.Fatalf("rejected media published a blob: before=%d after=%d", before, after)
	}
}

func blobCount(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "artifacts", "sha256"))
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// ebmlHeaderWide builds an EBML header with 8-byte sizes, matching ffmpeg.
func ebmlHeaderWide(docType string) []byte {
	const sizeBytes = 8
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
	element := func(id, payload []byte) []byte {
		return append(append(append([]byte{}, id...), vint(len(payload))...), payload...)
	}
	var body []byte
	body = append(body, element([]byte{0x42, 0x86}, []byte{1})...)
	body = append(body, element([]byte{0x42, 0xf7}, []byte{1})...)
	body = append(body, element([]byte{0x42, 0xf2}, []byte{4})...)
	body = append(body, element([]byte{0x42, 0xf3}, []byte{8})...)
	body = append(body, element([]byte{0x42, 0x82}, []byte(docType))...)
	body = append(body, element([]byte{0x42, 0x87}, []byte{4})...)
	return append(append([]byte{0x1a, 0x45, 0xdf, 0xa3}, vint(len(body))...), body...)
}

type fixedClock struct{ now time.Time }

func (c *fixedClock) Now() time.Time { return c.now }

type seqIDs struct{ n int }

func (s *seqIDs) NewID() string {
	s.n++
	return "id" + string(rune('0'+s.n))
}

type noopQueue struct{}

func (noopQueue) Enqueue(context.Context, domain.CapsuleID) error { return nil }

var _ ports.ReconcileQueue = noopQueue{}
