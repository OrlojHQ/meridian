// Package adapterproto defines the bounded, bidirectional protocol between
// capsuled and a structured harness adapter.
package adapterproto

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

const (
	Version = "meridian.adapter.v1"

	MaxFrameBytes       = 256 << 10
	MaxContentBytes     = 128 << 10
	MaxThoughtBytes     = 32 << 10
	MaxToolNameBytes    = 512
	MaxToolSummaryBytes = 32 << 10
	MaxResultBytes      = 64 << 10
	MaxMetadataBytes    = 32 << 10
	MaxResumeStateBytes = 16 << 10
	MaxIDBytes          = 160
	MaxOptions          = 32
	MaxOptionBytes      = 1024

	// Command lists come from repositories and harness plugins; 128 entries
	// at every limit still fit one frame.
	MaxCommands                = 128
	MaxCommandNameBytes        = 64
	MaxCommandDescriptionBytes = 512
	MaxCommandHintBytes        = 128
	MaxCommandAliases          = 4

	// Model lists come from harness configuration; option IDs are opaque to
	// everyone but the adapter that reported them.
	MaxModels                = 128
	MaxModelIDBytes          = 256
	MaxModelLabelBytes       = 128
	MaxModelDescriptionBytes = 512
	// Reasoning effort levels are a short list per model, with the same
	// ID, label, and description bounds as models.
	MaxEfforts = 16

	// MaxContextTokens bounds context_usage counts. It is far above any
	// model's window and keeps the values exact in JSON numbers.
	MaxContextTokens = 1 << 40
)

var (
	ErrFrameTooLarge = errors.New("adapter frame exceeds size limit")
	ErrMissingLF     = errors.New("adapter frame is not LF terminated")
	ErrInvalidFrame  = errors.New("invalid adapter frame")
	ErrUnknownType   = errors.New("unknown adapter frame type")
)

type Kind string

const (
	KindHello              Kind = "hello"
	KindStart              Kind = "start"
	KindResume             Kind = "resume"
	KindUserMessage        Kind = "user_message"
	KindAssistantDelta     Kind = "assistant_delta"
	KindAssistantMessage   Kind = "assistant_message"
	KindThoughtDelta       Kind = "thought_delta"
	KindThoughtMessage     Kind = "thought_message"
	KindToolStart          Kind = "tool_start"
	KindToolResult         Kind = "tool_result"
	KindStatus             Kind = "status"
	KindError              Kind = "error"
	KindPermissionRequest  Kind = "permission_request"
	KindPermissionResponse Kind = "permission_response"
	KindInputRequest       Kind = "input_request"
	KindInputResponse      Kind = "input_response"
	KindHeartbeat          Kind = "heartbeat"
	KindCancel             Kind = "cancel"
	KindAck                Kind = "ack"
	KindCursor             Kind = "cursor"
	KindGap                Kind = "gap"
	KindEnd                Kind = "end"
	KindCommands           Kind = "commands"
	KindModels             Kind = "models"
	KindSetModel           Kind = "set_model"
	KindSetEffort          Kind = "set_effort"
	KindContextUsage       Kind = "context_usage"
)

// CommandKind says how an adapter runs a reported command. A prompt command
// is forwarded verbatim as `/name args` for the harness to expand; an action
// command is mapped by the adapter to a harness protocol call. Controllers
// send both as ordinary user messages.
type CommandKind string

const (
	CommandPrompt CommandKind = "prompt"
	CommandAction CommandKind = "action"
)

type Command struct {
	Name         string      `json:"name"`
	Description  string      `json:"description,omitempty"`
	ArgumentHint string      `json:"argumentHint,omitempty"`
	Kind         CommandKind `json:"kind"`
	Aliases      []string    `json:"aliases,omitempty"`
}

// ModelOption is one model a harness offers. ID is what set_model names.
type ModelOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// ModelSet is the harness's current model and every model it offers. Current
// may be empty when the harness does not say, and need not be an option.
// Resolved, when both peers negotiated it, names the model the current option
// runs, for an option that is an alias such as a harness's "default".
// Effort, when both peers negotiated it, is the reasoning effort the current
// model offers. Images, when both peers negotiated it, is true when the
// harness accepts image content.
type ModelSet struct {
	Current  string        `json:"current,omitempty"`
	Resolved string        `json:"resolved,omitempty"`
	Options  []ModelOption `json:"options"`
	Effort   *EffortSet    `json:"effort,omitempty"`
	Images   bool          `json:"images,omitempty"`
}

