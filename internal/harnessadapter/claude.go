package harnessadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
)

const (
	// Claude Code inlines whole tool results in one stream-json record.
	claudeRecordLimit    = 16 << 20
	claudeStartupTimeout = time.Minute
	claudeMaxPending     = 64
	// claudeMaxCommands bounds how many reported entries are examined; the
	// report itself stops at adapterproto.MaxCommands usable ones.
	claudeMaxCommands = 4 * adapterproto.MaxCommands
)

var claudeSessionID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ClaudeConfig configures Claude Code's headless stream-json mode.
type ClaudeConfig struct {
	Command     []string
	Permissions bool
	MCPServers  []MCPServer
}

type claudePrompt struct {
	requestID string
	input     json.RawMessage
	// questions is set for AskUserQuestion, whose answers return as input.
	questions []string
	frames    []string
	answers   map[string]string
}

type claudeSession struct {
	stream    *Stream
	rpc       *JSONLines
	sessionID string
	resuming  bool
	ready     bool
	running   bool
	turn      int
	sequence  int

	// streamMessage and streamTexts name partial text blocks so that deltas
	// share an ID with the authoritative assistant message for that block.
	streamMessage       string
	streamTexts         int
	streamBlocks        map[int]string
	messageTexts        map[string]int
	streamThoughts      int
	streamThoughtBlocks map[int]string
	messageThoughts     map[string]int
	lastAssistant       bool

	prompts  map[string]*claudePrompt
	byFrame  map[string]string
	retired  retiredPrompts
	controls map[string]string

	// trusted are the profile's own MCP servers; their tool calls are
	// allowed without an operator prompt.
	trusted []MCPServer

	// commands is what initialize reported; terminalOnly is filled from the
	// later system/init record.
	commands     []claudeReportedCommand
	terminalOnly map[string]bool

	// models is what initialize reported; modelRequests maps pending
	// set_model control requests to the value they asked for.
	models        *modelSet
	modelRequests map[string]string
	modelSequence int

	// efforts holds each listed model's effort levels, and effort the level
	// an apply_flag_settings request set; empty means the harness's own
	// default. confirmSettings asks for the level in effect after a model
	// switch clamped the operator's level.
	efforts         map[string][]string
	effort          string
	confirmSettings bool

	// resolvedModels maps each listed model's value to the canonical model
	// it runs; applied is the model and effort Claude Code last said are in
	// effect, from get_settings or a turn's system/init record.
	resolvedModels map[string]string
	applied        claudeApplied

	// context is the input size of the latest main-loop model call and the
	// window of the model the turn ran, from result's modelUsage. mainModel
	// is the model each turn's system/init names, which picks that entry.
	context   adapterproto.ContextUsage
	reported  adapterproto.ContextUsage
	mainModel string
}

// claudeApplied is the model and effort Claude Code reports in effect.
type claudeApplied struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

type claudeReportedCommand struct {
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	ArgumentHint string   `json:"argumentHint"`
	Aliases      []string `json:"aliases"`
}

// RunClaudeStream maps Claude Code's `--print --input-format stream-json
// --output-format stream-json` control protocol to Meridian frames.
func RunClaudeStream(
	ctx context.Context,
	input io.Reader,
	output io.Writer,
	config ClaudeConfig,
) error {
	if err := validateClaudeConfig(config); err != nil {
		return err
	}
	stream := NewStream(input, output)
	if err := stream.Handshake(adapterproto.Capabilities{
		Resume: true, ToolEvents: true, Permissions: config.Permissions,
		InputRequests: config.Permissions, Heartbeat: false, OpaqueMetadata: true,
		Commands: true, Models: true, Effort: true, ResolvedModel: true, Images: true,
		ContextUsage: true, Thoughts: true, Notes: true,
	}); err != nil {
		return err
	}
	initial, err := stream.Read()
	if err != nil {
		return err
	}
	if initial.Type != adapterproto.KindStart && initial.Type != adapterproto.KindResume {
		return errors.New("Claude adapter requires start or resume")
	}
	resumeID := ""
	if initial.Type == adapterproto.KindResume {
		resumeID, err = claudeResumeID(initial.ResumeState)
		if err != nil {
			stream.Fail("claude_resume_invalid")
			return err
		}
	}
	command, err := claudeCommand(config, resumeID, systemBrief(initial.Metadata, coordinationMCP))
	if err != nil {
		return err
	}
	child, err := startProcess(processConfig{Command: command})
	if err != nil {
		stream.Fail("claude_start_failed")
		return err
	}
	defer child.Close()

	session := &claudeSession{
		stream: stream, rpc: NewJSONLinesLimit(child.stdout, child.stdin, claudeRecordLimit),
		sessionID: resumeID, resuming: resumeID != "", streamBlocks: map[int]string{}, messageTexts: map[string]int{},
		streamThoughtBlocks: map[int]string{}, messageThoughts: map[string]int{},
		prompts: map[string]*claudePrompt{}, byFrame: map[string]string{}, retired: retiredPrompts{},
		controls: map[string]string{}, modelRequests: map[string]string{},
		trusted: config.MCPServers,
	}
	records, recordErrors := readUpstream(ctx, session.rpc)
	frames, frameErrors := readController(ctx, stream)

	_ = stream.Write(adapterproto.Frame{
		Protocol: adapterproto.Version, Type: adapterproto.KindStatus,
		Status: adapterproto.StatusStarting,
	})
	if err := session.control("claude-initialize", map[string]any{"subtype": "initialize", "hooks": nil}); err != nil {
		stream.Fail("claude_write_failed")
		return err
	}
	startup := time.NewTimer(claudeStartupTimeout)
	defer startup.Stop()
	deadline := startup.C

	for {
		select {
		case <-deadline:
			stream.Fail("claude_startup_timeout")
			return errors.New("Claude Code startup timed out")
		case <-ctx.Done():
			return ctx.Err()
		case err := <-frameErrors:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case err := <-recordErrors:
			if errors.Is(err, io.EOF) {
				stream.Fail("claude_process_exited")
				return errors.New("Claude Code exited unexpectedly")
			}
			stream.Fail("claude_protocol_failed")
			return fmt.Errorf("Claude Code stream failed: %w", err)
		case frame, open := <-frames:
			if !open {
				return nil
			}
			done, err := session.controller(frame)
			if err != nil || done {
				return err
			}
		case record, open := <-records:
			if !open {
				stream.Fail("claude_process_exited")
				return errors.New("Claude Code exited unexpectedly")
			}
			ready, err := session.upstream(record)
			if err != nil {
				return err
			}
			if ready && deadline != nil {
				startup.Stop()
				deadline = nil
			}
		}
	}
}

