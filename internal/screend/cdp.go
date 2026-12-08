package screend

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	maxConsoleEntries = 100
	maxNetworkEntries = 100
	maxSnapshotNodes  = 160
)

// ActionRequest is one browser automation action sent from meridiand to meridian-screend.
type ActionRequest struct {
	Action      string  `json:"action"`
	URL         string  `json:"url,omitempty"`
	Ref         string  `json:"ref,omitempty"`
	X           float64 `json:"x,omitempty"`
	Y           float64 `json:"y,omitempty"`
	Button      string  `json:"button,omitempty"`
	DoubleClick bool    `json:"doubleClick,omitempty"`
	Text        string  `json:"text,omitempty"`
	Submit      bool    `json:"submit,omitempty"`
	Key         string  `json:"key,omitempty"`
	DeltaX      float64 `json:"deltaX,omitempty"`
	DeltaY      float64 `json:"deltaY,omitempty"`
	Width       int     `json:"width,omitempty"`
	Height      int     `json:"height,omitempty"`
	FullPage    bool    `json:"fullPage,omitempty"`
	Format      string  `json:"format,omitempty"`
}

// ElementRef maps a short ref (e1, e2, ...) to an interactive element's geometry.
type ElementRef struct {
	Ref    string  `json:"ref"`
	Role   string  `json:"role"`
	Name   string  `json:"name"`
	Tag    string  `json:"tag,omitempty"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

// ConsoleEntry is one bounded Runtime console or exception event.
type ConsoleEntry struct {
	Level     string    `json:"level"`
	Text      string    `json:"text"`
	Timestamp time.Time `json:"timestamp"`
}

// NetworkErrorEntry is one bounded failed/4xx/5xx Network event.
type NetworkErrorEntry struct {
	URL       string    `json:"url"`
	Method    string    `json:"method,omitempty"`
	Status    int       `json:"status,omitempty"`
	ErrorText string    `json:"errorText,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// ActionResponse is returned by POST /v1/browser/action.
type ActionResponse struct {
	OK            bool                `json:"ok"`
	URL           string              `json:"url,omitempty"`
	Title         string              `json:"title,omitempty"`
	Viewport      *ViewportSize       `json:"viewport,omitempty"`
	Snapshot      []ElementRef        `json:"snapshot,omitempty"`
	Text          string              `json:"text,omitempty"`
	ImageBase64   string              `json:"imageBase64,omitempty"`
	MediaType     string              `json:"mediaType,omitempty"`
	Width         int                 `json:"width,omitempty"`
	Height        int                 `json:"height,omitempty"`
	ConsoleLogs   []ConsoleEntry      `json:"consoleLogs,omitempty"`
	NetworkErrors []NetworkErrorEntry `json:"networkErrors,omitempty"`
}

type ViewportSize struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// CDPClient is a lightweight pure-Go Chrome DevTools Protocol client.
type CDPClient struct {
	cdpHTTPURL string
	httpClient *http.Client

	mu       sync.Mutex
	conn     *websocket.Conn
	nextID   atomic.Int64
	pending  map[int64]chan cdpReply
	readLoop bool
	closed   bool

	stateMu       sync.RWMutex
	currentURL    string
	viewport      ViewportSize
	refs          map[string]ElementRef
	consoleLogs   []ConsoleEntry
	networkErrors []NetworkErrorEntry
	reqURLs       map[string]struct{ url, method string }
}

type cdpReply struct {
	Result json.RawMessage
	Err    error
}

type cdpMessage struct {
	ID     int64           `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func NewCDPClient(cdpHTTPURL string) *CDPClient {
	if cdpHTTPURL == "" {
		cdpHTTPURL = "http://127.0.0.1:9222"
	}
	return &CDPClient{
		cdpHTTPURL: strings.TrimRight(cdpHTTPURL, "/"),
		httpClient: &http.Client{Timeout: 5 * time.Second},
		pending:    make(map[int64]chan cdpReply),
		viewport:   ViewportSize{Width: 1280, Height: 800},
		refs:       make(map[string]ElementRef),
		reqURLs:    make(map[string]struct{ url, method string }),
	}
}

func (c *CDPClient) CurrentURL() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.currentURL
}

func (c *CDPClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.conn != nil {
		err := c.conn.Close(websocket.StatusNormalClosure, "")
		c.conn = nil
		return err
	}
	return nil
}

func (c *CDPClient) ensureConnected(ctx context.Context) error {
	c.mu.Lock()
	if c.conn != nil && !c.closed {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()

	wsURL, err := c.discoverPageWSURL(ctx)
	if err != nil {
		return err
	}
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		return fmt.Errorf("dial CDP websocket: %w", err)
	}
	conn.SetReadLimit(32 << 20)

	c.mu.Lock()
	if c.conn != nil {
		c.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return nil
	}
	c.conn = conn
	c.closed = false
	if !c.readLoop {
		c.readLoop = true
		go c.reader(conn)
	}
	c.mu.Unlock()

	// Enable core domains so console logs and network errors stream continuously.
	_, _ = c.call(ctx, "Page.enable", nil)
	_, _ = c.call(ctx, "Runtime.enable", nil)
	_, _ = c.call(ctx, "Network.enable", nil)
	return nil
}

func (c *CDPClient) discoverPageWSURL(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cdpHTTPURL+"/json/list", nil)
	if err != nil {
		return "", err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("query CDP targets: %w", err)
	}
	defer resp.Body.Close()
	var targets []struct {
		Type                 string `json:"type"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&targets); err != nil {
		return "", err
	}
	for _, target := range targets {
		if target.Type == "page" && target.WebSocketDebuggerURL != "" {
			return target.WebSocketDebuggerURL, nil
		}
	}
	for _, target := range targets {
		if target.WebSocketDebuggerURL != "" {
			return target.WebSocketDebuggerURL, nil
		}
	}
	return "", errors.New("no CDP page target available")
}