// EffortSet is the current model's reasoning effort and the levels it
// offers. Current is the level in effect, including the harness's own
// default when it reports one, and empty when it does not say. IDs are what
// set_effort names.
type EffortSet struct {
	Current string        `json:"current,omitempty"`
	Options []ModelOption `json:"options"`
}

// ContextUsage is how full the harness's context window is, as the harness
// reported it: Tokens is the input size of the most recent model call, not
// the session's total spend, and Window is the model's context window. Both
// are counts with no model name. Compacted says the harness compacted the
// conversation just before this report. A compacted report may carry zero
// Tokens or Window when the harness does not yet know the new size.
type ContextUsage struct {
	Tokens    int64 `json:"tokens"`
	Window    int64 `json:"window"`
	Compacted bool  `json:"compacted,omitempty"`
}

// Valid reports whether the counts are in range. A report that is not a
// compaction must carry both a token count and a window.
func (u ContextUsage) Valid() bool {
	if u.Tokens < 0 || u.Window < 0 || u.Tokens > MaxContextTokens || u.Window > MaxContextTokens {
		return false
	}
	return u.Compacted || (u.Tokens > 0 && u.Window > 0)
}

// Known reports whether the report says how full the window is.
func (u ContextUsage) Known() bool {
	return u.Tokens > 0 && u.Window > 0
}

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

type Status string

const (
	StatusStarting   Status = "starting"
	StatusRunning    Status = "running"
	StatusIdle       Status = "idle"
	StatusWaiting    Status = "waiting"
	StatusSucceeded  Status = "succeeded"
	StatusFailed     Status = "failed"
	StatusCancelled  Status = "cancelled"
	StatusRestarting Status = "restarting"
)

type Capabilities struct {
	Resume         bool `json:"resume"`
	ToolEvents     bool `json:"toolEvents"`
	Permissions    bool `json:"permissions"`
	InputRequests  bool `json:"inputRequests"`
	Heartbeat      bool `json:"heartbeat"`
	OpaqueMetadata bool `json:"opaqueMetadata"`
	// Commands says the peer understands commands frames. An adapter
	// reports commands only when both hellos set it.
	Commands bool `json:"commands,omitempty"`
	// Models says the peer understands models and set_model frames.
	Models bool `json:"models,omitempty"`
	// Effort says the peer understands a models frame's effort and
	// set_effort frames. It requires Models.
	Effort bool `json:"effort,omitempty"`
	// ResolvedModel says the peer understands a models frame's resolved
	// model name. It requires Models.
	ResolvedModel bool `json:"resolvedModel,omitempty"`
	// Images says the peer understands a models frame's images flag: whether
	// the harness accepts image content. It requires Models.
	Images bool `json:"images,omitempty"`
	// ContextUsage says the peer understands context_usage frames. An
	// adapter reports usage only when both hellos set it.
	ContextUsage bool `json:"contextUsage,omitempty"`
	// Thoughts says the peer understands thought_delta and thought_message
	// frames. An adapter reports model reasoning only when both hellos set it.
	Thoughts bool `json:"thoughts,omitempty"`
	// Notes says the peer understands the notes index in Start and Resume
	// metadata (ADR 0060). capsuled removes the index when the adapter did
	// not offer it; the note files are delivered either way.
	Notes bool `json:"notes,omitempty"`
}

type Permission struct {
	Kind    string   `json:"kind"`
	Summary string   `json:"summary,omitempty"`
	Options []string `json:"options,omitempty"`
	Choice  string   `json:"choice,omitempty"`
}

type Input struct {
	Prompt string `json:"prompt,omitempty"`
	Value  string `json:"value,omitempty"`
	Secret bool   `json:"secret,omitempty"`
}

type Gap struct {
	RequestedAfter uint64 `json:"requestedAfter"`
	AvailableFrom  uint64 `json:"availableFrom"`
}

