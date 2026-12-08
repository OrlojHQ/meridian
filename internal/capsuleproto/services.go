package capsuleproto

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	ServicesConfigPath   = "/v1/services/config"
	ServicesCheckPath    = "/v1/services/check"
	maxServiceEnvEntries = 128
	maxServiceEnvBytes   = 8192
	maxExcludedPorts     = 32
	maxServiceProbeCount = 16
)

// ServicesConfigRequest pushes the Capsule's computed companion service
// environment variables and reserved service ports into capsuled memory (ADR 0077).
type ServicesConfigRequest struct {
	Env                  map[string]string `json:"env,omitempty"`
	ExcludedPreviewPorts []uint16          `json:"excludedPreviewPorts,omitempty"`
}

// ServiceProbeTarget asks capsuled to verify one companion service from inside
// the Capsule's network namespace.
type ServiceProbeTarget struct {
	Name   string `json:"name"`
	Preset string `json:"preset"`
	Port   uint16 `json:"port"`
}

type ServiceProbeRequest struct {
	Targets []ServiceProbeTarget `json:"targets"`
}

type ServiceProbeResult struct {
	Name  string `json:"name"`
	Ready bool   `json:"ready"`
	Error string `json:"error,omitempty"`
}

type ServiceProbeResponse struct {
	Results []ServiceProbeResult `json:"results"`
}

func (c *Client) ConfigureServices(ctx context.Context, input ServicesConfigRequest) error {
	return c.call(ctx, http.MethodPost, ServicesConfigPath, input, nil, true)
}

func (c *Client) CheckServices(ctx context.Context, input ServiceProbeRequest) (ServiceProbeResponse, error) {
	var result ServiceProbeResponse
	err := c.call(ctx, http.MethodPost, ServicesCheckPath, input, &result, true)
	return result, err
}

func parseExcludedPreviewPortsEnv(raw string) map[uint16]struct{} {
	out := make(map[uint16]struct{})
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		v, err := strconv.ParseUint(item, 10, 16)
		if err != nil || v < 1024 {
			continue
		}
		out[uint16(v)] = struct{}{}
	}
	return out
}

func validateServiceEnvConfig(env map[string]string, excluded []uint16) error {
	if len(env) > maxServiceEnvEntries || len(excluded) > maxExcludedPorts {
		return errors.New("service configuration exceeds bounds")
	}
	blocked := map[string]bool{
		"MERIDIAN_CAPSULE_TOKEN":  true,
		"MERIDIAN_PROVIDER_TOKEN": true,
		"MERIDIAN_GIT_USERNAME":   true,
		"MERIDIAN_GIT_PASSWORD":   true,
		"GIT_ASKPASS":             true,
		"SSH_ASKPASS":             true,
		"GH_TOKEN":                true,
		"GITHUB_TOKEN":            true,
	}
	for k, v := range env {
		if k == "" || len(k) > 128 || blocked[k] || strings.HasPrefix(k, "MERIDIAN_") ||
			strings.ContainsAny(k+v, "\x00\r\n") || len(v) > maxServiceEnvBytes {
			return errors.New("invalid service environment variable")
		}
		for i, r := range k {
			if i == 0 && !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_') {
				return errors.New("invalid service environment variable name")
			}
			if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_') {
				return errors.New("invalid service environment variable name")
			}
		}
	}
	for _, port := range excluded {
		if port < 1024 {
			return errors.New("invalid excluded preview port")
		}
	}
	return nil
}

func (s *Server) applyServicesConfig(input ServicesConfigRequest) error {
	if err := validateServiceEnvConfig(input.Env, input.ExcludedPreviewPorts); err != nil {
		return err
	}
	envCopy := make(map[string]string, len(input.Env))
	for k, v := range input.Env {
		envCopy[k] = v
	}
	portsCopy := parseExcludedPreviewPortsEnv(os.Getenv("MERIDIAN_EXCLUDED_PREVIEW_PORTS"))
	for _, port := range input.ExcludedPreviewPorts {
		portsCopy[port] = struct{}{}
	}
	s.serviceEnvMu.Lock()
	s.serviceEnv = envCopy
	s.excludedPreviewPorts = portsCopy
	s.serviceEnvMu.Unlock()
	s.invalidatePreviewPortsCache()
	return nil
}

func (s *Server) serviceEnvSnapshot() map[string]string {
	s.serviceEnvMu.RLock()
	defer s.serviceEnvMu.RUnlock()
	if len(s.serviceEnv) == 0 {
		return nil
	}
	out := make(map[string]string, len(s.serviceEnv))
	for k, v := range s.serviceEnv {
		out[k] = v
	}
	return out
}

