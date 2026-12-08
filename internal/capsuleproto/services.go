package capsuleproto

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/OrlojHQ/meridian/internal/serviceenv"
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
	for k, v := range env {
		if !serviceenv.ValidName(k) {
			return errors.New("invalid service environment variable name")
		}
		// Loader, shell, path, proxy, Docker, Git, and Meridian variables
		// never come from a companion service.
		if serviceenv.Blocked(k) || strings.ContainsAny(v, "\x00\r\n") || len(v) > maxServiceEnvBytes {
			return errors.New("invalid service environment variable")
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

// layerServiceEnv returns the service variables a child process may take:
// those that pass the service variable policy and that none of the protected
// maps (harness secrets, setup, Git, and gateway variables) set. Callers apply
// it to the base environment before the protected maps, so the protected
// values always win.
func layerServiceEnv(service map[string]string, protected ...map[string]string) map[string]string {
	if len(service) == 0 {
		return nil
	}
	out := make(map[string]string, len(service))
	for k, v := range service {
		if serviceenv.Blocked(k) {
			continue
		}
		shadowed := false
		for _, layer := range protected {
			if _, ok := layer[k]; ok {
				shadowed = true
				break
			}
		}
		if !shadowed {
			out[k] = v
		}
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
	for _, target := range input.Targets {
		if !validProbeTarget(target) {
			writeProtocolError(writer, http.StatusBadRequest, "invalid_request")
			return
		}
	}
	results := make([]ServiceProbeResult, len(input.Targets))
	var wg sync.WaitGroup
	for i, target := range input.Targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := probeServiceTarget(request.Context(), target)
			results[i] = ServiceProbeResult{Name: target.Name, Ready: err == nil}
			if err != nil {
				results[i].Error = err.Error()
			}
		}()
	}
	wg.Wait()
	writeJSON(writer, http.StatusOK, ServiceProbeResponse{Results: results})
}

// validProbeTarget accepts only a companion service name (a DNS-1123 label
// that starts with a letter, so never an IP address, FQDN, or URL fragment)
// on a non-privileged port other than capsuled's own.
func validProbeTarget(target ServiceProbeTarget) bool {
	if target.Port < 1024 || target.Port == 7777 || target.Port == 7778 {
		return false
	}
	name := target.Name
	if name == "" || len(name) > 32 || name == "localhost" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		lower := c >= 'a' && c <= 'z'
		digit := c >= '0' && c <= '9'
		switch {
		case i == 0 && !lower:
			return false
		case i == len(name)-1 && !lower && !digit:
			return false
		case !lower && !digit && c != '-':
			return false
		}
	}
	switch target.Preset {
	case "postgres", "redis", "minio", "custom":
		return true
	default:
		return false
	}
}

// probeHost maps a validated service name to the host the probe dials. The
// name resolves through the Capsule's services network (Docker) or its Pod
// host aliases (Kubernetes); tests point it at a loopback listener.
var probeHost = func(name string) string { return name }

func probeServiceTarget(ctx context.Context, target ServiceProbeTarget) error {
	addr := net.JoinHostPort(probeHost(target.Name), strconv.Itoa(int(target.Port)))
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	switch target.Preset {
	case "minio":
		target := url.URL{Scheme: "http", Host: addr, Path: "/minio/health/live"}
		req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, target.String(), nil)
		if err != nil {
			return err
		}
		client := &http.Client{
			Timeout: 2 * time.Second,
			// Never through an ambient proxy: the probe must reach the
			// companion service on the Capsule's own network.
			Transport: &http.Transport{
				Proxy:             nil,
				DialContext:       (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
				DisableKeepAlives: true,
			},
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
		reply, err := bufio.NewReaderSize(io.LimitReader(conn, 64), 64).ReadString('\n')
		if err != nil {
			return err
		}
		if !strings.HasPrefix(reply, "+PONG") {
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
	command.Env = setupEnvironment(childEnvironment(nil), layerServiceEnv(extraEnv))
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
