package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/harnesssetup"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/coder/websocket"
	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

func (p *Provider) CaptureWorkspace(ctx context.Context, resourceID string) (ports.WorkspaceCapture, error) {
	resource, err := p.Get(ctx, resourceID)
	if err != nil {
		return ports.WorkspaceCapture{}, err
	}
	if resource.State != ports.ProviderReady {
		return ports.WorkspaceCapture{}, fmt.Errorf("%w: Capsule runtime is not Ready", domain.ErrIllegalTransition)
	}
	var capture capsuleproto.CaptureResponse
	err = p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		capture, callErr = supervisor.CaptureWorkspace(ctx)
		return callErr
	})
	if err != nil {
		return ports.WorkspaceCapture{}, err
	}
	return ports.WorkspaceCapture{
		Archive: capture.Archive,
		Metadata: ports.SnapshotMetadata{
			ImageDigest: resource.ImageDigest, GitBranch: capture.Branch,
			GitHEAD: capture.HEAD, GitDirtySummary: capture.Dirty,
		},
	}, nil
}

func (p *Provider) RestoreWorkspace(
	ctx context.Context,
	resourceID, digest string,
	size int64,
	archive io.Reader,
) error {
	if size < 0 {
		return fmt.Errorf("%w: archive size is invalid", domain.ErrInvalid)
	}
	return p.callRuntime(ctx, resourceID, false, func(supervisor *capsuleproto.Client) error {
		return supervisor.RestoreWorkspace(ctx, digest, io.LimitReader(archive, size+1))
	})
}

func (p *Provider) StartRun(ctx context.Context, request ports.RuntimeRunRequest) (ports.RuntimeRun, error) {
	if request.GitHub != nil {
		defer request.GitHub.Wipe()
	}
	var result capsuleproto.RunStatusResponse
	err := p.callRuntime(ctx, request.ResourceID, false, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.StartRun(ctx, capsuleproto.RunStartRequest{
			RunID: string(request.RunID), Harness: request.Harness, Prompt: request.Prompt,
			Columns: request.Columns, Rows: request.Rows,
			Secrets: request.Secrets, Setup: request.Setup, Git: request.Git, Connection: request.Connection,
			GitHub: request.GitHub, StationMCP: stationMCPDelivery(request.StationMCP),
		})
		return callErr
	})
	return runtimeRun(result), err
}

func (p *Provider) StartStructured(
	ctx context.Context,
	request ports.RuntimeStructuredStartRequest,
) (ports.RuntimeRun, error) {
	if request.GitHub != nil {
		defer request.GitHub.Wipe()
	}
	var result capsuleproto.StructuredStatusResponse
	err := p.callRuntime(ctx, request.ResourceID, false, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.StartStructured(ctx, capsuleproto.StructuredStartRequest{
			RunID: string(request.RunID), Harness: request.Harness, Frame: request.Frame,
			Secrets: request.Secrets, Setup: request.Setup, Git: request.Git, Connection: request.Connection,
			Notes: request.Notes, GitHub: request.GitHub, StationMCP: stationMCPDelivery(request.StationMCP),
		})
		return callErr
	})
	return structuredRuntimeRun(result), err
}

func (p *Provider) GetStructured(
	ctx context.Context,
	resourceID string,
	runID domain.RunID,
) (ports.RuntimeRun, error) {
	var result capsuleproto.StructuredStatusResponse
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.StructuredStatus(ctx, string(runID))
		return callErr
	})
	return structuredRuntimeRun(result), err
}

func (p *Provider) SendStructured(
	ctx context.Context,
	request ports.RuntimeStructuredSendRequest,
) error {
	return p.callRuntime(ctx, request.ResourceID, false, func(supervisor *capsuleproto.Client) error {
		return supervisor.SendStructured(ctx, string(request.RunID), request.Frame)
	})
}

func (p *Provider) StructuredEvents(
	ctx context.Context,
	resourceID string,
	runID domain.RunID,
	after uint64,
) (ports.RuntimeStructuredEvents, error) {
	return p.StructuredEventsWait(ctx, resourceID, runID, after, 0)
}