// Frame is deliberately a closed union. Unknown JSON fields and unknown Type
// values are rejected; forward-compatible presentation data belongs in
// Metadata, which must be a bounded JSON object.
type Frame struct {
	Protocol     string          `json:"protocol"`
	Type         Kind            `json:"type"`
	ID           string          `json:"id,omitempty"`
	ResponseTo   string          `json:"responseTo,omitempty"`
	SessionID    string          `json:"sessionId,omitempty"`
	MessageID    string          `json:"messageId,omitempty"`
	ToolCallID   string          `json:"toolCallId,omitempty"`
	Role         Role            `json:"role,omitempty"`
	Content      string          `json:"content,omitempty"`
	ToolName     string          `json:"toolName,omitempty"`
	Summary      string          `json:"summary,omitempty"`
	Result       string          `json:"result,omitempty"`
	Status       Status          `json:"status,omitempty"`
	Code         string          `json:"code,omitempty"`
	Retryable    bool            `json:"retryable,omitempty"`
	Reason       string          `json:"reason,omitempty"`
	ResumeState  string          `json:"resumeState,omitempty"`
	Capabilities *Capabilities   `json:"capabilities,omitempty"`
	Permission   *Permission     `json:"permission,omitempty"`
	Input        *Input          `json:"input,omitempty"`
	Metadata     json.RawMessage `json:"metadata,omitempty"`
	Commands     []Command       `json:"commands,omitempty"`
	Models       *ModelSet       `json:"models,omitempty"`
	Model        string          `json:"model,omitempty"`
	Effort       string          `json:"effort,omitempty"`
	ContextUsage *ContextUsage   `json:"contextUsage,omitempty"`
	Cursor       uint64          `json:"cursor,omitempty"`
	Gap          *Gap            `json:"gap,omitempty"`
}

func (f Frame) Validate() error {
	if f.Protocol != Version {
		return invalid("protocol")
	}
	if !knownKind(f.Type) {
		return fmt.Errorf("%w: %q", ErrUnknownType, f.Type)
	}
	if f.ID != "" && !validID(f.ID) {
		return invalid("id")
	}
	if f.ResponseTo != "" && !validID(f.ResponseTo) {
		return invalid("responseTo")
	}
	if f.SessionID != "" && !validID(f.SessionID) {
		return invalid("sessionId")
	}
	if f.MessageID != "" && !validID(f.MessageID) {
		return invalid("messageId")
	}
	if f.ToolCallID != "" && !validID(f.ToolCallID) {
		return invalid("toolCallId")
	}
	if f.Code != "" && !validID(f.Code) {
		return invalid("code")
	}
	if !validText(f.Content, MaxContentBytes) ||
		!validText(f.ToolName, MaxToolNameBytes) ||
		!validText(f.Summary, MaxToolSummaryBytes) ||
		!validText(f.Result, MaxResultBytes) ||
		!validText(f.Reason, MaxToolSummaryBytes) ||
		!validText(f.ResumeState, MaxResumeStateBytes) {
		return invalid("content limit")
	}
	if len(f.Metadata) > 0 {
		if len(f.Metadata) > MaxMetadataBytes || !json.Valid(f.Metadata) ||
			firstNonSpace(f.Metadata) != '{' {
			return invalid("metadata")
		}
	}
	if err := validateShape(f); err != nil {
		return err
	}
	encoded, err := json.Marshal(f)
	if err != nil || len(encoded)+1 > MaxFrameBytes {
		return ErrFrameTooLarge
	}
	return nil
}