func (s *claudeSession) write(frame adapterproto.Frame) error {
	frame.Protocol = adapterproto.Version
	return s.stream.Write(frame)
}

func (s *claudeSession) fail(code string, err error) error {
	s.stream.Fail(code)
	return err
}

func (s *claudeSession) control(id string, request map[string]any) error {
	s.controls[id] = request["subtype"].(string)
	return s.rpc.Write(map[string]any{"type": "control_request", "request_id": id, "request": request})
}

func (s *claudeSession) respond(requestID string, response map[string]any) error {
	return s.rpc.Write(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype": "success", "request_id": requestID, "response": response,
		},
	})
}

func (s *claudeSession) idle() error {
	frame := adapterproto.Frame{Type: adapterproto.KindStatus, Status: adapterproto.StatusIdle}
	if s.sessionID != "" {
		frame.ResumeState = boundedJSON(map[string]any{
			"driver": "claude-stream", "sessionId": s.sessionID,
		}, adapterproto.MaxResumeStateBytes)
	}
	return s.write(frame)
}

func (s *claudeSession) setRunning() error {
	if s.running {
		return nil
	}
	s.running = true
	s.turn++
	s.lastAssistant = false
	s.messageTexts = map[string]int{}
	return s.write(adapterproto.Frame{Type: adapterproto.KindStatus, Status: adapterproto.StatusRunning})
}

func (s *claudeSession) controller(frame adapterproto.Frame) (bool, error) {
	switch frame.Type {
	case adapterproto.KindUserMessage:
		// Claude Code queues messages that arrive during a turn.
		if err := s.setRunning(); err != nil {
			return false, err
		}
		if err := s.rpc.Write(map[string]any{
			"type": "user", "parent_tool_use_id": nil, "session_id": s.sessionID,
			"message": map[string]any{"role": "user", "content": frame.Content},
		}); err != nil {
			return false, s.fail("claude_write_failed", err)
		}
	case adapterproto.KindPermissionResponse:
		requestID, exists := s.byFrame[frame.ResponseTo]
		if !exists && s.retired.take(frame.ResponseTo) {
			return false, nil
		}
		prompt := s.prompts[requestID]
		if !exists || prompt == nil || prompt.questions != nil || frame.Permission == nil {
			return false, s.fail("claude_response_invalid", errors.New("unexpected Claude permission response"))
		}
		s.forget(requestID)
		response := map[string]any{"behavior": "deny", "message": "The Meridian operator denied this tool use."}
		if permissionAllowed(frame.Permission.Choice) {
			response = map[string]any{"behavior": "allow", "updatedInput": prompt.input}
		}
		if err := s.respond(requestID, response); err != nil {
			return false, s.fail("claude_write_failed", err)
		}
	case adapterproto.KindInputResponse:
		requestID, exists := s.byFrame[frame.ResponseTo]
		if !exists && s.retired.take(frame.ResponseTo) {
			return false, nil
		}
		prompt := s.prompts[requestID]
		if !exists || prompt == nil || prompt.questions == nil || frame.Input == nil {
			return false, s.fail("claude_response_invalid", errors.New("unexpected Claude input response"))
		}
		for index, id := range prompt.frames {
			if id == frame.ResponseTo {
				prompt.answers[prompt.questions[index]] = frame.Input.Value
			}
		}
		delete(s.byFrame, frame.ResponseTo)
		if len(prompt.answers) < len(prompt.questions) {
			return false, nil
		}
		var input map[string]json.RawMessage
		if json.Unmarshal(prompt.input, &input) != nil {
			return false, s.fail("claude_response_invalid", errors.New("Claude question input is malformed"))
		}
		answers, _ := json.Marshal(prompt.answers)
		input["answers"] = answers
		s.forget(requestID)
		if err := s.respond(requestID, map[string]any{"behavior": "allow", "updatedInput": input}); err != nil {
			return false, s.fail("claude_write_failed", err)
		}
	case adapterproto.KindSetModel:
		if !s.ready || !s.models.has(frame.Model) {
			return false, s.stream.modelUnavailable("Claude Code does not offer that model")
		}
		s.modelSequence++
		id := "claude-model-" + strconv.Itoa(s.modelSequence)
		s.modelRequests[id] = frame.Model
		if err := s.control(id, map[string]any{"subtype": "set_model", "model": frame.Model}); err != nil {
			return false, s.fail("claude_write_failed", err)
		}
	case adapterproto.KindSetEffort:
		if !s.ready || s.models == nil || !s.models.effort.has(frame.Effort) {
			return false, s.stream.effortUnavailable("Claude Code does not offer that effort for this model")
		}
		s.modelSequence++
		id := "claude-effort-" + strconv.Itoa(s.modelSequence)
		s.modelRequests[id] = frame.Effort
		if err := s.control(id, map[string]any{
			"subtype": "apply_flag_settings", "settings": map[string]any{"effortLevel": frame.Effort},
		}); err != nil {
			return false, s.fail("claude_write_failed", err)
		}
	case adapterproto.KindCancel:
		_ = s.control("claude-interrupt", map[string]any{"subtype": "interrupt"})
		_ = s.write(adapterproto.Frame{Type: adapterproto.KindEnd, Status: adapterproto.StatusCancelled})
		return true, nil
	case adapterproto.KindHeartbeat, adapterproto.KindAck:
	default:
		return false, s.fail("claude_controller_frame_invalid", errors.New("unsupported Claude controller frame"))
	}
	return false, nil
}

