package app_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

type fakeServiceRuntime struct {
	resolved      map[string]string
	resetCalls    int
	lastReset     ports.CapsuleServiceLaunch
	cancelOnReset context.CancelFunc
}

func (f *fakeServiceRuntime) ResolveImage(_ context.Context, ref string, _ bool) (string, error) {
	if pinned, ok := f.resolved[ref]; ok {
		return pinned, nil
	}
	if domain.ValidPinnedImage(ref) {
		return ref, nil
	}
	repo := strings.Split(ref, ":")[0]
	return repo + "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", nil
}

func (f *fakeServiceRuntime) StartCapsuleServices(_ context.Context, _ domain.CapsuleID, _ string, services []ports.CapsuleServiceLaunch, _ map[string]string) ([]ports.CapsuleServiceResult, error) {
	out := make([]ports.CapsuleServiceResult, len(services))
	for i, s := range services {
		out[i] = ports.CapsuleServiceResult{Name: s.Name, State: domain.CapsuleServiceReady}
	}
	return out, nil
}

func (f *fakeServiceRuntime) StopCapsuleServices(context.Context, domain.CapsuleID, string) error {
	return nil
}

func (f *fakeServiceRuntime) ResetCapsuleService(_ context.Context, _ domain.CapsuleID, _ string, service ports.CapsuleServiceLaunch, _ map[string]string, _ []uint16) (ports.CapsuleServiceResult, error) {
	f.resetCalls++
	f.lastReset = service
	if f.cancelOnReset != nil {
		f.cancelOnReset()
	}
	return ports.CapsuleServiceResult{Name: service.Name, State: domain.CapsuleServiceReady}, nil
}

func (f *fakeServiceRuntime) CleanupOrphanServices(context.Context) error { return nil }

func TestProjectServicesCRUDPinningOwnerIsolationAndReset(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := sqlite.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	key, err := secrets.OpenOrCreateKey(secrets.DefaultKeyPath(dir), true)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	svc := app.NewService(store, &testClock{now: now}, &testIDs{}, nopQueue{})
	svc.ConfigureSecrets(key)

	rt := &fakeServiceRuntime{}
	svc.ConfigureServices(rt, 2)

	pA, _ := principal.User(domain.BootstrapOwnerID)
	ownerA := principal.With(ctx, pA)
	otherUser := domain.User{
		ID: "usr-b", Issuer: "https://issuer.example", Subject: "sub-b",
		Role: domain.UserMember, CreatedAt: now,
	}
	if err := store.Transact(principal.WithSystem(ctx), func(tx ports.Transaction) error {
		return tx.InsertUser(ctx, otherUser)
	}); err != nil {
		t.Fatal(err)
	}
	pB, _ := principal.User(otherUser.ID)
	ownerB := principal.With(ctx, pB)

	project, err := svc.CreateProject(ownerA, "app-with-db", "idem-proj-1")
	if err != nil {
		t.Fatal(err)
	}

	// Create Postgres preset service.
	initSQL := "CREATE EXTENSION IF NOT EXISTS pgcrypto;"
	pg, err := svc.CreateProjectService(ownerA, project.ID, app.ProjectServiceInput{
		Preset:  domain.ServicePresetPostgres,
		InitSQL: &initSQL,
	})
	if err != nil {
		t.Fatalf("CreateProjectService postgres: %v", err)
	}
	if pg.Service.Name != "postgres" || pg.Service.Port != 5432 || !domain.ValidPinnedImage(pg.Service.ResolvedImage) {
		t.Fatalf("unexpected postgres service: %+v", pg.Service)
	}

	// Create custom service with sealed secret env and capsule template.
	custom, err := svc.CreateProjectService(ownerA, project.ID, app.ProjectServiceInput{
		Name:       "mailpit",
		Preset:     domain.ServicePresetCustom,
		Image:      "axllent/mailpit:v1.20",
		Port:       8025,
		Env:        map[string]string{"MP_MAX_MESSAGES": "500"},
		SecretEnv:  map[string]string{"MP_SMTP_AUTH": "secret-val"},
		CapsuleEnv: map[string]string{"MAIL_URL": "http://<host>:<port>"},
		TmpfsPaths: []string{"/data"},
	})
	if err != nil {
		t.Fatalf("CreateProjectService custom: %v", err)
	}
	if len(custom.SecretEnvKeys) != 1 || custom.SecretEnvKeys[0] != "MP_SMTP_AUTH" {
		t.Fatalf("expected secret key names without values, got %+v", custom.SecretEnvKeys)
	}

	// Cap at 2 per project enforced.
	if _, err := svc.CreateProjectService(ownerA, project.ID, app.ProjectServiceInput{
		Preset: domain.ServicePresetRedis,
	}); !errors.Is(err, domain.ErrResourceExhausted) {
		t.Fatalf("expected ErrResourceExhausted at cap, got %v", err)
	}

	// Team Mode owner isolation: ownerB cannot list or delete ownerA's project services.
	if _, err := svc.ListProjectServices(ownerB, project.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-owner list, got %v", err)
	}
	if err := svc.DeleteProjectService(ownerB, project.ID, pg.Service.ID, pg.Service.ResourceVersion); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-owner delete, got %v", err)
	}

	// Create Capsule with default (all enabled) services.
	cap1, err := svc.CreateCapsule(ownerA, project.ID, "with-services", "idem-cap-1")
	if err != nil {
		t.Fatalf("CreateCapsule: %v", err)
	}
	pinned, err := svc.ListCapsuleServices(ownerA, cap1.ID)
	if err != nil || len(pinned) != 2 {
		t.Fatalf("expected 2 pinned capsule services, got %d (%v)", len(pinned), err)
	}

	// Create Capsule opting out of services via ContextWithServices([]string{}).
	cap2, err := svc.CreateCapsule(app.ContextWithServices(ownerA, []string{}), project.ID, "no-services", "idem-cap-2")
	if err != nil {
		t.Fatalf("CreateCapsule opt-out: %v", err)
	}
	pinnedNone, err := svc.ListCapsuleServices(ownerA, cap2.ID)
	if err != nil || len(pinnedNone) != 0 {
		t.Fatalf("expected 0 pinned capsule services on opt-out, got %d (%v)", len(pinnedNone), err)
	}

	// Mark cap1 Ready with a provider resource and test ResetCapsuleService.
	if err := store.Transact(principal.WithSystem(ctx), func(tx ports.Transaction) error {
		cur, err := tx.GetCapsule(ctx, cap1.ID)
		if err != nil {
			return err
		}
		prev := cur.ResourceVersion
		cur.ProviderResourceID = "meridian-cap1"
		cur.State = domain.CapsuleReady
		cur.ResourceVersion++
		return tx.UpdateCapsule(ctx, cur, prev)
	}); err != nil {
		t.Fatal(err)
	}

	// Cross-owner reset must be denied.
	if _, err := svc.ResetCapsuleService(ownerB, cap1.ID, "postgres"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-owner reset, got %v", err)
	}

	resetView, err := svc.ResetCapsuleService(ownerA, cap1.ID, "postgres")
	if err != nil {
		t.Fatalf("ResetCapsuleService: %v", err)
	}
	if rt.resetCalls != 1 || rt.lastReset.Name != "postgres" || rt.lastReset.Env["POSTGRES_PASSWORD"] == "" || resetView.Service.State != domain.CapsuleServiceReady {
		t.Fatalf("unexpected reset result: calls=%d launch=%+v view=%+v", rt.resetCalls, rt.lastReset, resetView)
	}
}