func validateShape(f Frame) error {
	requireID := func() error {
		if f.ID == "" {
			return invalid("id")
		}
		return nil
	}
	requireSession := func() error {
		if f.SessionID == "" {
			return invalid("sessionId")
		}
		return nil
	}
	switch f.Type {
	case KindHello:
		if err := requireID(); err != nil || f.Capabilities == nil {
			return invalid("hello")
		}
	case KindStart:
		if err := requireID(); err != nil {
			return err
		}
		if err := requireSession(); err != nil {
			return err
		}
	case KindResume:
		if err := requireID(); err != nil || f.ResumeState == "" {
			return invalid("resume")
		}
		if err := requireSession(); err != nil {
			return err
		}
	case KindUserMessage:
		if err := requireID(); err != nil || f.Role != RoleUser || f.Content == "" {
			return invalid("user message")
		}
		if err := requireSession(); err != nil {
			return err
		}
	case KindAssistantDelta, KindAssistantMessage:
		if f.Role != RoleAssistant || f.Content == "" || f.MessageID == "" {
			return invalid("assistant message")
		}
	case KindThoughtDelta, KindThoughtMessage:
		if f.Role != RoleAssistant || f.Content == "" || f.MessageID == "" ||
			!validText(f.Content, MaxThoughtBytes) {
			return invalid("thought message")
		}
	case KindToolStart:
		if f.Role != RoleAssistant || f.ToolCallID == "" || f.ToolName == "" {
			return invalid("tool start")
		}
	case KindToolResult:
		if f.Role != RoleTool || f.ToolCallID == "" || f.Result == "" {
			return invalid("tool result")
		}
	case KindStatus:
		if !validStatus(f.Status) {
			return invalid("status")
		}
	case KindError:
		if f.Code == "" || f.Summary == "" {
			return invalid("error")
		}
	case KindPermissionRequest:
		if err := requireID(); err != nil || f.Permission == nil ||
			!validPermission(*f.Permission, false) {
			return invalid("permission request")
		}
	case KindPermissionResponse:
		if err := requireID(); err != nil || f.ResponseTo == "" || f.Permission == nil ||
			!validPermission(*f.Permission, true) {
			return invalid("permission response")
		}
	case KindInputRequest:
		if err := requireID(); err != nil || f.Input == nil ||
			!validText(f.Input.Prompt, MaxToolSummaryBytes) || f.Input.Prompt == "" {
			return invalid("input request")
		}
	case KindInputResponse:
		if err := requireID(); err != nil || f.ResponseTo == "" || f.Input == nil ||
			!validText(f.Input.Value, MaxContentBytes) {
			return invalid("input response")
		}
	case KindHeartbeat:
		// An ID requests an acknowledgement; an empty ID is informational.
	case KindCancel:
		if err := requireID(); err != nil {
			return err
		}
	case KindAck:
		if err := requireID(); err != nil || f.ResponseTo == "" {
			return invalid("ack responseTo")
		}
	case KindCursor:
		if f.Cursor == 0 {
			return invalid("cursor")
		}
	case KindGap:
		if f.Gap == nil || f.Gap.AvailableFrom == 0 ||
			f.Gap.AvailableFrom <= f.Gap.RequestedAfter {
			return invalid("gap")
		}
	case KindEnd:
		if !validStatus(f.Status) || f.Status == StatusStarting ||
			f.Status == StatusRunning || f.Status == StatusWaiting ||
			f.Status == StatusRestarting {
			return invalid("end status")
		}
	case KindCommands:
		if !validCommands(f.Commands) {
			return invalid("commands")
		}
	case KindModels:
		if f.Models == nil || !validModels(*f.Models) {
			return invalid("models")
		}
	case KindSetModel:
		if err := requireID(); err != nil || !ValidModelID(f.Model) {
			return invalid("set model")
		}
	case KindSetEffort:
		if err := requireID(); err != nil || !ValidModelID(f.Effort) {
			return invalid("set effort")
		}
	case KindContextUsage:
		if f.ContextUsage == nil || !f.ContextUsage.Valid() {
			return invalid("context usage")
		}
	}
	if f.Type != KindCommands && f.Commands != nil {
		return invalid("commands")
	}
	if f.Type != KindModels && f.Models != nil {
		return invalid("models")
	}
	if f.Type != KindSetModel && f.Model != "" {
		return invalid("model")
	}
	if f.Type != KindSetEffort && f.Effort != "" {
		return invalid("effort")
	}
	if f.Type != KindContextUsage && f.ContextUsage != nil {
		return invalid("context usage")
	}
	return nil
}

func validModels(models ModelSet) bool {
	if !validLine(models.Resolved, MaxModelLabelBytes) {
		return false
	}
	if models.Effort != nil && !validOptions(models.Effort.Current, models.Effort.Options, MaxEfforts) {
		return false
	}
	return validOptions(models.Current, models.Options, MaxModels)
}