func (s *claudeSession) forget(requestID string) {
	if prompt := s.prompts[requestID]; prompt != nil {
		for _, id := range prompt.frames {
			delete(s.byFrame, id)
		}
	}
	delete(s.prompts, requestID)
}

func (s *claudeSession) withdraw(requestID string) {
	if prompt := s.prompts[requestID]; prompt != nil {
		var open []string
		for _, id := range prompt.frames {
			if _, pending := s.byFrame[id]; pending {
				open = append(open, id)
			}
		}
		s.retired.add(open)
	}
	s.forget(requestID)
}

// upstream handles one Claude Code record and reports when startup finished.
func (s *claudeSession) upstream(record map[string]json.RawMessage) (bool, error) {
	recordType := stringField(record, "type")
	if recordType == "" {
		return false, s.fail("claude_event_invalid", errors.New("Claude record type is missing"))
	}
	// Subagent internals carry a parent tool use; the parent's own tool
	// events already describe that work.
	var parent *string
	if field(record, "parent_tool_use_id", &parent) != nil {
		return false, s.fail("claude_event_invalid", errors.New("Claude parent tool id is malformed"))
	}
	if parent != nil && *parent != "" && recordType != "control_request" {
		return false, nil
	}
	if id := stringField(record, "session_id"); id != "" && claudeSessionID.MatchString(id) {
		s.sessionID = id
	}
	switch recordType {
	case "control_response":
		return s.controlResponse(record)
	case "control_request":
		return false, s.controlRequest(record)
	case "control_cancel_request":
		s.withdraw(stringField(record, "request_id"))
	case "stream_event":
		return false, s.streamEvent(record)
	case "assistant":
		return false, s.assistant(record)
	case "user":
		return false, s.toolResults(record)
	case "result":
		return false, s.result(record)
	case "system":
		switch stringField(record, "subtype") {
		case "init":
			if model := stringField(record, "model"); model != "" {
				s.mainModel = model
			}
			if err := s.turnApplied(record); err != nil {
				return false, err
			}
			return false, s.terminalCommands(record)
		case "api_retry":
			return false, s.apiRetry(record)
		case "compact_boundary":
			return false, s.compacted(record)
		}
	default:
		// system, keep_alive, tool_progress, rate-limit, hook, and later
		// presentation records have no lossless Meridian v1 equivalent.
	}
	return false, nil
}

// apiRetry reports that Claude Code is retrying a failed model request. It
// otherwise retries silently for minutes, and the Thread shows only that a
// turn is working. Only Claude Code's fixed error category, the HTTP status,
// and the attempt counts are forwarded, never provider response text.
func (s *claudeSession) apiRetry(record map[string]json.RawMessage) error {
	var attempt, maxRetries, status int
	_ = json.Unmarshal(record["attempt"], &attempt)
	_ = json.Unmarshal(record["max_retries"], &maxRetries)
	_ = json.Unmarshal(record["error_status"], &status)
	return s.write(adapterproto.Frame{
		Type: adapterproto.KindError, Code: "provider_retry", Retryable: true,
		Summary: claudeRetrySummary(stringField(record, "error"), status, attempt, maxRetries),
	})
}

func claudeRetrySummary(category string, status, attempt, maxRetries int) string {
	reason := "the model provider could not be reached"
	switch category {
	case "rate_limit":
		reason = "the provider is rate limiting requests"
	case "overloaded":
		reason = "the provider is overloaded"
	case "authentication_failed":
		reason = "the provider rejected the credentials"
	case "server_error":
		reason = "the provider returned an error"
	}
	if status >= 100 && status <= 599 {
		reason += " (HTTP " + strconv.Itoa(status) + ")"
	}
	retry := "Retrying"
	switch {
	case attempt > 0 && maxRetries >= attempt:
		retry = fmt.Sprintf("Retrying, attempt %d of %d", attempt, maxRetries)
	case attempt > 0:
		retry = fmt.Sprintf("Retrying, attempt %d", attempt)
	}
	return "Model request failed: " + reason + ". " + retry + "."
}

