package capsuleproto

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/OrlojHQ/meridian/internal/coordproto"
	"github.com/OrlojHQ/meridian/internal/harness"
	"github.com/OrlojHQ/meridian/internal/harnesssetup"
	"github.com/coder/websocket"
	"github.com/creack/pty"
)

const (
	maxPromptBytes = 256 << 10
	maxFrameBytes  = 64 << 10
	maxJSONLLine   = 64 << 10
	maxAttach      = 4
	maxRunHistory  = 128
)

type RunState string

const (
	RunStarting  RunState = "Starting"
	RunRunning   RunState = "Running"
	RunSucceeded RunState = "Succeeded"
	RunFailed    RunState = "Failed"
	RunCancelled RunState = "Cancelled"
)

type RunStartRequest struct {
	Connection *harnesssetup.Connection   `json:"connection,omitempty"`
	Setup      *harnesssetup.RuntimeSetup `json:"setup,omitempty"`
	Git        *harnesssetup.GitIdentity  `json:"git,omitempty"`
	GitHub     *harnesssetup.GitHubAccess `json:"github,omitempty"`
	RunID      string                     `json:"runId"`
	Harness    string                     `json:"harness"`
	Prompt     string                     `json:"prompt"`
	Columns    uint16                     `json:"columns,omitempty"`
	Rows       uint16                     `json:"rows,omitempty"`
	Secrets    map[string]string          `json:"secrets,omitempty"`
	StationMCP *StationMCPDelivery        `json:"stationMcp,omitempty"`
}

type RunStatusResponse struct {
	RunID     string    `json:"runId"`
	State     RunState  `json:"state"`
	ExitCode  *int      `json:"exitCode,omitempty"`
	Failure   string    `json:"failure,omitempty"`
	StartedAt time.Time `json:"startedAt"`
	EndedAt   time.Time `json:"endedAt,omitempty"`
	PTY       bool      `json:"pty"`
	Cursor    uint64    `json:"cursor"`
}

