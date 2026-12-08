package mcpgateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/domain"
)

func TestVirtualToolErrorRedactsInternalDetail(t *testing.T) {
	internal := errors.New("screen daemon request failed: dial unix /var/run/meridian/secret.sock: token=abc")
	if got := virtualToolError(internal); got.Message != "Tool call failed" || strings.Contains(got.Message, "secret") {
		t.Fatalf("internal error leaked to the agent: %+v", got)
	}
	if got := virtualToolError(fmt.Errorf("wrapped: %w", context.DeadlineExceeded)); strings.Contains(got.Message, "wrapped") {
		t.Fatalf("deadline error leaked detail: %+v", got)
	}

	invalid := fmt.Errorf("%w: URL must use http:// or https://\r\nInjected: header", domain.ErrInvalid)
	got := virtualToolError(invalid)
	if got.Code != -32602 || strings.ContainsAny(got.Message, "\r\n") || !strings.Contains(got.Message, "URL must use") {
		t.Fatalf("unexpected invalid-params error: %+v", got)
	}

	long := fmt.Errorf("%w: %s", domain.ErrConflict, strings.Repeat("界", 200))
	if got := virtualToolError(long); len(got.Message) > maxVirtualErrorBytes || !strings.HasSuffix(got.Message, "界") {
		t.Fatalf("expected a bounded, rune-safe message, got %d bytes", len(got.Message))
	}
}