func validOptions(current string, options []ModelOption, limit int) bool {
	if len(options) > limit || (current != "" && !ValidModelID(current)) {
		return false
	}
	ids := make(map[string]bool, len(options))
	for _, option := range options {
		if !ValidModelID(option.ID) || ids[option.ID] || option.Label == "" ||
			!validLine(option.Label, MaxModelLabelBytes) ||
			!validLine(option.Description, MaxModelDescriptionBytes) {
			return false
		}
		ids[option.ID] = true
	}
	return true
}

// ValidModelID accepts a non-empty, bounded model identifier without control
// characters. Its meaning belongs to the adapter that reported it.
func ValidModelID(id string) bool {
	return id != "" && validLine(id, MaxModelIDBytes)
}

func validCommands(commands []Command) bool {
	if len(commands) > MaxCommands {
		return false
	}
	names := make(map[string]bool, len(commands))
	claim := func(name string) bool {
		if !ValidCommandName(name) || names[name] {
			return false
		}
		names[name] = true
		return true
	}
	for _, command := range commands {
		if !claim(command.Name) ||
			(command.Kind != CommandPrompt && command.Kind != CommandAction) ||
			!validLine(command.Description, MaxCommandDescriptionBytes) ||
			!validLine(command.ArgumentHint, MaxCommandHintBytes) ||
			len(command.Aliases) > MaxCommandAliases {
			return false
		}
		for _, alias := range command.Aliases {
			if !claim(alias) {
				return false
			}
		}
	}
	return true
}

// ValidCommandName accepts the names a user can type after "/": an ASCII
// letter or digit followed by letters, digits, ".", "_", ":", or "-".
func ValidCommandName(name string) bool {
	if name == "" || len(name) > MaxCommandNameBytes {
		return false
	}
	for index, r := range name {
		alphanumeric := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
		if !alphanumeric && (index == 0 || !strings.ContainsRune("._:-", r)) {
			return false
		}
	}
	return true
}

// validLine accepts bounded UTF-8 text without control characters.
func validLine(value string, limit int) bool {
	if !validText(value, limit) {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r >= 0x7f && r <= 0x9f {
			return false
		}
	}
	return true
}

func validPermission(value Permission, response bool) bool {
	if !validText(value.Kind, MaxToolNameBytes) ||
		!validText(value.Summary, MaxToolSummaryBytes) ||
		!validText(value.Choice, MaxOptionBytes) ||
		len(value.Options) > MaxOptions || value.Kind == "" {
		return false
	}
	for _, option := range value.Options {
		if option == "" || !validText(option, MaxOptionBytes) {
			return false
		}
	}
	return !response || value.Choice != ""
}

func knownKind(kind Kind) bool {
	switch kind {
	case KindHello, KindStart, KindResume, KindUserMessage, KindAssistantDelta,
		KindAssistantMessage, KindThoughtDelta, KindThoughtMessage, KindToolStart,
		KindToolResult, KindStatus, KindError,
		KindPermissionRequest, KindPermissionResponse, KindInputRequest,
		KindInputResponse, KindHeartbeat, KindCancel, KindAck, KindCursor,
		KindGap, KindEnd, KindCommands, KindModels, KindSetModel, KindSetEffort,
		KindContextUsage:
		return true
	default:
		return false
	}
}

func validStatus(status Status) bool {
	switch status {
	case StatusStarting, StatusRunning, StatusIdle, StatusWaiting,
		StatusSucceeded, StatusFailed, StatusCancelled, StatusRestarting:
		return true
	default:
		return false
	}
}

func validID(value string) bool {
	if value == "" || len(value) > MaxIDBytes || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune("/\\", r) {
			return false
		}
	}
	return true
}

func validText(value string, limit int) bool {
	return len(value) <= limit && utf8.ValidString(value) && !strings.ContainsRune(value, '\x00')
}

func firstNonSpace(value []byte) byte {
	for _, current := range value {
		switch current {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return current
		}
	}
	return 0
}

func invalid(field string) error {
	return fmt.Errorf("%w: %s", ErrInvalidFrame, field)
}

// Decoder consumes exactly one LF-delimited JSON object at a time. It does not
// treat Unicode line/paragraph separators as framing bytes and rejects CRLF.
type Decoder struct {
	reader *bufio.Reader
}