func (p *Provider) StructuredEventsWait(
	ctx context.Context,
	resourceID string,
	runID domain.RunID,
	after uint64,
	wait time.Duration,
) (ports.RuntimeStructuredEvents, error) {
	var result capsuleproto.StructuredEventsResponse
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.StructuredEvents(ctx, string(runID), after, wait)
		return callErr
	})
	if err != nil {
		return ports.RuntimeStructuredEvents{}, err
	}
	output := ports.RuntimeStructuredEvents{NextCursor: result.NextCursor, Gap: result.Gap}
	for _, event := range result.Events {
		output.Items = append(output.Items, ports.RuntimeStructuredEvent{
			Sequence: event.Sequence, Frame: event.Frame,
		})
	}
	return output, nil
}

func (p *Provider) CancelStructured(
	ctx context.Context,
	resourceID string,
	runID domain.RunID,
) (ports.RuntimeRun, error) {
	var result capsuleproto.StructuredStatusResponse
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.CancelStructured(ctx, string(runID))
		return callErr
	})
	return structuredRuntimeRun(result), err
}

func (p *Provider) HarnessProfiles(
	ctx context.Context,
	resourceID string,
) ([]ports.RuntimeHarnessProfile, error) {
	var response capsuleproto.HarnessProfilesResponse
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		response, callErr = supervisor.HarnessProfiles(ctx)
		return callErr
	})
	if err != nil {
		return nil, err
	}
	result := make([]ports.RuntimeHarnessProfile, len(response.Items))
	for index, item := range response.Items {
		result[index] = ports.RuntimeHarnessProfile{
			Name: item.Name, Structured: item.Structured, AdapterKind: item.AdapterKind,
			Protocol: item.Protocol, PTY: item.PTY,
		}
	}
	return result, nil
}

func (p *Provider) GetRun(
	ctx context.Context,
	resourceID string,
	runID domain.RunID,
) (ports.RuntimeRun, error) {
	var result capsuleproto.RunStatusResponse
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.RunStatus(ctx, string(runID))
		return callErr
	})
	return runtimeRun(result), err
}

func (p *Provider) CancelRun(
	ctx context.Context,
	resourceID string,
	runID domain.RunID,
) (ports.RuntimeRun, error) {
	var result capsuleproto.RunStatusResponse
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.CancelRun(ctx, string(runID))
		return callErr
	})
	return runtimeRun(result), err
}

func (p *Provider) RunEvents(
	ctx context.Context,
	resourceID string,
	runID domain.RunID,
	after uint64,
) (ports.RuntimeEvents, error) {
	var result capsuleproto.RunEventSummariesResponse
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.RunEventSummaries(ctx, string(runID), after)
		return callErr
	})
	if err != nil {
		return ports.RuntimeEvents{}, err
	}
	output := ports.RuntimeEvents{NextCursor: result.NextCursor, Gap: result.Gap}
	for _, event := range result.Events {
		output.Items = append(output.Items, ports.RuntimeEvent{
			Sequence: event.Sequence, Type: event.Type,
		})
	}
	return output, nil
}

func (p *Provider) StartShell(ctx context.Context, resourceID string, columns, rows uint16, github *harnesssetup.GitHubAccess) error {
	if github != nil {
		defer github.Wipe()
	}
	return p.callRuntime(ctx, resourceID, false, func(supervisor *capsuleproto.Client) error {
		return supervisor.StartShell(ctx, columns, rows, github)
	})
}

func (p *Provider) RefreshGitHubToken(ctx context.Context, resourceID, token string) error {
	return p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		return supervisor.RefreshGitHubToken(ctx, token)
	})
}

func (p *Provider) AttachShell(ctx context.Context, resourceID string) (ports.RuntimeAttachment, error) {
	connection, err := p.attachRuntime(ctx, resourceID, func(supervisor *capsuleproto.Client) (*websocket.Conn, error) {
		return supervisor.AttachShell(ctx)
	})
	if err != nil {
		return nil, err
	}
	return &attachment{connection: connection}, nil
}

func (p *Provider) AttachRun(
	ctx context.Context,
	resourceID string,
	runID domain.RunID,
	after uint64,
) (ports.RuntimeAttachment, error) {
	connection, err := p.attachRuntime(ctx, resourceID, func(supervisor *capsuleproto.Client) (*websocket.Conn, error) {
		return supervisor.Attach(ctx, string(runID), after)
	})
	if err != nil {
		return nil, err
	}
	return &attachment{connection: connection}, nil
}

func (p *Provider) GitStatus(ctx context.Context, resourceID string) (ports.GitResult, error) {
	var result capsuleproto.GitResponse
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.GitStatus(ctx)
		return callErr
	})
	return ports.GitResult{Content: result.Content, Truncated: result.Truncated}, err
}

