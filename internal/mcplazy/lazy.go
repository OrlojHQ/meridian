// Package mcplazy is an in-Capsule stdio shim for an unauthenticated local
// MCP server. A fresh catalog answers initialize and tools/list without
// starting the server. The server starts on the first tool call and the
// shim exits after it has been idle. A missing or stale catalog starts the
// server immediately.
package mcplazy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

const (
	DefaultIdle   = 5 * time.Minute
	DefaultMaxAge = 24 * time.Hour
)

// Options selects the catalog and the command the shim may start.
type Options struct {
	CatalogPath string
	Idle        time.Duration
	MaxAge      time.Duration
	Command     []string
	// Spawn replaces process start in tests. wait reaps the process.
	Spawn func(ctx context.Context, command []string) (stdin io.WriteCloser, stdout io.ReadCloser, wait func() error, err error)
	Now   func() time.Time
}

type catalogFile struct {
	ProtocolVersion string          `json:"protocolVersion"`
	ServerName      string          `json:"serverName,omitempty"`
	ServerVersion   string          `json:"serverVersion,omitempty"`
	Tools           json.RawMessage `json:"tools,omitempty"`
	Resources       json.RawMessage `json:"resources,omitempty"`
	Prompts         json.RawMessage `json:"prompts,omitempty"`
	SavedAt         time.Time       `json:"savedAt"`
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

// Run speaks newline-delimited JSON-RPC on stdin and stdout.
func Run(ctx context.Context, opt Options, stdin io.Reader, stdout io.Writer) error {
	if len(opt.Command) == 0 || opt.Command[0] == "" {
		return errors.New("lazy MCP command is missing")
	}
	if opt.Idle <= 0 {
		opt.Idle = DefaultIdle
	}
	if opt.MaxAge <= 0 {
		opt.MaxAge = DefaultMaxAge
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Spawn == nil {
		opt.Spawn = defaultSpawn
	}
	lines := readLines(stdin)
	if cat, ok := loadFresh(opt); ok {
		return serveCached(ctx, opt, lines, stdout, cat)
	}
	return serveDirect(ctx, opt, lines, stdout)
}

func loadFresh(opt Options) (catalogFile, bool) {
	if opt.CatalogPath == "" {
		return catalogFile{}, false
	}
	raw, err := os.ReadFile(opt.CatalogPath)
	if err != nil || len(raw) == 0 || len(raw) > 1<<20 {
		return catalogFile{}, false
	}
	var cat catalogFile
	if json.Unmarshal(raw, &cat) != nil || cat.ProtocolVersion == "" || cat.SavedAt.IsZero() {
		return catalogFile{}, false
	}
	if opt.Now().Sub(cat.SavedAt) > opt.MaxAge {
		return catalogFile{}, false
	}
	return cat, true
}

func serveCached(ctx context.Context, opt Options, lines <-chan []byte, stdout io.Writer, cat catalogFile) error {
	var child *childProc
	defer func() {
		if child != nil {
			child.close()
		}
	}()
	var idle <-chan time.Time
	var timer *time.Timer
	arm := func() {
		if timer == nil {
			timer = time.NewTimer(opt.Idle)
		} else {
			timer.Reset(opt.Idle)
		}
		idle = timer.C
	}
	stop := func() {
		if timer != nil {
			timer.Stop()
		}
	}
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-idle:
			if child != nil {
				child.close()
				child = nil
			}
			if timer != nil {
				timer.Stop()
			}
			idle = nil
			continue
		case line, ok := <-lines:
			if !ok {
				return nil
			}
			var message rpcMessage
			if json.Unmarshal(line, &message) != nil || message.Method == "" {
				continue
			}
			if child == nil && message.Method == "server/discover" {
				if err := writeError(stdout, message.ID, -32601, "Method not found"); err != nil {
					return err
				}
				continue
			}
			if child == nil && catalogMethod(message.Method) {
				if err := writeResult(stdout, message.ID, catalogResult(message.Method, cat)); err != nil {
					return err
				}
				continue
			}
			if child == nil {
				started, err := startChild(ctx, opt)
				if err != nil {
					return err
				}
				child = started
				if err := child.prime(); err != nil {
					return err
				}
				arm()
			} else {
				arm()
			}
			if err := child.send(line); err != nil {
				return err
			}
			if len(message.ID) == 0 {
				continue
			}
			if _, err := child.copyResponse(stdout, message.ID); err != nil {
				return err
			}
		}
	}
}