func NewDecoder(reader io.Reader) *Decoder {
	return &Decoder{reader: bufio.NewReaderSize(reader, 4096)}
}

func (d *Decoder) Decode() (Frame, error) {
	line := make([]byte, 0, 4096)
	for {
		fragment, err := d.reader.ReadSlice('\n')
		if len(line)+len(fragment) > MaxFrameBytes {
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = d.reader.ReadSlice('\n')
			}
			return Frame{}, ErrFrameTooLarge
		}
		line = append(line, fragment...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) != 0 {
				return Frame{}, ErrMissingLF
			}
			return Frame{}, err
		}
		break
	}
	if len(line) < 2 || line[len(line)-1] != '\n' || line[len(line)-2] == '\r' {
		return Frame{}, ErrMissingLF
	}
	payload := line[:len(line)-1]
	if bytes.IndexByte(payload, '\n') >= 0 || bytes.IndexByte(payload, '\r') >= 0 {
		return Frame{}, ErrMissingLF
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var frame Frame
	if err := decoder.Decode(&frame); err != nil {
		return Frame{}, fmt.Errorf("%w: json", ErrInvalidFrame)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Frame{}, fmt.Errorf("%w: trailing data", ErrInvalidFrame)
	}
	if err := frame.Validate(); err != nil {
		return Frame{}, err
	}
	return frame, nil
}

type Encoder struct {
	writer io.Writer
}

func NewEncoder(writer io.Writer) *Encoder {
	return &Encoder{writer: writer}
}

func (e *Encoder) Encode(frame Frame) error {
	if err := frame.Validate(); err != nil {
		return err
	}
	value, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	value = append(value, '\n')
	if len(value) > MaxFrameBytes {
		return ErrFrameTooLarge
	}
	written, err := e.writer.Write(value)
	if err == nil && written != len(value) {
		return io.ErrShortWrite
	}
	return err
}

// CoordinationMetadataKey is the Start and Resume metadata field in which
// meridiand tells an adapter the Thread's coordination role, so the adapter
// can brief the harness through its own system-prompt channel. The role is
// presentation only: the coordination mailbox still enforces the grant.
const CoordinationMetadataKey = "coordination"

const (
	CoordinationLead     = "lead"
	CoordinationSubagent = "subagent"
)

// CoordinationMetadata encodes a Start or Resume metadata object carrying
// role, or nil when role is empty.
func CoordinationMetadata(role string) json.RawMessage {
	return StartMetadata(role, nil)
}

// StartMetadata encodes a Start or Resume metadata object carrying the
// coordination role and the notes index, or nil when it has neither.
func StartMetadata(role string, notes *NotesIndex) json.RawMessage {
	value := map[string]any{}
	if role != "" {
		value[CoordinationMetadataKey] = role
	}
	if notes != nil {
		value[NotesMetadataKey] = notes
	}
	if len(value) == 0 {
		return nil
	}
	encoded, _ := json.Marshal(value)
	return encoded
}

// NotesMetadataKey is the Start and Resume metadata field carrying the
// notes index (ADR 0060): names and numbers only, never content. The
// adapter renders it with a fixed template in the harness's system-prompt
// channel.
const NotesMetadataKey = "notes"

// MaxNotesIndexBytes bounds the encoded index.
const MaxNotesIndexBytes = 8 << 10

const (
	NotesTierProject = "project"
	NotesTierWorking = "working"
)

// NotesIndex says which note sets a session received and where. A tier
// whose directory is empty was not delivered to this session.
type NotesIndex struct {
	ProjectDir string       `json:"projectDir,omitempty"`
	WorkingDir string       `json:"workingDir,omitempty"`
	Notes      []NotesEntry `json:"notes"`
}

// NotesEntry is one delivered note.
type NotesEntry struct {
	Tier     string `json:"tier"`
	Name     string `json:"name"`
	Size     int    `json:"size"`
	Revision int64  `json:"revision"`
	// Changed says the note differs from what this Thread's previous
	// session received.
	Changed bool `json:"changed,omitempty"`
}

