package httpapi_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/app"
	"github.com/OrlojHQ/meridian/internal/httpapi"
	"github.com/OrlojHQ/meridian/internal/store/sqlite"
)

func TestMCPOAuthCallbackDoesNotEchoTheCode(t *testing.T) {
	const code = "callback-code-canary"
	ctx := t.Context()
	db, err := sqlite.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	service := app.NewService(db, clock{}, &claudeIDs{}, claudeQueue{})
	handler := httpapi.New(service, nil)
	planted := httptest.NewRecorder()
	handler.ServeHTTP(planted, httptest.NewRequest(http.MethodGet, "/mcp-oauth/callback?code="+code+"&state=not-a-real-state", nil))
	if planted.Code != http.StatusOK || strings.Contains(planted.Body.String(), code) || strings.Contains(planted.Body.String(), "not-a-real-state") {
		t.Fatalf("callback echoed the query: %d %s", planted.Code, planted.Body.String())
	}
	finished := httptest.NewRecorder()
	handler.ServeHTTP(finished, httptest.NewRequest(http.MethodGet, "/mcp-oauth/finished?result=ok&access_token=access-token-value", nil))
	if finished.Code != http.StatusOK || strings.Contains(finished.Body.String(), "access-token-value") || !strings.Contains(finished.Body.String(), "Connected.") {
		t.Fatalf("finished page = %s", finished.Body.String())
	}
}
