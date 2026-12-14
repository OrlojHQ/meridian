package httpapi_test

import (
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/OrlojHQ/meridian/internal/apiauth"
	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/httpapi"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
	"github.com/OrlojHQ/meridian/pkg/client"
)

func TestBoardCursor(t *testing.T) {
	ctx := principal.With(t.Context(), principal.Owner())
	store, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service := app.NewService(store, clock{}, &ids{}, idleQueue{})
	project, err := service.CreateProject(ctx, "board", "board")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Transact(ctx, func(tx ports.Transaction) error {
		for i := range 502 {
			id := fmt.Sprintf("capsule-%03d", i)
			c := domain.Capsule{
				ID: domain.CapsuleID(id), ProjectID: project.ID, Name: id,
				State: domain.CapsuleReady, DesiredState: domain.IntentReady,
				CreatedAt: project.CreatedAt, UpdatedAt: project.CreatedAt, ResourceVersion: 1,
			}
			if i == 0 {
				c.State, c.DesiredState = domain.CapsuleDeleted, domain.IntentDeleted
			}
			if err := tx.InsertCapsule(ctx, c); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	token, err := apiauth.ParseToken(isolationAPITokenValue)
	if err != nil {
		t.Fatal(err)
	}
	handler := httpapi.NewWithCapabilities(service, ports.ProviderCapabilities{Isolation: domain.IsolationContainer}, token)
	handler.SetReady(true)
	server := httptest.NewServer(handler)
	defer server.Close()
	api, err := client.NewClient(server.URL, testSecuritySource{token: isolationAPITokenValue})
	if err != nil {
		t.Fatal(err)
	}
	params := client.GetBoardParams{ProjectId: client.NewOptString(string(project.ID))}
	result, err := api.GetBoard(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	first := result.(*client.BoardPage)
	if !first.Truncated || first.NextCursor.Or("") == "" || len(first.Items) != 500 ||
		first.Items[0].Capsule.ID != "capsule-001" || first.Items[499].Capsule.ID != "capsule-500" {
		t.Fatalf("first page rows=%d cursor=%q", len(first.Items), first.NextCursor.Or(""))
	}
	params.Cursor = first.NextCursor
	result, err = api.GetBoard(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	last := result.(*client.BoardPage)
	if last.Truncated || last.NextCursor.IsSet() || len(last.Items) != 1 || last.Items[0].Capsule.ID != "capsule-501" {
		t.Fatalf("last page = %+v", last)
	}
	params.Cursor = client.NewOptString("bad!")
	if result, err := api.GetBoard(ctx, params); err != nil {
		t.Fatal(err)
	} else if _, ok := result.(*client.GetBoardBadRequest); !ok {
		t.Fatalf("invalid cursor returned %T", result)
	}
}
