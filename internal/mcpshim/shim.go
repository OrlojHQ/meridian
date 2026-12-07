// Package mcpshim bridges a Capsule's stdio MCP client to the Station gateway.
package mcpshim

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const maxMessage = 1 << 20

// Config is the Capsule side of one Station MCP server.
type Config struct {
	Server     string
	GatewayURL string
	Lease      string
	LeaseFile  string
	HTTP       *http.Client
}

// Stdio forwards newline-delimited JSON-RPC to the Station gateway.
// agy's server/discover is answered locally and does not wake a container.
func Stdio(ctx context.Context, config Config, in io.Reader, out io.Writer) error {
	lease, err := config.lease()
	if err != nil {
		return err
	}
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64<<10), maxMessage)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		response, err := forward(ctx, config, lease, line, out)
		if err != nil {
			return err
		}
		if response == nil {
			continue
		}
		if _, err := out.Write(append(response, '\n')); err != nil {
			return err
		}
	}
	return scanner.Err()
}

// List prints the tool names from tools/list.
func List(ctx context.Context, config Config, out io.Writer) error {
	raw, err := call(ctx, config, "tools/list", map[string]any{})
	if err != nil {
		return err
	}
	var result struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if json.Unmarshal(raw, &result) != nil {
		return fmt.Errorf("tools/list response is invalid")
	}
	for _, tool := range result.Tools {
		if _, err := fmt.Fprintln(out, tool.Name); err != nil {
			return err
		}
	}
	return nil
}

// Call invokes one tool and writes the JSON result.
func Call(ctx context.Context, config Config, tool string, args json.RawMessage, out io.Writer) error {
	if args == nil {
		args = []byte("{}")
	}
	raw, err := call(ctx, config, "tools/call", map[string]any{"name": tool, "arguments": json.RawMessage(args)})
	if err != nil {
		return err
	}
	_, err = out.Write(append(raw, '\n'))
	return err
}

func call(ctx context.Context, config Config, method string, params any) (json.RawMessage, error) {
	lease, err := config.lease()
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": method, "params": params,
	})
	if err != nil {
		return nil, err
	}
	response, err := forward(ctx, config, lease, body, nil)
	if err != nil {
		return nil, err
	}
	var message struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(response, &message) != nil {
		return nil, fmt.Errorf("MCP response is invalid")
	}
	if message.Error != nil {
		return nil, fmt.Errorf("%s", message.Error.Message)
	}
	return message.Result, nil
}

func forward(ctx context.Context, config Config, lease string, line []byte, progress io.Writer) ([]byte, error) {
	var request struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if json.Unmarshal(line, &request) != nil {
		return errorLine(nil, -32700, "Parse error"), nil
	}
	if request.Method == "server/discover" {
		if len(request.ID) == 0 || string(request.ID) == "null" {
			return nil, nil
		}
		return errorLine(request.ID, -32601, "Method not found"), nil
	}
	if len(request.ID) == 0 || string(request.ID) == "null" {
		// Notifications have no response. Still forward them so initialized lands.
		_, _ = post(ctx, config, lease, line, nil)
		return nil, nil
	}
	raw, err := post(ctx, config, lease, line, progress)
	if err != nil {
		return errorLine(request.ID, -32000, "MCP gateway request failed"), nil
	}
	return raw, nil
}

func post(ctx context.Context, config Config, lease string, body []byte, progress io.Writer) ([]byte, error) {
	url := strings.TrimRight(config.GatewayURL, "/") + "/" + config.Server
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+lease)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	client := config.HTTP
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		return nil, fmt.Errorf("MCP gateway status %d", response.StatusCode)
	}
	if response.StatusCode == http.StatusAccepted {
		return nil, nil
	}
	if strings.HasPrefix(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream") {
		return readSSE(response.Body, progress)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxMessage+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxMessage {
		return nil, fmt.Errorf("MCP response exceeds limit")
	}
	return raw, nil
}

func readSSE(body io.Reader, progress io.Writer) ([]byte, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64<<10), maxMessage)
	var last []byte
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[len("data:"):])
		var message struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(data, &message) == nil && message.Method != "" && (len(message.ID) == 0 || string(message.ID) == "null") {
			if progress != nil {
				if _, err := progress.Write(append(append([]byte(nil), data...), '\n')); err != nil {
					return nil, err
				}
			}
			continue
		}
		last = append([]byte(nil), data...)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return last, nil
}

func errorLine(id json.RawMessage, code int, message string) []byte {
	body := map[string]any{
		"jsonrpc": "2.0",
		"error":   map[string]any{"code": code, "message": message},
	}
	if len(id) > 0 {
		body["id"] = id
	}
	encoded, _ := json.Marshal(body)
	return encoded
}

func (c Config) lease() (string, error) {
	if c.Lease != "" {
		return c.Lease, nil
	}
	path := c.LeaseFile
	if path == "" {
		if home, err := os.UserHomeDir(); err == nil {
			path = home + "/.meridian/mcp-lease"
		}
	}
	if path == "" {
		return "", fmt.Errorf("MCP lease is not configured")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}