func serveDirect(ctx context.Context, opt Options, lines <-chan []byte, stdout io.Writer) error {
	child, err := startChild(ctx, opt)
	if err != nil {
		return err
	}
	defer child.close()
	pending := map[string]string{}
	captured := catalogFile{SavedAt: opt.Now()}
	timer := time.NewTimer(opt.Idle)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			writeCatalog(opt, captured)
			child.close()
			return ctx.Err()
		case <-timer.C:
			writeCatalog(opt, captured)
			child.close()
			return serveCached(ctx, opt, lines, stdout, captured)
		case line, ok := <-lines:
			if !ok {
				writeCatalog(opt, captured)
				return nil
			}
			timer.Reset(opt.Idle)
			var message rpcMessage
			if json.Unmarshal(line, &message) == nil && message.Method != "" && len(message.ID) > 0 {
				pending[string(message.ID)] = message.Method
			}
			if err := child.send(line); err != nil {
				return err
			}
			if len(message.ID) == 0 {
				continue
			}
			response, err := child.copyResponse(stdout, message.ID)
			if err != nil {
				return err
			}
			capture(&captured, pending, response)
		}
	}
}

func catalogResult(method string, cat catalogFile) any {
	switch method {
	case "initialize":
		capabilities := map[string]any{"tools": map[string]any{}}
		if listPresent(cat.Resources) {
			capabilities["resources"] = map[string]any{}
		}
		if listPresent(cat.Prompts) {
			capabilities["prompts"] = map[string]any{}
		}
		return map[string]any{
			"protocolVersion": cat.ProtocolVersion,
			"capabilities":    capabilities,
			"serverInfo":      map[string]any{"name": cat.ServerName, "version": cat.ServerVersion},
		}
	case "ping":
		return map[string]any{}
	case "tools/list":
		return map[string]any{"tools": rawList(cat.Tools)}
	case "resources/list":
		return map[string]any{"resources": rawList(cat.Resources)}
	case "prompts/list":
		return map[string]any{"prompts": rawList(cat.Prompts)}
	default:
		return map[string]any{}
	}
}

func listPresent(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null" && string(raw) != "[]"
}

func writeError(out io.Writer, id json.RawMessage, code int, message string) error {
	if len(id) == 0 {
		return nil
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": json.RawMessage(id),
		"error": map[string]any{"code": code, "message": message},
	})
	if err != nil {
		return err
	}
	_, err = out.Write(append(body, '\n'))
	return err
}

func writeResult(out io.Writer, id json.RawMessage, result any) error {
	if len(id) == 0 {
		return nil
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": json.RawMessage(id), "result": json.RawMessage(encoded),
	})
	if err != nil {
		return err
	}
	_, err = out.Write(append(body, '\n'))
	return err
}

func capture(cat *catalogFile, pending map[string]string, response []byte) {
	var message rpcMessage
	if json.Unmarshal(response, &message) != nil || len(message.ID) == 0 || len(message.Result) == 0 {
		return
	}
	switch pending[string(message.ID)] {
	case "initialize":
		var init struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		}
		if json.Unmarshal(message.Result, &init) == nil && init.ProtocolVersion != "" {
			cat.ProtocolVersion = init.ProtocolVersion
			cat.ServerName = init.ServerInfo.Name
			cat.ServerVersion = init.ServerInfo.Version
		}
	case "tools/list":
		cat.Tools = field(message.Result, "tools")
	case "resources/list":
		cat.Resources = field(message.Result, "resources")
	case "prompts/list":
		cat.Prompts = field(message.Result, "prompts")
	}
}

