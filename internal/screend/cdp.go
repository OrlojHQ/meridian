package screend

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

const (
	maxConsoleEntries  = 100
	maxNetworkEntries  = 100
	maxSnapshotNodes   = 160
	maxScreenshotBytes = 4 << 20
	maxCDPMessageBytes = 32 << 20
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

// cdpConn is one DevTools WebSocket and the calls waiting on it. Its reader
// goroutine fails exactly these calls when the socket closes, so a reconnect
// can never strand a call on a socket no goroutine reads.
type cdpConn struct {
	ws      *websocket.Conn
	pending map[int64]chan cdpReply
}

// CDPClient is a lightweight pure-Go Chrome DevTools Protocol client.
type CDPClient struct {
	cdpHTTPURL string
	httpClient *http.Client
	urlPolicy  func(string) error

	// connectMu serializes connection attempts.
	connectMu sync.Mutex

	mu     sync.Mutex
	conn   *cdpConn
	nextID atomic.Int64
	closed bool

	stateMu       sync.RWMutex
	currentURL    string
	mainFrameID   string
	viewport      ViewportSize
	screen        ViewportSize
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
		urlPolicy:  ValidateBrowserURL,
		viewport:   ViewportSize{Width: 1280, Height: 800},
		screen:     ViewportSize{Width: 1280, Height: 800},
		refs:       make(map[string]ElementRef),
		reqURLs:    make(map[string]struct{ url, method string }),
	}
}

// SetURLPolicy sets the check every navigation target must pass.
func (c *CDPClient) SetURLPolicy(policy func(string) error) {
	if policy != nil {
		c.urlPolicy = policy
	}
}

// SetScreenSize records the display size, the default viewport.
func (c *CDPClient) SetScreenSize(width, height int) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	c.screen = ViewportSize{Width: width, Height: height}
	c.viewport = c.screen
}

func (c *CDPClient) CurrentURL() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.currentURL
}

// Reachable reports whether Chromium's DevTools endpoint answers.
func (c *CDPClient) Reachable(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cdpHTTPURL+"/json/version", nil)
	if err != nil {
		return false
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// Close closes the DevTools connection; the client never reconnects after.
func (c *CDPClient) Close() error {
	c.mu.Lock()
	c.closed = true
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	if conn != nil {
		return conn.ws.Close(websocket.StatusNormalClosure, "")
	}
	return nil
}

// ensureConnected returns the live connection, dialing one if needed.
func (c *CDPClient) ensureConnected(ctx context.Context) (*cdpConn, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("CDP client is closed")
	}
	if conn := c.conn; conn != nil {
		c.mu.Unlock()
		return conn, nil
	}
	c.mu.Unlock()

	c.connectMu.Lock()
	defer c.connectMu.Unlock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("CDP client is closed")
	}
	if conn := c.conn; conn != nil {
		c.mu.Unlock()
		return conn, nil
	}
	c.mu.Unlock()

	wsURL, err := c.discoverPageWSURL(ctx)
	if err != nil {
		return nil, err
	}
	ws, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPClient: c.httpClient})
	if err != nil {
		return nil, fmt.Errorf("dial CDP websocket: %w", err)
	}
	ws.SetReadLimit(maxCDPMessageBytes)
	conn := &cdpConn{ws: ws, pending: make(map[int64]chan cdpReply)}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = ws.Close(websocket.StatusNormalClosure, "")
		return nil, errors.New("CDP client is closed")
	}
	c.conn = conn
	c.mu.Unlock()
	go c.reader(conn)

	// Enable core domains on this connection so console logs, network
	// errors, and navigations stream continuously.
	for _, method := range []string{"Page.enable", "Runtime.enable", "Network.enable"} {
		if _, err := c.callOn(ctx, conn, method, nil); err != nil {
			return nil, err
		}
	}
	return conn, nil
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
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&targets); err != nil {
		return "", err
	}
	base, err := url.Parse(c.cdpHTTPURL)
	if err != nil {
		return "", err
	}
	for _, pass := range []bool{true, false} {
		for _, target := range targets {
			if target.WebSocketDebuggerURL == "" || (pass && target.Type != "page") {
				continue
			}
			// The debugger URL must point back at the DevTools endpoint.
			parsed, err := url.Parse(target.WebSocketDebuggerURL)
			if err != nil || parsed.Host != base.Host {
				continue
			}
			return target.WebSocketDebuggerURL, nil
		}
	}
	return "", errors.New("no CDP page target available")
}

