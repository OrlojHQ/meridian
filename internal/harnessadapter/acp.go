package harnessadapter

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/buildinfo"
)

const (
	acpProtocolVersion = 1
	// ACP tool calls can inline whole command output and file diffs.
	acpRecordLimit    = 16 << 20
	acpStartupTimeout = time.Minute
	acpCancelGrace    = 2 * time.Second
	// A turn that produces no reply, and a setting change that is not
	// acknowledged, end with an error so the thread can accept another message.
	acpAnswerTimeout  = 5 * time.Minute
	acpSwitchTimeout  = 45 * time.Second
	acpMaxQueue       = 32
	acpMaxPending     = 64
	acpMaxTools       = 1024
	acpMaxPlanEntries = 64
	acpMaxSessionID   = 512

	acpErrorMethodNotFound = -32601
	acpErrorInvalidParams  = -32602
	acpErrorAuthRequired   = -32000
	acpErrorCancelled      = -32800
)

var acpSecretEnvName = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// ACPConfig configures an Agent Client Protocol agent launched over stdio.
type ACPConfig struct {
	Command     []string
	Permissions bool
	MCPServers  []MCPServer
	// SecretEnv names environment variables that receive a fresh random
	// value for each launch, for agents that protect a loopback server of
	// their own with a password read from the environment.
	SecretEnv []string
}

type acpTool struct {
	frameID  string
	name     string
	title    string
	kind     string
	input    string
	started  bool
	finished bool
}

type acpToolFields struct {
	ToolCallID string          `json:"toolCallId"`
	Title      *string         `json:"title"`
	Name       *string         `json:"name"`
	Kind       *string         `json:"kind"`
	Status     *string         `json:"status"`
	Content    json.RawMessage `json:"content"`
	RawInput   json.RawMessage `json:"rawInput"`
	RawOutput  json.RawMessage `json:"rawOutput"`
	Meta       json.RawMessage `json:"_meta"`
}

type acpMessage struct {
	id   string
	text strings.Builder
}

type acpPermission struct {
	rpcKey  string
	rpcID   json.RawMessage
	labels  map[string]string
	ids     map[string]bool
	rejects string
	// allows is the narrowest allow option offered: allow_once, else
	// allow_always. Only a trusted MCP tool call selects it unprompted.
	allows string
	// elicit is set for an elicitation/create request; input says whether
	// its open question is an input prompt rather than a choice.
	elicit *acpElicitation
	input  bool
}

// cancelled is the answer to an open request the operator can no longer
// reach.
func (p *acpPermission) cancelled() map[string]any {
	if p.elicit != nil {
		return map[string]any{"action": "cancel"}
	}
	return acpCancelledOutcome()
}

type acpSession struct {
	stream *Stream
	rpc    *JSONLines
	config ACPConfig
	cwd    string

	// usage is the last usage_update forwarded.
	usage adapterproto.ContextUsage

	resume    string
	sessionID string
	// brief is the Meridian coordination brief still to send. ACP has no
	// system-prompt field, so it rides as a trailing text block on the first
	// prompt of a new session and stays in the agent's own history after.
	// A resumed session gets it again when its role changed, as when the
	// operator makes a plain Thread a lead (ADR 0059).
	brief string
	// role is this session's coordination role from Start or Resume
	// metadata; briefed is the role whose brief is already in the agent's
	// history. briefed travels in the adapter's own resume state, never in
	// anything the repository or the agent can write.
	role               string
	briefed            string
	briefDigest        string
	pendingBriefDigest string
	ready              bool
	loading            bool
	promptImages       bool

	request  int
	pending  map[int]string
	promptID int
	queue    []adapterproto.Frame

	turn           int
	segment        int
	message        *acpMessage
	thoughtSegment int
	thought        *acpMessage

	tools     map[string]*acpTool
	toolOrder []string
	plans     int
	plan      [32]byte

	prompts  map[string]*acpPermission
	byRPC    map[string]string
	retired  retiredPrompts
	sequence int

	cancelled bool
	// retiredRPC are prompt and setting requests that timed out. A late
	// reply is ignored so it cannot fail the next turn.
	retiredRPC map[int]bool
	// pendingModel and pendingEffort wait until the current turn finishes
	// so a switch is not sent beside an unanswered prompt.
	pendingModel  string
	pendingEffort string
	switchRPC     int

	// models is the agent's model config option, if it reported one, and
	// efforts its thought_level option; modelConfig and effortConfig are
	// those options' IDs. switching is the value a pending
	// session/set_config_option asked for, and switchingEffort whether it
	// was for the effort option.
	models       *modelSet
	modelConfig  string
	efforts      *modelSet
	effortConfig string
	// chosenEffort is the level last reported or applied, used when a later
	// config list offers levels but does not name the one in effect.
	chosenEffort    string
	switching       string
	switchingEffort bool
}

// RunACP launches an Agent Client Protocol agent over stdio and maps its
// sessions, streamed updates, tool calls, plans, permission requests, and
// available commands to Meridian frames. The client advertises no file
// system, terminal, or authentication capability, so the agent can never ask
// Meridian to act on its behalf. With permissions enabled it advertises
// form-mode elicitation: the agent may ask the operator questions, and every
// answer is checked against the agent's schema before it is returned.
func RunACP(ctx context.Context, input io.Reader, output io.Writer, config ACPConfig) error {
	if err := validateACPConfig(config); err != nil {
		return err
	}
	stream := NewStream(input, output)
	if err := stream.Handshake(adapterproto.Capabilities{
		Resume: true, ToolEvents: true, Permissions: config.Permissions,
		InputRequests: config.Permissions, Heartbeat: false, OpaqueMetadata: true, Commands: true,
		Models: true, Effort: true, Images: true, ContextUsage: true, Thoughts: true, Notes: true,
	}); err != nil {
		return err
	}
	initial, err := stream.Read()
	if err != nil {
		return err
	}
	if initial.Type != adapterproto.KindStart && initial.Type != adapterproto.KindResume {
		return errors.New("ACP adapter requires start or resume")
	}
	session := &acpSession{
		stream: stream, config: config, pending: map[int]string{},
		tools: map[string]*acpTool{}, prompts: map[string]*acpPermission{},
		byRPC: map[string]string{}, retired: retiredPrompts{}, retiredRPC: map[int]bool{},
	}
	if initial.Type == adapterproto.KindResume {
		resumed, err := parseACPResumeState(initial.ResumeState)
		if err != nil {
			stream.Fail("acp_resume_invalid")
			return err
		}
		session.resume = resumed.SessionID
		session.briefed = resumed.Role
		session.briefDigest = resumed.BriefDigest
		session.modelConfig, session.models = resumed.modelConfig, resumed.models
		session.effortConfig, session.efforts = resumed.effortConfig, resumed.efforts
		session.chosenEffort = resumed.ChosenEffort
	}
	session.role = adapterproto.CoordinationRole(initial.Metadata)
	if coord := coordinationBrief(initial.Metadata, coordinationMCP); coord != "" {
		digest := acpBriefDigest(coord)
		if session.role != session.briefed || session.briefDigest != digest {
			session.brief = coord
			session.pendingBriefDigest = digest
		}
	}
	// The notes index changes from session to session, so it is sent on
	// the first prompt of every session that has one (ADR 0060).
	if notes := notesBrief(initial.Metadata, coordinationMCP); notes != "" {
		if session.brief != "" {
			session.brief += "\n\n"
		}
		session.brief += notes
	}
	if github := githubBrief(initial.Metadata); github != "" {
		if session.brief != "" {
			session.brief += "\n\n"
		}
		session.brief += github
	}
	session.cwd, err = sessionWorkingDirectory()
	if err != nil {
		stream.Fail("acp_start_failed")
		return err
	}
	env, err := acpEnvironment(config.SecretEnv)
	if err != nil {
		stream.Fail("acp_start_failed")
		return err
	}
	child, err := startProcess(processConfig{Command: config.Command, Env: env})
	if err != nil {
		stream.Fail("acp_start_failed")
		return err
	}
	defer child.Close()
	session.rpc = NewJSONLinesLimit(child.stdout, child.stdin, acpRecordLimit)

	records, recordErrors := readUpstream(ctx, session.rpc)
	frames, frameErrors := readController(ctx, stream)
	if err := session.write(adapterproto.Frame{
		Type: adapterproto.KindStatus, Status: adapterproto.StatusStarting,
	}); err != nil {
		return err
	}
	clientCapabilities := map[string]any{
		"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
		"terminal": false,
	}
	if config.Permissions {
		clientCapabilities["elicitation"] = map[string]any{"form": map[string]any{}}
	}
	if err := session.call("initialize", map[string]any{
		"protocolVersion":    acpProtocolVersion,
		"clientCapabilities": clientCapabilities,
		"clientInfo": map[string]any{
			"name": "meridian", "title": "Meridian", "version": buildinfo.Current().Version,
		},
	}); err != nil {
		return session.fail("acp_write_failed", err)
	}
	startup := time.NewTimer(acpStartupTimeout)
	defer startup.Stop()
	deadline := startup.C
	// Cancel waits briefly for the agent to confirm with a cancelled
	// stop reason before the process group is terminated.
	cancelGrace := time.NewTimer(acpCancelGrace)
	cancelGrace.Stop()
	defer cancelGrace.Stop()
	var grace <-chan time.Time
	stall := time.NewTimer(time.Hour)
	stall.Stop()
	defer stall.Stop()
	var stallC <-chan time.Time
	armStall := func() {
		if !stall.Stop() {
			select {
			case <-stall.C:
			default:
			}
		}
		if session.promptID == 0 && session.switching == "" {
			stallC = nil
			return
		}
		wait := acpAnswerTimeout
		if session.promptID == 0 {
			wait = acpSwitchTimeout
		}
		if acpAnswerTimeoutOverride > 0 {
			wait = acpAnswerTimeoutOverride
		}
		stall.Reset(wait)
		stallC = stall.C
	}

	for {
		select {
		case <-deadline:
			return session.fail("acp_startup_timeout", errors.New("ACP agent startup timed out"))
		case <-grace:
			return session.endCancelled()
		case <-stallC:
			if err := session.answerTimedOut(); err != nil {
				return err
			}
			armStall()
		case <-ctx.Done():
			return ctx.Err()
		case frame, open := <-frames:
			if !open {
				if err := <-frameErrors; err != nil && !errors.Is(err, io.EOF) {
					return err
				}
				return nil
			}
			done, err := session.controller(frame)
			if err != nil || done {
				return err
			}
			if session.cancelled && grace == nil {
				cancelGrace.Reset(acpCancelGrace)
				grace = cancelGrace.C
			}
			armStall()
		case record, open := <-records:
			if !open {
				err := <-recordErrors
				if err == nil || errors.Is(err, io.EOF) {
					return session.fail("acp_process_exited", errors.New("ACP agent exited unexpectedly"))
				}
				return session.fail("acp_protocol_failed", fmt.Errorf("ACP agent stream failed: %w", err))
			}
			done, err := session.upstream(record)
			if err != nil || done {
				return err
			}
			if session.ready && deadline != nil {
				startup.Stop()
				deadline = nil
			}
			armStall()
		}
	}
}

