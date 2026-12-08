package capsuleproto

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"

	"github.com/coder/websocket"
)

const (
	ScreenPreviewsPath        = "/v1/screen-preview"
	maxScreenPreviewBodyBytes = 16 << 20 // 16 MiB

	// ScreenPreviewAuthorizationHeader carries the screen browser's own
	// Authorization header from meridiand to capsuled. The Authorization
	// header on that hop is capsuled's supervisor token, which capsuled
	// never forwards to an app; it restores this value in its place.
	ScreenPreviewAuthorizationHeader = "X-Meridian-Preview-Authorization"
)

// ValidateScreenPreviewPath checks an escaped preview path and query: an
// absolute path with no dot segments (encoded or not), no backslash, and no
// control characters. A dot segment would let ServeMux redirect the request
// to another capsuled route.
func ValidateScreenPreviewPath(escapedPath, rawQuery string) error {
	if !strings.HasPrefix(escapedPath, "/") || strings.HasPrefix(escapedPath, "//") {
		return errors.New("invalid preview path")
	}
	if len(escapedPath)+len(rawQuery) > maxPreviewPathBytes {
		return errors.New("invalid preview path")
	}
	for _, r := range escapedPath + rawQuery {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return errors.New("invalid preview path")
		}
	}
	for _, segment := range strings.Split(escapedPath, "/") {
		decoded, err := url.PathUnescape(segment)
		if err != nil {
			return errors.New("invalid preview path")
		}
		if strings.ContainsAny(decoded, "\\\x00\r\n") {
			return errors.New("invalid preview path segment")
		}
		// An encoded slash must not hide a dot segment either.
		for _, piece := range strings.Split(decoded, "/") {
			if piece == "." || piece == ".." {
				return errors.New("invalid preview path segment")
			}
		}
	}
	return nil
}

func (s *Server) previewPortAllowed(port uint16) (bool, error) {
	if port < 1024 || port == 7777 || port == 7778 || s.isExcludedPreviewPort(port) {
		return false, nil
	}
	ports, cached, err := s.discoverPreviewPortsCached(false)
	if err != nil {
		return false, err
	}
	for _, p := range ports {
		if p == port {
			return true, nil
		}
	}
	if cached {
		ports, _, err = s.discoverPreviewPortsCached(true)
		if err != nil {
			return false, err
		}
		for _, p := range ports {
			if p == port {
				return true, nil
			}
		}
	}
	return false, nil
}

func (s *Server) forwardScreenPreview(writer http.ResponseWriter, request *http.Request) {
	port, pathValue, err := s.previewTarget(request)
	if err != nil {
		writeProtocolError(writer, http.StatusBadRequest, "invalid_preview_target")
		return
	}
	if !isWebSocketUpgrade(request) {
		s.forwardScreenPreviewHTTP(writer, request, port, pathValue)
		return
	}
	s.forwardScreenPreviewWebSocket(writer, request, port, pathValue)
}

// screenPreviewUpstreamHeader builds the header an app receives: the
// sanitized request header with the browser's own Authorization restored.
func screenPreviewUpstreamHeader(input http.Header) (http.Header, error) {
	header, err := sanitizeScreenPreviewHeader(input)
	if err != nil {
		return nil, err
	}
	if values := input.Values(ScreenPreviewAuthorizationHeader); len(values) > 0 {
		if len(values) != 1 || len(values[0]) > maxPreviewHeaderBytes ||
			strings.ContainsAny(values[0], "\x00\r\n") {
			return nil, errors.New("preview authorization is invalid")
		}
		header.Set("Authorization", values[0])
	}
	return header, nil
}