// mergeServiceEnv overlays service environment variables underneath base so
// harness/git/gateway variables in base always take precedence.
func (s *Server) mergeServiceEnv(base map[string]string) map[string]string {
	svc := s.serviceEnvSnapshot()
	if len(svc) == 0 {
		return base
	}
	out := make(map[string]string, len(svc)+len(base))
	for k, v := range svc {
		out[k] = v
	}
	for k, v := range base {
		out[k] = v
	}
	return out
}

func (s *Server) isExcludedPreviewPort(port uint16) bool {
	s.serviceEnvMu.RLock()
	defer s.serviceEnvMu.RUnlock()
	_, blocked := s.excludedPreviewPorts[port]
	return blocked
}

func (s *Server) configureServices(writer http.ResponseWriter, request *http.Request) {
	var input ServicesConfigRequest
	if !decodeRequest(writer, request, s.config.BodyLimit, &input) {
		return
	}
	if err := s.applyServicesConfig(input); err != nil {
		writeProtocolError(writer, http.StatusBadRequest, "invalid_request")
		return
	}
	writeJSON(writer, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) checkServices(writer http.ResponseWriter, request *http.Request) {
	var input ServiceProbeRequest
	if !decodeRequest(writer, request, s.config.BodyLimit, &input) {
		return
	}
	if len(input.Targets) == 0 || len(input.Targets) > maxServiceProbeCount {
		writeProtocolError(writer, http.StatusBadRequest, "invalid_request")
		return
	}
	results := make([]ServiceProbeResult, len(input.Targets))
	for i, target := range input.Targets {
		if target.Name == "" || len(target.Name) > 64 || strings.ContainsAny(target.Name, "/\\\x00\r\n :") || target.Port < 1024 {
			writeProtocolError(writer, http.StatusBadRequest, "invalid_request")
			return
		}
		err := probeServiceTarget(request.Context(), target)
		results[i] = ServiceProbeResult{Name: target.Name, Ready: err == nil}
		if err != nil {
			results[i].Error = err.Error()
		}
	}
	writeJSON(writer, http.StatusOK, ServiceProbeResponse{Results: results})
}

func probeServiceTarget(ctx context.Context, target ServiceProbeTarget) error {
	addr := net.JoinHostPort(target.Name, strconv.Itoa(int(target.Port)))
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	switch target.Preset {
	case "minio":
		req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, "http://"+addr+"/minio/health/live", nil)
		if err != nil {
			return err
		}
		client := &http.Client{
			Timeout: 2 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("minio health returned HTTP %d", resp.StatusCode)
		}
		return nil

	case "redis":
		conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(probeCtx, "tcp", addr)
		if err != nil {
			return err
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := conn.Write([]byte("PING\r\n")); err != nil {
			return err
		}
		buf := make([]byte, 32)
		n, err := conn.Read(buf)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(string(buf[:n]), "+PONG") {
			return errors.New("unexpected redis PING reply")
		}
		return nil

	case "postgres":
		// PostgreSQL wire protocol SSLRequest: length 8 (int32), code 80877103 (int32).
		// A ready postmaster responds with 1 byte ('N' or 'S').
		conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(probeCtx, "tcp", addr)
		if err != nil {
			return err
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		sslReq := []byte{0x00, 0x00, 0x00, 0x08, 0x04, 0xd2, 0x16, 0x2f}
		if _, err := conn.Write(sslReq); err != nil {
			return err
		}
		reply := make([]byte, 1)
		if _, err := io.ReadFull(conn, reply); err != nil {
			return err
		}
		if reply[0] != 'N' && reply[0] != 'S' {
			return errors.New("unexpected postgres startup reply")
		}
		return nil

	default:
		conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(probeCtx, "tcp", addr)
		if err != nil {
			return err
		}
		_ = conn.Close()
		return nil
	}
}

func runCommandWithEnv(
	ctx context.Context,
	name string,
	arguments []string,
	directory string,
	outputLimit int64,
	extraEnv map[string]string,
) error {
	command := exec.Command(name, arguments...)
	command.Env = setupEnvironment(childEnvironment(nil), extraEnv)
	command.WaitDelay = 2 * time.Second
	command.Dir = directory
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	output := &limitWriter{remaining: outputLimit}
	command.Stdout, command.Stderr = output, output
	if err := command.Start(); err != nil {
		return err
	}
	defer syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		<-done
		return ctx.Err()
	}
}