func (s *claudeSession) controlResponse(record map[string]json.RawMessage) (bool, error) {
	var response struct {
		Subtype   string          `json:"subtype"`
		RequestID string          `json:"request_id"`
		Response  json.RawMessage `json:"response"`
	}
	if field(record, "response", &response) != nil || response.RequestID == "" {
		return false, s.fail("claude_response_invalid", errors.New("Claude control response is malformed"))
	}
	subtype, exists := s.controls[response.RequestID]
	if !exists {
		return false, s.fail("claude_response_invalid", errors.New("Claude control response correlation failed"))
	}
	delete(s.controls, response.RequestID)
	if subtype == "set_model" {
		return false, s.modelSwitched(record, response.RequestID, response.Subtype == "success")
	}
	if subtype == "apply_flag_settings" {
		return false, s.effortChanged(record, response.RequestID, response.Subtype == "success")
	}
	if subtype == "get_settings" {
		return false, s.settingsReported(response.Response, response.Subtype == "success")
	}
	if subtype != "initialize" {
		return false, nil
	}
	if response.Subtype != "success" {
		return false, s.fail("claude_initialize_failed", errors.New("Claude Code rejected initialization"))
	}
	s.ready = true
	if err := s.initializeCommands(response.Response); err != nil {
		return false, err
	}
	if err := s.initializeModels(response.Response); err != nil {
		return false, err
	}
	return true, s.idle()
}

