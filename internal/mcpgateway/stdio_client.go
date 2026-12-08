package mcpgateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"sync"
)

const maxStdioMessage = 4 << 20

// stdioClient speaks newline-delimited JSON-RPC 2.0 to one MCP container.
type stdioClient struct {
	write   io.WriteCloser
	writeMu sync.Mutex
	mu      sync.Mutex
	next    int64
	wait    map[int64]chan stdioResult
	err     error
	done    chan struct{}
}

func newStdioClient(stdin io.WriteCloser, stdout io.Reader) *stdioClient {
	client := &stdioClient{
		write: stdin,
		wait:  map[int64]chan stdioResult{},
		done:  make(chan struct{}),
	}
	go client.read(stdout)
	return client
}

// Closed reports whether stdout ended, including a container the runtime
// already removed.
func (c *stdioClient) Closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *stdioClient) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id, ch, err := c.begin()
	if err != nil {
		return nil, err
	}
	defer c.cancel(id)
	if err := c.send(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": method, "params": params,
	}); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, errors.New("MCP server closed the connection")
	case result := <-ch:
		if result.err != nil {
			return nil, result.err
		}
		return result.raw, nil
	}
}

type stdioResult struct {
	raw json.RawMessage
	err error
}

func (c *stdioClient) Notify(method string, params any) error {
	body := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		body["params"] = params
	}
	return c.send(body)
}

func (c *stdioClient) begin() (int64, chan stdioResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return 0, nil, c.err
	}
	c.next++
	ch := make(chan stdioResult, 1)
	c.wait[c.next] = ch
	return c.next, ch, nil
}

func (c *stdioClient) cancel(id int64) {
	c.mu.Lock()
	delete(c.wait, id)
	c.mu.Unlock()
}

func (c *stdioClient) send(body map[string]any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return err
	}
	c.mu.Unlock()
	// The read loop must be able to deliver a response while a write waits
	// for the container to read. A single mutex around both deadlocks when
	// the container stops reading.
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.write.Write(encoded)
	return err
}

func (c *stdioClient) read(stdout io.Reader) {
	defer close(c.done)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), maxStdioMessage)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var message struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *rpcError       `json:"error"`
		}
		if json.Unmarshal(line, &message) != nil || len(message.ID) == 0 {
			continue
		}
		id, err := strconv.ParseInt(string(message.ID), 10, 64)
		if err != nil {
			continue
		}
		result := stdioResult{raw: append(json.RawMessage(nil), message.Result...)}
		if message.Error != nil {
			result = stdioResult{err: message.Error}
		}
		c.mu.Lock()
		ch := c.wait[id]
		c.mu.Unlock()
		if ch != nil {
			ch <- result
		}
	}
	c.mu.Lock()
	if c.err == nil {
		if err := scanner.Err(); err != nil {
			c.err = err
		} else {
			c.err = io.EOF
		}
	}
	c.mu.Unlock()
}

// rpcError is a JSON-RPC 2.0 error object.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}
