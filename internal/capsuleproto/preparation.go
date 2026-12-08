package capsuleproto

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"
)

type PreparationIdentity struct {
	SourceRevision string `json:"sourceRevision"`
	Platform       string `json:"platform"`
}
type ResolvePreparationRequest struct {
	RepositoryURL string              `json:"repositoryUrl"`
	GitCredential *GitHTTPSCredential `json:"gitCredential,omitempty"`
}
type FinishPreparationRequest struct {
	Setup          []string `json:"setup"`
	SourceRevision string   `json:"sourceRevision"`
	Key            string   `json:"key"`
}

func (c *Client) PreparationIdentity(ctx context.Context) (PreparationIdentity, error) {
	var result PreparationIdentity
	err := c.call(ctx, http.MethodGet, "/v1/preparation/identity", nil, &result, true)
	return result, err
}
func (c *Client) ResolvePreparation(ctx context.Context, input ResolvePreparationRequest) (PreparationIdentity, error) {
	var result PreparationIdentity
	err := c.call(ctx, http.MethodPost, "/v1/preparation/resolve", input, &result, true)
	return result, err
}
func (c *Client) FinishPreparation(ctx context.Context, input FinishPreparationRequest) error {
	var result PrepareResponse
	return c.call(ctx, http.MethodPost, "/v1/preparation/finish", input, &result, true)
}
func (s *Server) preparationIdentity(w http.ResponseWriter, r *http.Request) {
	s.gate.Lock()
	defer s.gate.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hasActiveRunLocked() {
		writeProtocolError(w, http.StatusConflict, "active_run")
		return
	}
	head := preparationHead(r.Context(), s.config.Workspace)
	writeJSON(w, http.StatusOK, PreparationIdentity{SourceRevision: head, Platform: runtime.GOOS + "/" + runtime.GOARCH})
}
func (s *Server) resolvePreparation(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.config.BodyLimit)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var input ResolvePreparationRequest
	if decoder.Decode(&input) != nil || !errors.Is(decoder.Decode(&struct{}{}), io.EOF) || input.RepositoryURL == "" ||
		s.validateRequest(PrepareRequest{
			Destination:   s.config.Workspace,
			RepositoryURL: input.RepositoryURL,
			GitCredential: input.GitCredential,
		}) != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if input.GitCredential != nil {
		defer func() {
			input.GitCredential.Username = ""
			input.GitCredential.Password = ""
			input.GitCredential = nil
		}()
	}
	s.gate.Lock()
	defer s.gate.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hasActiveRunLocked() {
		writeProtocolError(w, http.StatusConflict, "active_run")
		return
	}
	timeout := 30 * time.Second
	if s.config.SetupTimeout > 0 && s.config.SetupTimeout < timeout {
		timeout = s.config.SetupTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	head, err := resolveRemoteHead(ctx, s.sessionBase(), input.RepositoryURL, input.GitCredential)
	if err != nil {
		code := "resolve_failed"
		if errors.Is(err, errRepositoryAccess) {
			code = "repository_access"
		}
		writeProtocolError(w, http.StatusUnprocessableEntity, code)
		return
	}
	writeJSON(w, http.StatusOK, PreparationIdentity{
		SourceRevision: head,
		Platform:       runtime.GOOS + "/" + runtime.GOARCH,
	})
}
func (s *Server) finishPreparation(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.config.BodyLimit)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var input FinishPreparationRequest
	if decoder.Decode(&input) != nil || !errors.Is(decoder.Decode(&struct{}{}), io.EOF) || !validPreparationKey(input.Key) || s.validateRequest(PrepareRequest{Destination: s.config.Workspace, Setup: input.Setup}) != nil {
		writeProtocolError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	s.gate.Lock()
	defer s.gate.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hasActiveRunLocked() {
		writeProtocolError(w, http.StatusConflict, "active_run")
		return
	}
	root, err := os.OpenRoot(s.config.Workspace)
	if err != nil {
		writeProtocolError(w, http.StatusUnprocessableEntity, "workspace_invalid")
		return
	}
	defer root.Close()
	if value, err := root.ReadFile(".meridian-setup-complete"); err == nil && string(value) == input.Key {
		writeJSON(w, http.StatusOK, PrepareResponse{Status: StateReady})
		return
	}
	head := preparationHead(r.Context(), s.config.Workspace)
	if head != input.SourceRevision {
		writeProtocolError(w, http.StatusConflict, "source_changed")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.config.SetupTimeout)
	defer cancel()
	if len(input.Setup) > 0 {
		var setupErr error
		if s.config.captureClone && len(s.serviceEnvSnapshot()) > 0 {
			setupErr = runCommandWithEnv(ctx, input.Setup[0], input.Setup[1:], s.config.Workspace, s.config.OutputLimit, s.serviceEnvSnapshot())
		} else {
			setupErr = s.config.CommandRunner(ctx, input.Setup[0], input.Setup[1:], s.config.Workspace, s.config.OutputLimit)
		}
		if setupErr != nil {
			writeProtocolError(w, http.StatusUnprocessableEntity, "setup_command_failed")
			return
		}
	}
	// The setup marker sits in the worktree. Exclude it before it is written
	// so a finished setup is not a deliverable change.
	if err := ensurePrivateWorktreeExcludes(s.config.Workspace); err != nil {
		writeProtocolError(w, http.StatusUnprocessableEntity, "setup_marker_failed")
		return
	}
	// Rooted writes reject Capsule-controlled links outside the workspace.
	if err := root.WriteFile(".meridian-setup-complete", []byte(input.Key), 0600); err != nil {
		writeProtocolError(w, http.StatusUnprocessableEntity, "setup_marker_failed")
		return
	}
	writeJSON(w, http.StatusOK, PrepareResponse{Status: StateReady})
}
func validPreparationKey(value string) bool {
	return len(value) == 64 && strings.Trim(value, "0123456789abcdef") == ""
}