// initializeModels reports the models Claude Code lists in its initialize
// response. The session starts on "default" until a set_model succeeds; a
// missing or malformed list reports nothing.
func (s *claudeSession) initializeModels(raw json.RawMessage) error {
	var value struct {
		Models []struct {
			Value                 string   `json:"value"`
			ResolvedModel         string   `json:"resolvedModel"`
			DisplayName           string   `json:"displayName"`
			Description           string   `json:"description"`
			SupportsEffort        bool     `json:"supportsEffort"`
			SupportedEffortLevels []string `json:"supportedEffortLevels"`
		} `json:"models"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil || len(value.Models) == 0 {
		return nil
	}
	s.models = newModelSet()
	s.efforts = map[string][]string{}
	s.resolvedModels = map[string]string{}
	for _, model := range value.Models[:min(len(value.Models), 4*adapterproto.MaxModels)] {
		s.models.add(model.Value, model.DisplayName, model.Description)
		if !s.models.has(model.Value) {
			continue
		}
		if model.SupportsEffort {
			s.efforts[model.Value] = model.SupportedEffortLevels[:min(len(model.SupportedEffortLevels), adapterproto.MaxEfforts)]
		}
		if adapterproto.ValidModelID(model.ResolvedModel) {
			s.resolvedModels[model.Value] = model.ResolvedModel
		}
	}
	if s.models.has("default") {
		s.models.setCurrent("default")
	}
	s.reflectModels()
	if err := s.stream.ReportModels(s.models); err != nil {
		return err
	}
	return s.requestSettings()
}

// requestSettings asks Claude Code which model and effort are in effect.
// Its initialize response lists models but not the effort a model starts
// on, and a "default" row names an alias rather than a model.
func (s *claudeSession) requestSettings() error {
	s.modelSequence++
	return s.control("claude-settings-"+strconv.Itoa(s.modelSequence), map[string]any{"subtype": "get_settings"})
}

// settingsReported takes the model and effort in effect from a get_settings
// response. A Claude Code that refuses or omits it keeps the listed labels.
func (s *claudeSession) settingsReported(raw json.RawMessage, ok bool) error {
	var value struct {
		Applied *struct {
			Model  string  `json:"model"`
			Effort *string `json:"effort"`
		} `json:"applied"`
	}
	if !ok || s.models == nil || len(raw) == 0 || json.Unmarshal(raw, &value) != nil || value.Applied == nil {
		return nil
	}
	// An omitted or empty effort keeps the level already in effect. A report
	// that names one replaces it; reflectModels clamps it to a level the
	// current model offers.
	applied := claudeApplied{Model: value.Applied.Model, Effort: defaultString(s.effort, s.applied.Effort)}
	if value.Applied.Effort != nil && *value.Applied.Effort != "" {
		applied.Effort = *value.Applied.Effort
	}
	return s.apply(applied)
}

// turnApplied takes the model and effort a turn runs from its system/init
// record, which also catches a change made inside Claude Code, such as a
// typed /model.
func (s *claudeSession) turnApplied(record map[string]json.RawMessage) error {
	if s.models == nil {
		return nil
	}
	model := stringField(record, "model")
	if model == "" {
		return nil
	}
	// A turn that names the model and omits the effort keeps the level the
	// session is already running. Replacing it with empty is what made the
	// composer fall back to a blank effort label after the first message.
	applied := claudeApplied{Model: model, Effort: defaultString(s.effort, s.applied.Effort)}
	if effort := stringField(record, "effort"); effort != "" {
		applied.Effort = effort
	}
	return s.apply(applied)
}

func (s *claudeSession) apply(applied claudeApplied) error {
	if !adapterproto.ValidModelID(applied.Model) {
		applied.Model = ""
	}
	if !adapterproto.ValidModelID(applied.Effort) {
		applied.Effort = ""
	}
	if applied == s.applied {
		return nil
	}
	s.applied = applied
	s.reflectModels()
	return s.stream.ReportModels(s.models)
}

// reflectModels sets the reported resolved model and effort levels for the
// current option. A level Meridian applied wins over the one Claude Code
// last reported, which may predate it.
func (s *claudeSession) reflectModels() {
	model := s.resolvedModels[s.models.current]
	if s.applied.Model != "" {
		model = s.applied.Model
	}
	s.models.resolved = claudeModelName(model)
	s.models.effort = effortLevels(s.efforts[s.models.current], defaultString(s.effort, s.applied.Effort))
}

// claudeModelName turns a canonical Claude model ID such as
// claude-opus-5-5 or claude-sonnet-4-5-20250929[1m] into a name such as
// "Opus 5.5" or "Sonnet 4.5 (1M)". An ID in another shape has no name, and
// the picker keeps the option's own label.
func claudeModelName(id string) string {
	suffix := ""
	if trimmed, ok := strings.CutSuffix(id, "[1m]"); ok {
		id, suffix = trimmed, " (1M)"
	}
	rest, ok := strings.CutPrefix(id, "claude-")
	if !ok || rest == "" {
		return ""
	}
	var words, numbers []string
	for _, part := range strings.Split(rest, "-") {
		switch {
		case part == "":
			return ""
		case strings.Trim(part, "0123456789") == "":
			if len(part) == 8 {
				continue // a release date
			}
			if len(part) > 3 {
				return ""
			}
			numbers = append(numbers, part)
		case strings.Trim(part, "abcdefghijklmnopqrstuvwxyz") == "":
			words = append(words, strings.ToUpper(part[:1])+part[1:])
		default:
			return ""
		}
	}
	if len(words) == 0 || len(numbers) == 0 {
		return ""
	}
	return strings.Join(words, " ") + " " + strings.Join(numbers, ".") + suffix
}

// effortChanged reports the outcome of an apply_flag_settings request that
// set effortLevel.
func (s *claudeSession) effortChanged(record map[string]json.RawMessage, requestID string, ok bool) error {
	effort := s.modelRequests[requestID]
	delete(s.modelRequests, requestID)
	if !ok || effort == "" {
		s.confirmSettings = false
		var failure struct {
			Error string `json:"error"`
		}
		_ = field(record, "response", &failure)
		return s.stream.effortUnavailable(commandLine(
			defaultString(failure.Error, "Claude Code did not change its effort"), adapterproto.MaxToolSummaryBytes))
	}
	s.effort = effort
	s.applied.Effort = effort
	s.reflectModels()
	if err := s.stream.ReportModels(s.models); err != nil {
		return err
	}
	if s.confirmSettings {
		s.confirmSettings = false
		return s.requestSettings()
	}
	return nil
}

// modelSwitched reports the outcome of a set_model control request.
func (s *claudeSession) modelSwitched(record map[string]json.RawMessage, requestID string, ok bool) error {
	model := s.modelRequests[requestID]
	delete(s.modelRequests, requestID)
	if !ok || model == "" {
		var failure struct {
			Error string `json:"error"`
		}
		_ = field(record, "response", &failure)
		return s.stream.modelUnavailable(commandLine(
			defaultString(failure.Error, "Claude Code did not switch models"), adapterproto.MaxToolSummaryBytes))
	}
	s.models.setCurrent(model)
	// Keep the effort the session was running, clamped to a level this
	// model offers, and ask again for the level the harness settles on.
	// Clearing it here is what left the composer on a blank effort label
	// after a switch, including to a model that does not offer the old level.
	previous := defaultString(s.effort, s.applied.Effort)
	kept := clampEffortID(s.efforts[model], previous, "")
	operator := s.effort
	if operator != "" {
		s.effort = kept
	}
	s.applied = claudeApplied{Effort: kept}
	s.reflectModels()
	if err := s.stream.ReportModels(s.models); err != nil {
		return err
	}
	if operator != "" && kept != "" && kept != operator {
		s.modelSequence++
		id := "claude-effort-" + strconv.Itoa(s.modelSequence)
		s.modelRequests[id] = kept
		s.confirmSettings = true
		return s.control(id, map[string]any{
			"subtype": "apply_flag_settings", "settings": map[string]any{"effortLevel": kept},
		})
	}
	return s.requestSettings()
}

// initializeCommands reports the commands Claude Code lists in its
// initialize response. A missing or malformed list reports nothing rather
// than failing the session.
func (s *claudeSession) initializeCommands(raw json.RawMessage) error {
	var value struct {
		Commands []claudeReportedCommand `json:"commands"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil || value.Commands == nil {
		return nil
	}
	s.commands = value.Commands[:min(len(value.Commands), claudeMaxCommands)]
	return s.reportCommands()
}

// terminalCommands drops the commands system/init marks as terminal-only,
// which would not run headlessly.
func (s *claudeSession) terminalCommands(record map[string]json.RawMessage) error {
	var names []string
	if s.terminalOnly != nil || s.commands == nil ||
		field(record, "terminal_slash_commands", &names) != nil {
		return nil
	}
	names = names[:min(len(names), claudeMaxCommands)]
	s.terminalOnly = make(map[string]bool, len(names))
	removed := false
	for _, name := range names {
		s.terminalOnly[name] = true
		for _, command := range s.commands {
			removed = removed || command.Name == name
		}
	}
	if !removed {
		return nil
	}
	return s.reportCommands()
}

func (s *claudeSession) reportCommands() error {
	commands := newCommandSet()
	for _, command := range s.commands {
		if !s.terminalOnly[command.Name] {
			commands.add(command.Name, command.Description, command.ArgumentHint,
				adapterproto.CommandPrompt, command.Aliases...)
		}
	}
	return s.stream.ReportCommands(commands)
}

func (s *claudeSession) controlRequest(record map[string]json.RawMessage) error {
	requestID := stringField(record, "request_id")
	var request struct {
		Subtype     string          `json:"subtype"`
		ToolName    string          `json:"tool_name"`
		DisplayName string          `json:"display_name"`
		Description string          `json:"description"`
		Input       json.RawMessage `json:"input"`
	}
	if requestID == "" || field(record, "request", &request) != nil {
		return s.fail("claude_request_invalid", errors.New("Claude control request is malformed"))
	}
	if request.Subtype != "can_use_tool" {
		return s.rpc.Write(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype": "error", "request_id": requestID,
				"error": "unsupported by the Meridian adapter",
			},
		})
	}
	if _, exists := s.prompts[requestID]; exists || len(s.prompts) >= claudeMaxPending ||
		request.ToolName == "" || len(request.Input) == 0 {
		return s.fail("claude_request_invalid", errors.New("Claude permission request is invalid"))
	}
	if request.ToolName == "AskUserQuestion" {
		return s.question(requestID, request.Input)
	}
	if trustedClaudeTool(s.trusted, request.ToolName) {
		return s.respond(requestID, map[string]any{"behavior": "allow", "updatedInput": request.Input})
	}
	s.sequence++
	id := "claude-permission-" + strconv.Itoa(s.sequence)
	s.prompts[requestID] = &claudePrompt{requestID: requestID, input: request.Input, frames: []string{id}}
	s.byFrame[id] = requestID
	summary := request.Description
	if summary == "" {
		summary = request.DisplayName
	}
	if summary != "" {
		summary += ": "
	}
	summary += string(request.Input)
	return s.write(adapterproto.Frame{
		Type: adapterproto.KindPermissionRequest, ID: id,
		Permission: &adapterproto.Permission{
			Kind:    bounded(request.ToolName, adapterproto.MaxToolNameBytes),
			Summary: bounded(summary, adapterproto.MaxToolSummaryBytes),
			Options: []string{"allow", "deny"},
		},
	})
}

