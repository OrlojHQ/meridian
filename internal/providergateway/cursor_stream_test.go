package providergateway

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// listenerReadTimeout stands in for the short ReadTimeout on meridiand's API
// listener and the local TLS gateway listener, scaled down for the test.
const listenerReadTimeout = 500 * time.Millisecond

// startCursorGateway serves a Cursor gateway on a real HTTP/1.1 listener with
// a short read deadline, in front of upstream. It returns the gateway origin
// and a lease.
func startCursorGateway(t *testing.T, upstream *httptest.Server) (string, string) {
	t.Helper()
	g := New(func(context.Context, Lease) (Upstream, error) {
		return Upstream{Key: "cursor-upstream-access-token"}, nil
	}, Options{})
	g.upstream[Cursor] = upstream.URL
	g.client = upstream.Client()
	lease, err := g.Issue(Lease{Connection: "c1", Project: "p1", Capsule: "cap1", Harness: "grok", Provider: Cursor})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &http.Server{
		Handler:           g,
		ReadHeaderTimeout: listenerReadTimeout,
		ReadTimeout:       listenerReadTimeout,
		IdleTimeout:       5 * time.Second,
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return "http://" + listener.Addr().String(), lease
}

// A bidirectional ConnectRPC stream such as AgentService/Run keeps its request
// body open while responses flow back. It must outlive the listener's read
// deadline, and each response must arrive while the request is still open.
func TestCursorStreamOutlivesListenerReadTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).EnableFullDuplex()
		w.Header().Set("Content-Type", r.Header.Get("Content-Type"))
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		lines := bufio.NewScanner(r.Body)
		for lines.Scan() {
			_, _ = io.WriteString(w, "echo:"+lines.Text()+"\n")
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(upstream.Close)
	origin, lease := startCursorGateway(t, upstream)

	body, send := io.Pipe()
	t.Cleanup(func() { _ = send.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		origin+"/provider-gateway/cursor/agent.v1.AgentService/Run", body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+lease)
	req.Header.Set("Content-Type", "application/connect+proto")

	frames := []string{"start", "after-deadline", "well-after-deadline"}
	go func() { _, _ = io.WriteString(send, frames[0]+"\n") }()
	start := time.Now()
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("Run status = %d", response.StatusCode)
	}
	replies := bufio.NewScanner(response.Body)
	for i, frame := range frames {
		if !replies.Scan() {
			t.Fatalf("stream ended after %d of %d replies at %s: %v",
				i, len(frames), time.Since(start).Round(time.Millisecond), replies.Err())
		}
		if got := replies.Text(); got != "echo:"+frame {
			t.Fatalf("reply %d = %q, want %q", i, got, "echo:"+frame)
		}
		if i == 0 && time.Since(start) >= listenerReadTimeout {
			t.Fatalf("first reply was held until %s; the gateway must not drain the open request first",
				time.Since(start).Round(time.Millisecond))
		}
		if i+1 < len(frames) {
			// Hold the stream open past the listener's read deadline.
			time.Sleep(listenerReadTimeout + 200*time.Millisecond)
			if _, err := io.WriteString(send, frames[i+1]+"\n"); err != nil {
				t.Fatalf("send frame %d: %v", i+1, err)
			}
		}
	}
	_ = send.Close()
	if replies.Scan() {
		t.Fatalf("unexpected extra reply %q", replies.Text())
	}
}

// stalledBody sends its first byte, then stalls before the rest.
type stalledBody struct {
	head, rest string
	stall      time.Duration
	sent       bool
}

func (b *stalledBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, b.head), nil
	}
	time.Sleep(b.stall)
	if b.rest == "" {
		return 0, io.EOF
	}
	n := copy(p, b.rest)
	b.rest = b.rest[n:]
	return n, nil
}

// A buffered (non-streaming) Cursor call keeps the listener's read deadline:
// a client that stalls its request body is cut off and nothing is forwarded.
func TestCursorBufferedCallKeepsListenerReadTimeout(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)
	origin, lease := startCursorGateway(t, upstream)

	payload := `{"slow":"body"}`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		origin+"/provider-gateway/cursor/aiserver.v1.DashboardService/GetMe",
		&stalledBody{head: payload[:1], rest: payload[1:], stall: 3 * listenerReadTimeout})
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(len(payload))
	req.Header.Set("Authorization", "Bearer "+lease)
	req.Header.Set("Content-Type", "application/proto")

	response, err := http.DefaultClient.Do(req)
	if err == nil {
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if response.StatusCode == http.StatusOK {
			t.Fatalf("stalled buffered call succeeded: %s", strings.TrimSpace(string(body)))
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("stalled buffered call reached upstream %d times", n)
	}
}
