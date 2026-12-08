package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const contentSecurityPolicy = "default-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'; img-src 'self' data:; media-src 'self'; font-src 'self'; style-src 'self'; script-src 'self'; connect-src 'self' ws://127.0.0.1:* ws://localhost:* ws://[::1]:*"

type cachedAsset struct {
	raw         []byte
	gzipped     []byte
	etag        string
	contentType string
}

var (
	assetCacheOnce sync.Once
	assetCache     map[string]cachedAsset
)

func loadAssetCache() map[string]cachedAsset {
	assetCacheOnce.Do(func() {
		files := assets()
		cache := map[string]cachedAsset{}
		_ = fs.WalkDir(files, ".", func(name string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return nil
			}
			raw, readErr := fs.ReadFile(files, name)
			if readErr != nil {
				return nil
			}
			sum := sha256.Sum256(raw)
			etag := `"` + hex.EncodeToString(sum[:16]) + `"`
			contentType := assetContentType(name, raw)
			var gzipped []byte
			if shouldPrecompress(name, len(raw)) {
				var buf bytes.Buffer
				if gz, gzErr := gzip.NewWriterLevel(&buf, gzip.BestCompression); gzErr == nil {
					if _, writeErr := gz.Write(raw); writeErr == nil && gz.Close() == nil && buf.Len() < len(raw) {
						gzipped = buf.Bytes()
					}
				}
			}
			cache[name] = cachedAsset{
				raw:         raw,
				gzipped:     gzipped,
				etag:        etag,
				contentType: contentType,
			}
			return nil
		})
		assetCache = cache
	})
	return assetCache
}

func assetContentType(name string, raw []byte) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json", ".map":
		return "application/json; charset=utf-8"
	case ".wasm":
		return "application/wasm"
	}
	if detected := mime.TypeByExtension(filepath.Ext(name)); detected != "" {
		return detected
	}
	return http.DetectContentType(raw)
}

func shouldPrecompress(name string, size int) bool {
	if size < 256 {
		return false
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".html", ".js", ".mjs", ".css", ".svg", ".json", ".map", ".txt", ".xml", ".wasm":
		return true
	default:
		return false
	}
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

// Handler returns a same-origin SPA handler mounted beneath /ui/.
func Handler() http.Handler {
	cache := loadAssetCache()
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		setSecurityHeaders(writer.Header())
		if request.Method != http.MethodGet && request.Method != http.MethodHead {
			http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if request.URL.Path == "/" || request.URL.Path == "/ui" {
			http.Redirect(writer, request, "/ui/", http.StatusTemporaryRedirect)
			return
		}
		if !strings.HasPrefix(request.URL.Path, "/ui/") {
			http.NotFound(writer, request)
			return
		}

		name := strings.TrimPrefix(path.Clean(request.URL.Path), "/ui/")
		if name == "" || name == "." {
			name = "index.html"
		}
		asset, ok := cache[name]
		if !ok {
			if strings.HasPrefix(name, "assets/") {
				http.NotFound(writer, request)
				return
			}
			name = "index.html"
			asset, ok = cache[name]
			if !ok {
				http.Error(writer, "UI unavailable", http.StatusInternalServerError)
				return
			}
		}

		if name == "index.html" {
			writer.Header().Set("Cache-Control", "no-cache")
		} else if strings.HasPrefix(name, "assets/") {
			writer.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			writer.Header().Set("Cache-Control", "no-cache")
		}
		writer.Header().Set("ETag", asset.etag)
		if len(asset.gzipped) > 0 {
			writer.Header().Add("Vary", "Accept-Encoding")
		}
		if etagMatchesValues(request.Header.Values("If-None-Match"), asset.etag) {
			writer.WriteHeader(http.StatusNotModified)
			return
		}

		writer.Header().Set("Content-Type", asset.contentType)
		payload := asset.raw
		if len(asset.gzipped) > 0 && acceptsGzip(request.Header.Get("Accept-Encoding")) {
			writer.Header().Set("Content-Encoding", "gzip")
			payload = asset.gzipped
		}
		writer.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		writer.WriteHeader(http.StatusOK)
		if request.Method == http.MethodGet {
			_, _ = writer.Write(payload)
		}
	})
}

func setSecurityHeaders(header http.Header) {
	header.Set("Content-Security-Policy", contentSecurityPolicy)
	header.Set("Cross-Origin-Opener-Policy", "same-origin")
	header.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("X-Frame-Options", "DENY")
}