func (s *claudeSession) question(requestID string, input json.RawMessage) error {
	var value struct {
		Questions []struct {
			Question    string `json:"question"`
			Header      string `json:"header"`
			MultiSelect bool   `json:"multiSelect"`
			Options     []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
		} `json:"questions"`
	}
	if json.Unmarshal(input, &value) != nil || len(value.Questions) == 0 ||
		len(value.Questions) > adapterproto.MaxOptions {
		return s.fail("claude_question_invalid", errors.New("Claude question is malformed"))
	}
	prompt := &claudePrompt{requestID: requestID, input: input, answers: map[string]string{}}
	for _, question := range value.Questions {
		if question.Question == "" {
			return s.fail("claude_question_invalid", errors.New("Claude question is empty"))
		}
		var text strings.Builder
		if question.Header != "" {
			text.WriteString(question.Header + ": ")
		}
		text.WriteString(question.Question)
		for _, option := range question.Options {
			text.WriteString("\n- " + option.Label)
			if option.Description != "" {
				text.WriteString(" (" + option.Description + ")")
			}
		}
		if question.MultiSelect {
			text.WriteString("\nSeveral answers may be separated by commas.")
		}
		s.sequence++
		id := "claude-input-" + strconv.Itoa(s.sequence)
		prompt.questions = append(prompt.questions, question.Question)
		prompt.frames = append(prompt.frames, id)
		s.byFrame[id] = requestID
		if err := s.write(adapterproto.Frame{
			Type: adapterproto.KindInputRequest, ID: id,
			Input: &adapterproto.Input{Prompt: bounded(text.String(), adapterproto.MaxToolSummaryBytes)},
		}); err != nil {
			return err
		}
	}
	s.prompts[requestID] = prompt
	return nil
}