func (c *CDPClient) reader(conn *websocket.Conn) {
	defer func() {
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		c.readLoop = false
		for id, ch := range c.pending {
			ch <- cdpReply{Err: errors.New("CDP connection closed")}
			delete(c.pending, id)
		}
		c.mu.Unlock()
	}()

	for {
		_, data, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		var msg cdpMessage
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg.ID != 0 {
			c.mu.Lock()
			ch := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.mu.Unlock()
			if ch != nil {
				var reply cdpReply
				if msg.Error != nil {
					reply.Err = fmt.Errorf("CDP error %d: %s", msg.Error.Code, msg.Error.Message)
				} else {
					reply.Result = msg.Result
				}
				ch <- reply
			}
			continue
		}
		c.handleEvent(msg.Method, msg.Params)
	}
}

func (c *CDPClient) handleEvent(method string, params json.RawMessage) {
	switch method {
	case "Runtime.consoleAPICalled":
		var ev struct {
			Type string `json:"type"`
			Args []struct {
				Value       any    `json:"value"`
				Description string `json:"description"`
			} `json:"args"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		parts := make([]string, 0, len(ev.Args))
		for _, arg := range ev.Args {
			if arg.Description != "" {
				parts = append(parts, arg.Description)
			} else if arg.Value != nil {
				parts = append(parts, fmt.Sprint(arg.Value))
			}
		}
		c.appendConsole(ConsoleEntry{
			Level:     ev.Type,
			Text:      truncateString(strings.Join(parts, " "), 512),
			Timestamp: time.Now().UTC(),
		})

	case "Runtime.exceptionThrown":
		var ev struct {
			ExceptionDetails struct {
				Text      string `json:"text"`
				Exception *struct {
					Description string `json:"description"`
				} `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return
		}
		text := ev.ExceptionDetails.Text
		if ev.ExceptionDetails.Exception != nil && ev.ExceptionDetails.Exception.Description != "" {
			text = ev.ExceptionDetails.Exception.Description
		}
		c.appendConsole(ConsoleEntry{
			Level:     "exception",
			Text:      truncateString(text, 512),
			Timestamp: time.Now().UTC(),
		})

	case "Network.requestWillBeSent":
		var ev struct {
			RequestID string `json:"requestId"`
			Request   struct {
				URL    string `json:"url"`
				Method string `json:"method"`
			} `json:"request"`
		}
		if json.Unmarshal(params, &ev) == nil && ev.RequestID != "" {
			c.stateMu.Lock()
			if len(c.reqURLs) > 512 {
				c.reqURLs = make(map[string]struct{ url, method string })
			}
			c.reqURLs[ev.RequestID] = struct{ url, method string }{ev.Request.URL, ev.Request.Method}
			c.stateMu.Unlock()
		}

	case "Network.responseReceived":
		var ev struct {
			RequestID string `json:"requestId"`
			Response  struct {
				URL    string `json:"url"`
				Status int    `json:"status"`
			} `json:"response"`
		}
		if json.Unmarshal(params, &ev) == nil && ev.Response.Status >= 400 {
			c.stateMu.Lock()
			info := c.reqURLs[ev.RequestID]
			c.stateMu.Unlock()
			c.appendNetworkError(NetworkErrorEntry{
				URL:       truncateString(ev.Response.URL, 512),
				Method:    info.method,
				Status:    ev.Response.Status,
				Timestamp: time.Now().UTC(),
			})
		}

	case "Network.loadingFailed":
		var ev struct {
			RequestID string `json:"requestId"`
			ErrorText string `json:"errorText"`
		}
		if json.Unmarshal(params, &ev) == nil {
			c.stateMu.Lock()
			info := c.reqURLs[ev.RequestID]
			c.stateMu.Unlock()
			c.appendNetworkError(NetworkErrorEntry{
				URL:       truncateString(info.url, 512),
				Method:    info.method,
				ErrorText: truncateString(ev.ErrorText, 256),
				Timestamp: time.Now().UTC(),
			})
		}
	}
}