func (p *Provider) GitDiff(ctx context.Context, resourceID string) (ports.GitResult, error) {
	var result capsuleproto.GitResponse
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.GitDiff(ctx)
		return callErr
	})
	return ports.GitResult{Content: result.Content, Truncated: result.Truncated}, err
}

func (p *Provider) GitPatch(ctx context.Context, resourceID string, request ports.GitPatchRequest) (ports.GitPatchResult, error) {
	var result capsuleproto.GitPatchResponse
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.GitPatch(ctx, capsuleproto.GitPatchRequest{
			BaseCommit: request.BaseCommit, MaxBytes: request.MaxBytes, IncludePatch: request.IncludePatch,
		})
		return callErr
	})
	return ports.GitPatchResult{
		Patch: result.Patch, Truncated: result.Truncated, Head: result.Head, BaseCommit: result.BaseCommit,
		FilesChanged: result.FilesChanged, Insertions: result.Insertions, Deletions: result.Deletions,
	}, err
}

func (p *Provider) ListWorkspaceFiles(
	ctx context.Context, resourceID, filePath, after string, limit int,
) (ports.WorkspaceFilePage, error) {
	var result capsuleproto.BrowseListResponse
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.BrowseList(ctx, capsuleproto.BrowseListRequest{
			Path: filePath, After: after, Limit: limit,
		})
		return callErr
	})
	if err != nil {
		return ports.WorkspaceFilePage{}, err
	}
	output := ports.WorkspaceFilePage{Path: result.Path, NextAfter: result.NextAfter}
	for _, item := range result.Items {
		output.Items = append(output.Items, ports.WorkspaceFileEntry{
			Name: item.Name, Type: item.Type, Size: item.Size, Executable: item.Executable,
		})
	}
	return output, nil
}

func (p *Provider) ReadWorkspaceFile(
	ctx context.Context, resourceID, filePath string,
) (ports.WorkspaceFile, error) {
	var result capsuleproto.BrowseReadResponse
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.BrowseRead(ctx, capsuleproto.BrowseReadRequest{Path: filePath})
		return callErr
	})
	if err != nil {
		return ports.WorkspaceFile{}, err
	}
	return ports.WorkspaceFile{
		Path: result.Path, Content: result.Content, Size: result.Size,
		Executable: result.Executable,
	}, nil
}

func (p *Provider) WriteWorkspaceFile(
	ctx context.Context, resourceID, filePath string, content []byte,
) error {
	return p.callRuntime(ctx, resourceID, false, func(supervisor *capsuleproto.Client) error {
		return supervisor.BrowseWrite(ctx, capsuleproto.BrowseWriteRequest{Path: filePath, Content: content})
	})
}

func (p *Provider) InspectDelivery(
	ctx context.Context, resourceID string,
) (ports.DeliveryInspection, error) {
	var result capsuleproto.DeliveryStateResponse
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.DeliveryState(ctx)
		return callErr
	})
	ahead, unpushed, deliverable := result.NormalizedCounts()
	return ports.DeliveryInspection{
		HEAD: result.HEAD, Branch: result.Branch, Dirty: result.Dirty,
		OriginURL: result.OriginURL, DefaultBranch: result.DefaultBranch, Tree: result.Tree,
		AheadCount: ahead, UnpushedCount: unpushed, HasDeliverableChanges: deliverable,
	}, err
}

func (p *Provider) CommitDelivery(
	ctx context.Context, request ports.DeliveryCommitRequest,
) (ports.DeliveryCommitResult, error) {
	var result capsuleproto.DeliveryCommitResponse
	err := p.callRuntime(ctx, request.ResourceID, false, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.DeliveryCommit(ctx, capsuleproto.DeliveryCommitRequest{
			Message: request.Message, AuthorName: request.AuthorName,
			AuthorEmail: request.AuthorEmail, ExpectedHEAD: request.ExpectedHEAD,
			ExpectedTree: request.ExpectedTree,
		})
		return callErr
	})
	return ports.DeliveryCommitResult{Commit: result.Commit, Tree: result.Tree}, err
}

func (p *Provider) PushDelivery(
	ctx context.Context, request ports.DeliveryPushRequest,
) (ports.DeliveryPushResult, error) {
	push, wipe := pushRequest(request)
	defer wipe()
	var result capsuleproto.DeliveryPushResponse
	err := p.callRuntime(ctx, request.ResourceID, false, func(supervisor *capsuleproto.Client) error {
		var callErr error
		result, callErr = supervisor.DeliveryPush(ctx, push)
		return callErr
	})
	return ports.DeliveryPushResult{
		Commit: result.Commit, DestinationRef: result.DestinationRef,
	}, err
}