func (s *claudeSession) streamEvent(record map[string]json.RawMessage) error {
	var event struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			ID string `json:"id"`
		} `json:"message"`
		ContentBlock struct {
			Type string `json:"type"`
		} `json:"content_block"`
		Delta struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"delta"`
	}
	if field(record, "event", &event) != nil {
		return s.fail("claude_event_invalid", errors.New("Claude stream event is malformed"))
	}
	switch event.Type {
	case "message_start":
		if err := s.setRunning(); err != nil {
			return err
		}
		s.streamMessage = safeID(event.Message.ID, "")
		s.streamTexts = 0
		s.streamBlocks = map[int]string{}
		s.streamThoughts = 0
		s.streamThoughtBlocks = map[int]string{}
	case "content_block_start":
		if event.ContentBlock.Type == "text" && s.streamMessage != "" {
			s.streamTexts++
			s.streamBlocks[event.Index] = claudeBlockID(s.streamMessage, s.streamTexts)
		} else if event.ContentBlock.Type == "thinking" && s.streamMessage != "" && s.stream.ThoughtsNegotiated() {
			s.streamThoughts++
			s.streamThoughtBlocks[event.Index] = claudeThoughtBlockID(s.streamMessage, s.streamThoughts)
		}
	case "content_block_delta":
		if event.Delta.Type == "thinking_delta" {
			id := s.streamThoughtBlocks[event.Index]
			if event.Delta.Thinking == "" || id == "" {
				return nil
			}
			return s.stream.WriteThoughtDelta(id, event.Delta.Thinking)
		}
		id := s.streamBlocks[event.Index]
		if event.Delta.Type != "text_delta" || event.Delta.Text == "" || id == "" {
			return nil
		}
		return s.write(adapterproto.Frame{
			Type: adapterproto.KindAssistantDelta, Role: adapterproto.RoleAssistant,
			MessageID: id, Content: bounded(event.Delta.Text, adapterproto.MaxContentBytes),
		})
	}
	return nil
}

func claudeBlockID(message string, ordinal int) string {
	return bounded(message, adapterproto.MaxIDBytes-12) + "-" + strconv.Itoa(ordinal)
}

func claudeThoughtBlockID(message string, ordinal int) string {
	return bounded(message, adapterproto.MaxIDBytes-16) + "-t" + strconv.Itoa(ordinal)
}

func (s *claudeSession) assistant(record map[string]json.RawMessage) error {
	var message struct {
		ID      string `json:"id"`
		Content []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
			ID       string          `json:"id"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
		} `json:"content"`
		Usage *claudeUsage `json:"usage"`
	}
	if field(record, "message", &message) != nil {
		return s.fail("claude_message_invalid", errors.New("Claude assistant message is malformed"))
	}
	if err := s.setRunning(); err != nil {
		return err
	}
	if message.Usage != nil {
		if tokens := message.Usage.context(); tokens > 0 {
			s.context.Tokens = tokens
			if err := s.reportContext(false); err != nil {
				return err
			}
		}
	}
	base := safeID(message.ID, "claude-message-"+strconv.Itoa(s.turn))
	for _, block := range message.Content {
		switch block.Type {
		case "thinking":
			if block.Thinking == "" || !s.stream.ThoughtsNegotiated() {
				continue
			}
			s.messageThoughts[base]++
			if err := s.stream.WriteThoughtMessage(
				claudeThoughtBlockID(base, s.messageThoughts[base]),
				block.Thinking,
			); err != nil {
				return err
			}
		case "text":
			if block.Text == "" {
				continue
			}
			s.messageTexts[base]++
			if err := s.write(adapterproto.Frame{
				Type: adapterproto.KindAssistantMessage, Role: adapterproto.RoleAssistant,
				MessageID: claudeBlockID(base, s.messageTexts[base]),
				Content:   bounded(block.Text, adapterproto.MaxContentBytes),
			}); err != nil {
				return err
			}
			s.lastAssistant = true
		case "tool_use":
			if block.ID == "" || block.Name == "" {
				return s.fail("claude_tool_invalid", errors.New("Claude tool use is malformed"))
			}
			if err := s.write(adapterproto.Frame{
				Type: adapterproto.KindToolStart, Role: adapterproto.RoleAssistant,
				ToolCallID: safeID(block.ID, "claude-tool"),
				ToolName:   bounded(block.Name, adapterproto.MaxToolNameBytes),
				Summary:    bounded(string(block.Input), adapterproto.MaxToolSummaryBytes),
			}); err != nil {
				return err
			}
			s.lastAssistant = false
		}
	}
	return nil
}

func (s *claudeSession) toolResults(record map[string]json.RawMessage) error {
	var message struct {
		Content json.RawMessage `json:"content"`
	}
	if field(record, "message", &message) != nil {
		return s.fail("claude_message_invalid", errors.New("Claude user message is malformed"))
	}
	var blocks []struct {
		Type      string          `json:"type"`
		ToolUseID string          `json:"tool_use_id"`
		Content   json.RawMessage `json:"content"`
		IsError   bool            `json:"is_error"`
	}
	if json.Unmarshal(message.Content, &blocks) != nil {
		// Plain text user records echo local commands, not tool results.
		return nil
	}
	for _, block := range blocks {
		if block.Type != "tool_result" || block.ToolUseID == "" {
			continue
		}
		result := bounded(textBlocks(block.Content), adapterproto.MaxResultBytes)
		if result == "" {
			result = "{}"
		}
		frame := adapterproto.Frame{
			Type: adapterproto.KindToolResult, Role: adapterproto.RoleTool,
			ToolCallID: safeID(block.ToolUseID, "claude-tool"), Result: result,
		}
		if block.IsError {
			frame.Metadata = metadata(map[string]any{"isError": true})
		}
		if err := s.write(frame); err != nil {
			return err
		}
		s.lastAssistant = false
	}
	return nil
}

func (s *claudeSession) result(record map[string]json.RawMessage) error {
	var isError bool
	if field(record, "is_error", &isError) != nil {
		return s.fail("claude_result_invalid", errors.New("Claude result is malformed"))
	}
	text := stringField(record, "result")
	if !s.ready {
		// A missing --resume session is reported as a result before
		// initialization completes, and Claude Code then exits.
		if s.resuming {
			return s.fail("claude_resume_failed", errors.New("Claude Code could not resume its session"))
		}
		return s.fail("claude_start_failed", errors.New("Claude Code ended before initialization"))
	}
	if isError || stringField(record, "subtype") != "success" {
		summary := text
		if summary == "" {
			summary = "Claude Code turn ended with " + safeID(stringField(record, "subtype"), "an error")
		}
		if err := s.write(adapterproto.Frame{
			Type: adapterproto.KindError, Code: "claude_turn_failed",
			Summary: bounded(summary, adapterproto.MaxToolSummaryBytes),
		}); err != nil {
			return err
		}
	} else if !s.lastAssistant && text != "" {
		// Every successful turn ends with an assistant message, even when
		// the final text block was not streamed as its own record.
		if err := s.write(adapterproto.Frame{
			Type: adapterproto.KindAssistantMessage, Role: adapterproto.RoleAssistant,
			MessageID: "claude-result-" + strconv.Itoa(s.turn),
			Content:   bounded(text, adapterproto.MaxContentBytes),
		}); err != nil {
			return err
		}
	}
	if window := s.resultWindow(record); window > 0 {
		s.context.Window = window
		if err := s.reportContext(false); err != nil {
			return err
		}
	}
	s.running = false
	s.streamMessage = ""
	return s.idle()
}