type RunEvent struct {
	Sequence uint64         `json:"sequence"`
	Type     string         `json:"type"`
	Data     string         `json:"data,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

type RunEventsResponse struct {
	Events     []RunEvent `json:"events"`
	NextCursor uint64     `json:"nextCursor"`
	Gap        bool       `json:"gap,omitempty"`
}

// RunEventSummary is all the Station persists. Decoding into this type also
// skips data and metadata from older supervisors that ignore summary=1.
type RunEventSummary struct {
	Sequence uint64 `json:"sequence"`
	Type     string `json:"type"`
}

type RunEventSummariesResponse struct {
	Events     []RunEventSummary `json:"events"`
	NextCursor uint64            `json:"nextCursor"`
	Gap        bool              `json:"gap,omitempty"`
	More       bool              `json:"more,omitempty"`
}

func resolveProfileSecrets(references []string, supplied map[string]string) (map[string]string, bool) {
	if len(references) == 0 {
		return nil, true
	}
	result := make(map[string]string, len(references))
	for _, name := range references {
		value, exists := supplied[name]
		if !exists {
			clearSecretValues(result)
			return nil, false
		}
		result[name] = value
	}
	return result, true
}

func childEnvironment(secretValues map[string]string) []string {
	blocked := make(map[string]bool, len(secretValues))
	for name := range secretValues {
		blocked[name] = true
	}
	result := make([]string, 0, len(os.Environ())+len(secretValues))
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if blocked[key] || key == "MERIDIAN_CAPSULE_TOKEN" ||
			key == "MERIDIAN_GIT_USERNAME" || key == "MERIDIAN_GIT_PASSWORD" ||
			key == "GIT_ASKPASS" || key == "SSH_ASKPASS" ||
			key == "GH_TOKEN" || key == "GITHUB_TOKEN" {
			continue
		}
		result = append(result, item)
	}
	for name, value := range secretValues {
		result = append(result, name+"="+value)
	}
	return result
}

func withPTYEnvironment(environment []string) []string {
	defaults := []struct {
		name  string
		value string
	}{
		{name: "TERM", value: "xterm-256color"},
		{name: "COLORTERM", value: "truecolor"},
		{name: "LANG", value: "C.UTF-8"},
	}
	result := append([]string(nil), environment...)
	for _, fallback := range defaults {
		found := false
		for index, item := range result {
			name, value, _ := strings.Cut(item, "=")
			if name != fallback.name {
				continue
			}
			found = true
			if value == "" {
				result[index] = fallback.name + "=" + fallback.value
			}
			break
		}
		if !found {
			result = append(result, fallback.name+"="+fallback.value)
		}
	}
	return result
}

func clearSecretValues(values map[string]string) {
	for name, value := range values {
		values[name] = strings.Repeat("\x00", len(value))
		delete(values, name)
	}
}

type GitResponse struct {
	Content   string `json:"content"`
	Truncated bool   `json:"truncated,omitempty"`
}

type GitPatchResponse struct {
	Patch        string `json:"patch,omitempty"`
	Truncated    bool   `json:"truncated,omitempty"`
	Head         string `json:"head"`
	BaseCommit   string `json:"baseCommit"`
	FilesChanged int    `json:"filesChanged"`
	Insertions   int    `json:"insertions"`
	Deletions    int    `json:"deletions"`
}

type supervisedRun struct {
	setupEnv    map[string]string
	serviceEnv  map[string]string
	mu          sync.Mutex
	capture     sync.WaitGroup
	id          string
	state       RunState
	exitCode    *int
	failure     string
	startedAt   time.Time
	endedAt     time.Time
	pty         bool
	profile     harness.Profile
	command     *exec.Cmd
	terminal    *os.File
	cancel      context.CancelFunc
	events      []RunEvent
	next        uint64
	eventLimit  int
	outputLimit int64
	outputBytes int64
	attachments int
	secrets     map[string]string
	tokens      *tokenVault
}

func (s *Server) startRun(writer http.ResponseWriter, request *http.Request) {
	var input RunStartRequest
	if !decodeRequest(writer, request, s.config.BodyLimit+2<<20, &input) {
		return
	}
	if input.RunID == "" || len(input.RunID) > 200 || strings.ContainsAny(input.RunID, "/\\\x00\r\n") ||
		input.Harness == "" || len(input.Harness) > 128 || len(input.Prompt) > maxPromptBytes {
		writeProtocolError(writer, http.StatusBadRequest, "invalid_request")
		return
	}
	s.gate.Lock()
	defer s.gate.Unlock()
	s.mu.Lock()
	if existing := s.runs[input.RunID]; existing != nil {
		s.mu.Unlock()
		writeJSON(writer, http.StatusOK, existing.status())
		return
	}
	if s.activeRunsLocked() >= s.config.RunLimit {
		s.mu.Unlock()
		writeProtocolError(writer, http.StatusTooManyRequests, "run_limit")
		return
	}
	s.mu.Unlock()

	config, err := s.loadHarnessConfig()
	if errors.Is(err, errHarnessConfigurationUnavailable) {
		writeProtocolError(writer, http.StatusUnprocessableEntity, "harness_configuration_unavailable")
		return
	}
	if err != nil {
		writeProtocolError(writer, http.StatusUnprocessableEntity, "harness_configuration_invalid")
		return
	}
	if !config.Has(input.Harness) {
		writeProtocolError(writer, http.StatusNotFound, "harness_not_found")
		return
	}
	profile, err := config.ProfileFor(input.Harness, harness.InteractionNative)
	if err != nil {
		writeProtocolError(writer, http.StatusUnprocessableEntity, "native_interaction_unavailable")
		return
	}
	resolved, ok := resolveProfileSecrets(profile.SecretRefs, input.Secrets)
	if !ok {
		writeProtocolError(writer, http.StatusUnprocessableEntity, "secrets_unresolved")
		return
	}
	directory, err := workspacePath(s.config.Workspace, profile.Workdir)
	if err != nil {
		writeProtocolError(writer, http.StatusBadRequest, "unsafe_working_directory")
		return
	}
	if err := validateWorkspaceDirectory(s.config.Workspace, directory); err != nil {
		writeProtocolError(writer, http.StatusUnprocessableEntity, "working_directory_unavailable")
		return
	}
	setupEnv, err := s.prepareHarnessSetup(request.Context(), input.Setup, input.Harness)
	if err == nil {
		setupEnv, err = s.prepareProviderConnection(request.Context(), input.Connection, input.Setup, input.Harness, setupEnv)
	}
	if err == nil {
		setupEnv, err = s.prepareSessionGit(input.Git, input.GitHub, setupEnv)
	}
	if err == nil {
		setupEnv, err = s.prepareStationMCP(input.StationMCP, input.Harness, setupEnv)
		if input.StationMCP != nil {
			input.StationMCP.wipe()
		}
	}
	if input.GitHub != nil {
		input.GitHub.Wipe()
	}
	if err != nil {
		code := "harness_setup_unavailable"
		if errors.Is(err, errSetupDependencies) {
			code = "harness_dependency_install_failed"
		}
		writeProtocolError(writer, http.StatusUnprocessableEntity, code)
		return
	}
	run := &supervisedRun{
		setupEnv: setupEnv, serviceEnv: s.serviceEnvSnapshot(), id: input.RunID, state: RunStarting, startedAt: time.Now().UTC(),
		pty: profile.PTY, profile: profile, eventLimit: s.config.EventLimit,
		outputLimit: s.config.OutputLimit,
		secrets:     resolved,
		tokens:      s.githubTokens,
	}
	s.mu.Lock()
	if existing := s.runs[input.RunID]; existing != nil {
		s.mu.Unlock()
		writeJSON(writer, http.StatusOK, existing.status())
		return
	}
	if s.activeRunsLocked() >= s.config.RunLimit {
		s.mu.Unlock()
		writeProtocolError(writer, http.StatusTooManyRequests, "run_limit")
		return
	}
	// Create the cancel function before the Run is visible, so a cancel that
	// arrives before execute is scheduled is never dropped.
	ctx, cancel := context.WithTimeout(context.Background(), run.profile.Timeout)
	run.mu.Lock()
	run.cancel = cancel
	run.mu.Unlock()
	s.runs[input.RunID] = run
	s.pruneRunHistoryLocked()
	s.mu.Unlock()
	run.addEvent("run.starting", nil, nil)
	go run.execute(ctx, cancel, directory, input.Prompt, input.Columns, input.Rows)
	writeJSON(writer, http.StatusAccepted, run.status())
}

func (s *Server) runStatus(writer http.ResponseWriter, request *http.Request) {
	run := s.lookupRun(request.PathValue("runID"))
	if run == nil {
		writeProtocolError(writer, http.StatusNotFound, "run_not_found")
		return
	}
	writeJSON(writer, http.StatusOK, run.status())
}

func (s *Server) cancelRun(writer http.ResponseWriter, request *http.Request) {
	run := s.lookupRun(request.PathValue("runID"))
	if run == nil {
		writeProtocolError(writer, http.StatusNotFound, "run_not_found")
		return
	}
	run.mu.Lock()
	cancel := run.cancel
	state := run.state
	run.mu.Unlock()
	if cancel != nil && (state == RunStarting || state == RunRunning) {
		cancel()
	}
	writeJSON(writer, http.StatusAccepted, run.status())
}

func (s *Server) runEvents(writer http.ResponseWriter, request *http.Request) {
	run := s.lookupRun(request.PathValue("runID"))
	if run == nil {
		writeProtocolError(writer, http.StatusNotFound, "run_not_found")
		return
	}
	after, err := strconv.ParseUint(defaultString(request.URL.Query().Get("after"), "0"), 10, 64)
	if err != nil {
		writeProtocolError(writer, http.StatusBadRequest, "invalid_cursor")
		return
	}
	if request.URL.Query().Get("summary") == "1" {
		writeJSON(writer, http.StatusOK, run.summariesAfter(after))
		return
	}
	writeJSON(writer, http.StatusOK, run.eventsAfter(after))
}

func (s *Server) lookupRun(id string) *supervisedRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs[id]
}

func (r *supervisedRun) execute(
	ctx context.Context, cancel context.CancelFunc, directory, prompt string, columns, rows uint16,
) {
	defer cancel()

	arguments := append([]string(nil), r.profile.Arguments...)
	if r.profile.Prompt == harness.PromptArgument {
		arguments = append(arguments, prompt)
	}
	command := exec.Command(r.profile.Executable, arguments...)
	command.Dir = directory
	// Companion service variables sit under the harness secrets and setup
	// variables: a service can never replace a key, token, or gateway URL.
	command.Env = setupEnvironment(
		setupEnvironment(childEnvironment(r.secrets), layerServiceEnv(r.serviceEnv, r.secrets, r.setupEnv)),
		r.setupEnv,
	)
	clearGitHubEnv(r.setupEnv)
	clearSecretValues(r.secrets)
	r.secrets = nil
	r.mu.Lock()
	r.command = command
	r.mu.Unlock()

	var wait func() error
	if r.profile.PTY {
		command.Env = withPTYEnvironment(command.Env)
		if columns == 0 {
			columns = 80
		}
		if rows == 0 {
			rows = 24
		}
		terminal, err := pty.StartWithSize(command, &pty.Winsize{Cols: columns, Rows: rows})
		command.Env = nil
		if err != nil {
			r.finish(RunFailed, nil, "run process failed to start")
			return
		}
		r.mu.Lock()
		r.terminal = terminal
		r.state = RunRunning
		r.mu.Unlock()
		r.addEvent("run.running", nil, nil)
		if r.profile.Prompt == harness.PromptStdin || r.profile.Prompt == harness.PromptInteractive {
			_, _ = io.WriteString(terminal, prompt)
			if r.profile.Prompt == harness.PromptStdin {
				_, _ = io.WriteString(terminal, "\n")
			}
		}
		r.captureTextAsync(terminal)
		wait = command.Wait
	} else {
		command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		// StdoutPipe/StderrPipe are closed by Wait as soon as the process
		// exits, discarding unread output. Non-File writers make Wait finish
		// copying first; WaitDelay bounds descendants that keep pipes open.
		stdout, stdoutWriter := io.Pipe()
		stderr, stderrWriter := io.Pipe()
		command.Stdout, command.Stderr = stdoutWriter, stderrWriter
		command.WaitDelay = 2 * time.Second
		closeOutput := func() {
			_ = stdoutWriter.Close()
			_ = stderrWriter.Close()
		}
		var stdin io.WriteCloser
		var err error
		if r.profile.Prompt == harness.PromptStdin {
			stdin, err = command.StdinPipe()
			if err != nil {
				closeOutput()
				r.finish(RunFailed, nil, "run input setup failed")
				return
			}
		}
		if err := command.Start(); err != nil {
			command.Env = nil
			closeOutput()
			r.finish(RunFailed, nil, "run process failed to start")
			return
		}
		command.Env = nil
		r.mu.Lock()
		r.state = RunRunning
		r.mu.Unlock()
		r.addEvent("run.running", nil, nil)
		if r.profile.Output == harness.OutputJSONL {
			r.captureJSONLAsync(stdout, "stdout")
			r.captureJSONLAsync(stderr, "stderr")
		} else {
			r.captureTextAsync(stdout)
			r.captureTextAsync(stderr)
		}
		if stdin != nil {
			_, _ = io.WriteString(stdin, prompt)
			_ = stdin.Close()
		}
		wait = func() error {
			err := command.Wait()
			closeOutput()
			if errors.Is(err, exec.ErrWaitDelay) {
				// The process exited cleanly; a descendant held output open.
				return nil
			}
			return err
		}
	}

	done := make(chan error, 1)
	go func() { done <- wait() }()
	select {
	case err := <-done:
		r.completeFromWait(err, false)
	case <-ctx.Done():
		r.mu.Lock()
		pid := 0
		if r.command != nil && r.command.Process != nil {
			pid = r.command.Process.Pid
		}
		r.mu.Unlock()
		if pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGTERM)
			select {
			case err := <-done:
				r.completeFromWait(err, errors.Is(ctx.Err(), context.Canceled))
				return
			case <-time.After(2 * time.Second):
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
		err := <-done
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			r.finish(RunFailed, exitCode(err), "run timed out")
		} else {
			r.finish(RunCancelled, exitCode(err), "")
		}
	}
}

func (r *supervisedRun) completeFromWait(err error, cancelled bool) {
	if cancelled {
		r.finish(RunCancelled, exitCode(err), "")
		return
	}
	if err == nil {
		code := 0
		r.finish(RunSucceeded, &code, "")
		return
	}
	r.finish(RunFailed, exitCode(err), "run process exited unsuccessfully")
}

func exitCode(err error) *int {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code := exit.ExitCode()
		return &code
	}
	return nil
}

func (r *supervisedRun) finish(state RunState, code *int, failure string) {
	r.mu.Lock()
	if r.terminal != nil {
		_ = r.terminal.Close()
	}
	r.mu.Unlock()
	// Publish the terminal state only after every output event is recorded,
	// so a client that observes it can read complete output.
	r.capture.Wait()
	var metadata map[string]any
	if failure != "" {
		metadata = map[string]any{"failure": failure}
	}
	r.addEvent("run."+strings.ToLower(string(state)), nil, metadata)
	r.mu.Lock()
	r.state, r.exitCode, r.failure = state, code, failure
	r.endedAt = time.Now().UTC()
	r.mu.Unlock()
}

func (r *supervisedRun) captureTextAsync(reader io.Reader) {
	redactor := newTokenRedactor(r.tokens)
	r.capture.Add(1)
	go func() {
		defer r.capture.Done()
		r.captureText(reader, redactor)
	}()
}

func (r *supervisedRun) captureJSONLAsync(reader io.Reader, stream string) {
	r.capture.Add(1)
	go func() {
		defer r.capture.Done()
		r.captureJSONL(reader, stream)
	}()
}

func (r *supervisedRun) captureText(reader io.Reader, redactor *tokenRedactor) {
	streamRedacted(reader, 16<<10, redactor, func(chunk []byte) {
		r.addEvent("output", chunk, nil)
	})
}

func (r *supervisedRun) captureJSONL(reader io.Reader, stream string) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), maxJSONLLine)
	for scanner.Scan() {
		var metadata map[string]any
		line := scanner.Bytes()
		for _, token := range r.tokens.snapshot() {
			line = bytes.ReplaceAll(line, token, []byte("[redacted]"))
		}
		if json.Unmarshal(line, &metadata) != nil || !safeMetadata(metadata) {
			r.addEvent("parse_error", nil, map[string]any{"stream": stream, "reason": "invalid_jsonl"})
			continue
		}
		metadata["stream"] = stream
		r.addEvent("record", nil, metadata)
	}
	if scanner.Err() != nil {
		r.addEvent("parse_error", nil, map[string]any{"stream": stream, "reason": "line_too_large"})
		// Keep draining so the process is not blocked on a full pipe.
		_, _ = io.Copy(io.Discard, reader)
	}
}

func safeMetadata(value map[string]any) bool {
	if len(value) > 32 {
		return false
	}
	encoded, err := json.Marshal(value)
	return err == nil && len(encoded) <= maxJSONLLine
}

func (r *supervisedRun) addEvent(kind string, data []byte, metadata map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	event := RunEvent{Sequence: r.next, Type: kind, Metadata: metadata}
	if len(data) > maxFrameBytes {
		data = data[:maxFrameBytes]
	}
	if len(data) > 0 {
		event.Data = base64.StdEncoding.EncodeToString(data)
	}
	r.events = append(r.events, event)
	r.outputBytes += int64(len(event.Data))
	for len(r.events) > r.eventLimit || r.outputBytes > r.outputLimit {
		r.outputBytes -= int64(len(r.events[0].Data))
		r.events = r.events[1:]
	}
}

func (r *supervisedRun) status() RunStatusResponse {
	r.mu.Lock()
	defer r.mu.Unlock()
	return RunStatusResponse{
		RunID: r.id, State: r.state, ExitCode: r.exitCode, Failure: r.failure,
		StartedAt: r.startedAt, EndedAt: r.endedAt, PTY: r.pty, Cursor: r.next,
	}
}

func (r *supervisedRun) summariesAfter(after uint64) RunEventSummariesResponse {
	r.mu.Lock()
	defer r.mu.Unlock()
	page := RunEventSummariesResponse{NextCursor: after}
	if after >= r.next {
		return page
	}
	if len(r.events) == 0 {
		// Output eviction can leave nothing to replay. Account for the
		// entire missing range, as there is no first event to mark it.
		page.Gap, page.NextCursor = true, r.next
		return page
	}
	// Reserve the envelope (including cursor and newline), and per item
	// the field names, a 20-digit sequence, comma and worst-case JSON escapes.
	remaining := defaultBodyLimit - 128
	for _, event := range r.events {
		if event.Sequence <= after {
			continue
		}
		remaining -= 48 + 6*int64(len(event.Type))
		if remaining < 0 {
			page.More = true
			break
		}
		if len(page.Events) == 0 {
			page.Gap = event.Sequence-1 > after
		}
		page.Events = append(page.Events, RunEventSummary{Sequence: event.Sequence, Type: event.Type})
		page.NextCursor = event.Sequence
	}
	return page
}

func (r *supervisedRun) eventsAfter(after uint64) RunEventsResponse {
	r.mu.Lock()
	defer r.mu.Unlock()
	response := RunEventsResponse{NextCursor: r.next}
	if len(r.events) == 0 {
		return response
	}
	if after+1 < r.events[0].Sequence {
		response.Gap = true
		after = r.events[0].Sequence - 1
	}
	for _, event := range r.events {
		if event.Sequence > after {
			response.Events = append(response.Events, event)
		}
	}
	return response
}

func (s *Server) attachRun(writer http.ResponseWriter, request *http.Request) {
	run := s.lookupRun(request.PathValue("runID"))
	if run == nil || !run.pty {
		writeProtocolError(writer, http.StatusNotFound, "attach_unavailable")
		return
	}
	after, err := strconv.ParseUint(defaultString(request.URL.Query().Get("after"), "0"), 10, 64)
	if err != nil {
		writeProtocolError(writer, http.StatusBadRequest, "invalid_cursor")
		return
	}
	run.mu.Lock()
	if run.attachments >= maxAttach {
		run.mu.Unlock()
		writeProtocolError(writer, http.StatusTooManyRequests, "attachment_limit")
		return
	}
	run.attachments++
	run.mu.Unlock()
	defer func() {
		run.mu.Lock()
		run.attachments--
		run.mu.Unlock()
	}()
	connection, err := websocket.Accept(writer, request, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer connection.CloseNow()
	connection.SetReadLimit(maxFrameBytes)
	initial := run.eventsAfter(after)
	if initial.Gap {
		gap := RunEvent{Type: "gap", Metadata: map[string]any{"requestedAfter": after}}
		if len(initial.Events) > 0 {
			gap.Sequence = initial.Events[0].Sequence - 1
		}
		if err := connection.Write(request.Context(), websocket.MessageText, mustJSON(gap)); err != nil {
			return
		}
	}
	for _, event := range initial.Events {
		if err := connection.Write(request.Context(), websocket.MessageText, mustJSON(event)); err != nil {
			return
		}
		after = event.Sequence
	}
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	errorsChannel := make(chan error, 2)
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		cursor := after
		for {
			select {
			case <-ctx.Done():
				errorsChannel <- ctx.Err()
				return
			case <-ticker.C:
				replay := run.eventsAfter(cursor)
				if replay.Gap {
					gap := RunEvent{Type: "gap", Metadata: map[string]any{"requestedAfter": cursor}}
					if len(replay.Events) > 0 {
						gap.Sequence = replay.Events[0].Sequence - 1
					}
					if err := connection.Write(ctx, websocket.MessageText, mustJSON(gap)); err != nil {
						errorsChannel <- err
						return
					}
				}
				for _, event := range replay.Events {
					if err := connection.Write(ctx, websocket.MessageText, mustJSON(event)); err != nil {
						errorsChannel <- err
						return
					}
					cursor = event.Sequence
				}
			}
		}
	}()
	go func() {
		for {
			messageType, value, err := connection.Read(ctx)
			if err != nil {
				errorsChannel <- err
				return
			}
			if messageType == websocket.MessageBinary {
				run.mu.Lock()
				terminal := run.terminal
				run.mu.Unlock()
				if terminal != nil {
					_, _ = terminal.Write(value)
				}
				continue
			}
			var control struct {
				Type    string `json:"type"`
				Columns uint16 `json:"columns"`
				Rows    uint16 `json:"rows"`
			}
			if json.Unmarshal(value, &control) != nil || control.Type != "resize" ||
				control.Columns == 0 || control.Rows == 0 {
				continue
			}
			run.mu.Lock()
			terminal := run.terminal
			run.mu.Unlock()
			if terminal != nil {
				_ = pty.Setsize(terminal, &pty.Winsize{Cols: control.Columns, Rows: control.Rows})
			}
		}
	}()
	<-errorsChannel
}

func (s *Server) gitStatus(writer http.ResponseWriter, request *http.Request) {
	s.git(writer, request, []string{"-C", s.config.Workspace, "status", "--porcelain=v1", "--untracked-files=all"})
}

func (s *Server) gitDiff(writer http.ResponseWriter, request *http.Request) {
	s.git(writer, request, []string{"-C", s.config.Workspace, "diff", "--no-ext-diff", "--no-color", "--"})
}

func (s *Server) git(writer http.ResponseWriter, request *http.Request, arguments []string) {
	ctx, cancel := context.WithTimeout(request.Context(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "git", arguments...)
	command.WaitDelay = 2 * time.Second
	output := prefixWriter{max: int(s.config.DiffLimit)}
	command.Stdout, command.Stderr = &output, io.Discard
	err := command.Run()
	if ctx.Err() != nil {
		writeProtocolError(writer, http.StatusGatewayTimeout, "git_timeout")
		return
	}
	if err != nil {
		s.writeGitFailure(writer)
		return
	}
	writeJSON(writer, http.StatusOK, GitResponse{Content: output.gitText(), Truncated: output.truncated})
}

// Avoid manufacturing a replacement character when the byte budget splits
// the last rune of an otherwise valid UTF-8 file.
func (w *prefixWriter) gitText() string {
	if w.truncated {
		for i := len(w.buf) - 1; i >= 0 && i >= len(w.buf)-utf8.UTFMax; i-- {
			if utf8.RuneStart(w.buf[i]) {
				if !utf8.FullRune(w.buf[i:]) {
					return string(w.buf[:i])
				}
				break
			}
		}
	}
	return string(w.buf)
}

// writeGitFailure reports a failed workspace git command. A workspace with no
// .git, such as a Project created without a repository, gets its own code so
// clients can show that state instead of an error.
func (s *Server) writeGitFailure(writer http.ResponseWriter) {
	code := "git_failed"
	if s.workspaceHasNoRepository() {
		code = "git_no_repository"
	}
	writeProtocolError(writer, http.StatusUnprocessableEntity, code)
}

// workspaceHasNoRepository reports a workspace with no .git entry at all.
func (s *Server) workspaceHasNoRepository() bool {
	_, err := os.Lstat(filepath.Join(s.config.Workspace, ".git"))
	return errors.Is(err, os.ErrNotExist)
}

func (s *Server) gitPatch(writer http.ResponseWriter, request *http.Request) {
	query := request.URL.Query()
	base := strings.ToLower(strings.TrimSpace(query.Get("base")))
	if base != "" && !validGitSHA(base) {
		writeProtocolError(writer, http.StatusBadRequest, "invalid_request")
		return
	}
	includePatch := query.Get("includePatch") == "1" || query.Get("includePatch") == "true"
	maxBytes := coordproto.DefaultPatchBytes
	if raw := query.Get("maxBytes"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > coordproto.MaxPatchBytes {
			writeProtocolError(writer, http.StatusBadRequest, "invalid_request")
			return
		}
		maxBytes = parsed
	}
	ctx, cancel := context.WithTimeout(request.Context(), 10*time.Second)
	defer cancel()
	head, err := s.gitOutput(ctx, "rev-parse", "HEAD")
	if err != nil {
		if ctx.Err() != nil {
			writeProtocolError(writer, http.StatusGatewayTimeout, "git_timeout")
			return
		}
		s.writeGitFailure(writer)
		return
	}
	head = strings.ToLower(strings.TrimSpace(head))
	if !validGitSHA(head) {
		writeProtocolError(writer, http.StatusUnprocessableEntity, "git_failed")
		return
	}
	if base == "" {
		base = head
	}
	stat, err := s.gitOutput(ctx, "diff", "--numstat", base)
	if err != nil {
		if ctx.Err() != nil {
			writeProtocolError(writer, http.StatusGatewayTimeout, "git_timeout")
			return
		}
		writeProtocolError(writer, http.StatusUnprocessableEntity, "git_failed")
		return
	}
	files, insertions, deletions := parseNumstat(stat)
	response := GitPatchResponse{
		Head: head, BaseCommit: base, FilesChanged: files, Insertions: insertions, Deletions: deletions,
	}
	if !includePatch {
		writeJSON(writer, http.StatusOK, response)
		return
	}
	patch := prefixWriter{max: maxBytes}
	for _, args := range [][]string{
		{"format-patch", "--stdout", base},
		{"diff", "--no-ext-diff", "--no-color", "HEAD", "--"},
	} {
		err := s.gitWrite(ctx, &patch, args...)
		if ctx.Err() != nil {
			writeProtocolError(writer, http.StatusGatewayTimeout, "git_timeout")
			return
		}
		if err != nil {
			writeProtocolError(writer, http.StatusUnprocessableEntity, "git_failed")
			return
		}
	}
	response.Patch = patch.gitText()
	response.Truncated = patch.truncated
	writeJSON(writer, http.StatusOK, response)
}

func (s *Server) gitCommand(ctx context.Context, arguments ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, "git", append([]string{
		"-c", "core.hooksPath=/dev/null", "-C", s.config.Workspace,
	}, arguments...)...)
	command.WaitDelay = 2 * time.Second
	command.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	)
	return command
}

func (s *Server) gitOutput(ctx context.Context, arguments ...string) (string, error) {
	command := s.gitCommand(ctx, arguments...)
	command.Stderr = io.Discard
	output, err := command.Output()
	if err != nil {
		return "", err
	}
	return string(output), nil
}

func (s *Server) gitWrite(ctx context.Context, output io.Writer, arguments ...string) error {
	command := s.gitCommand(ctx, arguments...)
	command.Stdout, command.Stderr = output, io.Discard
	return command.Run()
}

func parseNumstat(output string) (files, insertions, deletions int) {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		files++
		if fields[0] != "-" {
			if n, err := strconv.Atoi(fields[0]); err == nil {
				insertions += n
			}
		}
		if fields[1] != "-" {
			if n, err := strconv.Atoi(fields[1]); err == nil {
				deletions += n
			}
		}
	}
	return files, insertions, deletions
}

func validGitSHA(value string) bool {
	if len(value) < 7 || len(value) > 64 {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

var errOutputTruncated = errors.New("output truncated")

type boundedBuffer struct {
	value     []byte
	limit     int64
	truncated bool
}

func (b *boundedBuffer) Write(value []byte) (int, error) {
	remaining := b.limit - int64(len(b.value))
	if remaining <= 0 {
		b.truncated = true
		return len(value), errOutputTruncated
	}
	if int64(len(value)) > remaining {
		b.value = append(b.value, value[:remaining]...)
		b.truncated = true
		return len(value), errOutputTruncated
	}
	b.value = append(b.value, value...)
	return len(value), nil
}

func workspacePath(workspace, relative string) (string, error) {
	if filepath.IsAbs(relative) || filepath.Clean(relative) != relative {
		return "", errors.New("unsafe relative path")
	}
	result := filepath.Join(workspace, relative)
	rel, err := filepath.Rel(workspace, result)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("path escapes workspace")
	}
	return result, nil
}

func validateWorkspaceDirectory(workspace, directory string) error {
	relative, err := filepath.Rel(workspace, directory)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errors.New("working directory escapes workspace")
	}
	current := workspace
	parts := strings.Split(relative, string(filepath.Separator))
	if relative == "." {
		parts = nil
	}
	for _, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("working directory contains a symlink")
		}
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("working directory is unavailable")
	}
	return nil
}

func decodeRequest(writer http.ResponseWriter, request *http.Request, limit int64, output any) bool {
	request.Body = http.MaxBytesReader(writer, request.Body, limit)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(output) != nil {
		writeProtocolError(writer, http.StatusBadRequest, "invalid_request")
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeProtocolError(writer, http.StatusBadRequest, "invalid_request")
		return false
	}
	return true
}

func defaultString(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func mustJSON(value any) []byte {
	encoded, _ := json.Marshal(value)
	return encoded
}

func (r RunStatusResponse) String() string {
	return fmt.Sprintf("%s:%s", r.RunID, r.State)
}