func (s *Server) forwardScreenPreviewHTTP(
	writer http.ResponseWriter,
	request *http.Request,
	port uint16,
	pathValue string,
) {
	header, err := screenPreviewUpstreamHeader(request.Header)
	if err != nil {
		writeProtocolError(writer, http.StatusRequestHeaderFieldsTooLarge, "preview_headers_too_large")
		return
	}
	body, err := readBoundedBody(request.Body, maxScreenPreviewBodyBytes)
	if err != nil {
		writeProtocolError(writer, http.StatusRequestEntityTooLarge, "preview_body_too_large")
		return
	}
	allowed, err := s.previewPortAllowed(port)
	if err != nil {
		writeProtocolError(writer, http.StatusInternalServerError, "preview_discovery_failed")
		return
	}
	if !allowed {
		writeProtocolError(writer, http.StatusNotFound, "preview_port_not_found")
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), s.config.PreviewTimeout)
	defer cancel()
	targetURL := &url.URL{
		Scheme:   "http",
		Host:     "127.0.0.1:" + strconv.Itoa(int(port)),
		Path:     pathValue,
		RawQuery: request.URL.RawQuery,
	}
	upstreamRequest, err := http.NewRequestWithContext(ctx, request.Method, targetURL.String(), bytes.NewReader(body))
	if err != nil {
		writeProtocolError(writer, http.StatusBadRequest, "invalid_preview_target")
		return
	}
	upstreamRequest.Header = header
	upstreamRequest.Host = "localhost:" + strconv.Itoa(int(port))
	client := &http.Client{
		Transport: s.previewTransportForPort(port),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(upstreamRequest)
	if err != nil {
		s.evictPreviewTransport(port)
		s.invalidatePreviewPortsCache()
		writeProtocolError(writer, http.StatusBadGateway, "preview_upstream_unavailable")
		return
	}
	defer response.Body.Close()

	responseHeader, err := sanitizeScreenPreviewHeader(response.Header)
	if err != nil {
		writeProtocolError(writer, http.StatusBadGateway, "preview_headers_too_large")
		return
	}
	responseBody, err := readBoundedBody(response.Body, maxScreenPreviewBodyBytes)
	if err != nil {
		writeProtocolError(writer, http.StatusBadGateway, "preview_body_too_large")
		return
	}
	responseHeader.Del("Content-Length")
	for name, values := range responseHeader {
		for _, value := range values {
			writer.Header().Add(name, value)
		}
	}
	writer.Header().Set(VersionHeader, Version)
	writer.WriteHeader(response.StatusCode)
	_, _ = writer.Write(responseBody)
}

