package app_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
	"github.com/OrlojHQ/meridian/internal/transcripts"
)

func TestProjectThreadProvisioningPromotionReplayAndFailure(t *testing.T) {
	ctx := operatorContext()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	ids := &testIDs{}
	queue := &recordingQueue{}
	runtime := &structuredRuntime{}
	key, err := transcripts.NewInstallationKey("project-thread-test", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	service := app.NewService(store, clock, ids, queue)
	service.ConfigureThreads(runtime, key)
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.InsertProject(ctx, domain.Project{
			OwnerUserID: domain.BootstrapOwnerID,
			ID:          "project-spawn", Name: "project", CreatedAt: now,
			UpdatedAt: now, ResourceVersion: 1,
		})
	}); err != nil {
		t.Fatal(err)
	}

	input := app.CreateProjectThreadInput{
		ProjectID: "project-spawn", Harness: "mock", Prompt: "never store this prompt",
		IdempotencyKey: "spawn-one",
	}
	created, err := service.CreateProjectThread(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if created.Intent.State != domain.ProjectThreadProvisioning {
		t.Fatalf("state = %s", created.Intent.State)
	}
	if _, err := service.GetThread(ctx, created.Intent.ThreadID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Thread existed before Capsule Ready: %v", err)
	}
	for _, path := range []string{store.Path(), store.Path() + "-wal"} {
		raw, readErr := os.ReadFile(path)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			t.Fatal(readErr)
		}
		if bytes.Contains(raw, []byte(input.Prompt)) {
			t.Fatalf("plaintext prompt found in %s", path)
		}
	}
	replayed, err := service.CreateProjectThread(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if replayed.Intent.ID != created.Intent.ID ||
		replayed.Intent.CapsuleID != created.Intent.CapsuleID ||
		replayed.Intent.ThreadID != created.Intent.ThreadID {
		t.Fatalf("idempotent replay changed resources: %#v / %#v", created, replayed)
	}
	different := input
	different.Prompt = "different"
	if _, err := service.CreateProjectThread(ctx, different); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("different idempotent request error = %v", err)
	}

	capsule := setProjectThreadCapsuleState(
		t, ctx, store, created.Intent.CapsuleID, domain.CapsuleReady,
	)
	if err := service.ReconcileProjectThreadCapsule(asSystem(ctx), capsule); err != nil {
		t.Fatal(err)
	}
	promoted, err := service.GetProjectThreadIntent(ctx, created.Intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if promoted.Intent.State != domain.ProjectThreadReady ||
		promoted.Thread == nil || promoted.Run == nil ||
		promoted.Thread.MessageCount != 1 {
		t.Fatalf("promoted result = %#v", promoted)
	}
	replayed, err = service.CreateProjectThread(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if replayed.Intent.ID != created.Intent.ID {
		t.Fatalf("ready replay intent = %s", replayed.Intent.ID)
	}
	runtime.mu.Lock()
	if runtime.starts[promoted.Intent.RunID] != 1 ||
		runtime.sends[string(promoted.Intent.MessageID)] != 1 {
		t.Fatalf("starts/sends = %#v/%#v", runtime.starts, runtime.sends)
	}
	runtime.mu.Unlock()

	failed, err := service.CreateProjectThread(ctx, app.CreateProjectThreadInput{
		ProjectID: "project-spawn", Harness: "mock", Prompt: "encrypted failure prompt",
		IdempotencyKey: "spawn-failed",
	})
	if err != nil {
		t.Fatal(err)
	}
	failedCapsule := setProjectThreadCapsuleState(
		t, ctx, store, failed.Intent.CapsuleID, domain.CapsuleFailed,
	)
	if err := service.ReconcileProjectThreadCapsule(asSystem(ctx), failedCapsule); err != nil {
		t.Fatal(err)
	}
	failedResult, err := service.GetProjectThreadIntent(ctx, failed.Intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if failedResult.Intent.State != domain.ProjectThreadFailed ||
		failedResult.Intent.FailureCode != "capsule_failed" {
		t.Fatalf("failed intent = %#v", failedResult.Intent)
	}
	if _, err := service.GetThread(ctx, failed.Intent.ThreadID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("failed provisioning created Thread: %v", err)
	}
	id, version := failedCapsule.ID, failedCapsule.ResourceVersion
	if _, err := service.RetryCapsule(ctx, id, version-1, "stale"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("stale retry: %v", err)
	}
	for range 2 {
		retried, err := service.RetryCapsule(ctx, id, version, "retry")
		if err != nil || retried.ID != id || retried.State != domain.CapsuleCreating || retried.ResourceVersion != version+1 {
			t.Fatalf("retry: %#v, %v", retried, err)
		}
	}
	ready := setProjectThreadCapsuleState(t, ctx, store, id, domain.CapsuleReady)
	for range 2 {
		if err := service.ReconcileProjectThreadCapsule(asSystem(ctx), ready); err != nil {
			t.Fatal(err)
		}
	}
	result, err := service.GetProjectThreadIntent(ctx, failed.Intent.ID)
	if err != nil || result.Intent.State != domain.ProjectThreadReady ||
		result.Thread == nil || result.Thread.ID != failed.Intent.ThreadID || result.Thread.MessageCount != 1 ||
		result.Run == nil || result.Run.ID != failed.Intent.RunID {
		t.Fatalf("retried intent: %#v, %v", result, err)
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.starts[failed.Intent.RunID] != 1 || runtime.sends[string(failed.Intent.MessageID)] != 1 {
		t.Fatal("retry must start and deliver exactly once")
	}
}

func TestProjectThreadWithoutPromptStartsIdle(t *testing.T) {
	ctx := operatorContext()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	runtime := &structuredRuntime{}
	key, err := transcripts.NewInstallationKey("project-thread-idle", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	service := app.NewService(store, &testClock{now: now}, &testIDs{}, &recordingQueue{})
	service.ConfigureThreads(runtime, key)
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.InsertProject(ctx, domain.Project{
			OwnerUserID: domain.BootstrapOwnerID,
			ID:          "project-idle", Name: "project", CreatedAt: now,
			UpdatedAt: now, ResourceVersion: 1,
		})
	}); err != nil {
		t.Fatal(err)
	}
	input := app.CreateProjectThreadInput{
		ProjectID: "project-idle", Harness: "mock", IdempotencyKey: "idle",
	}
	created, err := service.CreateProjectThread(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	withPrompt := input
	withPrompt.Prompt = "now with a prompt"
	if _, err := service.CreateProjectThread(ctx, withPrompt); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("replay with a prompt error = %v, want conflict", err)
	}
	capsule := setProjectThreadCapsuleState(
		t, ctx, store, created.Intent.CapsuleID, domain.CapsuleReady,
	)
	if err := service.ReconcileProjectThreadCapsule(asSystem(ctx), capsule); err != nil {
		t.Fatal(err)
	}
	promoted, err := service.GetProjectThreadIntent(ctx, created.Intent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if promoted.Intent.State != domain.ProjectThreadReady ||
		promoted.Thread == nil || promoted.Run == nil ||
		promoted.Thread.MessageCount != 0 {
		t.Fatalf("promoted result = %#v", promoted)
	}
	// A replay after promotion has nothing to deliver.
	if _, err := service.CreateProjectThread(ctx, input); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	starts, sends := runtime.starts[promoted.Intent.RunID], len(runtime.sends)
	runtime.mu.Unlock()
	if starts != 1 || sends != 0 {
		t.Fatalf("starts/sends = %d/%d, want 1/0", starts, sends)
	}

	sent, err := service.SendThreadMessage(
		ctx, promoted.Thread.ID, promoted.Thread.ResourceVersion, "first turn", "first", "",
	)
	if err != nil {
		t.Fatal(err)
	}
	if sent.Thread.MessageCount != 1 {
		t.Fatalf("message count after the first send = %d", sent.Thread.MessageCount)
	}
}

func TestProjectThreadRecoveryPromotesWithoutSending(t *testing.T) {
	ctx := operatorContext()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	runtime := &structuredRuntime{}
	key, err := transcripts.NewInstallationKey("project-thread-recovery", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	service := app.NewService(store, &testClock{now: now}, &testIDs{}, &recordingQueue{})
	service.ConfigureThreads(runtime, key)
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.InsertProject(ctx, domain.Project{
			OwnerUserID: domain.BootstrapOwnerID,
			ID:          "project-recovery", Name: "project", CreatedAt: now,
			UpdatedAt: now, ResourceVersion: 1,
		})
	}); err != nil {
		t.Fatal(err)
	}
	created, err := service.CreateProjectThread(ctx, app.CreateProjectThreadInput{
		ProjectID: "project-recovery", Harness: "mock", Prompt: "recover me",
		IdempotencyKey: "recovery",
	})
	if err != nil {
		t.Fatal(err)
	}
	setProjectThreadCapsuleState(t, ctx, store, created.Intent.CapsuleID, domain.CapsuleReady)
	if err := service.RecoverProjectThreads(asSystem(ctx)); err != nil {
		t.Fatal(err)
	}
	result, err := service.GetProjectThreadIntent(ctx, created.Intent.ID)
	if err != nil || result.Intent.State != domain.ProjectThreadReady {
		t.Fatalf("recovered intent = %#v, %v", result, err)
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.starts[created.Intent.RunID] != 1 {
		t.Fatalf("runtime starts = %#v", runtime.starts)
	}
	if runtime.sends[string(created.Intent.MessageID)] != 0 {
		t.Fatalf("recovery resent user message: %#v", runtime.sends)
	}
}

func TestCreateProjectThreadAllowlistsHarnessImage(t *testing.T) {
	ctx := operatorContext()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC)
	key, err := transcripts.NewInstallationKey("project-thread-images", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	service := app.NewService(store, &testClock{now: now}, &testIDs{}, &recordingQueue{})
	service.ConfigureThreads(&structuredRuntime{}, key)
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.InsertProject(ctx, domain.Project{
			OwnerUserID: domain.BootstrapOwnerID,
			ID:          "project-images", Name: "project", ImageReference: "meridian-capsule:dev",
			HarnessImages: []domain.HarnessImage{
				{Name: "opencode", ImageReference: "meridian-capsule-opencode:dev"},
				{Name: "mock", ImageReference: "meridian-capsule:dev"},
			},
			CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
		})
	}); err != nil {
		t.Fatal(err)
	}

	created, err := service.CreateProjectThread(ctx, app.CreateProjectThreadInput{
		ProjectID: "project-images", Harness: "opencode", Prompt: "use the allowlisted image",
		IdempotencyKey: "spawn-opencode",
	})
	if err != nil {
		t.Fatal(err)
	}
	capsule, err := service.GetCapsule(ctx, created.Intent.CapsuleID)
	if err != nil || capsule.ImageReference != "meridian-capsule-opencode:dev" {
		t.Fatalf("frozen image = %#v, %v", capsule, err)
	}
	if _, err := service.CreateProjectThread(ctx, app.CreateProjectThreadInput{
		ProjectID: "project-images", Harness: "pi", Prompt: "not allowlisted",
		IdempotencyKey: "spawn-pi",
	}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("unknown harness error = %v", err)
	}
}

func TestCreateProjectThreadRejectsNativeOnlyPackBeforeProvisioning(t *testing.T) {
	ctx := operatorContext()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	key, err := transcripts.NewInstallationKey("project-thread-packs", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	queue := &recordingQueue{}
	service := app.NewService(store, &testClock{now: now}, &testIDs{}, queue)
	service.ConfigureThreads(&structuredRuntime{}, key)
	// The official packs declare structured; a catalog that declares only
	// native for them must still stop spawn before provisioning.
	packs := domain.InstallationHarnessImages("meridian-capsule:dev", "")
	for index := range packs {
		packs[index].InteractionModes = []domain.HarnessInteractionMode{domain.HarnessInteractionNative}
	}
	service.ConfigureHarnessPacks(packs)
	projects := []domain.Project{
		{
			ID: "project-packs", Name: "packs", ImageReference: "meridian-capsule:dev",
			HarnessImages: []domain.HarnessImage{
				{Name: "claude", ImageReference: "meridian-capsule-claude:dev"},
				{Name: "codex", ImageReference: "meridian-capsule-codex:dev"},
				{Name: "opencode", ImageReference: "meridian-capsule-opencode:dev"},
				{Name: "pi", ImageReference: "meridian-capsule-pi:dev"},
				{Name: "mock", ImageReference: "meridian-capsule:dev"},
			},
		},
		{
			// Without an allowlist every name resolves to the default image.
			ID: "project-default-claude", Name: "default", ImageReference: "meridian-capsule-claude:dev",
		},
		{
			ID: "project-custom", Name: "custom", ImageReference: "meridian-capsule:dev",
			HarnessImages: []domain.HarnessImage{
				{Name: "claude", ImageReference: "example.test/claude-structured:1"},
			},
		},
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		for _, project := range projects {
			project.CreatedAt, project.UpdatedAt, project.ResourceVersion = now, now, 1
			project.OwnerUserID = domain.BootstrapOwnerID
			if err := tx.InsertProject(ctx, project); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		project domain.ProjectID
		harness string
	}{
		{"project-packs", "claude"},
		{"project-packs", "codex"},
		{"project-packs", "opencode"},
		{"project-packs", "pi"},
		{"project-default-claude", "claude"},
	} {
		_, err := service.CreateProjectThread(ctx, app.CreateProjectThreadInput{
			ProjectID: tc.project, Harness: tc.harness, Prompt: "give it a task",
			IdempotencyKey: "task-" + tc.harness,
		})
		if !errors.Is(err, domain.ErrUnsupported) || !strings.Contains(err.Error(), "runs only in a terminal") {
			t.Fatalf("%s/%s error = %v", tc.project, tc.harness, err)
		}
		page, err := service.ListCapsules(ctx, tc.project, "", 0, 100)
		if err != nil || len(page.Items) != 0 {
			t.Fatalf("%s/%s provisioned %#v, %v", tc.project, tc.harness, page.Items, err)
		}
	}
	queue.mu.Lock()
	enqueued := len(queue.ids)
	queue.mu.Unlock()
	if enqueued != 0 {
		t.Fatalf("rejected spawns enqueued %d Capsules", enqueued)
	}

	// mock and custom images have no catalog declaration; their Capsule's
	// profiles decide, so spawn proceeds as before.
	for _, tc := range []struct {
		project domain.ProjectID
		harness string
	}{
		{"project-packs", "mock"},
		{"project-custom", "claude"},
	} {
		created, err := service.CreateProjectThread(ctx, app.CreateProjectThreadInput{
			ProjectID: tc.project, Harness: tc.harness, Prompt: "give it a task",
			IdempotencyKey: "task-" + string(tc.project) + "-" + tc.harness,
		})
		if err != nil || created.Intent.State != domain.ProjectThreadProvisioning {
			t.Fatalf("%s/%s = %#v, %v", tc.project, tc.harness, created.Intent, err)
		}
	}
}

func TestCreateCapsuleForHarnessRejectsStructuredOnlyPackBeforeProvisioning(t *testing.T) {
	ctx := operatorContext()
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	queue := &recordingQueue{}
	service := app.NewService(store, &testClock{now: now}, &testIDs{}, queue)
	service.ConfigureHarnessPacks(domain.InstallationHarnessImages("meridian-capsule:dev", ""))
	project := domain.Project{
		OwnerUserID: domain.BootstrapOwnerID,
		ID:          "project-dsh", Name: "dsh", ImageReference: "meridian-capsule:dev",
		HarnessImages: []domain.HarnessImage{
			{Name: "dsh", ImageReference: "meridian-capsule-dsh:dev"},
			{Name: "claude", ImageReference: "meridian-capsule-claude:dev"},
		},
		CreatedAt: now, UpdatedAt: now, ResourceVersion: 1,
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.InsertProject(ctx, project)
	}); err != nil {
		t.Fatal(err)
	}

	_, err = service.CreateCapsuleForHarness(ctx, project.ID, "dsh-terminal", "dsh", "launch-dsh")
	if !errors.Is(err, domain.ErrUnsupported) || !strings.Contains(err.Error(), "no terminal session") {
		t.Fatalf("dsh launcher error = %v", err)
	}
	page, err := service.ListCapsules(ctx, project.ID, "", 0, 100)
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("rejected launcher provisioned %#v, %v", page.Items, err)
	}
	if _, err := service.CreateCapsuleForHarness(ctx, project.ID, "claude-terminal", "claude", "launch-claude"); err != nil {
		t.Fatalf("claude launcher = %v", err)
	}
}

func setProjectThreadCapsuleState(
	t *testing.T,
	ctx context.Context,
	store *sqlite.Store,
	id domain.CapsuleID,
	state domain.CapsuleState,
) domain.Capsule {
	t.Helper()
	var capsule domain.Capsule
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		var err error
		capsule, err = tx.GetCapsule(ctx, id)
		if err != nil {
			return err
		}
		previous := capsule.ResourceVersion
		capsule.State = state
		if state == domain.CapsuleReady {
			capsule.ProviderResourceID = "resource-" + string(id)
		}
		capsule.UpdatedAt = capsule.UpdatedAt.Add(time.Second)
		capsule.ResourceVersion++
		return tx.UpdateCapsule(ctx, capsule, previous)
	}); err != nil {
		t.Fatal(err)
	}
	return capsule
}
