package capsuleproto

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/coordproto"
	"github.com/OrlojHQ/meridian/internal/harnesssetup"
	"github.com/coder/websocket"
)

type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

type Error struct {
	Status int
	Code   string
}

type CaptureResponse struct {
	Archive io.ReadCloser
	Branch  string
	HEAD    string
	Dirty   string
}

func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("capsuled %s", e.Code)
	}
	return fmt.Sprintf("capsuled request failed with status %d", e.Status)
}

// ProtocolCode is the capsuled error.code, when the supervisor sent one.
func (e *Error) ProtocolCode() string {
	return e.Code
}

func NewClient(baseURL, token string, client *http.Client) (*Client, error) {
	if !strings.HasPrefix(baseURL, "http://127.0.0.1:") {
		return nil, fmt.Errorf("capsuled endpoint must use loopback HTTP")
	}
	if len(token) < 32 {
		return nil, fmt.Errorf("capsuled token is invalid")
	}
	if client == nil {
		client = http.DefaultClient
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    client,
	}, nil
}

// NewTLSClient reaches capsuled's pod-network listener (ADR 0065). It accepts
// only an https origin and a config pinned to one Capsule (see
// ClientTLSConfig), and builds its own transport so no proxy, HTTP/2, or
// default TLS setting applies.
func NewTLSClient(baseURL, token string, config *tls.Config) (*Client, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.Port() == "" ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.User != nil {
		return nil, fmt.Errorf("capsuled pod endpoint must be an https origin")
	}
	if config == nil || config.RootCAs == nil || config.ServerName == "" ||
		len(config.Certificates) != 1 || config.InsecureSkipVerify ||
		config.VerifyPeerCertificate != nil || config.MinVersion < tls.VersionTLS13 {
		return nil, fmt.Errorf("capsuled pod endpoint requires a pinned TLS 1.3 configuration")
	}
	if len(token) < 32 {
		return nil, fmt.Errorf("capsuled token is invalid")
	}
	pinned := config.Clone()
	pinned.NextProtos = []string{"http/1.1"}
	transport := &http.Transport{
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:     pinned,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   false,
		MaxIdleConns:        4,
		IdleConnTimeout:     30 * time.Second,
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    &http.Client{Transport: transport},
	}, nil
}

// CloseIdleConnections releases pooled connections when an operation's
// session ends.
func (c *Client) CloseIdleConnections() {
	c.http.CloseIdleConnections()
}

func (c *Client) websocketURL(path string) string {
	if rest, ok := strings.CutPrefix(c.baseURL, "https://"); ok {
		return "wss://" + rest + path
	}
	return strings.Replace(c.baseURL, "http://", "ws://", 1) + path
}

func (c *Client) Health(ctx context.Context) (ProbeResponse, error) {
	var response ProbeResponse
	if err := c.call(ctx, http.MethodGet, HealthPath, nil, &response, false); err != nil {
		return ProbeResponse{}, err
	}
	if response.Version != Version || response.Status != "ok" {
		return ProbeResponse{}, fmt.Errorf("capsuled returned incompatible health response")
	}
	return response, nil
}

func (c *Client) Status(ctx context.Context) (StatusResponse, error) {
	var response StatusResponse
	if err := c.call(ctx, http.MethodGet, StatusPath, nil, &response, true); err != nil {
		return StatusResponse{}, err
	}
	if response.Version != Version {
		return StatusResponse{}, fmt.Errorf("capsuled protocol version mismatch")
	}
	return response, nil
}

func (c *Client) Prepare(ctx context.Context, request PrepareRequest) (PrepareResponse, error) {
	var response PrepareResponse
	if err := c.call(ctx, http.MethodPost, PreparePath, request, &response, true); err != nil {
		return PrepareResponse{}, err
	}
	if response.Status != StateReady {
		return PrepareResponse{}, fmt.Errorf("capsuled preparation is %s", response.Status)
	}
	return response, nil
}

func (c *Client) StartRun(ctx context.Context, request RunStartRequest) (RunStatusResponse, error) {
	var response RunStatusResponse
	err := c.call(ctx, http.MethodPost, RunStartPath, request, &response, true)
	return response, err
}