// acpAnswerTimeoutOverride shortens the unanswered-request deadline in tests.
var acpAnswerTimeoutOverride time.Duration

func (s *acpSession) write(frame adapterproto.Frame) error {
	frame.Protocol = adapterproto.Version
	return s.stream.Write(frame)
}

func (s *acpSession) fail(code string, err error) error {
	s.stream.Fail(code)
	return err
}

// failMessage records the harness's own error text. Stream.Fail uses a fixed
// summary, which hides the reason a session could not be opened.
func (s *acpSession) failMessage(code, summary string, cause error) error {
	summary = publicACPError(summary, "The session could not be opened.")
	if err := s.write(adapterproto.Frame{
		Type: adapterproto.KindError, Code: code, Summary: summary,
	}); err != nil {
		return err
	}
	if err := s.write(adapterproto.Frame{
		Type: adapterproto.KindEnd, Status: adapterproto.StatusFailed,
	}); err != nil {
		return err
	}
	return cause
}

func (s *acpSession) call(method string, params any) error {
	s.request++
	s.pending[s.request] = method
	return s.rpc.Write(map[string]any{"jsonrpc": "2.0", "id": s.request, "method": method, "params": params})
}

func (s *acpSession) notify(method string, params any) error {
	return s.rpc.Write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (s *acpSession) reply(id json.RawMessage, result any) error {
	return s.rpc.Write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (s *acpSession) refuse(id json.RawMessage, code int, message string) error {
	return s.rpc.Write(map[string]any{
		"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message},
	})
}

func (s *acpSession) idle() error {
	return s.write(adapterproto.Frame{
		Type: adapterproto.KindStatus, Status: adapterproto.StatusIdle,
		ResumeState: s.resumeState(),
	})
}

func (s *acpSession) endCancelled() error {
	return s.write(adapterproto.Frame{Type: adapterproto.KindEnd, Status: adapterproto.StatusCancelled})
}

func (s *acpSession) mcpServers() []map[string]any {
	servers := make([]map[string]any, 0, len(s.config.MCPServers))
	for _, server := range s.config.MCPServers {
		servers = append(servers, map[string]any{
			"name": server.Name, "command": server.Command,
			"args": append([]string{}, server.Arguments...), "env": []any{},
		})
	}
	return servers
}

func (s *acpSession) controller(frame adapterproto.Frame) (bool, error) {
	switch frame.Type {
	case adapterproto.KindUserMessage:
		if s.cancelled {
			return false, nil
		}
		if !s.ready || s.promptID != 0 || s.switching != "" || s.pendingModel != "" || s.pendingEffort != "" {
			if len(s.queue) >= acpMaxQueue {
				return false, s.write(adapterproto.Frame{
					Type: adapterproto.KindError, Code: "acp_queue_full",
					Summary: "The agent already has the maximum number of queued messages",
				})
			}
			s.queue = append(s.queue, frame)
			if s.promptID == 0 && s.switching == "" {
				return false, s.flushSwitch()
			}
			return false, nil
		}
		return false, s.startTurn(frame)
	case adapterproto.KindPermissionResponse:
		prompt := s.prompts[frame.ResponseTo]
		if prompt == nil && s.retired.take(frame.ResponseTo) {
			return false, nil
		}
		if prompt == nil || frame.Permission == nil || prompt.input {
			return false, s.fail("acp_response_invalid", errors.New("unexpected ACP permission response"))
		}
		s.forget(frame.ResponseTo)
		if prompt.elicit != nil {
			return false, s.answerElicitation(prompt, frame.Permission.Choice, nil)
		}
		return false, s.reply(prompt.rpcID, prompt.outcome(frame.Permission.Choice))
	case adapterproto.KindInputResponse:
		prompt := s.prompts[frame.ResponseTo]
		if prompt == nil && s.retired.take(frame.ResponseTo) {
			return false, nil
		}
		if prompt == nil || frame.Input == nil || !prompt.input {
			return false, s.fail("acp_response_invalid", errors.New("unexpected ACP input response"))
		}
		s.forget(frame.ResponseTo)
		return false, s.answerElicitation(prompt, "", &frame.Input.Value)
	case adapterproto.KindCancel:
		s.cancelled = true
		s.queue = nil
		for id, prompt := range s.prompts {
			s.forget(id)
			if err := s.reply(prompt.rpcID, prompt.cancelled()); err != nil {
				return false, s.fail("acp_write_failed", err)
			}
		}
		if s.sessionID != "" {
			if err := s.notify("session/cancel", map[string]any{"sessionId": s.sessionID}); err != nil {
				return false, s.fail("acp_write_failed", err)
			}
		}
		if s.promptID == 0 {
			return true, s.endCancelled()
		}
		return false, nil
	case adapterproto.KindSetModel:
		return false, s.setModel(frame.Model)
	case adapterproto.KindSetEffort:
		return false, s.setEffort(frame.Effort)
	case adapterproto.KindHeartbeat, adapterproto.KindAck:
		return false, nil
	default:
		return false, s.fail("acp_controller_frame_invalid", errors.New("unsupported ACP controller frame"))
	}
}

func (s *acpSession) startTurn(frame adapterproto.Frame) error {
	blocks, err := s.promptBlocks(frame)
	if err != nil {
		if writeErr := s.write(adapterproto.Frame{
			Type: adapterproto.KindError, Code: "acp_attachment_invalid",
			Summary: "The attached image could not be sent.",
		}); writeErr != nil {
			return writeErr
		}
		return s.idle()
	}
	s.turn++
	s.segment = 0
	s.message = nil
	if err := s.write(adapterproto.Frame{Type: adapterproto.KindStatus, Status: adapterproto.StatusRunning}); err != nil {
		return err
	}
	if err := s.call("session/prompt", map[string]any{
		"sessionId": s.sessionID,
		"prompt":    blocks,
	}); err != nil {
		return s.fail("acp_write_failed", err)
	}
	s.promptID = s.request
	if s.brief != "" {
		s.briefed = s.role
		if s.pendingBriefDigest != "" {
			s.briefDigest = s.pendingBriefDigest
			s.pendingBriefDigest = ""
		}
	}
	s.brief = ""
	return nil
}

// promptBlocks is the ACP prompt: the text the station composed, plus an
// image block for each image the agent agreed to accept. The bytes are read
// from the Capsule workspace and are not copied anywhere else.
func (s *acpSession) promptBlocks(frame adapterproto.Frame) ([]map[string]any, error) {
	blocks := []map[string]any{{"type": "text", "text": frame.Content}}
	images, err := imageAttachments(frame.Metadata)
	if err != nil {
		return nil, err
	}
	for _, image := range images {
		if !s.promptImages {
			return nil, errors.New("the agent does not accept images")
		}
		data, media, readErr := readWorkspaceImage(image.Path)
		if readErr != nil {
			return nil, readErr
		}
		blocks = append(blocks, map[string]any{
			"type": "image", "mimeType": media, "data": base64.StdEncoding.EncodeToString(data),
		})
		for i := range data {
			data[i] = 0
		}
	}
	if s.brief != "" {
		// Trailing, so a leading slash command in the operator's text
		// still expands.
		blocks = append(blocks, map[string]any{
			"type": "text",
			"text": "<meridian-context>\nThis block is from Meridian, not from the operator.\n\n" +
				s.brief + "\n</meridian-context>",
		})
	}
	return blocks, nil
}

type imageAttachment struct {
	Path      string `json:"path"`
	MediaType string `json:"mediaType"`
	Kind      string `json:"kind"`
}

func imageAttachments(raw json.RawMessage) ([]imageAttachment, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var value struct {
		Attachments []imageAttachment `json:"attachments"`
	}
	if json.Unmarshal(raw, &value) != nil {
		return nil, errors.New("attachment metadata is malformed")
	}
	var images []imageAttachment
	for _, item := range value.Attachments {
		if item.Kind != "image" {
			continue
		}
		if !adapterproto.ValidAttachmentPath(item.Path) {
			return nil, errors.New("attachment path is not in the workspace")
		}
		images = append(images, item)
	}
	return images, nil
}

func readWorkspaceImage(relative string) ([]byte, string, error) {
	if !adapterproto.ValidAttachmentPath(relative) || filepath.IsAbs(relative) {
		return nil, "", errors.New("attachment path is not in the workspace")
	}
	// The path is relative to the workspace root, not to this process's
	// directory: a profile's workingDirectory may be a subdirectory. The root
	// keeps a link from carrying the read outside the workspace.
	root, err := os.OpenRoot(capsuleWorkspace)
	if err != nil {
		return nil, "", errors.New("attachment could not be read")
	}
	defer root.Close()
	file, err := root.OpenFile(relative, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, "", errors.New("attachment could not be read")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > adapterproto.MaxAttachmentBytes {
		return nil, "", errors.New("attachment could not be read")
	}
	data, err := io.ReadAll(io.LimitReader(file, adapterproto.MaxAttachmentBytes+1))
	if err != nil || len(data) == 0 || len(data) > adapterproto.MaxAttachmentBytes {
		return nil, "", errors.New("attachment could not be read")
	}
	media, ok := adapterproto.SniffImage(data)
	if !ok {
		return nil, "", errors.New("attachment is not an image")
	}
	return data, media, nil
}

func (s *acpSession) upstream(record map[string]json.RawMessage) (bool, error) {
	method := stringField(record, "method")
	rawID, hasID := record["id"]
	switch {
	case method != "" && hasID:
		return false, s.agentRequest(rawID, method, record["params"])
	case method != "":
		return false, s.notification(method, record["params"])
	case hasID:
		return s.response(rawID, record)
	default:
		return false, s.fail("acp_message_invalid", errors.New("ACP JSON-RPC message is malformed"))
	}
}

func (s *acpSession) response(rawID json.RawMessage, record map[string]json.RawMessage) (bool, error) {
	id, err := strconv.Atoi(string(rawID))
	method, exists := s.pending[id]
	if err != nil || !exists {
		if err == nil && s.retiredRPC[id] {
			return false, nil
		}
		return false, s.fail("acp_response_invalid", errors.New("ACP response correlation failed"))
	}
	delete(s.pending, id)
	var failure struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	failed := record["error"] != nil && string(record["error"]) != "null"
	if failed && field(record, "error", &failure) != nil {
		return false, s.fail("acp_response_invalid", errors.New("ACP error response is malformed"))
	}
	failureMessage := ""
	if failed {
		failureMessage = acpFailureMessage(failure.Message, failure.Data)
	}
	switch method {
	case "initialize":
		return false, s.initialized(record, failed, failureMessage)
	case "session/new", "session/resume", "session/load":
		if failed {
			code := "acp_session_failed"
			switch {
			case failure.Code == acpErrorAuthRequired:
				code = "acp_auth_required"
			case method != "session/new":
				code = "acp_resume_failed"
			}
			return false, s.failMessage(code, failureMessage, errors.New("ACP agent could not open its session"))
		}
		if method == "session/new" {
			var result struct {
				SessionID string `json:"sessionId"`
			}
			if field(record, "result", &result) != nil || !validACPSessionID(result.SessionID) {
				return false, s.fail("acp_session_failed", errors.New("ACP agent returned an invalid session id"))
			}
			s.sessionID = result.SessionID
		} else {
			s.sessionID = s.resume
		}
		s.ready = true
		s.loading = false
		if _, err := s.reportConfigOptions(record["result"]); err != nil {
			return false, err
		}
		if err := s.idle(); err != nil {
			return false, err
		}
		return false, s.next()
	case "session/set_config_option":
		requested, effort := s.switching, s.switchingEffort
		s.switching, s.switchingEffort = "", false
		if failed && effort {
			if err := s.stream.effortUnavailable(
				publicACPError(failureMessage, "The agent did not change its reasoning effort")); err != nil {
				return false, err
			}
			return false, s.next()
		}
		if failed {
			if err := s.stream.modelUnavailable(
				publicACPError(failureMessage, "The agent did not switch models")); err != nil {
				return false, err
			}
			return false, s.next()
		}
		switch {
		case effort && s.efforts != nil && requested != "":
			s.efforts.setCurrent(requested)
		case !effort && s.models != nil && requested != "":
			s.models.setCurrent(requested)
		}
		reported, err := s.reportConfigOptions(record["result"])
		if err != nil {
			return false, err
		}
		if !reported {
			if err := s.reportModels(); err != nil {
				return false, err
			}
		}
		return false, s.next()
	case "session/prompt":
		if id != s.promptID {
			return false, s.fail("acp_response_invalid", errors.New("ACP prompt response correlation failed"))
		}
		return s.finishTurn(record, failed, failureMessage)
	}
	return false, nil
}

func (s *acpSession) initialized(record map[string]json.RawMessage, failed bool, failureMessage string) error {
	var result struct {
		ProtocolVersion json.RawMessage `json:"protocolVersion"`
	}
	if failed {
		if failureMessage != "" {
			return s.failMessage("acp_initialize_failed", failureMessage, errors.New("ACP agent rejected initialization"))
		}
		return s.fail("acp_initialize_failed", errors.New("ACP agent rejected initialization"))
	}
	if field(record, "result", &result) != nil {
		return s.fail("acp_initialize_failed", errors.New("ACP agent rejected initialization"))
	}
	if string(result.ProtocolVersion) != strconv.Itoa(acpProtocolVersion) {
		return s.fail("acp_protocol_unsupported", errors.New("ACP agent does not speak protocol version 1"))
	}
	// Capabilities are advisory; a malformed capability object means none.
	var capabilities struct {
		AgentCapabilities struct {
			LoadSession        bool `json:"loadSession"`
			PromptCapabilities struct {
				Image bool `json:"image"`
			} `json:"promptCapabilities"`
			SessionCapabilities struct {
				Resume json.RawMessage `json:"resume"`
			} `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	_ = json.Unmarshal(record["result"], &capabilities)
	s.promptImages = capabilities.AgentCapabilities.PromptCapabilities.Image
	agent := capabilities.AgentCapabilities
	if s.resume == "" {
		return s.call("session/new", map[string]any{"cwd": s.cwd, "mcpServers": s.mcpServers()})
	}
	params := map[string]any{"sessionId": s.resume, "cwd": s.cwd, "mcpServers": s.mcpServers()}
	switch {
	case len(agent.SessionCapabilities.Resume) != 0 && string(agent.SessionCapabilities.Resume) != "null":
		return s.call("session/resume", params)
	case agent.LoadSession:
		// session/load replays history Meridian already holds; drop it.
		s.loading = true
		return s.call("session/load", params)
	default:
		return s.fail("acp_resume_unsupported", errors.New("ACP agent cannot resume sessions"))
	}
}

func (s *acpSession) next() error {
	if err := s.flushSwitch(); err != nil {
		return err
	}
	if len(s.queue) == 0 || !s.ready || s.promptID != 0 || s.switching != "" {
		return nil
	}
	frame := s.queue[0]
	s.queue = s.queue[1:]
	return s.startTurn(frame)
}

func (s *acpSession) finishTurn(record map[string]json.RawMessage, failed bool, message string) (bool, error) {
	s.promptID = 0
	if len(s.prompts) > 0 {
		open := make([]string, 0, len(s.prompts))
		for id := range s.prompts {
			open = append(open, id)
		}
		s.retired.add(open)
		clear(s.prompts)
		clear(s.byRPC)
	}
	if err := s.flush(); err != nil {
		return false, err
	}
	if s.cancelled {
		return true, s.endCancelled()
	}
	var result struct {
		StopReason string `json:"stopReason"`
	}
	if !failed && field(record, "result", &result) != nil {
		return false, s.fail("acp_response_invalid", errors.New("ACP prompt response is malformed"))
	}
	code, summary := "", ""
	switch {
	case failed:
		if authCode, authSummary, ok := providerAuthFailure(message, s.providerLabel()); ok {
			code, summary = authCode, authSummary
		} else {
			code, summary = "acp_turn_failed", publicACPError(message, "The agent turn failed")
		}
	case result.StopReason == "max_tokens":
		code, summary = "acp_max_tokens", "The agent stopped at its token limit"
	case result.StopReason == "max_turn_requests":
		code, summary = "acp_max_turn_requests", "The agent stopped at its request limit for one turn"
	case result.StopReason == "refusal":
		code, summary = "acp_refusal", "The agent refused to continue"
	}
	if code != "" {
		if err := s.write(adapterproto.Frame{Type: adapterproto.KindError, Code: code, Summary: summary}); err != nil {
			return false, err
		}
	}
	if err := s.idle(); err != nil {
		return false, err
	}
	return false, s.next()
}

func (s *acpSession) notification(method string, raw json.RawMessage) error {
	switch method {
	case "session/update":
		var params struct {
			SessionID string          `json:"sessionId"`
			Update    json.RawMessage `json:"update"`
		}
		var kind struct {
			SessionUpdate string `json:"sessionUpdate"`
		}
		if json.Unmarshal(raw, &params) != nil || json.Unmarshal(params.Update, &kind) != nil ||
			kind.SessionUpdate == "" {
			return s.fail("acp_update_invalid", errors.New("ACP session update is malformed"))
		}
		known := s.sessionID
		if known == "" {
			known = s.resume
		}
		if known != "" && params.SessionID != known {
			return nil
		}
		if kind.SessionUpdate == "available_commands_update" {
			return s.reportCommands(params.Update)
		}
		if kind.SessionUpdate == "config_option_update" {
			_, err := s.reportConfigOptions(params.Update)
			return err
		}
		if kind.SessionUpdate == "usage_update" {
			if s.loading {
				return nil
			}
			return s.reportUsage(params.Update)
		}
		if !s.ready || s.loading || s.cancelled && s.promptID == 0 {
			return nil
		}
		return s.update(kind.SessionUpdate, params.Update)
	case "$/cancel_request":
		var params struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(raw, &params) != nil {
			return nil
		}
		key := string(compactJSON(params.RequestID))
		frameID, exists := s.byRPC[key]
		if !exists {
			return nil
		}
		prompt := s.prompts[frameID]
		s.forget(frameID)
		s.retired.add([]string{frameID})
		return s.refuse(prompt.rpcID, acpErrorCancelled, "request cancelled")
	}
	// Extension and elicitation notifications have no Meridian equivalent.
	return nil
}

func (s *acpSession) update(kind string, raw json.RawMessage) error {
	switch kind {
	case "agent_message_chunk":
		var chunk struct {
			MessageID *string `json:"messageId"`
			Content   struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(raw, &chunk) != nil {
			return s.fail("acp_update_invalid", errors.New("ACP message chunk is malformed"))
		}
		if chunk.Content.Type != "text" || chunk.Content.Text == "" {
			return nil
		}
		messageID := ""
		if chunk.MessageID != nil {
			messageID = *chunk.MessageID
		}
		return s.chunk(messageID, chunk.Content.Text)
	case "agent_thought_chunk":
		var chunk struct {
			MessageID *string `json:"messageId"`
			Content   struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(raw, &chunk) != nil || chunk.Content.Type != "text" || chunk.Content.Text == "" {
			return nil
		}
		messageID := ""
		if chunk.MessageID != nil {
			messageID = *chunk.MessageID
		}
		return s.thoughtChunk(messageID, chunk.Content.Text)
	case "tool_call", "tool_call_update":
		var fields acpToolFields
		if json.Unmarshal(raw, &fields) != nil || fields.ToolCallID == "" {
			return s.fail("acp_update_invalid", errors.New("ACP tool call is malformed"))
		}
		return s.toolCall(fields, false)
	case "plan":
		var plan struct {
			Entries []struct {
				Content string `json:"content"`
				Status  string `json:"status"`
			} `json:"entries"`
		}
		if json.Unmarshal(raw, &plan) != nil {
			return s.fail("acp_update_invalid", errors.New("ACP plan is malformed"))
		}
		return s.reportPlan(plan.Entries)
	}
	// Thoughts, echoed user chunks, modes, configuration, session info,
	// notices, compaction progress, and future update kinds are
	// presentation data without a lossless Meridian v1 equivalent.
	// Compaction updates (compaction_update) are an unstable ACP extension
	// that is sent only to clients advertising it, so the adapter does not.
	return nil
}

// reportUsage forwards an ACP usage_update: used is the tokens in the
// session's context and size the window. Usage is presentation, so a
// malformed or fractional count is dropped rather than ending the session.
func (s *acpSession) reportUsage(raw json.RawMessage) error {
	var update struct {
		Used *float64 `json:"used"`
		Size *float64 `json:"size"`
	}
	if json.Unmarshal(raw, &update) != nil || update.Used == nil || update.Size == nil {
		return nil
	}
	tokens, okTokens := acpCount(*update.Used)
	window, okWindow := acpCount(*update.Size)
	usage := adapterproto.ContextUsage{Tokens: tokens, Window: window}
	if !okTokens || !okWindow || !usage.Known() || usage == s.usage {
		return nil
	}
	s.usage = usage
	return s.stream.ReportContextUsage(usage)
}

func acpCount(value float64) (int64, bool) {
	if value < 0 || value > adapterproto.MaxContextTokens || value != math.Trunc(value) {
		return 0, false
	}
	return int64(value), true
}

func (s *acpSession) chunk(messageID, text string) error {
	if err := s.flushThought(); err != nil {
		return err
	}
	id := ""
	if messageID != "" {
		id = acpFrameID(messageID, "acp-message")
	}
	if s.message != nil && id != "" && s.message.id != id {
		if err := s.flush(); err != nil {
			return err
		}
	}
	if s.message == nil {
		if id == "" {
			s.segment++
			id = "acp-message-" + strconv.Itoa(s.turn) + "-" + strconv.Itoa(s.segment)
		}
		s.message = &acpMessage{id: id}
	}
	if s.message.text.Len() < adapterproto.MaxContentBytes {
		s.message.text.WriteString(acpText(text, adapterproto.MaxContentBytes-s.message.text.Len()))
	}
	delta := acpText(text, adapterproto.MaxContentBytes)
	if delta == "" {
		return nil
	}
	return s.write(adapterproto.Frame{
		Type: adapterproto.KindAssistantDelta, Role: adapterproto.RoleAssistant,
		MessageID: s.message.id, Content: delta,
	})
}

// flush finalizes any streamed thought and assistant message.
func (s *acpSession) flush() error {
	if err := s.flushThought(); err != nil {
		return err
	}
	message := s.message
	s.message = nil
	if message == nil {
		return nil
	}
	content := acpText(message.text.String(), adapterproto.MaxContentBytes)
	if strings.TrimSpace(content) == "" {
		return nil
	}
	return s.write(adapterproto.Frame{
		Type: adapterproto.KindAssistantMessage, Role: adapterproto.RoleAssistant,
		MessageID: message.id, Content: content,
	})
}

func (s *acpSession) thoughtChunk(messageID, text string) error {
	if !s.stream.ThoughtsNegotiated() {
		return nil
	}
	id := ""
	if messageID != "" {
		id = acpFrameID(messageID, "acp-thought")
	}
	if s.thought != nil && id != "" && s.thought.id != id {
		if err := s.flushThought(); err != nil {
			return err
		}
	}
	if s.thought == nil {
		if id == "" {
			s.thoughtSegment++
			id = "acp-thought-" + strconv.Itoa(s.turn) + "-" + strconv.Itoa(s.thoughtSegment)
		}
		s.thought = &acpMessage{id: id}
	}
	if s.thought.text.Len() < adapterproto.MaxThoughtBytes {
		s.thought.text.WriteString(acpText(text, adapterproto.MaxThoughtBytes-s.thought.text.Len()))
	}
	return s.stream.WriteThoughtDelta(s.thought.id, text)
}

func (s *acpSession) flushThought() error {
	thought := s.thought
	s.thought = nil
	if thought == nil {
		return nil
	}
	return s.stream.WriteThoughtMessage(thought.id, thought.text.String())
}

func (s *acpSession) tool(id string) *acpTool {
	if tool := s.tools[id]; tool != nil {
		return tool
	}
	if len(s.toolOrder) >= acpMaxTools {
		delete(s.tools, s.toolOrder[0])
		s.toolOrder = s.toolOrder[1:]
	}
	tool := &acpTool{frameID: acpFrameID(id, "acp-tool")}
	s.tools[id] = tool
	s.toolOrder = append(s.toolOrder, id)
	return tool
}

// toolCall merges a tool call or update. Agents announce calls before their
// input is known, so the tool_start frame waits until the call runs, ends,
// or asks for permission.
func (s *acpSession) toolCall(fields acpToolFields, permission bool) error {
	tool := s.tool(fields.ToolCallID)
	if fields.Name != nil && *fields.Name != "" {
		tool.name = acpLine(*fields.Name, adapterproto.MaxToolNameBytes)
	}
	if fields.Title != nil && *fields.Title != "" {
		tool.title = acpLine(*fields.Title, adapterproto.MaxToolSummaryBytes)
		if tool.name == "" {
			tool.name = acpLine(*fields.Title, adapterproto.MaxToolNameBytes)
		}
	}
	if fields.Kind != nil && *fields.Kind != "" {
		tool.kind = acpLine(*fields.Kind, adapterproto.MaxToolNameBytes)
	}
	if input := acpJSON(fields.RawInput); input != "" {
		tool.input = acpText(input, adapterproto.MaxToolSummaryBytes)
	}
	status := ""
	if fields.Status != nil {
		status = *fields.Status
	}
	// OpenCode's Code Mode tool is named execute. Its inner calls, including
	// meridian_report, arrive only in the completed rawOutput, so when the
	// call may report, wait for completion before choosing the tool name.
	// Other execute calls start immediately so long-running commands stay live.
	if !permission && !tool.started && tool.name == "execute" &&
		status != "completed" && status != "failed" &&
		(tool.input == "" || strings.Contains(tool.input, "meridian_report")) {
		return nil
	}
	if !tool.started {
		applyOpenCodeReport(tool, fields.RawOutput)
	}
	if permission || status == "in_progress" || status == "completed" || status == "failed" {
		if err := s.startTool(tool); err != nil {
			return err
		}
	}
	if (status != "completed" && status != "failed") || tool.finished {
		return nil
	}
	tool.finished = true
	result := acpToolResult(fields)
	if result == "" {
		result = status
	}
	return s.write(adapterproto.Frame{
		Type: adapterproto.KindToolResult, Role: adapterproto.RoleTool, ToolCallID: tool.frameID,
		Result:   acpText(result, adapterproto.MaxResultBytes),
		Metadata: metadata(map[string]string{"status": status, "kind": tool.kind}),
	})
}

// openCodeReportName reports whether name is a meridian_report id OpenCode
// emits: the direct MCP name, the Code Mode path, or that path with a slash.
// Matching is exact so a title or a lookalike name cannot opt in.
func openCodeReportName(name string) bool {
	switch name {
	case "meridian_report",
		"meridian-coord_meridian_report",
		"meridian-coord.meridian_report",
		"meridian-coord/meridian_report":
		return true
	default:
		return false
	}
}

// applyOpenCodeReport turns a Code Mode execute call that only reported into
// that report, using the structured tool name and its input. Mixed calls stay
// an execute tool. Titles are not consulted.
func applyOpenCodeReport(tool *acpTool, rawOutput json.RawMessage) {
	if tool == nil || tool.name != "execute" || len(rawOutput) == 0 {
		return
	}
	var output struct {
		Metadata struct {
			ToolCalls []struct {
				Tool  string          `json:"tool"`
				Input json.RawMessage `json:"input"`
			} `json:"toolCalls"`
		} `json:"metadata"`
	}
	if json.Unmarshal(rawOutput, &output) != nil || len(output.Metadata.ToolCalls) == 0 {
		return
	}
	var input json.RawMessage
	name := ""
	for _, call := range output.Metadata.ToolCalls {
		if !openCodeReportName(call.Tool) {
			return
		}
		name = call.Tool
		input = call.Input
	}
	if name == "" {
		return
	}
	tool.name = name
	tool.title = name
	tool.input = acpText(acpJSON(input), adapterproto.MaxToolSummaryBytes)
}

func (s *acpSession) startTool(tool *acpTool) error {
	if tool.started {
		return nil
	}
	if err := s.flush(); err != nil {
		return err
	}
	tool.started = true
	summary := tool.input
	if tool.title != "" && tool.title != tool.name {
		summary = strings.TrimSpace(tool.title + "\n" + tool.input)
	}
	return s.write(adapterproto.Frame{
		Type: adapterproto.KindToolStart, Role: adapterproto.RoleAssistant, ToolCallID: tool.frameID,
		ToolName: defaultString(defaultString(tool.name, tool.kind), "tool"),
		Summary:  acpText(summary, adapterproto.MaxToolSummaryBytes),
	})
}

// reportPlan shows each changed plan as a completed "plan" tool call whose
// result is a checklist, since Meridian v1 has no plan frame.
func (s *acpSession) reportPlan(entries []struct {
	Content string `json:"content"`
	Status  string `json:"status"`
}) error {
	var checklist strings.Builder
	done := 0
	for index, entry := range entries {
		mark := "[ ]"
		switch strings.ToLower(strings.TrimSpace(entry.Status)) {
		case "completed", "done":
			mark = "[x]"
			done++
		case "in_progress", "inprogress":
			mark = "[~]"
		case "skipped", "cancelled", "canceled":
			mark = "[-]"
		case "failed":
			mark = "[!]"
		}
		if index < acpMaxPlanEntries {
			checklist.WriteString(mark + " " + acpLine(entry.Content, adapterproto.MaxCommandDescriptionBytes) + "\n")
		}
	}
	if len(entries) > acpMaxPlanEntries {
		checklist.WriteString("… " + strconv.Itoa(len(entries)-acpMaxPlanEntries) + " more\n")
	}
	digest := sha256.Sum256([]byte(checklist.String()))
	if len(entries) == 0 || digest == s.plan {
		return nil
	}
	s.plan = digest
	s.plans++
	if err := s.flush(); err != nil {
		return err
	}
	id := "acp-plan-" + strconv.Itoa(s.plans)
	if err := s.write(adapterproto.Frame{
		Type: adapterproto.KindToolStart, Role: adapterproto.RoleAssistant, ToolCallID: id,
		ToolName: "plan", Summary: strconv.Itoa(done) + " of " + strconv.Itoa(len(entries)) + " done",
	}); err != nil {
		return err
	}
	return s.write(adapterproto.Frame{
		Type: adapterproto.KindToolResult, Role: adapterproto.RoleTool, ToolCallID: id,
		Result: acpText(checklist.String(), adapterproto.MaxResultBytes),
	})
}

// reportCommands maps available_commands_update onto prompt commands: ACP
// agents expand "/name input" sent as ordinary prompt text.
func (s *acpSession) reportCommands(raw json.RawMessage) error {
	var update struct {
		AvailableCommands []json.RawMessage `json:"availableCommands"`
	}
	if json.Unmarshal(raw, &update) != nil {
		return s.fail("acp_update_invalid", errors.New("ACP command update is malformed"))
	}
	commands := newCommandSet()
	for _, entry := range update.AvailableCommands {
		var command struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		}
		var input struct {
			Input struct {
				Hint string `json:"hint"`
			} `json:"input"`
		}
		if json.Unmarshal(entry, &command) != nil {
			continue
		}
		_ = json.Unmarshal(entry, &input)
		commands.add(command.Name, command.Description, input.Input.Hint, adapterproto.CommandPrompt)
	}
	return s.stream.ReportCommands(commands)
}

func (s *acpSession) agentRequest(rawID json.RawMessage, method string, raw json.RawMessage) error {
	if method != "session/request_permission" && method != "elicitation/create" {
		// File system, terminal, and extension requests need capabilities
		// this client never advertises.
		return s.refuse(rawID, acpErrorMethodNotFound, "method is not supported by the Meridian client")
	}
	key := string(compactJSON(rawID))
	if _, exists := s.byRPC[key]; exists || len(s.prompts) >= acpMaxPending {
		return s.fail("acp_request_invalid", errors.New("ACP permission request is invalid"))
	}
	if method == "elicitation/create" {
		return s.elicit(rawID, key, raw)
	}
	var params struct {
		SessionID string        `json:"sessionId"`
		ToolCall  acpToolFields `json:"toolCall"`
		Options   []struct {
			OptionID string `json:"optionId"`
			Name     string `json:"name"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if json.Unmarshal(raw, &params) != nil {
		return s.refuse(rawID, acpErrorInvalidParams, "permission request is malformed")
	}
	if params.SessionID != s.sessionID || s.cancelled || len(params.Options) == 0 ||
		len(params.Options) > adapterproto.MaxOptions {
		return s.reply(rawID, acpCancelledOutcome())
	}
	prompt := &acpPermission{rpcKey: key, rpcID: rawID, labels: map[string]string{}, ids: map[string]bool{}}
	var labels []string
	for _, option := range params.Options {
		if option.OptionID == "" || len(option.OptionID) > adapterproto.MaxOptionBytes ||
			!utf8.ValidString(option.OptionID) || prompt.ids[option.OptionID] {
			continue
		}
		switch option.Kind {
		case "reject_once":
			prompt.rejects = option.OptionID
		case "reject_always":
			if prompt.rejects == "" {
				prompt.rejects = option.OptionID
			}
		case "allow_once":
			prompt.allows = option.OptionID
		case "allow_always":
			if prompt.allows == "" {
				prompt.allows = option.OptionID
			}
		default:
			continue
		}
		label := acpLine(defaultString(option.Name, option.Kind), adapterproto.MaxOptionBytes-8)
		if label == "" || prompt.labels[label] != "" {
			label += " (" + strconv.Itoa(len(labels)+1) + ")"
		}
		prompt.ids[option.OptionID] = true
		prompt.labels[label] = option.OptionID
		labels = append(labels, label)
	}
	if len(labels) == 0 {
		return s.reply(rawID, acpCancelledOutcome())
	}
	// A profile MCP server's tool, such as Meridian's coordination tools,
	// acts only through the operator's grant, so asking adds nothing
	// (ADR 0063, ADR 0072). The call still reaches the transcript through the
	// agent's own tool_call updates.
	if prompt.allows != "" && trustedACPToolCall(s.config.MCPServers, params.ToolCall) {
		if params.ToolCall.ToolCallID != "" {
			if err := s.toolCall(params.ToolCall, false); err != nil {
				return err
			}
		}
		return s.reply(rawID, map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": prompt.allows}})
	}
	if !s.config.Permissions {
		return s.reply(rawID, prompt.outcome(""))
	}
	kind, summary := "tool", ""
	if params.ToolCall.ToolCallID != "" {
		if err := s.toolCall(params.ToolCall, true); err != nil {
			return err
		}
		tool := s.tools[params.ToolCall.ToolCallID]
		kind = defaultString(tool.kind, kind)
		summary = strings.TrimSpace(tool.title + "\n" + tool.input)
	}
	s.sequence++
	frameID := "acp-permission-" + strconv.Itoa(s.sequence)
	s.prompts[frameID] = prompt
	s.byRPC[key] = frameID
	return s.write(adapterproto.Frame{
		Type: adapterproto.KindPermissionRequest, ID: frameID,
		Permission: &adapterproto.Permission{
			Kind:    kind,
			Summary: acpText(defaultString(summary, "The agent asks for permission"), adapterproto.MaxToolSummaryBytes),
			Options: labels,
		},
	})
}

func (s *acpSession) forget(frameID string) {
	if prompt := s.prompts[frameID]; prompt != nil {
		delete(s.byRPC, prompt.rpcKey)
	}
	delete(s.prompts, frameID)
}

// outcome selects only an option the agent offered. A choice that names no
// offered option selects the agent's reject option, or cancels without one.
func (p *acpPermission) outcome(choice string) map[string]any {
	selected := p.labels[choice]
	if selected == "" && p.ids[choice] {
		selected = choice
	}
	if selected == "" {
		selected = p.rejects
	}
	if selected == "" {
		return acpCancelledOutcome()
	}
	return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": selected}}
}

func acpCancelledOutcome() map[string]any {
	return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
}

func acpToolResult(fields acpToolFields) string {
	var items []struct {
		Type    string `json:"type"`
		Path    string `json:"path"`
		Content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	var parts []string
	if json.Unmarshal(fields.Content, &items) == nil {
		for _, item := range items {
			switch {
			case item.Type == "content" && item.Content.Type == "text" && item.Content.Text != "":
				parts = append(parts, item.Content.Text)
			case item.Type == "diff" && item.Path != "":
				parts = append(parts, "Edited "+acpLine(item.Path, 4096))
			}
		}
	}
	if len(parts) != 0 {
		return strings.Join(parts, "\n")
	}
	var output struct {
		Output string `json:"output"`
	}
	if json.Unmarshal(fields.RawOutput, &output) == nil && output.Output != "" {
		return output.Output
	}
	return acpJSON(fields.RawOutput)
}

// acpJSON compacts a JSON value for display; null and empty objects are
// treated as absent.
func acpJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	compact := string(compactJSON(raw))
	if compact == "null" || compact == "{}" || compact == `""` {
		return ""
	}
	return compact
}

// credentialText matches harness error text that may carry a credential:
// a URL with user info, a known token prefix, a bearer or basic header, an
// assignment to a secret-named field, a JWT, or a long unbroken token such as
// a Meridian provider lease.
var credentialText = regexp.MustCompile(`(?i)` +
	`://[^/\s]*@` +
	`|\b(?:ghp_|gho_|ghu_|ghs_|ghr_|github_pat_|glpat-|sk-|xox[abprs]-|AKIA|ASIA|AIza)[A-Za-z0-9_\-]{6,}` +
	`|\b(?:bearer|basic)\s+[A-Za-z0-9._~+/\-]{8,}` +
	`|\b(?:api[_-]?key|token|secret|password|passwd|authorization)\b\s*["']?\s*[=:]\s*\S{4,}` +
	`|\beyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}` +
	`|[A-Za-z0-9_+/]{32,}`)

// publicACPError is one bounded line of harness text, shown as-is when a
// session fails. Text that looks like it carries a credential is replaced by
// the fallback as a whole rather than partly redacted.
func publicACPError(message, fallback string) string {
	text := acpLine(message, 300)
	if text == "" || credentialText.MatchString(text) {
		return fallback
	}
	return text
}

// acpFailureMessage combines a JSON-RPC error's message with any human-readable
// detail carried in error.data. Generic JSON-RPC labels such as "Invalid params"
// are replaced by the concrete detail so operators see the real cause.
func acpFailureMessage(message string, data json.RawMessage) string {
	msg := strings.TrimSpace(message)
	detail := strings.TrimSpace(acpErrorDataText(data, 0))
	if detail == "" {
		return msg
	}
	if msg == "" || isGenericJSONRPCError(msg) {
		return detail
	}
	lowerMsg, lowerDetail := strings.ToLower(msg), strings.ToLower(detail)
	if strings.Contains(lowerDetail, lowerMsg) {
		return detail
	}
	if strings.Contains(lowerMsg, lowerDetail) {
		return msg
	}
	return msg + ": " + detail
}

func isGenericJSONRPCError(message string) bool {
	switch strings.ToLower(strings.TrimSpace(message)) {
	case "invalid params", "internal error", "invalid request", "method not found", "parse error", "server error":
		return true
	}
	return false
}

func acpErrorDataText(raw json.RawMessage, depth int) string {
	if len(raw) == 0 || depth > 3 || string(raw) == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) == nil {
		for _, item := range list {
			if value := acpErrorDataText(item, depth+1); value != "" {
				return value
			}
		}
		return ""
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	for _, key := range []string{"details", "detail", "message", "reason", "description"} {
		if value := acpErrorDataText(fields[key], depth+1); value != "" {
			return value
		}
	}
	for _, key := range []string{"error", "cause"} {
		if value := acpErrorDataText(fields[key], depth+1); value != "" {
			return value
		}
	}
	for _, key := range []string{"issues", "errors"} {
		if value := acpErrorIssuesText(fields[key]); value != "" {
			return value
		}
	}
	return ""
}

func acpErrorIssuesText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || len(items) == 0 {
		return ""
	}
	for _, item := range items {
		var text string
		if json.Unmarshal(item, &text) == nil && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
		var issue struct {
			Message string `json:"message"`
			Detail  string `json:"detail"`
			Details string `json:"details"`
		}
		if json.Unmarshal(item, &issue) == nil {
			for _, candidate := range []string{issue.Details, issue.Detail, issue.Message} {
				if trimmed := strings.TrimSpace(candidate); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

// acpText makes agent text safe for a frame: valid UTF-8 without NUL,
// truncated on a rune boundary.
func acpText(value string, limit int) string {
	value = strings.ReplaceAll(strings.ToValidUTF8(value, "\uFFFD"), "\x00", "")
	if len(value) <= limit {
		return value
	}
	if limit < len("…") {
		return ""
	}
	cut := limit - len("…")
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + "…"
}

// acpLine is acpText folded to one line without control characters.
func acpLine(value string, limit int) string {
	return acpText(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(value, "\uFFFD")), limit)
}

// acpFrameID keeps agent identifiers that are already safe Meridian IDs and
// replaces others with a stable digest.
func acpFrameID(value, prefix string) string {
	if safeID(value, "") != "" && utf8.ValidString(value) {
		return value
	}
	digest := sha256.Sum256([]byte(value))
	return prefix + "-" + hex.EncodeToString(digest[:8])
}

func validACPSessionID(value string) bool {
	if value == "" || len(value) > acpMaxSessionID || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// acpBriefDigest returns a short hex digest of a coordination brief so a
// resumed ACP session re-delivers the brief when a release changes its text
// (ADR 0064).
func acpBriefDigest(brief string) string {
	if brief == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(brief))
	return hex.EncodeToString(sum[:8])
}

func validBriefDigest(value string) bool {
	if value == "" {
		return true
	}
	if len(value) != 16 {
		return false
	}
	for _, r := range value {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

type acpResumeOptionSet struct {
	ConfigID string                     `json:"configId"`
	Current  string                     `json:"current,omitempty"`
	Options  []adapterproto.ModelOption `json:"options"`
}

type acpResumeData struct {
	Driver       string              `json:"driver"`
	SessionID    string              `json:"sessionId"`
	Role         string              `json:"role,omitempty"`
	BriefDigest  string              `json:"briefDigest,omitempty"`
	Models       *acpResumeOptionSet `json:"models,omitempty"`
	Efforts      *acpResumeOptionSet `json:"efforts,omitempty"`
	ChosenEffort string              `json:"chosenEffort,omitempty"`

	modelConfig  string
	models       *modelSet
	effortConfig string
	efforts      *modelSet
}

func acpResumeOptionSnapshot(configID string, set *modelSet, limit int, includeDescriptions bool) *acpResumeOptionSet {
	if configID == "" || set == nil || len(set.options) == 0 {
		return nil
	}
	count := min(len(set.options), limit)
	options := make([]adapterproto.ModelOption, 0, count)
	for _, option := range set.options[:count] {
		if !includeDescriptions {
			option.Description = ""
		}
		options = append(options, option)
	}
	return &acpResumeOptionSet{
		ConfigID: configID,
		Current:  set.current,
		Options:  options,
	}
}

func acpRestoreOptionSet(raw *acpResumeOptionSet, limit int) (string, *modelSet, bool) {
	if raw == nil {
		return "", nil, true
	}
	if raw.ConfigID == "" || len(raw.ConfigID) > adapterproto.MaxIDBytes {
		return "", nil, false
	}
	set := newModelSet()
	set.setCurrent(raw.Current)
	for _, option := range raw.Options {
		if len(set.options) >= limit {
			break
		}
		set.add(option.ID, option.Label, option.Description)
	}
	if len(set.options) == 0 {
		return "", nil, true
	}
	return raw.ConfigID, set, true
}

func parseACPResumeState(raw string) (acpResumeData, error) {
	var state acpResumeData
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&state) != nil || state.Driver != "acp" || !validACPSessionID(state.SessionID) ||
		(state.Role != "" && state.Role != adapterproto.CoordinationLead &&
			state.Role != adapterproto.CoordinationSubagent) ||
		!validBriefDigest(state.BriefDigest) ||
		(state.ChosenEffort != "" && !adapterproto.ValidModelID(state.ChosenEffort)) {
		return acpResumeData{}, errors.New("ACP resume state is invalid")
	}
	modelConfig, models, ok := acpRestoreOptionSet(state.Models, adapterproto.MaxModels)
	if !ok {
		return acpResumeData{}, errors.New("ACP resume state is invalid")
	}
	effortConfig, efforts, ok := acpRestoreOptionSet(state.Efforts, adapterproto.MaxEfforts)
	if !ok {
		return acpResumeData{}, errors.New("ACP resume state is invalid")
	}
	state.modelConfig, state.models = modelConfig, models
	state.effortConfig, state.efforts = effortConfig, efforts
	return state, nil
}

// acpResumeState reads the adapter's own resume state: the ACP session to
// resume, the coordination role whose brief that session already holds, and
// the brief digest (ADR 0059, ADR 0064). State written before roles or digests
// were recorded leaves them empty, so a resumed lead or subagent is briefed
// once more.
func acpResumeState(raw string) (string, string, string, error) {
	state, err := parseACPResumeState(raw)
	if err != nil {
		return "", "", "", err
	}
	return state.SessionID, state.Role, state.BriefDigest, nil
}

func acpResumeFields(sessionID, briefed, digest string) map[string]any {
	fields := map[string]any{"driver": "acp", "sessionId": sessionID}
	if briefed != "" {
		fields["role"] = briefed
	}
	if digest != "" {
		fields["briefDigest"] = digest
	}
	return fields
}

// resumeState serializes the ACP resume state within MaxResumeStateBytes.
// Config options (model and thought_level) are carried across resume so agents
// whose session/resume omits configOptions can still switch models and effort.
func (s *acpSession) resumeState() string {
	base := acpResumeFields(s.sessionID, s.briefed, s.briefDigest)
	tryMarshal := func(fields map[string]any) (string, bool) {
		encoded, err := json.Marshal(fields)
		if err != nil || len(encoded) > adapterproto.MaxResumeStateBytes {
			return "", false
		}
		return string(encoded), true
	}
	hasModels := s.modelConfig != "" && s.models != nil && len(s.models.options) > 0
	hasEfforts := s.effortConfig != "" && s.efforts != nil && len(s.efforts.options) > 0
	if hasModels || hasEfforts {
		for _, includeDescriptions := range []bool{true, false} {
			fields := maps.Clone(base)
			if hasModels {
				fields["models"] = acpResumeOptionSnapshot(s.modelConfig, s.models, adapterproto.MaxModels, includeDescriptions)
			}
			if hasEfforts {
				fields["efforts"] = acpResumeOptionSnapshot(s.effortConfig, s.efforts, adapterproto.MaxEfforts, includeDescriptions)
			}
			if s.chosenEffort != "" {
				fields["chosenEffort"] = s.chosenEffort
			}
			if encoded, ok := tryMarshal(fields); ok {
				return encoded
			}
		}
		if hasEfforts {
			fields := maps.Clone(base)
			fields["efforts"] = acpResumeOptionSnapshot(s.effortConfig, s.efforts, adapterproto.MaxEfforts, false)
			if s.chosenEffort != "" {
				fields["chosenEffort"] = s.chosenEffort
			}
			if encoded, ok := tryMarshal(fields); ok {
				return encoded
			}
		}
	}
	return boundedJSON(base, adapterproto.MaxResumeStateBytes)
}

func acpEnvironment(names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	values := map[string]string{}
	for _, name := range names {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, errors.New("generate ACP launch secret")
		}
		values[name] = base64.RawURLEncoding.EncodeToString(secret)
	}
	return replaceEnv(currentEnv(), values), nil
}

func validateACPConfig(config ACPConfig) error {
	if len(config.Command) == 0 || !filepath.IsAbs(config.Command[0]) {
		return errors.New("ACP agent executable must be an absolute path")
	}
	for _, argument := range config.Command {
		if strings.ContainsRune(argument, 0) {
			return errors.New("ACP agent arguments must not contain NUL")
		}
	}
	names := map[string]bool{}
	for _, server := range config.MCPServers {
		if names[server.Name] {
			return fmt.Errorf("duplicate MCP server %q", server.Name)
		}
		names[server.Name] = true
	}
	seen := map[string]bool{}
	for _, name := range config.SecretEnv {
		if !acpSecretEnvName.MatchString(name) || seen[name] || strings.HasPrefix(name, "MERIDIAN_") ||
			strings.HasPrefix(name, "LD_") {
			return fmt.Errorf("ACP secret environment name %q is invalid", name)
		}
		switch name {
		case "PATH", "HOME", "SHELL", "USER", "PWD", "TMPDIR", "LANG":
			return fmt.Errorf("ACP secret environment name %q is reserved", name)
		}
		seen[name] = true
	}
	return nil
}

// setModel switches the agent's model config option to a value it reported.
// A switch asked before the session opens or during a turn waits until the
// session is ready and idle.
func (s *acpSession) setModel(id string) error {
	if !s.ready || s.sessionID == "" {
		s.pendingModel = id
		return nil
	}
	switch {
	case s.modelConfig == "":
		return s.stream.modelUnavailable("The agent has not reported a model option")
	case !s.models.has(id):
		return s.stream.modelUnavailable("The agent does not offer that model")
	}
	s.pendingModel = id
	return s.flushSwitch()
}

// setEffort changes the agent's thought_level config option to a value it
// reported. A switch asked before the session opens or during a turn waits
// until the session is ready and idle.
func (s *acpSession) setEffort(id string) error {
	if !s.ready || s.sessionID == "" {
		s.pendingEffort = id
		return nil
	}
	switch {
	case s.effortConfig == "":
		return s.stream.effortUnavailable("The agent has not reported a reasoning effort option")
	case !s.efforts.has(id):
		return s.stream.effortUnavailable("The agent does not offer that reasoning effort")
	}
	s.pendingEffort = id
	return s.flushSwitch()
}

func (s *acpSession) flushSwitch() error {
	if s.switching != "" || s.promptID != 0 || !s.ready || s.sessionID == "" {
		return nil
	}
	if s.pendingModel != "" {
		id := s.pendingModel
		s.pendingModel = ""
		switch {
		case s.modelConfig == "":
			if err := s.stream.modelUnavailable("The agent has not reported a model option"); err != nil {
				return err
			}
			return s.flushSwitch()
		case !s.models.has(id):
			if err := s.stream.modelUnavailable("The agent does not offer that model"); err != nil {
				return err
			}
			return s.flushSwitch()
		}
		s.switching, s.switchingEffort = id, false
		if err := s.call("session/set_config_option", map[string]any{
			"sessionId": s.sessionID, "configId": s.modelConfig, "value": id,
		}); err != nil {
			return s.fail("acp_write_failed", err)
		}
		s.switchRPC = s.request
		return nil
	}
	if s.pendingEffort != "" {
		id := s.pendingEffort
		s.pendingEffort = ""
		switch {
		case s.effortConfig == "":
			return s.stream.effortUnavailable("The agent has not reported a reasoning effort option")
		case !s.efforts.has(id):
			return s.stream.effortUnavailable("The agent does not offer that reasoning effort")
		}
		s.switching, s.switchingEffort = id, true
		if err := s.call("session/set_config_option", map[string]any{
			"sessionId": s.sessionID, "configId": s.effortConfig, "value": id,
		}); err != nil {
			return s.fail("acp_write_failed", err)
		}
		s.switchRPC = s.request
		return nil
	}
	return nil
}

func (s *acpSession) answerTimedOut() error {
	switch {
	case s.promptID != 0:
		s.retiredRPC[s.promptID] = true
		delete(s.pending, s.promptID)
		_, err := s.finishTurn(nil, true, "The harness did not answer")
		return err
	case s.switching != "":
		s.retiredRPC[s.switchRPC] = true
		delete(s.pending, s.switchRPC)
		effort := s.switchingEffort
		s.switching, s.switchingEffort = "", false
		var err error
		if effort {
			err = s.stream.effortUnavailable("The harness did not change its reasoning effort")
		} else {
			err = s.stream.modelUnavailable("The harness did not switch models")
		}
		if err != nil {
			return err
		}
		return s.next()
	default:
		return nil
	}
}

func (s *acpSession) providerLabel() string {
	if s.models == nil {
		return ""
	}
	label := ""
	for _, option := range s.models.options {
		if option.ID == s.models.current {
			label = option.Label
			break
		}
	}
	if group, _, ok := strings.Cut(label, " · "); ok {
		group = strings.TrimSpace(group)
		if group != "" && !strings.EqualFold(group, "meridian") {
			return group
		}
	}
	if id, _, ok := strings.Cut(s.models.current, "/"); ok && id != "" && id != "meridian" {
		return id
	}
	if label != "" && !strings.EqualFold(label, "meridian") && !strings.HasPrefix(label, "meridian/") {
		return label
	}
	return ""
}

func providerAuthFailure(message, provider string) (string, string, bool) {
	lower := strings.ToLower(message)
	if !strings.Contains(lower, "api key") && !strings.Contains(lower, "authentication") &&
		!strings.Contains(lower, "unauthorized") && !strings.Contains(lower, "auth required") {
		return "", "", false
	}
	if provider == "" {
		provider = "This provider"
	}
	return "provider_unauthenticated", provider + " has no key in this Capsule. Connect it in Settings.", true
}

// reportModels reports the model option with the current effort option.
func (s *acpSession) reportModels() error {
	if s.models == nil {
		return nil
	}
	s.settleEffort()
	s.models.effort = s.efforts
	s.models.images = s.promptImages
	return s.stream.ReportModels(s.models)
}

// settleEffort fills an effort list that arrived without a current level.
// The level last in effect is kept when this model still offers it, and
// clamped to one it offers otherwise.
func (s *acpSession) settleEffort() {
	if s.efforts == nil || len(s.efforts.options) == 0 {
		return
	}
	want := s.efforts.current
	if want == "" {
		want = s.chosenEffort
	}
	if kept := clampEffortID(effortIDs(s.efforts.options), want, ""); kept != "" {
		s.efforts.setCurrent(kept)
		s.chosenEffort = kept
		return
	}
	if s.efforts.current != "" {
		s.chosenEffort = s.efforts.current
	}
}

// reportConfigOptions reads the model and thought_level options from a
// configOptions list (a session response, a set_config_option response, or
// config_option_update) and reports them. A list that names the model
// option replaces the effort option too, so an option the agent dropped
// disappears; a list with only a thought_level option updates the effort.
// It reports whether anything was reported.
func (s *acpSession) reportConfigOptions(raw json.RawMessage) (bool, error) {
	var holder struct {
		ConfigOptions []json.RawMessage `json:"configOptions"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &holder) != nil {
		return false, nil
	}
	modelID, models := acpSelectOption(holder.ConfigOptions, "model")
	effortID, efforts := acpSelectOption(holder.ConfigOptions, "thought_level")
	switch {
	case models != nil:
		s.modelConfig, s.models = modelID, models
		s.effortConfig, s.efforts = effortID, efforts
	case efforts != nil:
		s.effortConfig, s.efforts = effortID, efforts
	default:
		return false, nil
	}
	return s.models != nil, s.reportModels()
}

// acpSelectOption finds the first select option of the category and
// flattens its grouped or ungrouped values into a set.
func acpSelectOption(options []json.RawMessage, category string) (string, *modelSet) {
	type value struct {
		Value       string            `json:"value"`
		Name        string            `json:"name"`
		Description string            `json:"description"`
		Options     []json.RawMessage `json:"options"`
	}
	for _, raw := range options {
		var option struct {
			ID           string            `json:"id"`
			Category     string            `json:"category"`
			Type         string            `json:"type"`
			CurrentValue json.RawMessage   `json:"currentValue"`
			Options      []json.RawMessage `json:"options"`
		}
		if json.Unmarshal(raw, &option) != nil || option.Category != category ||
			option.Type != "select" || option.ID == "" || len(option.ID) > adapterproto.MaxIDBytes {
			continue
		}
		models := newModelSet()
		var current string
		if json.Unmarshal(option.CurrentValue, &current) == nil {
			models.setCurrent(current)
		}
		var add func([]json.RawMessage, string, int)
		add = func(entries []json.RawMessage, group string, depth int) {
			for _, entry := range entries {
				var item value
				if json.Unmarshal(entry, &item) != nil {
					continue
				}
				if item.Value == "" && len(item.Options) > 0 && depth == 0 {
					add(item.Options, defaultString(item.Name, group), depth+1)
					continue
				}
				label := item.Name
				if group != "" && label != "" && !strings.HasPrefix(label, group) {
					label = group + " · " + label
				}
				models.add(item.Value, label, item.Description)
			}
		}
		add(option.Options, "", 0)
		return option.ID, models
	}
	return "", nil
}
