package httpapi

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/OrlojHQ/meridian/internal/gitgateway"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
)

const gzipMinBytes = 1024

var gzipWriterPool = sync.Pool{
	New: func() any {
		writer, _ := gzip.NewWriterLevel(io.Discard, 5)
		return writer
	},
}

func acceptsGzip(header string) bool {
	if header == "" {
		return false
	}
	for part := range strings.SplitSeq(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		encoding, params, hasParams := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(encoding), "gzip") {
			continue
		}
		if !hasParams {
			return true
		}
		allowed := true
		for param := range strings.SplitSeq(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q <= 0 {
					allowed = false
				}
			}
		}
		if allowed {
			return true
		}
	}
	return false
}

// shouldCompressRequest checks whether a request is eligible for HTTP gzip
// response compression. It explicitly excludes non-GET methods, WebSocket
// upgrades, SSE streams, gateways, and sensitive auth/token/secret routes to
// prevent BREACH attacks and avoid interfering with streaming/upgrade handlers.
func shouldCompressRequest(request *http.Request) bool {
	if request.Method != http.MethodGet {
		return false
	}
	if !acceptsGzip(request.Header.Get("Accept-Encoding")) {
		return false
	}
	if request.Header.Get("Upgrade") != "" ||
		strings.Contains(strings.ToLower(request.Header.Get("Connection")), "upgrade") {
		return false
	}
	p := request.URL.Path
	switch {
	case p == "/ui" || strings.HasPrefix(p, "/ui/"):
		return false
	case strings.HasPrefix(p, "/provider-gateway/"):
		return false
	case strings.HasPrefix(p, gitgateway.Prefix):
		return false
	case strings.HasPrefix(p, mcpgateway.Prefix):
		return false
	case p == "/auth" || strings.HasPrefix(p, "/auth/"):
		return false
	case p == "/secrets" || strings.HasPrefix(p, "/secrets/"):
		return false
	case strings.HasPrefix(p, "/personal-access-tokens"):
		return false
	case strings.HasPrefix(p, "/sessions"):
		return false
	case strings.HasPrefix(p, "/claude-login") || p == "/callback" || strings.HasPrefix(p, "/mcp-oauth/"):
		return false
	case strings.HasSuffix(p, "/blocks/stream") || strings.HasSuffix(p, "/events/stream"):
		return false
	case strings.HasSuffix(p, "/attach") || strings.HasSuffix(p, "/workspace"):
		return false
	}
	return true
}

type gzipResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	decided     bool
	compress    bool
	buf         bytes.Buffer
	gz          *gzip.Writer
}

func (w *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.status = code
	w.wroteHeader = true
	if !w.eligibleForGzip(code) {
		w.decided = true
		w.compress = false
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *gzipResponseWriter) eligibleForGzip(code int) bool {
	if code < 200 || code >= 300 || code == http.StatusNoContent || code == http.StatusNotModified {
		return false
	}
	header := w.Header()
	if header.Get("Content-Encoding") != "" {
		return false
	}
	if strings.Contains(strings.ToLower(header.Get("Cache-Control")), "no-store") {
		return false
	}
	contentType := strings.ToLower(header.Get("Content-Type"))
	if strings.HasPrefix(contentType, "text/event-stream") {
		return false
	}
	return strings.HasPrefix(contentType, "application/json")
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.decided {
		if w.compress {
			return w.gz.Write(p)
		}
		return w.ResponseWriter.Write(p)
	}
	if w.buf.Len()+len(p) < gzipMinBytes {
		return w.buf.Write(p)
	}
	w.activateGzip()
	if w.buf.Len() > 0 {
		if _, err := w.gz.Write(w.buf.Bytes()); err != nil {
			return 0, err
		}
		w.buf.Reset()
	}
	return w.gz.Write(p)
}

func (w *gzipResponseWriter) activateGzip() {
	w.decided = true
	w.compress = true
	header := w.Header()
	header.Del("Content-Length")
	header.Set("Content-Encoding", "gzip")
	addVaryAcceptEncoding(header)
	w.ResponseWriter.WriteHeader(w.status)
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(w.ResponseWriter)
	w.gz = gz
}

func (w *gzipResponseWriter) Flush() {
	if !w.wroteHeader {
		return
	}
	if !w.decided {
		w.decided = true
		w.compress = false
		w.ResponseWriter.WriteHeader(w.status)
		if w.buf.Len() > 0 {
			_, _ = w.ResponseWriter.Write(w.buf.Bytes())
			w.buf.Reset()
		}
	} else if w.compress && w.gz != nil {
		_ = w.gz.Flush()
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *gzipResponseWriter) finish() {
	if !w.wroteHeader {
		return
	}
	if w.compress && w.gz != nil {
		_ = w.gz.Close()
		w.gz.Reset(io.Discard)
		gzipWriterPool.Put(w.gz)
		w.gz = nil
		return
	}
	if !w.decided {
		w.decided = true
		addVaryAcceptEncoding(w.Header())
		w.ResponseWriter.WriteHeader(w.status)
		if w.buf.Len() > 0 {
			_, _ = w.ResponseWriter.Write(w.buf.Bytes())
			w.buf.Reset()
		}
	}
}

func addVaryAcceptEncoding(header http.Header) {
	for _, existing := range header.Values("Vary") {
		for part := range strings.SplitSeq(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "Accept-Encoding") {
				return
			}
		}
	}
	header.Add("Vary", "Accept-Encoding")
}

// checkETag sets the ETag response header and checks If-None-Match on GET/HEAD
// requests. When matched, it writes 304 Not Modified and returns true.
func checkETag(writer http.ResponseWriter, request *http.Request, tag string) bool {
	if tag == "" {
		return false
	}
	writer.Header().Set("ETag", tag)
	if request == nil || (request.Method != http.MethodGet && request.Method != http.MethodHead) {
		return false
	}
	if !etagMatchesValues(request.Header.Values("If-None-Match"), tag) {
		return false
	}
	if shouldCompressRequest(request) {
		addVaryAcceptEncoding(writer.Header())
	}
	writer.WriteHeader(http.StatusNotModified)
	return true
}

func etagMatchesValues(values []string, current string) bool {
	for _, value := range values {
		if etagMatches(value, current) {
			return true
		}
	}
	return false
}

func etagMatches(ifNoneMatch, current string) bool {
	if ifNoneMatch == "" || current == "" {
		return false
	}
	normalizedCurrent := strings.TrimPrefix(strings.TrimSpace(current), "W/")
	for part := range strings.SplitSeq(ifNoneMatch, ",") {
		candidate := strings.TrimSpace(part)
		if candidate == "*" {
			return true
		}
		if strings.TrimPrefix(candidate, "W/") == normalizedCurrent {
			return true
		}
	}
	return false
}

// writeJSONWithCompositeETag marshals value once, derives a strong ETag from
// its SHA-256 digest, honors If-None-Match with 304 Not Modified, and writes
// the JSON payload otherwise.
func writeJSONWithCompositeETag(writer http.ResponseWriter, request *http.Request, status int, value any) {
	encoded, err := json.Marshal(value)
	if err != nil {
		writeJSON(writer, status, value)
		return
	}
	encoded = append(encoded, '\n')
	sum := sha256.Sum256(encoded)
	tag := `"` + hex.EncodeToString(sum[:16]) + `"`
	if checkETag(writer, request, tag) {
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_, _ = writer.Write(encoded)
}