func (c *Client) RunStatus(ctx context.Context, runID string) (RunStatusResponse, error) {
	var response RunStatusResponse
	err := c.call(ctx, http.MethodGet, "/v1/runs/"+url.PathEscape(runID), nil, &response, true)
	return response, err
}

func (c *Client) CancelRun(ctx context.Context, runID string) (RunStatusResponse, error) {
	var response RunStatusResponse
	err := c.call(ctx, http.MethodPost, "/v1/runs/"+url.PathEscape(runID)+"/cancel", struct{}{}, &response, true)
	return response, err
}

const (
	// Full v1 replies include the base64 output ring plus event envelopes and
	// metadata. Allow headroom for those without raising the general body limit.
	fullRunEventsLimit = 2 * defaultOutputLimit
	// Even 64-byte types with worst-case escaping fit at least 150 per page.
	maxSummaryPages = 16
)

func (c *Client) RunEvents(ctx context.Context, runID string, after uint64) (RunEventsResponse, error) {
	var response RunEventsResponse
	path := "/v1/runs/" + url.PathEscape(runID) + "/events?after=" + strconv.FormatUint(after, 10)
	err := c.callLimit(ctx, http.MethodGet, path, nil, &response, true, fullRunEventsLimit)
	return response, err
}

// RunEventSummaries drains a default ring in one provider operation. Bound
// both requests and items so a busy or misbehaving peer can't keep us polling.
func (c *Client) RunEventSummaries(ctx context.Context, runID string, after uint64) (RunEventSummariesResponse, error) {
	result := RunEventSummariesResponse{NextCursor: after}
	path := "/v1/runs/" + url.PathEscape(runID) + "/events?summary=1&after="
	limit := fullRunEventsLimit // Older v1 supervisors ignore summary and never send more.
	for range maxSummaryPages {
		var page RunEventSummariesResponse
		target := path + strconv.FormatUint(result.NextCursor, 10)
		if err := c.callLimit(ctx, http.MethodGet, target, nil, &page, true, limit); err != nil {
			return RunEventSummariesResponse{}, err
		}
		limit = defaultBodyLimit
		if err := page.validate(result.NextCursor); err != nil {
			return RunEventSummariesResponse{}, err
		}
		if page.Gap && len(result.Events) > 0 {
			// The ring rolled between requests. The Station can represent
			// only a leading gap; leave this gap for its next sync.
			break
		}
		result.Gap = result.Gap || page.Gap
		room := defaultEventLimit - len(result.Events)
		if len(page.Events) > room {
			result.Events = append(result.Events, page.Events[:room]...)
			result.NextCursor = result.Events[len(result.Events)-1].Sequence
			result.More = true
			break
		}
		result.Events = append(result.Events, page.Events...)
		result.NextCursor, result.More = page.NextCursor, page.More
		if !page.More || len(result.Events) == defaultEventLimit {
			break
		}
	}
	return result, nil
}

func (page RunEventSummariesResponse) validate(after uint64) error {
	cursor := after
	for i, event := range page.Events {
		gap := i == 0 && page.Gap
		if event.Sequence <= cursor || (event.Sequence-cursor > 1) != gap ||
			event.Type == "" || len(event.Type) > 64 {
			return errors.New("capsuled returned an invalid run event summary")
		}
		cursor = event.Sequence
	}
	if len(page.Events) == 0 && page.Gap && !page.More && page.NextCursor > after {
		return nil // Entire range evicted.
	}
	if page.NextCursor != cursor || (len(page.Events) == 0 && (page.More || page.Gap)) {
		return errors.New("capsuled returned an invalid run event cursor")
	}
	return nil
}

func (c *Client) StartStructured(
	ctx context.Context,
	request StructuredStartRequest,
) (StructuredStatusResponse, error) {
	var response StructuredStatusResponse
	err := c.callLimit(
		ctx, http.MethodPost, "/v1/structured/sessions", request, &response, true,
		adapterproto.MaxFrameBytes+defaultBodyLimit,
	)
	if err == nil {
		err = validateStructuredStatus(response)
	}
	return response, err
}