// Valid checks the index grammar, so a template can render it verbatim.
func (n NotesIndex) Valid() bool {
	if len(n.Notes) > 64 || !validNotesDir(n.ProjectDir) || !validNotesDir(n.WorkingDir) {
		return false
	}
	for _, entry := range n.Notes {
		if (entry.Tier != NotesTierProject && entry.Tier != NotesTierWorking) || !validNoteName(entry.Name) ||
			entry.Size < 0 || entry.Size > 32<<10 || entry.Revision < 1 {
			return false
		}
	}
	encoded, err := json.Marshal(n)
	return err == nil && len(encoded) <= MaxNotesIndexBytes
}

func validNotesDir(dir string) bool {
	if dir == "" {
		return true
	}
	if len(dir) > 255 || dir[0] != '/' {
		return false
	}
	for _, r := range dir {
		if r < 0x20 || r == 0x7f || r == '`' {
			return false
		}
	}
	return utf8.ValidString(dir)
}

func validNoteName(name string) bool {
	if name == "" || len(name) > 48 || name[0] == '-' {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

// ReadNotesIndex reads the index StartMetadata wrote. An index that does
// not match the grammar reads as none.
func ReadNotesIndex(metadata json.RawMessage) *NotesIndex {
	var value map[string]json.RawMessage
	if len(metadata) == 0 || json.Unmarshal(metadata, &value) != nil || len(value[NotesMetadataKey]) == 0 {
		return nil
	}
	var index NotesIndex
	if json.Unmarshal(value[NotesMetadataKey], &index) != nil || !index.Valid() {
		return nil
	}
	return &index
}

// WithNotesIndex replaces the notes index in a metadata object, or removes
// it when index is nil. Other fields are kept.
func WithNotesIndex(metadata json.RawMessage, index *NotesIndex) json.RawMessage {
	value := map[string]json.RawMessage{}
	if len(metadata) > 0 && json.Unmarshal(metadata, &value) != nil {
		return metadata
	}
	if index == nil {
		delete(value, NotesMetadataKey)
	} else {
		encoded, err := json.Marshal(index)
		if err != nil {
			return metadata
		}
		value[NotesMetadataKey] = encoded
	}
	if len(value) == 0 {
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return metadata
	}
	return encoded
}

// GitHubMetadataKey is the Start and Resume metadata field that says this
// session has a GitHub App installation token (ADR 0061). It carries the App
// slug only. The token stays out of the frame.
const GitHubMetadataKey = "github"

// WithGitHubAccess records that the session can use GitHub. login is included
// only when it matches the GitHub login grammar. Other fields are kept.
func WithGitHubAccess(metadata json.RawMessage, login string) json.RawMessage {
	value := map[string]json.RawMessage{}
	if len(metadata) > 0 && json.Unmarshal(metadata, &value) != nil {
		return metadata
	}
	login = sanitizeGitHubLogin(login)
	encoded, err := json.Marshal(struct {
		Login string `json:"login,omitempty"`
	}{Login: login})
	if err != nil {
		return metadata
	}
	value[GitHubMetadataKey] = encoded
	out, err := json.Marshal(value)
	if err != nil {
		return metadata
	}
	return out
}

// ReadGitHubAccess reports whether the session was given GitHub access and
// the slug when it is safe to show.
func ReadGitHubAccess(metadata json.RawMessage) (login string, ok bool) {
	var value map[string]json.RawMessage
	if len(metadata) == 0 || json.Unmarshal(metadata, &value) != nil || len(value[GitHubMetadataKey]) == 0 {
		return "", false
	}
	var body struct {
		Login string `json:"login"`
	}
	if json.Unmarshal(value[GitHubMetadataKey], &body) != nil {
		return "", true
	}
	return sanitizeGitHubLogin(body.Login), true
}

func sanitizeGitHubLogin(login string) string {
	if len(login) < 1 || len(login) > 39 {
		return ""
	}
	for i := 0; i < len(login); i++ {
		r := login[i]
		ok := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-'
		if !ok || (r == '-' && (i == 0 || i == len(login)-1)) {
			return ""
		}
	}
	return login
}

// CoordinationRole reads the role CoordinationMetadata wrote. Unknown values
// read as no role.
func CoordinationRole(metadata json.RawMessage) string {
	var value map[string]json.RawMessage
	if len(metadata) == 0 || json.Unmarshal(metadata, &value) != nil {
		return ""
	}
	var role string
	if json.Unmarshal(value[CoordinationMetadataKey], &role) != nil {
		return ""
	}
	switch role {
	case CoordinationLead, CoordinationSubagent:
		return role
	default:
		return ""
	}
}

// WorkerBriefMetadataKey is the Start and Resume metadata field carrying a
// lead's allowed subagent harnesses, known models, and current worker default.
const WorkerBriefMetadataKey = "workerModels"

// MaxWorkerBriefBytes bounds the encoded lead worker brief metadata.
const MaxWorkerBriefBytes = 8 << 10

// WorkerHarnessModels lists known model IDs for one allowed subagent harness.
type WorkerHarnessModels struct {
	Harness string   `json:"harness"`
	Models  []string `json:"models,omitempty"`
}

// LeadWorkerBrief summarizes the harnesses, models, and default worker setting
// a lead agent may use when spawning subagents.
type LeadWorkerBrief struct {
	AllowedHarnesses []string `json:"allowedHarnesses,omitempty"`
	// NotEnabledHarnesses are structured harnesses on the Project allowlist
	// that this grant does not allow. The operator can add them.
	NotEnabledHarnesses []string              `json:"notEnabledHarnesses,omitempty"`
	Mode                string                `json:"mode,omitempty"`
	DefaultHarness      string                `json:"defaultHarness,omitempty"`
	DefaultModel        string                `json:"defaultModel,omitempty"`
	DefaultLabel        string                `json:"defaultLabel,omitempty"`
	AvailableModels     []WorkerHarnessModels `json:"availableModels,omitempty"`
}

// Valid checks the grammar and bounds of a LeadWorkerBrief so an adapter can
// safely render it into the lead's system prompt.
func (b LeadWorkerBrief) Valid() bool {
	if len(b.AllowedHarnesses) > 16 || len(b.NotEnabledHarnesses) > 16 || len(b.AvailableModels) > 16 {
		return false
	}
	if b.Mode != "" && b.Mode != "match" && b.Mode != "custom" {
		return false
	}
	for _, h := range b.AllowedHarnesses {
		if !validBriefHarness(h) {
			return false
		}
	}
	for _, h := range b.NotEnabledHarnesses {
		if !validBriefHarness(h) {
			return false
		}
	}
	if b.DefaultHarness != "" && !validBriefHarness(b.DefaultHarness) {
		return false
	}
	if b.DefaultModel != "" && !ValidModelID(b.DefaultModel) {
		return false
	}
	if b.DefaultLabel != "" && !validLine(b.DefaultLabel, MaxModelLabelBytes) {
		return false
	}
	for _, hm := range b.AvailableModels {
		if !validBriefHarness(hm.Harness) || len(hm.Models) > 64 {
			return false
		}
		for _, m := range hm.Models {
			if !ValidModelID(m) {
				return false
			}
		}
	}
	encoded, err := json.Marshal(b)
	return err == nil && len(encoded) <= MaxWorkerBriefBytes
}

func validBriefHarness(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

// WithLeadWorkerBrief attaches or replaces the lead worker brief in metadata.
func WithLeadWorkerBrief(metadata json.RawMessage, brief *LeadWorkerBrief) json.RawMessage {
	if brief == nil || !brief.Valid() {
		return metadata
	}
	value := map[string]json.RawMessage{}
	if len(metadata) > 0 && json.Unmarshal(metadata, &value) != nil {
		return metadata
	}
	encoded, err := json.Marshal(brief)
	if err != nil {
		return metadata
	}
	value[WorkerBriefMetadataKey] = encoded
	out, err := json.Marshal(value)
	if err != nil {
		return metadata
	}
	return out
}

// ReadLeadWorkerBrief reads and validates the lead worker brief from metadata.
func ReadLeadWorkerBrief(metadata json.RawMessage) *LeadWorkerBrief {
	var value map[string]json.RawMessage
	if len(metadata) == 0 || json.Unmarshal(metadata, &value) != nil || len(value[WorkerBriefMetadataKey]) == 0 {
		return nil
	}
	var brief LeadWorkerBrief
	if json.Unmarshal(value[WorkerBriefMetadataKey], &brief) != nil || !brief.Valid() {
		return nil
	}
	return &brief
}
