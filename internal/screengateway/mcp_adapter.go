package screengateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/screend"
)

// MediaSaveInput is passed by the meridian-browser MCP adapter to persist a
// proof-of-work screenshot or WebM clip into Meridian's CAS + SQLite store.
type MediaSaveInput struct {
	OwnerUserID domain.UserID
	CapsuleID   domain.CapsuleID
	Kind        domain.MediaKind
	MediaType   string
	Caption     string
	URLPath     string
	Data        []byte
	DurationMs  int64
	Width       int
	Height      int
	CreatedBy   domain.MediaCreator
}

// MediaSaver persists validated proof-of-work media and returns the saved artifact.
type MediaSaver func(ctx context.Context, in MediaSaveInput) (domain.CapsuleMediaArtifact, error)

// MCPAdapter exposes Meridian's built-in ephemeral browser screen as the virtual
// MCP server `meridian-browser` (ADR 0078). Tool outputs are always untrusted.
type MCPAdapter struct {
	manager *Manager
	save    MediaSaver
}

func NewMCPAdapter(manager *Manager, save MediaSaver) *MCPAdapter {
	return &MCPAdapter{manager: manager, save: save}
}

func (a *MCPAdapter) Name() string {
	return domain.ScreenMCPServerName
}

func (a *MCPAdapter) Instructions() string {
	return "Control this Capsule's isolated ephemeral browser screen to inspect web apps on localhost:<port>, verify UI flows, and capture proof-of-work screenshots or WebM clips."
}