func (c *Client) StructuredStatus(
	ctx context.Context,
	runID string,
) (StructuredStatusResponse, error) {
	var response StructuredStatusResponse
	err := c.call(ctx, http.MethodGet,
		"/v1/structured/sessions/"+url.PathEscape(runID), nil, &response, true)
	if err == nil {
		err = validateStructuredStatus(response)
	}
	return response, err
}

func (c *Client) SendStructured(
	ctx context.Context,
	runID string,
	frame adapterproto.Frame,
) error {
	return c.callLimit(
		ctx, http.MethodPost,
		"/v1/structured/sessions/"+url.PathEscape(runID)+"/frames",
		StructuredSendRequest{Frame: frame}, &map[string]string{}, true,
		defaultBodyLimit,
	)
}

func (c *Client) StructuredEvents(
	ctx context.Context,
	runID string,
	after uint64,
	wait time.Duration,
) (StructuredEventsResponse, error) {
	if wait < 0 || wait > structuredMaxWait {
		return StructuredEventsResponse{}, errors.New("structured event wait is invalid")
	}
	path := "/v1/structured/sessions/" + url.PathEscape(runID) + "/events?after=" +
		strconv.FormatUint(after, 10) + "&waitMillis=" +
		strconv.FormatInt(wait.Milliseconds(), 10)
	var response StructuredEventsResponse
	err := c.callLimit(
		ctx, http.MethodGet, path, nil, &response, true,
		int64(adapterproto.MaxFrameBytes)*int64(defaultRunLimit),
	)
	if err == nil {
		err = validateStructuredEvents(response, after)
	}
	return response, err
}

func (c *Client) CancelStructured(
	ctx context.Context,
	runID string,
) (StructuredStatusResponse, error) {
	var response StructuredStatusResponse
	err := c.call(ctx, http.MethodPost,
		"/v1/structured/sessions/"+url.PathEscape(runID)+"/cancel",
		struct{}{}, &response, true)
	if err == nil {
		err = validateStructuredStatus(response)
	}
	return response, err
}

func (c *Client) HarnessProfiles(ctx context.Context) (HarnessProfilesResponse, error) {
	var response HarnessProfilesResponse
	err := c.call(ctx, http.MethodGet, "/v1/harness-profiles", nil, &response, true)
	return response, err
}

// Git limits apply to the raw prefix. Each byte can expand to a six-byte
// JSON escape, plus the response envelope (hashes, counters and flags).
func gitResponseLimit(rawBytes int64) int64 {
	return 6*rawBytes + 1024
}

func (c *Client) GitStatus(ctx context.Context) (GitResponse, error) {
	var response GitResponse
	err := c.callLimit(ctx, http.MethodGet, GitStatusPath, nil, &response, true, gitResponseLimit(defaultOutputLimit))
	return response, err
}

func (c *Client) GitDiff(ctx context.Context) (GitResponse, error) {
	var response GitResponse
	err := c.callLimit(ctx, http.MethodGet, GitDiffPath, nil, &response, true, gitResponseLimit(defaultOutputLimit))
	return response, err
}

func (c *Client) GitPatch(ctx context.Context, request GitPatchRequest) (GitPatchResponse, error) {
	values := url.Values{}
	if request.BaseCommit != "" {
		values.Set("base", request.BaseCommit)
	}
	if request.MaxBytes > 0 {
		values.Set("maxBytes", strconv.Itoa(request.MaxBytes))
	}
	if request.IncludePatch {
		values.Set("includePatch", "1")
	}
	path := GitPatchPath
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var response GitPatchResponse
	limit := 0
	if request.IncludePatch {
		limit = coordproto.DefaultPatchBytes
		if request.MaxBytes > 0 {
			limit = min(request.MaxBytes, coordproto.MaxPatchBytes)
		}
	}
	err := c.callLimit(ctx, http.MethodGet, path, nil, &response, true, gitResponseLimit(int64(limit)))
	return response, err
}

type GitPatchRequest struct {
	BaseCommit   string
	MaxBytes     int
	IncludePatch bool
}