func (p *Provider) DiscoverPreviewPorts(
	ctx context.Context,
	resourceID string,
) ([]ports.PreviewPort, error) {
	var response capsuleproto.PreviewPortsResponse
	err := p.callRuntime(ctx, resourceID, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		response, callErr = supervisor.PreviewPorts(ctx)
		return callErr
	})
	if err != nil {
		return nil, err
	}
	result := make([]ports.PreviewPort, len(response.Items))
	for index, item := range response.Items {
		result[index] = ports.PreviewPort{Port: item.Port}
	}
	return result, nil
}

func (p *Provider) ForwardPreviewHTTP(
	ctx context.Context,
	resourceID string,
	port uint16,
	request *http.Request,
) (ports.PreviewResponse, error) {
	var (
		status int
		header http.Header
		body   []byte
	)
	err := p.callRuntime(ctx, resourceID, false, func(supervisor *capsuleproto.Client) error {
		var callErr error
		status, header, body, callErr = supervisor.ForwardPreviewHTTP(ctx, port, request)
		return callErr
	})
	if err != nil {
		return ports.PreviewResponse{}, err
	}
	return ports.PreviewResponse{StatusCode: status, Header: header, Body: body}, nil
}

func (p *Provider) AttachPreview(
	ctx context.Context,
	resourceID string,
	port uint16,
	path string,
	header http.Header,
) (ports.RuntimeAttachment, string, error) {
	connection, err := p.attachRuntime(ctx, resourceID, func(supervisor *capsuleproto.Client) (*websocket.Conn, error) {
		return supervisor.AttachPreview(ctx, port, path, header)
	})
	if err != nil {
		return nil, "", err
	}
	return &attachment{connection: connection}, connection.Subprotocol(), nil
}

func (p *Provider) runtimeClient(ctx context.Context, resourceID string) (*capsuleproto.Client, error) {
	supervisor, _, err := p.runtimeClientChecked(ctx, resourceID)
	return supervisor, err
}

func (p *Provider) runtimeClientChecked(ctx context.Context, resourceID string) (*capsuleproto.Client, bool, error) {
	if !p.validResourceID(resourceID) {
		return nil, false, domain.ErrNotFound
	}
	p.runtimeMu.RLock()
	cached := p.runtimeClients[resourceID]
	p.runtimeMu.RUnlock()
	if cached != nil {
		return cached, true, nil
	}
	inspection, err := p.engine.ContainerInspect(ctx, resourceID, client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil, false, domain.ErrNotFound
	}
	if err != nil {
		return nil, false, fmt.Errorf("inspect Capsule runtime: %w", err)
	}
	capsuleID, err := p.verifyLabels(inspection.Container.Config.Labels, "", "capsule")
	if err != nil {
		return nil, false, err
	}
	if stoppedContainer(inspection.Container.State) {
		return nil, false, domain.ErrRuntimeStopped
	}
	if inspection.Container.State == nil || !inspection.Container.State.Running ||
		inspection.Container.State.Paused {
		return nil, false, fmt.Errorf("%w: Capsule runtime is not active", domain.ErrIllegalTransition)
	}
	token, err := p.tokens.load(domain.CapsuleID(capsuleID))
	if err != nil {
		return nil, false, fmt.Errorf("load Capsule runtime token: %w", err)
	}
	supervisor, err := p.supervisorClient(inspection.Container, token)
	if err != nil {
		return nil, false, err
	}
	p.cacheRuntimeClient(resourceID, supervisor)
	return supervisor, false, nil
}

// callRuntime executes fn against the Capsule supervisor, using the cached
// client when available. If a cached client fails with a transport error (for
// example after a container restart or host-port change), it invalidates the
// cache, re-inspects the container, and retries once when retryable is true.
func (p *Provider) callRuntime(
	ctx context.Context,
	resourceID string,
	retryable bool,
	fn func(*capsuleproto.Client) error,
) error {
	supervisor, cached, err := p.runtimeClientChecked(ctx, resourceID)
	if err != nil {
		return err
	}
	err = fn(supervisor)
	if err == nil {
		return nil
	}
	if cached && isTransportError(ctx, err) {
		p.invalidateRuntimeClient(resourceID)
		fresh, _, refreshErr := p.runtimeClientChecked(ctx, resourceID)
		if refreshErr != nil {
			return refreshErr
		}
		if retryable {
			return mapRuntimeError(fn(fresh))
		}
	}
	return mapRuntimeError(err)
}