func TestResetCapsuleServiceRecordsStateAfterCancel(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := sqlite.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	key, err := secrets.OpenOrCreateKey(secrets.DefaultKeyPath(dir), true)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	svc := app.NewService(store, &testClock{now: now}, &testIDs{}, nopQueue{})
	svc.ConfigureSecrets(key)
	resetCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	rt := &fakeServiceRuntime{cancelOnReset: cancel}
	svc.ConfigureServices(rt, 2)

	pA, _ := principal.User(domain.BootstrapOwnerID)
	ownerA := principal.With(ctx, pA)
	project, err := svc.CreateProject(ownerA, "app-with-db", "idem-proj-cancel")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateProjectService(ownerA, project.ID, app.ProjectServiceInput{
		Preset: domain.ServicePresetPostgres,
	}); err != nil {
		t.Fatal(err)
	}
	cap, err := svc.CreateCapsule(ownerA, project.ID, "with-services", "idem-cap-cancel")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Transact(principal.WithSystem(ctx), func(tx ports.Transaction) error {
		cur, err := tx.GetCapsule(ctx, cap.ID)
		if err != nil {
			return err
		}
		prev := cur.ResourceVersion
		cur.ProviderResourceID = "meridian-cap-cancel"
		cur.State = domain.CapsuleReady
		cur.ResourceVersion++
		return tx.UpdateCapsule(ctx, cur, prev)
	}); err != nil {
		t.Fatal(err)
	}

	ownerCtx := principal.With(resetCtx, pA)
	view, err := svc.ResetCapsuleService(ownerCtx, cap.ID, "postgres")
	if err != nil {
		t.Fatalf("ResetCapsuleService after cancel: %v", err)
	}
	if view.Service.State != domain.CapsuleServiceReady {
		t.Fatalf("state = %s", view.Service.State)
	}
	if resetCtx.Err() == nil {
		t.Fatal("expected the caller context to be cancelled during reset")
	}

	listed, err := svc.ListCapsuleServices(ownerA, cap.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Service.State != domain.CapsuleServiceReady {
		t.Fatalf("persisted services = %+v", listed)
	}
	page, err := svc.ListAuditRecords(ownerA, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, record := range page.Items {
		if record.Action == domain.AuditCapsuleServiceReset && record.Result == domain.AuditAllowed &&
			record.ObjectID == string(cap.ID)+"/postgres" {
			found = true
		}
	}
	if !found {
		t.Fatalf("audit record missing: %+v", page.Items)
	}
}