func (c *Client) CaptureWorkspace(ctx context.Context) (CaptureResponse, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+CapturePath, nil)
	if err != nil {
		return CaptureResponse{}, err
	}
	c.authenticateRequest(request)
	response, err := c.http.Do(request)
	if err != nil {
		return CaptureResponse{}, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		_ = response.Body.Close()
		return CaptureResponse{}, &Error{Status: response.StatusCode}
	}
	decode := func(name string) (string, error) {
		value, err := base64.RawURLEncoding.DecodeString(response.Header.Get(name))
		return string(value), err
	}
	branch, branchErr := decode("Meridian-Git-Branch")
	head, headErr := decode("Meridian-Git-Head")
	dirty, dirtyErr := decode("Meridian-Git-Dirty")
	if err := errors.Join(branchErr, headErr, dirtyErr); err != nil {
		_ = response.Body.Close()
		return CaptureResponse{}, fmt.Errorf("decode capture metadata: %w", err)
	}
	return CaptureResponse{Archive: response.Body, Branch: branch, HEAD: head, Dirty: dirty}, nil
}

func (c *Client) RestoreWorkspace(ctx context.Context, digest string, archive io.Reader) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, c.baseURL+RestorePath, archive)
	if err != nil {
		return err
	}
	c.authenticateRequest(request)
	request.Header.Set("Content-Type", "application/x-tar")
	request.Header.Set("Meridian-Archive-SHA256", digest)
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var envelope struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&envelope)
		return &Error{Status: response.StatusCode, Code: envelope.Error.Code}
	}
	_, err = io.Copy(io.Discard, io.LimitReader(response.Body, defaultBodyLimit))
	return err
}

func (c *Client) BrowseList(
	ctx context.Context,
	request BrowseListRequest,
) (BrowseListResponse, error) {
	var response BrowseListResponse
	err := c.callLimit(
		ctx, http.MethodPost, BrowseListPath, request, &response, true,
		int64(maxBrowseEntries)*(maxBrowseNameBytes*6+128),
	)
	return response, err
}

func (c *Client) BrowseWrite(ctx context.Context, request BrowseWriteRequest) error {
	var response struct{}
	return c.callLimit(
		ctx, http.MethodPost, BrowseWritePath, request, &response, true, 4096,
	)
}

func (c *Client) BrowseRead(
	ctx context.Context,
	request BrowseReadRequest,
) (BrowseReadResponse, error) {
	var response BrowseReadResponse
	err := c.callLimit(
		ctx, http.MethodPost, BrowseReadPath, request, &response, true,
		2*maxBrowseFileBytes,
	)
	return response, err
}

func (c *Client) DeliveryState(ctx context.Context) (DeliveryStateResponse, error) {
	var response DeliveryStateResponse
	err := c.call(ctx, http.MethodGet, DeliveryPath+"/state", nil, &response, true)
	return response, err
}

func (c *Client) DeliveryCommit(
	ctx context.Context,
	request DeliveryCommitRequest,
) (DeliveryCommitResponse, error) {
	var response DeliveryCommitResponse
	err := c.call(
		ctx, http.MethodPost, DeliveryPath+"/commit", request, &response, true,
	)
	return response, err
}

func (c *Client) DeliveryPush(
	ctx context.Context,
	request DeliveryPushRequest,
) (DeliveryPushResponse, error) {
	var response DeliveryPushResponse
	err := c.call(
		ctx, http.MethodPost, DeliveryPath+"/push", request, &response, true,
	)
	return response, err
}

func (c *Client) StartShell(ctx context.Context, columns, rows uint16, github *harnesssetup.GitHubAccess) error {
	path := "/v1/shell?columns=" + strconv.FormatUint(uint64(columns), 10) + "&rows=" + strconv.FormatUint(uint64(rows), 10)
	var body any
	if github != nil {
		body = struct {
			GitHub *harnesssetup.GitHubAccess `json:"github"`
		}{GitHub: github}
	}
	err := c.call(ctx, http.MethodPost, path, body, &map[string]string{}, true)
	if github != nil {
		github.Wipe()
	}
	return err
}

func (c *Client) RefreshGitHubToken(ctx context.Context, token string) error {
	body := struct {
		Token string `json:"token"`
	}{Token: token}
	// capsuled answers {"ok":true}. A reply decoded as map[string]string
	// failed after the file was written, so the Station treated every
	// delivered refresh as failed and stopped refreshing.
	var reply struct {
		OK bool `json:"ok"`
	}
	err := c.call(ctx, http.MethodPost, "/v1/github/token", body, &reply, true)
	body.Token = ""
	return err
}