func preparationHead(ctx context.Context, workspace string) string {
	command := exec.CommandContext(ctx, "git", "-c", "core.fsmonitor=false", "-C", workspace, "rev-parse", "--verify", "HEAD")
	command.Env = childEnvironment(nil)
	value, err := command.Output()
	if err != nil {
		return ""
	}
	return validCommitRevision(string(value))
}

func validCommitRevision(raw string) string {
	head := strings.TrimSpace(raw)
	if (len(head) != 40 && len(head) != 64) || strings.Trim(head, "0123456789abcdef") != "" {
		return ""
	}
	return head
}

func resolveRemoteHead(
	ctx context.Context,
	sessionBase, repositoryURL string,
	credential *GitHTTPSCredential,
) (string, error) {
	args := []string{"-c", "credential.helper=", "-c", "core.fsmonitor=false"}
	var helperPath string
	if credential != nil {
		var err error
		helperPath, err = createGitAskpassIn(sessionBase)
		if err != nil {
			return "", err
		}
		defer os.Remove(helperPath)
		args = append(args, "-c", "core.askPass="+helperPath)
	}
	args = append(args, "ls-remote", "--", repositoryURL, "HEAD")
	command := exec.Command("git", args...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if credential != nil {
		command.Env = secureGitEnvironment(os.Environ(), helperPath, *credential)
	} else {
		command.Env = append(childEnvironment(nil),
			"GIT_TERMINAL_PROMPT=0",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
		)
	}
	stdout := &prefixWriter{max: 4096}
	stderr := &prefixWriter{max: 4096}
	command.Stdout = stdout
	command.Stderr = stderr
	if err := command.Start(); err != nil {
		clearEnvironment(command.Env)
		command.Env = nil
		wipeBytes(stdout.buf)
		wipeBytes(stderr.buf)
		return "", err
	}
	clearEnvironment(command.Env)
	command.Env = nil
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	var waitErr error
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		<-done
		waitErr = ctx.Err()
	}
	defer wipeBytes(stdout.buf)
	defer wipeBytes(stderr.buf)
	if waitErr != nil {
		return "", classifyCloneError(stderr.buf, waitErr)
	}
	for _, line := range bytes.Split(stdout.buf, []byte{'\n'}) {
		fields := strings.Fields(string(line))
		if len(fields) >= 2 && fields[1] == "HEAD" {
			if head := validCommitRevision(fields[0]); head != "" {
				return head, nil
			}
		}
	}
	return "", errors.New("remote HEAD revision not found")
}