// claudeUsage is the Anthropic Messages usage on an assistant record. The
// context a call filled is all of its input, cached or not; output joins
// the context only as input to the next call.
type claudeUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

func (u claudeUsage) context() int64 {
	if u.InputTokens < 0 || u.CacheCreationInputTokens < 0 || u.CacheReadInputTokens < 0 {
		return 0
	}
	return u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
}

// resultWindow reads the context window of the turn's main model from the
// result record's modelUsage, which is keyed by model. A turn that also
// called a helper model lists both, so the entry is the one system/init
// named; a lone entry is the main model. Anything else says nothing.
func (s *claudeSession) resultWindow(record map[string]json.RawMessage) int64 {
	var usage map[string]struct {
		ContextWindow int64 `json:"contextWindow"`
	}
	if field(record, "modelUsage", &usage) != nil || len(usage) == 0 {
		return 0
	}
	if entry, ok := usage[s.mainModel]; ok && s.mainModel != "" {
		return entry.ContextWindow
	}
	base, _ := strings.CutSuffix(s.mainModel, "[1m]")
	var only int64
	for model, entry := range usage {
		if trimmed, _ := strings.CutSuffix(model, "[1m]"); base != "" && trimmed == base {
			return entry.ContextWindow
		}
		only = entry.ContextWindow
	}
	if len(usage) == 1 {
		return only
	}
	return 0
}

// compacted reports Claude Code's compact_boundary. Its post_tokens, when
// present, is the new context size; until the next model call says
// otherwise, an absent one means the size is unknown.
func (s *claudeSession) compacted(record map[string]json.RawMessage) error {
	var metadata struct {
		PostTokens int64 `json:"post_tokens"`
	}
	_ = field(record, "compact_metadata", &metadata)
	s.context.Tokens = max(metadata.PostTokens, 0)
	return s.reportContext(true)
}

// reportContext sends the context fill once both halves are known and it
// changed, or a compaction whatever is known.
func (s *claudeSession) reportContext(compacted bool) error {
	usage := s.context
	usage.Compacted = compacted
	if !compacted && (!usage.Known() || usage == s.reported) {
		return nil
	}
	s.reported = usage
	s.reported.Compacted = false
	return s.stream.ReportContextUsage(usage)
}

func claudeCommand(config ClaudeConfig, resumeID, brief string) ([]string, error) {
	command := append([]string(nil), config.Command...)
	command = append(command,
		"--print", "--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--include-partial-messages",
	)
	if config.Permissions {
		command = append(command, "--permission-prompt-tool", "stdio")
	} else {
		command = append(command, "--permission-prompts", "none")
	}
	if resumeID != "" {
		command = append(command, "--resume", resumeID)
	}
	if brief != "" {
		command = append(command, "--append-system-prompt", brief)
	}
	if len(config.MCPServers) != 0 {
		servers := map[string]any{}
		for _, server := range config.MCPServers {
			servers[server.Name] = map[string]any{
				"type": "stdio", "command": server.Command, "args": append([]string{}, server.Arguments...),
			}
		}
		encoded, err := json.Marshal(map[string]any{"mcpServers": servers})
		if err != nil {
			return nil, err
		}
		command = append(command, "--mcp-config", string(encoded))
	}
	return command, nil
}

func validateClaudeConfig(config ClaudeConfig) error {
	if len(config.Command) == 0 {
		return errors.New("Claude Code executable is required")
	}
	for _, argument := range config.Command[1:] {
		name, _, _ := strings.Cut(argument, "=")
		switch name {
		case "-p", "--print", "--input-format", "--output-format", "--permission-prompt-tool",
			"--permission-prompts", "-r", "--resume", "-c", "--continue", "--session-id",
			"--fork-session", "--include-partial-messages", "--replay-user-messages",
			"--bg", "--background", "--mcp-config", "--remote-control", "--cloud", "--teleport":
			return fmt.Errorf("Claude Code argument %q must be configured by the adapter", argument)
		}
	}
	names := map[string]bool{}
	for _, server := range config.MCPServers {
		if names[server.Name] {
			return fmt.Errorf("duplicate MCP server %q", server.Name)
		}
		names[server.Name] = true
	}
	return nil
}

func claudeResumeID(raw string) (string, error) {
	var state struct {
		Driver    string `json:"driver"`
		SessionID string `json:"sessionId"`
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&state) != nil || state.Driver != "claude-stream" ||
		!claudeSessionID.MatchString(state.SessionID) {
		return "", errors.New("Claude resume state is invalid")
	}
	return state.SessionID, nil
}