func (p *Provider) attachRuntime(
	ctx context.Context,
	resourceID string,
	dial func(*capsuleproto.Client) (*websocket.Conn, error),
) (*websocket.Conn, error) {
	supervisor, cached, err := p.runtimeClientChecked(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	connection, err := dial(supervisor)
	if err == nil {
		return connection, nil
	}
	if cached && isTransportError(ctx, err) {
		p.invalidateRuntimeClient(resourceID)
		fresh, _, refreshErr := p.runtimeClientChecked(ctx, resourceID)
		if refreshErr != nil {
			return nil, refreshErr
		}
		connection, err = dial(fresh)
		if err == nil {
			return connection, nil
		}
	}
	return nil, mapRuntimeError(err)
}

func isTransportError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return false
	}
	var protocolError *capsuleproto.Error
	if errors.As(err, &protocolError) {
		// An HTTP 401 from a cached loopback client can happen after a
		// container restart if another container reused the old host port.
		return protocolError.Status == http.StatusUnauthorized
	}
	return true
}

func runtimeRun(value capsuleproto.RunStatusResponse) ports.RuntimeRun {
	result := ports.RuntimeRun{
		Failure: value.Failure, Cursor: value.Cursor, PTY: value.PTY,
	}
	switch value.State {
	case capsuleproto.RunStarting:
		result.State = domain.RunStarting
	case capsuleproto.RunRunning:
		result.State = domain.RunRunning
	case capsuleproto.RunSucceeded:
		result.State = domain.RunSucceeded
	case capsuleproto.RunFailed:
		result.State = domain.RunFailed
	case capsuleproto.RunCancelled:
		result.State = domain.RunCancelled
	default:
		result.State = domain.RunFailed
		result.Failure = "Capsule runtime returned an unknown Run state"
	}
	if value.ExitCode != nil {
		result.ExitStatus, result.HasExit = *value.ExitCode, true
	}
	return result
}

func structuredRuntimeRun(value capsuleproto.StructuredStatusResponse) ports.RuntimeRun {
	result := runtimeRun(value.RunStatusResponse)
	result.Structured = true
	result.Negotiated = value.Capabilities != nil
	result.Models = value.Capabilities != nil && value.Capabilities.Models
	result.Effort = result.Models && value.Capabilities.Effort
	result.Notes = value.Capabilities != nil && value.Capabilities.Notes
	return result
}

func mapRuntimeError(err error) error {
	if err == nil {
		return nil
	}
	var protocolError *capsuleproto.Error
	if errors.As(err, &protocolError) {
		if mapped := domain.MapCapsuleProtocolError(protocolError.Status, protocolError.Code); mapped != nil {
			return fmt.Errorf("%w: %w", mapped, protocolError)
		}
	}
	return err
}

type attachment struct {
	connection *websocket.Conn
}

func (a *attachment) Read(ctx context.Context) (bool, []byte, error) {
	messageType, value, err := a.connection.Read(ctx)
	return messageType == websocket.MessageBinary, value, err
}

func (a *attachment) Write(ctx context.Context, binary bool, value []byte) error {
	messageType := websocket.MessageText
	if binary {
		messageType = websocket.MessageBinary
	}
	return a.connection.Write(ctx, messageType, value)
}

func (a *attachment) Close() error {
	return a.connection.Close(websocket.StatusNormalClosure, "")
}

// pushRequest converts a provider push request. wipe clears the copied
// credential or capability once the request is sent.
func pushRequest(request ports.DeliveryPushRequest) (capsuleproto.DeliveryPushRequest, func()) {
	push := capsuleproto.DeliveryPushRequest{
		SourceCommit: request.SourceCommit, DestinationRef: request.DestinationRef,
		ExpectedOldRef: request.ExpectedOldRef,
	}
	if request.Gateway != nil {
		push.Gateway = &capsuleproto.GitGatewayPush{
			URL: request.Gateway.URL, CA: request.Gateway.CA,
			Username: request.Gateway.Username, Capability: request.Gateway.Capability,
		}
		return push, func() { push.Gateway.Capability = "" }
	}
	push.GitCredential = &capsuleproto.GitHTTPSCredential{
		Username: request.GitCredential.Username, Password: request.GitCredential.Password,
	}
	return push, func() { push.GitCredential.Username, push.GitCredential.Password = "", "" }
}