func (c *CDPClient) appendConsole(entry ConsoleEntry) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	c.consoleLogs = append(c.consoleLogs, entry)
	if len(c.consoleLogs) > maxConsoleEntries {
		c.consoleLogs = append([]ConsoleEntry(nil), c.consoleLogs[len(c.consoleLogs)-maxConsoleEntries:]...)
	}
}

func (c *CDPClient) appendNetworkError(entry NetworkErrorEntry) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	c.networkErrors = append(c.networkErrors, entry)
	if len(c.networkErrors) > maxNetworkEntries {
		c.networkErrors = append([]NetworkErrorEntry(nil), c.networkErrors[len(c.networkErrors)-maxNetworkEntries:]...)
	}
}

func (c *CDPClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := c.ensureConnected(ctx); err != nil {
		return nil, err
	}
	id := c.nextID.Add(1)
	ch := make(chan cdpReply, 1)
	payload := map[string]any{"id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	conn := c.conn
	if conn == nil {
		c.mu.Unlock()
		return nil, errors.New("CDP not connected")
	}
	c.pending[id] = ch
	c.mu.Unlock()

	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, err
	}

	select {
	case reply := <-ch:
		return reply.Result, reply.Err
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

// ValidateBrowserURL allows only http:// and https:// URLs.
func ValidateBrowserURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return errors.New("URL must use http:// or https:// with a valid host")
	}
	return nil
}

