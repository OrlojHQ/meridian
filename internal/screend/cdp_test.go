package screend

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestCDPClientActionsAgainstMockServer(t *testing.T) {
	var mu sync.Mutex
	var methods []string

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/list" {
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/1"
			_ = json.NewEncoder(w).Encode([]map[string]string{{
				"type":                 "page",
				"webSocketDebuggerUrl": wsURL,
			}})
			return
		}
		if r.URL.Path == "/devtools/page/1" {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "")
			for {
				_, data, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				var req struct {
					ID     int64           `json:"id"`
					Method string          `json:"method"`
					Params json.RawMessage `json:"params"`
				}
				if json.Unmarshal(data, &req) != nil {
					continue
				}
				mu.Lock()
				methods = append(methods, req.Method)
				mu.Unlock()

				var result any = map[string]any{}
				switch req.Method {
				case "Runtime.evaluate":
					result = map[string]any{
						"result": map[string]any{
							"value": map[string]any{
								"url":      "http://localhost:3000/login",
								"title":    "Sign in",
								"viewport": map[string]int{"width": 1280, "height": 800},
								"text":     "Sign in to Meridian",
								"snapshot": []ElementRef{{
									Ref: "e1", Role: "button", Name: "Submit", X: 400, Y: 300, Width: 80, Height: 32,
								}},
							},
						},
					}
				case "Page.captureScreenshot":
					png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0}
					result = map[string]any{"data": base64.StdEncoding.EncodeToString(png)}
				}
				reply, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
				_ = conn.Write(r.Context(), websocket.MessageText, reply)

				// Emit a synthetic console error right after Page.navigate.
				if req.Method == "Page.navigate" {
					ev, _ := json.Marshal(map[string]any{
						"method": "Runtime.consoleAPICalled",
						"params": map[string]any{
							"type": "error",
							"args": []map[string]any{{"value": "hydration mismatch"}},
						},
					})
					_ = conn.Write(r.Context(), websocket.MessageText, ev)
				}
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	cdp := NewCDPClient(srv.URL)
	defer cdp.Close()
	ctx := context.Background()

	// Reject non-http(s) URLs.
	if _, err := cdp.Execute(ctx, ActionRequest{Action: "navigate", URL: "file:///etc/passwd"}); err == nil {
		t.Fatal("expected file:// URL to be rejected")
	}

	if _, err := cdp.Execute(ctx, ActionRequest{Action: "navigate", URL: "http://localhost:3000/login"}); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	snap, err := cdp.Execute(ctx, ActionRequest{Action: "snapshot"})
	if err != nil || len(snap.Snapshot) != 1 || snap.Snapshot[0].Ref != "e1" {
		t.Fatalf("snapshot = %+v, %v", snap, err)
	}
	if _, err := cdp.Execute(ctx, ActionRequest{Action: "click", Ref: "e1"}); err != nil {
		t.Fatalf("click by ref: %v", err)
	}
	shot, err := cdp.Execute(ctx, ActionRequest{Action: "screenshot"})
	if err != nil || shot.MediaType != "image/png" || shot.ImageBase64 == "" {
		t.Fatalf("screenshot = %+v, %v", shot, err)
	}
	logs, err := cdp.Execute(ctx, ActionRequest{Action: "console_logs"})
	if err != nil || len(logs.ConsoleLogs) == 0 || logs.ConsoleLogs[0].Text != "hydration mismatch" {
		t.Fatalf("console_logs = %+v, %v", logs, err)
	}
}

func TestCDPEnableFailureClearsConnection(t *testing.T) {
	var failPageEnable atomic.Bool
	failPageEnable.Store(true)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/list" {
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/page/1"
			_ = json.NewEncoder(w).Encode([]map[string]string{{
				"type":                 "page",
				"webSocketDebuggerUrl": wsURL,
			}})
			return
		}
		if r.URL.Path != "/devtools/page/1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			if req.Method == "Page.enable" && failPageEnable.CompareAndSwap(true, false) {
				reply, _ := json.Marshal(map[string]any{
					"id":    req.ID,
					"error": map[string]any{"code": -32000, "message": "enable failed"},
				})
				_ = conn.Write(r.Context(), websocket.MessageText, reply)
				continue
			}
			reply, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
			_ = conn.Write(r.Context(), websocket.MessageText, reply)
		}
	}))
	defer srv.Close()

	cdp := NewCDPClient(srv.URL)
	defer cdp.Close()
	if _, err := cdp.Execute(context.Background(), ActionRequest{Action: "navigate", URL: "http://example.com/"}); err == nil {
		t.Fatal("expected the first Page.enable to fail")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		cdp.mu.Lock()
		cleared := cdp.conn == nil
		cdp.mu.Unlock()
		if cleared || time.Now().After(deadline) {
			if !cleared {
				t.Fatal("a failed enable left the CDP connection installed")
			}
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := cdp.Execute(context.Background(), ActionRequest{Action: "navigate", URL: "http://example.com/ok"}); err != nil {
		t.Fatalf("expected a reconnect after the failed enable, got %v", err)
	}
}