func (s *Server) forwardScreenPreviewWebSocket(
	writer http.ResponseWriter,
	request *http.Request,
	port uint16,
	pathValue string,
) {
	allowed, err := s.previewPortAllowed(port)
	if err != nil || !allowed {
		writeProtocolError(writer, http.StatusNotFound, "preview_port_not_found")
		return
	}
	header, err := screenPreviewUpstreamHeader(request.Header)
	if err != nil {
		writeProtocolError(writer, http.StatusRequestHeaderFieldsTooLarge, "preview_headers_too_large")
		return
	}
	subprotocols := websocketSubprotocols(request.Header)
	targetURL := &url.URL{
		Scheme:   "ws",
		Host:     "127.0.0.1:" + strconv.Itoa(int(port)),
		Path:     pathValue,
		RawQuery: request.URL.RawQuery,
	}
	// The dial uses this port's transport and follows no redirect: an app
	// answering the upgrade with 3xx cannot steer it to another port,
	// capsuled itself, or a metadata address.
	upstream, resp, err := websocket.Dial(request.Context(), targetURL.String(), &websocket.DialOptions{
		HTTPClient: &http.Client{
			Transport: s.previewTransportForPort(port),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		HTTPHeader:   header,
		Host:         "localhost:" + strconv.Itoa(int(port)),
		Subprotocols: subprotocols,
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		writeProtocolError(writer, http.StatusBadGateway, "preview_upstream_unavailable")
		return
	}
	defer upstream.CloseNow()
	upstream.SetReadLimit(maxScreenPreviewBodyBytes)

	var acceptProtos []string
	if proto := upstream.Subprotocol(); proto != "" {
		acceptProtos = []string{proto}
	}
	downstream, err := websocket.Accept(writer, request, &websocket.AcceptOptions{
		Subprotocols: acceptProtos,
		// meridiand, authenticated by the supervisor token, is the only peer.
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer downstream.CloseNow()
	downstream.SetReadLimit(maxScreenPreviewBodyBytes)

	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	done := make(chan struct{}, 2)
	pump := func(dst, src *websocket.Conn) {
		defer func() { done <- struct{}{} }()
		for {
			mt, data, err := src.Read(ctx)
			if err != nil {
				return
			}
			if err := dst.Write(ctx, mt, data); err != nil {
				return
			}
		}
	}
	go pump(upstream, downstream)
	go pump(downstream, upstream)
	<-done
	cancel()
}

// sanitizeScreenPreviewHeader strips hop-by-hop headers, Meridian control
// headers, and Authorization, while preserving Cookie, Set-Cookie, and
// Location for the Capsule's own throwaway meridian-screen browser (ADR 0078).
// Authorization on a capsuled request is the supervisor token; an app's own
// Authorization travels as ScreenPreviewAuthorizationHeader.
func sanitizeScreenPreviewHeader(input http.Header) (http.Header, error) {
	connectionTokens := make(map[string]struct{})
	for _, value := range input.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			connectionTokens[textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(token))] = struct{}{}
		}
	}
	output := make(http.Header)
	count, size := 0, 0
	for name, values := range input {
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		if screenPreviewHeaderBlocked(canonical) {
			continue
		}
		if _, blocked := connectionTokens[canonical]; blocked {
			continue
		}
		for _, value := range values {
			count++
			size += len(canonical) + len(value)
			if count > maxPreviewHeaders || size > maxPreviewHeaderBytes ||
				strings.ContainsAny(canonical+value, "\x00\r\n") {
				return nil, errors.New("preview headers exceed bounds")
			}
			output.Add(canonical, value)
		}
	}
	return output, nil
}

func screenPreviewHeaderBlocked(name string) bool {
	if strings.HasPrefix(strings.ToLower(name), "x-meridian-") {
		return true
	}
	switch name {
	case "Authorization", "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"Proxy-Connection", "Trailer", "Transfer-Encoding", "Upgrade", "Te", "Host",
		"Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Extensions",
		"Sec-Websocket-Accept", "Sec-Websocket-Protocol",
		VersionHeader:
		return true
	default:
		return false
	}
}

// screenPreviewClientHeader prepares a browser request header for the
// capsuled hop: Meridian headers are dropped and the browser's Authorization
// moves to ScreenPreviewAuthorizationHeader before the supervisor token is set.
func screenPreviewClientHeader(input http.Header) http.Header {
	headers := make(http.Header, len(input))
	for name, values := range input {
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		if strings.HasPrefix(strings.ToLower(canonical), "x-meridian-") || canonical == "Authorization" {
			continue
		}
		headers[canonical] = append([]string(nil), values...)
	}
	if auth := input.Values("Authorization"); len(auth) > 0 {
		headers.Set(ScreenPreviewAuthorizationHeader, auth[0])
	}
	return headers
}

func (c *Client) noRedirectClient() *http.Client {
	transport := c.http.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// ForwardScreenPreviewHTTP forwards one HTTP request through capsuled's
// internal /v1/screen-preview/{port}/{path...} route preserving cookies and redirects.
func (c *Client) ForwardScreenPreviewHTTP(
	ctx context.Context,
	port uint16,
	input *http.Request,
) (int, http.Header, []byte, error) {
	if input == nil || input.URL == nil {
		return 0, nil, nil, errors.New("preview request is required")
	}
	escapedPath := input.URL.EscapedPath()
	if err := ValidateScreenPreviewPath(escapedPath, input.URL.RawQuery); err != nil {
		return 0, nil, nil, err
	}
	path := ScreenPreviewsPath + "/" + strconv.Itoa(int(port)) + escapedPath
	if input.URL.RawQuery != "" {
		path += "?" + input.URL.RawQuery
	}
	request, err := http.NewRequestWithContext(ctx, input.Method, c.baseURL+path, input.Body)
	if err != nil {
		return 0, nil, nil, err
	}
	request.Header = screenPreviewClientHeader(input.Header)
	c.authenticateRequest(request)
	response, err := c.noRedirectClient().Do(request)
	if err != nil {
		return 0, nil, nil, err
	}
	defer response.Body.Close()
	body, err := readBoundedBody(response.Body, maxScreenPreviewBodyBytes)
	if err != nil {
		return 0, nil, nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 600 {
		return 0, nil, nil, &Error{Status: response.StatusCode}
	}
	return response.StatusCode, response.Header.Clone(), body, nil
}

// AttachScreenPreview dials a WebSocket through capsuled's /v1/screen-preview route.
// path is the escaped path and optional query; the dial follows no redirect,
// so the supervisor token is never sent anywhere but this route.
func (c *Client) AttachScreenPreview(
	ctx context.Context,
	port uint16,
	path string,
	header http.Header,
) (*websocket.Conn, error) {
	escapedPath, rawQuery, _ := strings.Cut(path, "?")
	if err := ValidateScreenPreviewPath(escapedPath, rawQuery); err != nil {
		return nil, err
	}
	endpoint := c.websocketURL(ScreenPreviewsPath + "/" + strconv.Itoa(int(port)) + path)
	subprotocols := websocketSubprotocols(header)
	headers := screenPreviewClientHeader(header)
	headers.Del("Sec-WebSocket-Protocol")
	headers.Set(VersionHeader, Version)
	headers.Set("Authorization", "Bearer "+c.token)
	connection, response, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{
		HTTPClient:   c.noRedirectClient(),
		HTTPHeader:   headers,
		Subprotocols: subprotocols,
	})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	connection.SetReadLimit(maxScreenPreviewBodyBytes)
	return connection, nil
}