func (c *CDPClient) reader(conn *cdpConn) {
	defer func() {
		c.mu.Lock()
		if c.conn == conn {
			c.conn = nil
		}
		pending := conn.pending
		conn.pending = nil
		c.mu.Unlock()
		for _, ch := range pending {
			ch <- cdpReply{Err: errors.New("CDP connection closed")}
		}
	}()

	for {
		_, data, err := conn.ws.Read(context.Background())
		if err != nil {
			return
		}
		var msg cdpMessage
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg.ID != 0 {
			c.mu.Lock()
			ch := conn.pending[msg.ID]
			delete(conn.pending, msg.ID)
			c.mu.Unlock()
			if ch != nil {
				var reply cdpReply
				if msg.Error != nil {
					reply.Err = fmt.Errorf("CDP error %d: %s", msg.Error.Code, truncateString(msg.Error.Message, 256))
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
	case "Page.frameNavigated":
		var ev struct {
			Frame struct {
				ID       string `json:"id"`
				ParentID string `json:"parentId"`
				URL      string `json:"url"`
			} `json:"frame"`
		}
		if json.Unmarshal(params, &ev) == nil && ev.Frame.ParentID == "" {
			c.stateMu.Lock()
			c.mainFrameID = ev.Frame.ID
			c.currentURL = truncateString(ev.Frame.URL, 2048)
			c.stateMu.Unlock()
		}

	case "Page.navigatedWithinDocument":
		var ev struct {
			FrameID string `json:"frameId"`
			URL     string `json:"url"`
		}
		if json.Unmarshal(params, &ev) == nil {
			c.stateMu.Lock()
			if ev.FrameID != "" && ev.FrameID == c.mainFrameID {
				c.currentURL = truncateString(ev.URL, 2048)
			}
			c.stateMu.Unlock()
		}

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
			Level:     truncateString(ev.Type, 32),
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
			c.reqURLs[ev.RequestID] = struct{ url, method string }{
				truncateString(ev.Request.URL, 512), truncateString(ev.Request.Method, 16),
			}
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
				URL:       info.url,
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
	conn, err := c.ensureConnected(ctx)
	if err != nil {
		return nil, err
	}
	return c.callOn(ctx, conn, method, params)
}

// callOn sends one call on conn and waits for its reply.
func (c *CDPClient) callOn(ctx context.Context, conn *cdpConn, method string, params any) (json.RawMessage, error) {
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
	if conn.pending == nil {
		c.mu.Unlock()
		return nil, errors.New("CDP connection closed")
	}
	conn.pending[id] = ch
	c.mu.Unlock()

	if err := conn.ws.Write(ctx, websocket.MessageText, raw); err != nil {
		c.mu.Lock()
		if conn.pending != nil {
			delete(conn.pending, id)
		}
		c.mu.Unlock()
		return nil, err
	}

	select {
	case reply := <-ch:
		return reply.Result, reply.Err
	case <-ctx.Done():
		c.mu.Lock()
		if conn.pending != nil {
			delete(conn.pending, id)
		}
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

// ValidateBrowserURL allows only http:// and https:// URLs without credentials.
func ValidateBrowserURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
		parsed.User != nil {
		return errors.New("URL must use http:// or https:// with a valid host")
	}
	return nil
}

// keyDefinition is the DevTools description of one named key.
type keyDefinition struct {
	key     string
	code    string
	keyCode int
	text    string
}

var namedKeys = map[string]keyDefinition{
	"enter":      {key: "Enter", code: "Enter", keyCode: 13, text: "\r"},
	"tab":        {key: "Tab", code: "Tab", keyCode: 9},
	"escape":     {key: "Escape", code: "Escape", keyCode: 27},
	"esc":        {key: "Escape", code: "Escape", keyCode: 27},
	"backspace":  {key: "Backspace", code: "Backspace", keyCode: 8},
	"delete":     {key: "Delete", code: "Delete", keyCode: 46},
	"arrowup":    {key: "ArrowUp", code: "ArrowUp", keyCode: 38},
	"arrowdown":  {key: "ArrowDown", code: "ArrowDown", keyCode: 40},
	"arrowleft":  {key: "ArrowLeft", code: "ArrowLeft", keyCode: 37},
	"arrowright": {key: "ArrowRight", code: "ArrowRight", keyCode: 39},
	"home":       {key: "Home", code: "Home", keyCode: 36},
	"end":        {key: "End", code: "End", keyCode: 35},
	"pageup":     {key: "PageUp", code: "PageUp", keyCode: 33},
	"pagedown":   {key: "PageDown", code: "PageDown", keyCode: 34},
	"space":      {key: " ", code: "Space", keyCode: 32, text: " "},
	" ":          {key: " ", code: "Space", keyCode: 32, text: " "},
}

// resolveKey maps a key name or one printable character to its DevTools
// key, code, virtual key code, and text, so Enter submits forms and typed
// characters reach inputs.
func resolveKey(name string) (keyDefinition, error) {
	if def, ok := namedKeys[strings.ToLower(name)]; ok {
		return def, nil
	}
	if utf8.RuneCountInString(name) != 1 {
		return keyDefinition{}, fmt.Errorf("unsupported key %q", truncateString(name, 32))
	}
	r, _ := utf8.DecodeRuneInString(name)
	def := keyDefinition{key: name, text: name}
	switch {
	case r >= 'a' && r <= 'z':
		def.code, def.keyCode = "Key"+strings.ToUpper(name), int(r-'a'+'A')
	case r >= 'A' && r <= 'Z':
		def.code, def.keyCode = "Key"+name, int(r)
	case r >= '0' && r <= '9':
		def.code, def.keyCode = "Digit"+name, int(r)
	case r < 0x20 || r == 0x7f:
		return keyDefinition{}, fmt.Errorf("unsupported key %q", name)
	}
	return def, nil
}

func (c *CDPClient) pressKey(ctx context.Context, name string) error {
	def, err := resolveKey(name)
	if err != nil {
		return err
	}
	down := map[string]any{
		"type":                  "keyDown",
		"key":                   def.key,
		"code":                  def.code,
		"windowsVirtualKeyCode": def.keyCode,
		"nativeVirtualKeyCode":  def.keyCode,
	}
	if def.text != "" {
		down["text"] = def.text
		down["unmodifiedText"] = def.text
	} else {
		down["type"] = "rawKeyDown"
	}
	if _, err := c.call(ctx, "Input.dispatchKeyEvent", down); err != nil {
		return err
	}
	_, err = c.call(ctx, "Input.dispatchKeyEvent", map[string]any{
		"type":                  "keyUp",
		"key":                   def.key,
		"code":                  def.code,
		"windowsVirtualKeyCode": def.keyCode,
		"nativeVirtualKeyCode":  def.keyCode,
	})
	return err
}

// Execute runs one browser action against Chromium over CDP.
func (c *CDPClient) Execute(ctx context.Context, req ActionRequest) (ActionResponse, error) {
	switch req.Action {
	case "navigate":
		target := strings.TrimSpace(req.URL)
		if err := c.urlPolicy(target); err != nil {
			return ActionResponse{}, err
		}
		raw, err := c.call(ctx, "Page.navigate", map[string]any{"url": target})
		if err != nil {
			return ActionResponse{}, err
		}
		var nav struct {
			ErrorText string `json:"errorText"`
		}
		if json.Unmarshal(raw, &nav) == nil && nav.ErrorText != "" {
			return ActionResponse{}, fmt.Errorf("navigation failed: %s", truncateString(nav.ErrorText, 128))
		}
		c.stateMu.Lock()
		c.currentURL = target
		c.stateMu.Unlock()
		return ActionResponse{OK: true, URL: target}, nil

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
		if button != "left" && button != "right" && button != "middle" {
			return ActionResponse{}, errors.New("button must be left, right, or middle")
		}
		if _, err := c.call(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type": "mouseMoved", "x": x, "y": y,
		}); err != nil {
			return ActionResponse{}, err
		}
		clicks := 1
		if req.DoubleClick {
			clicks = 2
		}
		// A double click is two press/release pairs, the second with
		// clickCount 2, as a real mouse produces.
		for count := 1; count <= clicks; count++ {
			for _, eventType := range []string{"mousePressed", "mouseReleased"} {
				if _, err := c.call(ctx, "Input.dispatchMouseEvent", map[string]any{
					"type":       eventType,
					"x":          x,
					"y":          y,
					"button":     button,
					"clickCount": count,
				}); err != nil {
					return ActionResponse{}, err
				}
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
			if err := c.pressKey(ctx, "Enter"); err != nil {
				return ActionResponse{}, err
			}
		}
		return ActionResponse{OK: true, URL: c.CurrentURL()}, nil

	case "press_key":
		if req.Key == "" {
			return ActionResponse{}, errors.New("key is required")
		}
		if err := c.pressKey(ctx, req.Key); err != nil {
			return ActionResponse{}, err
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
			c.currentURL = truncateString(entry.URL, 2048)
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
		return c.screenshot(ctx, req)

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
		return ActionResponse{}, fmt.Errorf("unsupported browser action %q", truncateString(req.Action, 32))
	}
}

func (c *CDPClient) screenshot(ctx context.Context, req ActionRequest) (ActionResponse, error) {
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
	if base64.StdEncoding.DecodedLen(len(shot.Data)) > maxScreenshotBytes+3 {
		return ActionResponse{}, fmt.Errorf("screenshot exceeds %d bytes; capture the viewport or use webp", maxScreenshotBytes)
	}
	decoded, err := base64.StdEncoding.DecodeString(shot.Data)
	if err != nil {
		return ActionResponse{}, errors.New("invalid base64 screenshot data from CDP")
	}
	if len(decoded) > maxScreenshotBytes {
		return ActionResponse{}, fmt.Errorf("screenshot exceeds %d bytes; capture the viewport or use webp", maxScreenshotBytes)
	}
	c.stateMu.RLock()
	vp := c.viewport
	curURL := c.currentURL
	c.stateMu.RUnlock()
	width, height, ok := imageDimensions(decoded)
	if !ok {
		width, height = vp.Width, vp.Height
	}
	return ActionResponse{
		OK:          true,
		URL:         curURL,
		ImageBase64: shot.Data,
		MediaType:   mediaType,
		Width:       width,
		Height:      height,
	}, nil
}

// imageDimensions reads the pixel size from a PNG or WebP header.
func imageDimensions(data []byte) (int, int, bool) {
	if len(data) >= 24 && string(data[:8]) == "\x89PNG\r\n\x1a\n" && string(data[12:16]) == "IHDR" {
		return int(binary.BigEndian.Uint32(data[16:20])), int(binary.BigEndian.Uint32(data[20:24])), true
	}
	if len(data) < 30 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, 0, false
	}
	switch string(data[12:16]) {
	case "VP8X":
		w := 1 + (int(data[24]) | int(data[25])<<8 | int(data[26])<<16)
		h := 1 + (int(data[27]) | int(data[28])<<8 | int(data[29])<<16)
		return w, h, true
	case "VP8 ":
		w := int(binary.LittleEndian.Uint16(data[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(data[28:30]) & 0x3fff)
		return w, h, true
	case "VP8L":
		if data[20] != 0x2f {
			return 0, 0, false
		}
		b := data[21:25]
		w := 1 + (int(b[0]) | int(b[1]&0x3f)<<8)
		h := 1 + (int(b[1]>>6) | int(b[2])<<2 | int(b[3]&0x0f)<<10)
		return w, h, true
	}
	return 0, 0, false
}

// snapshotJS collects up to 160 visible interactive elements: hidden ones
// are skipped before the cap is applied, not after.
const snapshotJS = `(() => {
  const selector = 'a,button,input,textarea,select,[role="button"],[role="link"],[role="textbox"],[role="checkbox"],[role="tab"],[contenteditable="true"]';
  const refs = [];
  let idx = 1;
  for (const el of document.querySelectorAll(selector)) {
    if (refs.length >= 160) break;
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
	val.URL = truncateString(val.URL, 2048)
	val.Title = truncateString(val.Title, 256)
	val.Text = truncateString(val.Text, 4096)
	refMap := make(map[string]ElementRef, len(val.Snapshot))
	for i := range val.Snapshot {
		val.Snapshot[i].Name = truncateString(val.Snapshot[i].Name, 120)
		val.Snapshot[i].Role = truncateString(val.Snapshot[i].Role, 32)
		val.Snapshot[i].Tag = truncateString(val.Snapshot[i].Tag, 32)
		refMap[val.Snapshot[i].Ref] = val.Snapshot[i]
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
		return 0, 0, fmt.Errorf("element ref %q not found; run browser_snapshot first", truncateString(ref, 16))
	}
	return el.X, el.Y, nil
}

// truncateString shortens s to at most max bytes without splitting a rune.
func truncateString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
