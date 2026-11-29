package httpapi_test

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/apiauth"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/httpapi"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/secrets"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
	"github.com/OrlojHQ/meridian/internal/transcripts"
	"github.com/OrlojHQ/meridian/pkg/client"
)

func TestWorkQueueRoutes(t *testing.T) {
	ctx := principal.With(context.Background(), principal.Owner())
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	rt := &runtime{}
	service := app.NewService(store, clock{}, &ids{}, idleQueue{}, rt)
	transcriptKey, err := transcripts.NewInstallationKey("http-work-queue", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer transcriptKey.Zero()
	secretKey, err := secrets.OpenOrCreateKey(filepath.Join(t.TempDir(), "secret.key"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer secretKey.Zero()
	service.ConfigureThreads(rt, transcriptKey)
	service.ConfigureCoordination(idleCoordination{}, 0)
	service.ConfigureSecrets(secretKey)

	tokenValue := "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	token, err := apiauth.ParseToken(tokenValue)
	if err != nil {
		t.Fatal(err)
	}
	handler := httpapi.NewWithCapabilities(service, ports.ProviderCapabilities{
		Run: true, Structured: true, Coordination: true, Isolation: domain.IsolationContainer,
	}, token)
	handler.SetReady(true)
	server := httptest.NewServer(handler)
	defer server.Close()

	api, err := client.NewClient(server.URL, testSecuritySource{token: tokenValue})
	if err != nil {
		t.Fatal(err)
	}

	projRes, err := api.CreateProject(ctx, &client.CreateProjectRequest{
		Name: "work-queue",
		HarnessImages: []client.HarnessImage{
			{Name: "mock", ImageReference: "example@sha256:" + strings.Repeat("a", 64)},
		},
	}, client.CreateProjectParams{IdempotencyKey: "proj-q-1"})
	if err != nil {
		t.Fatal(err)
	}
	projectID := projRes.(*client.ProjectHeaders).Response.ID

	leadRes, err := api.CreateProjectThread(ctx, &client.CreateProjectThreadRequest{
		Harness:      "mock",
		Prompt:       client.NewOptString("lead"),
		Coordination: client.NewOptCoordinationPolicy(client.CoordinationPolicy{}),
	}, client.CreateProjectThreadParams{ProjectId: projectID, IdempotencyKey: "lead-q-1"})
	if err != nil {
		t.Fatal(err)
	}
	intent := leadRes.(*client.ProjectThreadIntentHeaders).Response
	var capsule domain.Capsule
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		var err error
		capsule, err = tx.GetCapsule(ctx, domain.CapsuleID(intent.CapsuleId))
		if err != nil {
			return err
		}
		previous := capsule.ResourceVersion
		capsule.State, capsule.ProviderResourceID = domain.CapsuleReady, "resource-lead-q"
		capsule.ResourceVersion++
		return tx.UpdateCapsule(ctx, capsule, previous)
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.ReconcileProjectThreadCapsule(principal.WithSystem(ctx), capsule); err != nil {
		t.Fatal(err)
	}
	threadID := intent.ThreadId

	// GET default empty queue.
	gotRes, err := api.GetThreadWorkQueue(context.Background(), client.GetThreadWorkQueueParams{ThreadId: threadID})
	if err != nil {
		t.Fatal(err)
	}
	q, ok := gotRes.(*client.WorkQueue)
	if !ok || len(q.Items) != 0 || q.MaxConcurrent != 1 {
		t.Fatalf("GET work-queue = %#v", gotRes)
	}

	// POST two items.
	add1Res, err := api.AddWorkQueueItem(context.Background(), &client.AddWorkQueueItemRequest{
		Title:    "PR 1",
		Prompt:   client.NewOptString("Do part 1"),
		IssueRef: client.NewOptString("#316"),
	}, client.AddWorkQueueItemParams{ThreadId: threadID, IdempotencyKey: "add-1"})
	if err != nil {
		t.Fatal(err)
	}
	item1, ok := add1Res.(*client.WorkQueueItem)
	if !ok || item1.Title != "PR 1" || item1.Prompt != "Do part 1" {
		t.Fatalf("POST item 1 = %#v", add1Res)
	}

	add2Res, err := api.AddWorkQueueItem(context.Background(), &client.AddWorkQueueItemRequest{
		Title:       "PR 2",
		Prompt:      client.NewOptString("Do part 2"),
		AfterItemId: client.NewOptString(item1.ID),
	}, client.AddWorkQueueItemParams{ThreadId: threadID, IdempotencyKey: "add-2"})
	if err != nil {
		t.Fatal(err)
	}
	item2, ok := add2Res.(*client.WorkQueueItem)
	if !ok || !item2.AfterItemId.Set || item2.AfterItemId.Value != item1.ID {
		t.Fatalf("POST item 2 = %#v", add2Res)
	}

	// PATCH settings + pause.
	gotRes, err = api.GetThreadWorkQueue(context.Background(), client.GetThreadWorkQueueParams{ThreadId: threadID})
	if err != nil {
		t.Fatal(err)
	}
	q = gotRes.(*client.WorkQueue)
	patchRes, err := api.UpdateThreadWorkQueue(context.Background(), &client.UpdateWorkQueueRequest{
		MaxConcurrent:           client.NewOptInt(2),
		Paused:                  client.NewOptBool(true),
		ExpectedResourceVersion: client.NewOptInt64(q.ResourceVersion),
	}, client.UpdateThreadWorkQueueParams{ThreadId: threadID, IdempotencyKey: "patch-q"})
	if err != nil {
		t.Fatal(err)
	}
	q, ok = patchRes.(*client.WorkQueue)
	if !ok || !q.Paused || q.MaxConcurrent != 2 {
		t.Fatalf("PATCH work-queue = %#v", patchRes)
	}

	// POST reorder.
	reorderRes, err := api.ReorderWorkQueue(context.Background(), &client.ReorderWorkQueueRequest{
		ItemIds:                 []string{item2.ID, item1.ID},
		ExpectedResourceVersion: q.ResourceVersion,
	}, client.ReorderWorkQueueParams{ThreadId: threadID, IdempotencyKey: "reorder-q"})
	if err != nil {
		t.Fatal(err)
	}
	q, ok = reorderRes.(*client.WorkQueue)
	if !ok || q.Items[0].ID != item2.ID || q.Items[1].ID != item1.ID {
		t.Fatalf("POST reorder = %#v", reorderRes)
	}

	// PATCH item state (skip).
	skipRes, err := api.UpdateWorkQueueItem(context.Background(), &client.UpdateWorkQueueItemRequest{
		State:                   client.NewOptUpdateWorkQueueItemRequestState(client.UpdateWorkQueueItemRequestStateSkipped),
		ExpectedResourceVersion: q.Items[0].ResourceVersion,
	}, client.UpdateWorkQueueItemParams{ThreadId: threadID, ItemId: item2.ID, IdempotencyKey: "skip-2"})
	if err != nil {
		t.Fatal(err)
	}
	updated, ok := skipRes.(*client.WorkQueueItem)
	if !ok || updated.State != client.WorkQueueItemStateSkipped {
		t.Fatalf("PATCH item skip = %#v", skipRes)
	}
}