// Execute runs one browser action against Chromium over CDP.
func (c *CDPClient) Execute(ctx context.Context, req ActionRequest) (ActionResponse, error) {
	switch req.Action {
	case "navigate":
		if err := ValidateBrowserURL(req.URL); err != nil {
			return ActionResponse{}, err
		}
		if _, err := c.call(ctx, "Page.navigate", map[string]any{"url": req.URL}); err != nil {
			return ActionResponse{}, err
		}
		c.stateMu.Lock()
		c.currentURL = req.URL
		c.stateMu.Unlock()
		return ActionResponse{OK: true, URL: req.URL}, nil

	case "snapshot":
		return c.snapshot(ctx)

	case "click":
		x, y, err := c.resolveCoords(req.Ref, req.X, req.Y)
		if err != nil {
			return ActionResponse{}, err
		}
		button := req.Button
		if button == "" {
			button = "left"
		}
		clicks := 1
		if req.DoubleClick {
			clicks = 2
		}
		for _, eventType := range []string{"mouseMoved", "mousePressed", "mouseReleased"} {
			if _, err := c.call(ctx, "Input.dispatchMouseEvent", map[string]any{
				"type":       eventType,
				"x":          x,
				"y":          y,
				"button":     button,
				"clickCount": clicks,
			}); err != nil {
				return ActionResponse{}, err
			}
		}
		return ActionResponse{OK: true, URL: c.CurrentURL()}, nil

	case "type":
		if req.Ref != "" {
			if _, err := c.Execute(ctx, ActionRequest{Action: "click", Ref: req.Ref}); err != nil {
				return ActionResponse{}, err
			}
		}
		if req.Text != "" {
			if _, err := c.call(ctx, "Input.insertText", map[string]any{"text": req.Text}); err != nil {
				return ActionResponse{}, err
			}
		}
		if req.Submit {
			if _, err := c.Execute(ctx, ActionRequest{Action: "press_key", Key: "Enter"}); err != nil {
				return ActionResponse{}, err
			}
		}
		return ActionResponse{OK: true, URL: c.CurrentURL()}, nil

	case "press_key":
		if req.Key == "" {
			return ActionResponse{}, errors.New("key is required")
		}
		for _, eventType := range []string{"keyDown", "keyUp"} {
			if _, err := c.call(ctx, "Input.dispatchKeyEvent", map[string]any{
				"type": eventType,
				"key":  req.Key,
			}); err != nil {
				return ActionResponse{}, err
			}
		}
		return ActionResponse{OK: true, URL: c.CurrentURL()}, nil

	case "scroll":
		x, y := req.X, req.Y
		if req.Ref != "" {
			var err error
			x, y, err = c.resolveCoords(req.Ref, 0, 0)
			if err != nil {
				return ActionResponse{}, err
			}
		} else if x == 0 && y == 0 {
			c.stateMu.RLock()
			x, y = float64(c.viewport.Width)/2, float64(c.viewport.Height)/2
			c.stateMu.RUnlock()
		}
		if _, err := c.call(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type":   "mouseWheel",
			"x":      x,
			"y":      y,
			"deltaX": req.DeltaX,
			"deltaY": req.DeltaY,
		}); err != nil {
			return ActionResponse{}, err
		}
		return ActionResponse{OK: true, URL: c.CurrentURL()}, nil

	case "back":
		raw, err := c.call(ctx, "Page.getNavigationHistory", nil)
		if err != nil {
			return ActionResponse{}, err
		}
		var hist struct {
			CurrentIndex int `json:"currentIndex"`
			Entries      []struct {
				ID  int    `json:"id"`
				URL string `json:"url"`
			} `json:"entries"`
		}
		if json.Unmarshal(raw, &hist) == nil && hist.CurrentIndex > 0 && hist.CurrentIndex-1 < len(hist.Entries) {
			entry := hist.Entries[hist.CurrentIndex-1]
			if _, err := c.call(ctx, "Page.navigateToHistoryEntry", map[string]any{"entryId": entry.ID}); err != nil {
				return ActionResponse{}, err
			}
			c.stateMu.Lock()
			c.currentURL = entry.URL
			c.stateMu.Unlock()
		}
		return ActionResponse{OK: true, URL: c.CurrentURL()}, nil

	case "reload":
		if _, err := c.call(ctx, "Page.reload", nil); err != nil {
			return ActionResponse{}, err
		}
		return ActionResponse{OK: true, URL: c.CurrentURL()}, nil

	case "viewport":
		if req.Width < 320 || req.Width > 3840 || req.Height < 240 || req.Height > 2160 {
			return ActionResponse{}, errors.New("viewport dimensions out of range")
		}
		if _, err := c.call(ctx, "Emulation.setDeviceMetricsOverride", map[string]any{
			"width":             req.Width,
			"height":            req.Height,
			"deviceScaleFactor": 1,
			"mobile":            false,
		}); err != nil {
			return ActionResponse{}, err
		}
		c.stateMu.Lock()
		c.viewport = ViewportSize{Width: req.Width, Height: req.Height}
		c.stateMu.Unlock()
		return ActionResponse{OK: true, URL: c.CurrentURL(), Viewport: &ViewportSize{Width: req.Width, Height: req.Height}}, nil

	case "screenshot":
		format := "png"
		mediaType := "image/png"
		if strings.EqualFold(req.Format, "webp") {
			format = "webp"
			mediaType = "image/webp"
		}
		params := map[string]any{"format": format}
		if req.FullPage {
			params["captureBeyondViewport"] = true
		}
		raw, err := c.call(ctx, "Page.captureScreenshot", params)
		if err != nil {
			return ActionResponse{}, err
		}
		var shot struct {
			Data string `json:"data"`
		}
		if err := json.Unmarshal(raw, &shot); err != nil || shot.Data == "" {
			return ActionResponse{}, errors.New("empty screenshot data from CDP")
		}
		if _, err := base64.StdEncoding.DecodeString(shot.Data); err != nil {
			return ActionResponse{}, errors.New("invalid base64 screenshot data from CDP")
		}
		c.stateMu.RLock()
		vp := c.viewport
		curURL := c.currentURL
		c.stateMu.RUnlock()
		return ActionResponse{
			OK:          true,
			URL:         curURL,
			ImageBase64: shot.Data,
			MediaType:   mediaType,
			Width:       vp.Width,
			Height:      vp.Height,
		}, nil

	case "console_logs":
		c.stateMu.RLock()
		logs := append([]ConsoleEntry(nil), c.consoleLogs...)
		curURL := c.currentURL
		c.stateMu.RUnlock()
		return ActionResponse{OK: true, URL: curURL, ConsoleLogs: logs}, nil

	case "network_errors":
		c.stateMu.RLock()
		errs := append([]NetworkErrorEntry(nil), c.networkErrors...)
		curURL := c.currentURL
		c.stateMu.RUnlock()
		return ActionResponse{OK: true, URL: curURL, NetworkErrors: errs}, nil

	default:
		return ActionResponse{}, fmt.Errorf("unsupported browser action %q", req.Action)
	}
}