func (c *Client) AttachShell(ctx context.Context) (*websocket.Conn, error) {
	endpoint := c.websocketURL("/v1/shell/attach")
	headers := http.Header{}
	headers.Set(VersionHeader, Version)
	headers.Set("Authorization", "Bearer "+c.token)
	connection, response, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{
		HTTPClient: c.http, HTTPHeader: headers,
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	return connection, err
}

func (c *Client) Attach(ctx context.Context, runID string, after uint64) (*websocket.Conn, error) {
	endpoint := c.websocketURL(
		"/v1/runs/" + url.PathEscape(runID) + "/attach?after=" + strconv.FormatUint(after, 10))
	headers := http.Header{}
	headers.Set(VersionHeader, Version)
	headers.Set("Authorization", "Bearer "+c.token)
	connection, response, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{
		HTTPClient: c.http,
		HTTPHeader: headers,
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	return connection, err
}

func (c *Client) PreviewPorts(ctx context.Context) (PreviewPortsResponse, error) {
	var response PreviewPortsResponse
	err := c.call(ctx, http.MethodGet, PreviewsPath, nil, &response, true)
	return response, err
}

func (c *Client) ForwardPreviewHTTP(
	ctx context.Context,
	port uint16,
	input *http.Request,
) (int, http.Header, []byte, error) {
	if input == nil || input.URL == nil {
		return 0, nil, nil, errors.New("preview request is required")
	}
	path := PreviewsPath + "/" + strconv.Itoa(int(port)) + input.URL.EscapedPath()
	if input.URL.RawQuery != "" {
		path += "?" + input.URL.RawQuery
	}
	request, err := http.NewRequestWithContext(ctx, input.Method, c.baseURL+path, input.Body)
	if err != nil {
		return 0, nil, nil, err
	}
	request.Header = input.Header.Clone()
	c.authenticateRequest(request)
	transport := c.http.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	response, err := (&http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}).Do(request)
	if err != nil {
		return 0, nil, nil, err
	}
	defer response.Body.Close()
	body, err := readBoundedBody(response.Body, maxPreviewBodyBytes)
	if err != nil {
		return 0, nil, nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 600 {
		return 0, nil, nil, &Error{Status: response.StatusCode}
	}
	return response.StatusCode, response.Header.Clone(), body, nil
}

func (c *Client) AttachPreview(
	ctx context.Context,
	port uint16,
	path string,
	header http.Header,
) (*websocket.Conn, error) {
	endpoint := c.websocketURL(PreviewsPath + "/" + strconv.Itoa(int(port)) + path)
	headers := header.Clone()
	subprotocols := websocketSubprotocols(header)
	headers.Del("Sec-WebSocket-Protocol")
	headers.Set(VersionHeader, Version)
	headers.Set("Authorization", "Bearer "+c.token)
	connection, response, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{
		HTTPClient:   c.http,
		HTTPHeader:   headers,
		Subprotocols: subprotocols,
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	return connection, err
}

func (c *Client) call(
	ctx context.Context,
	method, path string,
	input, output any,
	authenticated bool,
) error {
	return c.callLimit(ctx, method, path, input, output, authenticated, defaultBodyLimit)
}

func (c *Client) callLimit(
	ctx context.Context,
	method, path string,
	input, output any,
	authenticated bool,
	responseLimit int64,
) error {
	var body io.Reader
	if input != nil {
		encoded, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	if input != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if authenticated {
		c.authenticateRequest(request)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var envelope struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&envelope)
		return &Error{Status: response.StatusCode, Code: envelope.Error.Code}
	}
	if output == nil {
		return nil
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, responseLimit))
	if err := decoder.Decode(output); err != nil {
		return fmt.Errorf("decode capsuled response: %w", err)
	}
	return nil
}

func (c *Client) authenticateRequest(request *http.Request) {
	request.Header.Set(VersionHeader, Version)
	request.Header.Set("Authorization", "Bearer "+c.token)
}