func writeCatalog(opt Options, cat catalogFile) {
	if opt.CatalogPath == "" || cat.ProtocolVersion == "" || len(cat.Tools) == 0 {
		return
	}
	raw, err := json.Marshal(cat)
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(opt.CatalogPath), 0o700) != nil {
		return
	}
	_ = os.WriteFile(opt.CatalogPath, raw, 0o600)
}

func startChild(ctx context.Context, opt Options) (*childProc, error) {
	childCtx, cancel := context.WithCancel(ctx)
	stdin, stdout, wait, err := opt.Spawn(childCtx, opt.Command)
	if err != nil {
		cancel()
		return nil, err
	}
	return &childProc{stdin: stdin, stdout: bufio.NewReader(stdout), wait: wait, cancel: cancel}, nil
}

type childProc struct {
	stdin  io.WriteCloser
	stdout *bufio.Reader
	wait   func() error
	cancel context.CancelFunc
	closed bool
}

func (c *childProc) prime() error {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "meridian-lazy", "version": "1"},
		},
	})
	if err != nil {
		return err
	}
	if err := c.send(body); err != nil {
		return err
	}
	if _, err := c.readResponse(json.RawMessage("1")); err != nil {
		return err
	}
	note, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	if err != nil {
		return err
	}
	return c.send(note)
}

func (c *childProc) send(line []byte) error {
	if len(line) == 0 || line[len(line)-1] != '\n' {
		line = append(line, '\n')
	}
	_, err := c.stdin.Write(line)
	return err
}

// copyResponse reads until the response with id, forwarding notifications
// (and any other unmatched line) so a progress message cannot be returned
// as the tool result.
func (c *childProc) copyResponse(out io.Writer, id json.RawMessage) ([]byte, error) {
	return c.readResponse(id, out)
}

func (c *childProc) readResponse(id json.RawMessage, forward ...io.Writer) ([]byte, error) {
	want := string(id)
	for {
		line, err := c.readLine()
		if err != nil {
			return nil, err
		}
		var message rpcMessage
		if json.Unmarshal(line, &message) != nil || string(message.ID) != want {
			for _, writer := range forward {
				if _, err := writer.Write(append(append([]byte(nil), line...), '\n')); err != nil {
					return nil, err
				}
			}
			if err != nil && len(line) == 0 {
				return nil, err
			}
			continue
		}
		for _, writer := range forward {
			if _, err := writer.Write(append(append([]byte(nil), line...), '\n')); err != nil {
				return nil, err
			}
		}
		return line, nil
	}
}

func (c *childProc) readLine() ([]byte, error) {
	line, err := c.stdout.ReadBytes('\n')
	if len(line) > 0 && line[len(line)-1] == '\n' {
		line = line[:len(line)-1]
	}
	if err != nil && len(line) == 0 {
		return nil, err
	}
	return line, nil
}

func (c *childProc) close() {
	if c == nil || c.closed {
		return
	}
	c.closed = true
	_ = c.stdin.Close()
	c.cancel()
	if c.wait != nil {
		_ = c.wait()
	}
}

func catalogMethod(method string) bool {
	switch method {
	case "initialize", "notifications/initialized", "ping", "tools/list", "resources/list", "prompts/list":
		return true
	default:
		return false
	}
}

func rawList(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" {
		return json.RawMessage("[]")
	}
	return raw
}

func field(raw json.RawMessage, name string) json.RawMessage {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return nil
	}
	return object[name]
}

func readLines(r io.Reader) <-chan []byte {
	ch := make(chan []byte)
	go func() {
		defer close(ch)
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 64<<10), 4<<20)
		for scanner.Scan() {
			ch <- append([]byte(nil), scanner.Bytes()...)
		}
	}()
	return ch
}

func defaultSpawn(ctx context.Context, command []string) (io.WriteCloser, io.ReadCloser, func() error, error) {
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stderr = io.Discard
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, err
	}
	return stdin, stdout, cmd.Wait, nil
}