const snapshotJS = `(() => {
  const selector = 'a,button,input,textarea,select,[role="button"],[role="link"],[role="textbox"],[role="checkbox"],[role="tab"],[contenteditable="true"]';
  const nodes = Array.from(document.querySelectorAll(selector)).slice(0, 160);
  const refs = [];
  let idx = 1;
  for (const el of nodes) {
    const r = el.getBoundingClientRect();
    if (r.width <= 0 || r.height <= 0) continue;
    const role = el.getAttribute('role') || el.tagName.toLowerCase();
    const name = (el.getAttribute('aria-label') || el.innerText || el.getAttribute('placeholder') || el.getAttribute('name') || '').trim().slice(0, 120);
    refs.push({
      ref: 'e' + (idx++),
      role,
      name,
      tag: el.tagName.toLowerCase(),
      x: Math.round(r.left + r.width / 2),
      y: Math.round(r.top + r.height / 2),
      width: Math.round(r.width),
      height: Math.round(r.height),
    });
  }
  return {
    url: location.href,
    title: document.title || '',
    viewport: { width: window.innerWidth, height: window.innerHeight },
    text: (document.body && document.body.innerText ? document.body.innerText : '').slice(0, 4096),
    snapshot: refs,
  };
})()`

func (c *CDPClient) snapshot(ctx context.Context) (ActionResponse, error) {
	raw, err := c.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    snapshotJS,
		"returnByValue": true,
	})
	if err != nil {
		return ActionResponse{}, err
	}
	var evalRes struct {
		Result struct {
			Value struct {
				URL      string       `json:"url"`
				Title    string       `json:"title"`
				Viewport ViewportSize `json:"viewport"`
				Text     string       `json:"text"`
				Snapshot []ElementRef `json:"snapshot"`
			} `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &evalRes); err != nil {
		return ActionResponse{}, err
	}
	val := evalRes.Result.Value
	if len(val.Snapshot) > maxSnapshotNodes {
		val.Snapshot = val.Snapshot[:maxSnapshotNodes]
	}
	refMap := make(map[string]ElementRef, len(val.Snapshot))
	for _, el := range val.Snapshot {
		refMap[el.Ref] = el
	}
	c.stateMu.Lock()
	if val.URL != "" {
		c.currentURL = val.URL
	}
	if val.Viewport.Width > 0 && val.Viewport.Height > 0 {
		c.viewport = val.Viewport
	}
	c.refs = refMap
	vp := c.viewport
	c.stateMu.Unlock()

	return ActionResponse{
		OK:       true,
		URL:      val.URL,
		Title:    val.Title,
		Viewport: &vp,
		Snapshot: val.Snapshot,
		Text:     val.Text,
	}, nil
}

func (c *CDPClient) resolveCoords(ref string, x, y float64) (float64, float64, error) {
	if ref == "" {
		return x, y, nil
	}
	c.stateMu.RLock()
	el, ok := c.refs[ref]
	c.stateMu.RUnlock()
	if !ok {
		return 0, 0, fmt.Errorf("element ref %q not found; run browser_snapshot first", ref)
	}
	return el.X, el.Y, nil
}

func truncateString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