func (a *MCPAdapter) Tools() []domain.MCPToolDefinition {
	return []domain.MCPToolDefinition{
		{
			Name:        "browser_open",
			Description: "Navigate the Capsule's isolated browser to a URL (e.g. http://127.0.0.1:3000/login). Wakes the screen automatically if asleep.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"URL to open"}},"required":["url"]}`),
		},
		{
			Name:        "browser_snapshot",
			Description: "Return the current URL, title, viewport, visible text excerpt, and interactive elements with short refs (e1, e2, ...).",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		},
		{
			Name:        "browser_click",
			Description: "Click an interactive element by ref (from browser_snapshot) or coordinates (x, y).",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"ref":{"type":"string"},"x":{"type":"number"},"y":{"type":"number"},"button":{"type":"string","enum":["left","right","middle"]},"doubleClick":{"type":"boolean"}}}`),
		},
		{
			Name:        "browser_type",
			Description: "Type text into an element (optionally clicking ref first) and optionally press Enter.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"ref":{"type":"string"},"text":{"type":"string"},"submit":{"type":"boolean"}},"required":["text"]}`),
		},
		{
			Name:        "browser_press_key",
			Description: "Send a keyboard key press (e.g. Enter, Escape, Tab, ArrowDown).",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]}`),
		},
		{
			Name:        "browser_scroll",
			Description: "Scroll the page by deltaX and deltaY pixels.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"deltaX":{"type":"number"},"deltaY":{"type":"number"}}}`),
		},
		{
			Name:        "browser_screenshot",
			Description: "Capture a PNG screenshot of the browser, save it as a proof-of-work artifact for the operator, and return the image.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"caption":{"type":"string","description":"Short caption explaining what the screenshot proves"},"fullPage":{"type":"boolean"}}}`),
		},
		{
			Name:        "browser_console_logs",
			Description: "Return recent browser console logs and uncaught exceptions.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		},
		{
			Name:        "browser_network_errors",
			Description: "Return recent failed network requests and HTTP 4xx/5xx responses.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		},
		{
			Name:        "browser_record_start",
			Description: "Start a bounded WebM proof-of-work video recording (up to 60 seconds / 15 MiB) of the browser screen.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		},
		{
			Name:        "browser_record_stop",
			Description: "Stop the active WebM recording and save it as a proof-of-work video artifact for the operator.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"caption":{"type":"string","description":"Short caption describing what the recording demonstrates"}}}`),
		},
	}
}

func (a *MCPAdapter) CallTool(ctx context.Context, lease mcpgateway.Lease, tool string, args json.RawMessage, progress func(string)) (any, error) {
	if a == nil || a.manager == nil || !a.manager.Enabled() {
		return nil, domain.ErrUnsupported
	}
	switch tool {
	case "browser_open":
		var in struct {
			URL string `json:"url"`
		}
		if err := decodeArgs(args, &in); err != nil || strings.TrimSpace(in.URL) == "" {
			return nil, fmt.Errorf("%w: url is required", domain.ErrInvalid)
		}
		resp, err := a.manager.Action(ctx, lease.CapsuleID, screend.ActionRequest{
			Action: "navigate",
			URL:    strings.TrimSpace(in.URL),
		}, true, progress)
		if err != nil {
			return nil, err
		}
		return textContent(resp), nil

	case "browser_snapshot":
		resp, err := a.manager.Action(ctx, lease.CapsuleID, screend.ActionRequest{Action: "snapshot"}, true, progress)
		if err != nil {
			return nil, err
		}
		return textContent(resp), nil

	case "browser_click":
		var in struct {
			Ref         string  `json:"ref"`
			X           float64 `json:"x"`
			Y           float64 `json:"y"`
			Button      string  `json:"button"`
			DoubleClick bool    `json:"doubleClick"`
		}
		if err := decodeArgs(args, &in); err != nil {
			return nil, fmt.Errorf("%w: invalid click args", domain.ErrInvalid)
		}
		resp, err := a.manager.Action(ctx, lease.CapsuleID, screend.ActionRequest{
			Action:      "click",
			Ref:         in.Ref,
			X:           in.X,
			Y:           in.Y,
			Button:      in.Button,
			DoubleClick: in.DoubleClick,
		}, true, progress)
		if err != nil {
			return nil, err
		}
		return textContent(resp), nil

	case "browser_type":
		var in struct {
			Ref    string `json:"ref"`
			Text   string `json:"text"`
			Submit bool   `json:"submit"`
		}
		if err := decodeArgs(args, &in); err != nil {
			return nil, fmt.Errorf("%w: invalid type args", domain.ErrInvalid)
		}
		resp, err := a.manager.Action(ctx, lease.CapsuleID, screend.ActionRequest{
			Action: "type",
			Ref:    in.Ref,
			Text:   in.Text,
			Submit: in.Submit,
		}, true, progress)
		if err != nil {
			return nil, err
		}
		return textContent(resp), nil

	case "browser_press_key":
		var in struct {
			Key string `json:"key"`
		}
		if err := decodeArgs(args, &in); err != nil || in.Key == "" {
			return nil, fmt.Errorf("%w: key is required", domain.ErrInvalid)
		}
		resp, err := a.manager.Action(ctx, lease.CapsuleID, screend.ActionRequest{
			Action: "press_key",
			Key:    in.Key,
		}, true, progress)
		if err != nil {
			return nil, err
		}
		return textContent(resp), nil

	case "browser_scroll":
		var in struct {
			DeltaX float64 `json:"deltaX"`
			DeltaY float64 `json:"deltaY"`
		}
		if err := decodeArgs(args, &in); err != nil {
			return nil, fmt.Errorf("%w: invalid scroll args", domain.ErrInvalid)
		}
		resp, err := a.manager.Action(ctx, lease.CapsuleID, screend.ActionRequest{
			Action: "scroll",
			DeltaX: in.DeltaX,
			DeltaY: in.DeltaY,
		}, true, progress)
		if err != nil {
			return nil, err
		}
		return textContent(resp), nil

	case "browser_screenshot":
		var in struct {
			Caption  string `json:"caption"`
			FullPage bool   `json:"fullPage"`
		}
		_ = decodeArgs(args, &in)
		resp, err := a.manager.Action(ctx, lease.CapsuleID, screend.ActionRequest{
			Action:   "screenshot",
			FullPage: in.FullPage,
			Format:   "png",
		}, true, progress)
		if err != nil {
			return nil, err
		}
		raw, err := base64.StdEncoding.DecodeString(resp.ImageBase64)
		if err != nil {
			return nil, fmt.Errorf("decode screenshot: %w", err)
		}
		mediaType := resp.MediaType
		if mediaType == "" {
			mediaType = "image/png"
		}
		var savedID domain.MediaArtifactID
		if a.save != nil {
			artifact, err := a.save(ctx, MediaSaveInput{
				OwnerUserID: lease.OwnerUserID,
				CapsuleID:   lease.CapsuleID,
				Kind:        domain.MediaKindScreenshot,
				MediaType:   mediaType,
				Caption:     sanitizeCaption(in.Caption),
				URLPath:     ExtractURLPath(resp.URL),
				Data:        raw,
				Width:       resp.Width,
				Height:      resp.Height,
				CreatedBy:   domain.MediaCreatorAgent,
			})
			if err != nil {
				return nil, err
			}
			savedID = artifact.ID
		}
		summary, _ := json.Marshal(map[string]any{
			"mediaId":   savedID,
			"mediaType": mediaType,
			"url":       resp.URL,
			"width":     resp.Width,
			"height":    resp.Height,
		})
		return map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": string(summary)},
				{"type": "image", "data": resp.ImageBase64, "mimeType": mediaType},
			},
		}, nil

	case "browser_console_logs":
		resp, err := a.manager.Action(ctx, lease.CapsuleID, screend.ActionRequest{Action: "console_logs"}, true, progress)
		if err != nil {
			return nil, err
		}
		return textContent(resp), nil

	case "browser_network_errors":
		resp, err := a.manager.Action(ctx, lease.CapsuleID, screend.ActionRequest{Action: "network_errors"}, true, progress)
		if err != nil {
			return nil, err
		}
		return textContent(resp), nil

	case "browser_record_start":
		status, err := a.manager.StartRecording(ctx, lease.CapsuleID, progress)
		if err != nil {
			return nil, err
		}
		return textContent(map[string]any{"recording": status.Recording}), nil

	case "browser_record_stop":
		var in struct {
			Caption string `json:"caption"`
		}
		_ = decodeArgs(args, &in)
		rec, err := a.manager.StopRecording(ctx, lease.CapsuleID)
		if err != nil {
			return nil, err
		}
		var savedID domain.MediaArtifactID
		if a.save != nil {
			artifact, err := a.save(ctx, MediaSaveInput{
				OwnerUserID: lease.OwnerUserID,
				CapsuleID:   lease.CapsuleID,
				Kind:        domain.MediaKindRecording,
				MediaType:   "video/webm",
				Caption:     sanitizeCaption(in.Caption),
				URLPath:     ExtractURLPath(rec.URL),
				Data:        rec.Data,
				DurationMs:  rec.DurationMs,
				Width:       rec.Width,
				Height:      rec.Height,
				CreatedBy:   domain.MediaCreatorAgent,
			})
			if err != nil {
				return nil, err
			}
			savedID = artifact.ID
		}
		return textContent(map[string]any{
			"mediaId":    savedID,
			"mediaType":  "video/webm",
			"durationMs": rec.DurationMs,
			"sizeBytes":  len(rec.Data),
			"url":        rec.URL,
		}), nil

	default:
		return nil, fmt.Errorf("%w: unknown browser tool %q", domain.ErrNotFound, tool)
	}
}

func decodeArgs(raw json.RawMessage, out any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func textContent(v any) map[string]any {
	raw, _ := json.Marshal(v)
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": string(raw)},
		},
	}
}

func sanitizeCaption(caption string) string {
	caption = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(caption, "\r", " "), "\n", " "))
	if len(caption) > domain.MaxMediaCaptionBytes {
		caption = caption[:domain.MaxMediaCaptionBytes]
	}
	return caption
}

// ExtractURLPath returns a bounded route path (without query credentials) from a browser URL.
func ExtractURLPath(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Path == "" {
		return ""
	}
	p := strings.ReplaceAll(strings.ReplaceAll(parsed.Path, "\r", ""), "\n", "")
	if len(p) > domain.MaxMediaURLPathBytes {
		p = p[:domain.MaxMediaURLPathBytes]
	}
	return p
}
