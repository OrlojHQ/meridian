package tui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/pkg/client"
)

// API is the narrow transport boundary used by the dashboard model.
type API interface {
	Snapshot(context.Context, Selection) (Snapshot, error)
	Execute(context.Context, ActionRequest) (ActionResult, error)
}

// A zero Selection requests only the content-free overview. Previous is the
// last selected row, never a cache of other Capsules' decrypted history.
type Selection struct {
	CapsuleID   string
	ThreadID    string
	ShowDeleted bool
	Previous    *CapsuleDetail
}

type Snapshot struct {
	Projects      []client.Project
	Capsules      []CapsuleDetail
	HarnessImages []client.HarnessImage
	LoadedAt      time.Time
}

// An absent mode list (older daemon or custom pack) is not a refusal.
// Use the same catalog identity rules as the Station for pinned releases.
func (s Snapshot) threadOnly(image client.HarnessImage) bool {
	if image.InteractionModes != nil {
		return !slices.Contains(image.InteractionModes, client.HarnessImageInteractionModesItemNative)
	}
	for _, pack := range s.HarnessImages {
		if pack.Name != image.Name || pack.InteractionModes == nil {
			continue
		}
		if _, ok := domain.CatalogPack([]domain.HarnessPack{{HarnessImage: domain.HarnessImage{Name: pack.Name, ImageReference: pack.ImageReference}}},
			domain.HarnessImage{Name: image.Name, ImageReference: image.ImageReference}); ok {
			return !slices.Contains(pack.InteractionModes, client.HarnessImageInteractionModesItemNative)
		}
	}
	return false
}

type CapsuleDetail struct {
	Project         client.Project
	Capsule         client.Capsule
	Profiles        []client.HarnessProfile
	Threads         []ThreadDetail
	Runs            []client.Run
	Events          []client.RunEvent
	EventError      string
	Moments         []client.Moment
	Timeline        *client.TimelineView
	Attention       string
	PrimaryThreadID string
	SubagentReport  string
	ChildRollup     client.OptChildRollup

	summaryOnly bool
	board       *boardRevision
}

// Preserve the board's revision separately: the primary Thread's current
// Run need not be the newest Run in the selected Capsule's full list.
type boardRevision struct {
	run    client.OptRun
	thread client.OptThread
}

// ThreadDetail keeps decrypted transcript content at the generated API
// boundary. It never exposes persistence or provider internals to the model.
type ThreadDetail struct {
	Thread          client.Thread
	Blocks          []client.ThreadBlock
	Cursor          int64
	More            bool
	Truncated       bool
	Gap             *client.ThreadAdapterEvent
	TranscriptCode  string
	TranscriptError string
	summaryOnly     bool
}

func (d CapsuleDetail) LatestRun() *client.Run {
	if len(d.Runs) == 0 {
		return nil
	}
	return &d.Runs[0]
}

func (d CapsuleDetail) ActiveRun() *client.Run {
	for index := range d.Runs {
		switch d.Runs[index].State {
		case client.RunStateQueued, client.RunStateStarting, client.RunStateRunning, client.RunStateCancelling:
			return &d.Runs[index]
		}
	}
	return nil
}

func (d CapsuleDetail) RunningRun() *client.Run {
	for index := range d.Runs {
		if d.Runs[index].State == client.RunStateRunning {
			return &d.Runs[index]
		}
	}
	return nil
}

func (d CapsuleDetail) LatestMoment() *client.Moment {
	if len(d.Moments) == 0 {
		return nil
	}
	return &d.Moments[0]
}

type Action string

const (
	ActionCreate   Action = "create"
	ActionPause    Action = "pause"
	ActionRetry    Action = "retry"
	ActionResume   Action = "resume"
	ActionDiff     Action = "diff"
	ActionMoment   Action = "moment"
	ActionShard    Action = "shard"
	ActionRewind   Action = "rewind"
	ActionSeal     Action = "seal"
	ActionDelete   Action = "delete"
	ActionRunStart Action = "run-start"

	ActionThreadCreate          Action = "thread-create"
	ActionThreadStart           Action = "thread-start"
	ActionThreadResume          Action = "thread-resume"
	ActionThreadSend            Action = "thread-send"
	ActionThreadRespond         Action = "thread-respond"
	ActionThreadCancel          Action = "thread-cancel"
	ActionThreadArchive         Action = "thread-archive"
	ActionThreadDelete          Action = "thread-delete"
	ActionProjectThreadSpawn    Action = "project-thread-spawn"
	ActionProjectCreate         Action = "project-create"
	ActionProjectApplyHarnesses Action = "project-apply-harnesses"
	ActionProjectDelete         Action = "project-delete"
)

type ActionRequest struct {
	Action          Action
	ProjectID       string
	CapsuleID       string
	Name            string
	MomentID        string
	ResourceVersion int64
	ThreadID        string
	Harness         string
	Content         string
	ResponseTo      string
	Choice          string
	Input           string
	Start           bool
	RepositoryURL   string
	Image           string
	HarnessImages   []string
}

type ActionResult struct {
	Message   string
	Content   string
	ThreadID  string
	RunID     string
	CapsuleID string
	ProjectID string
}

type generatedAPI struct {
	client *client.Client
}

func NewAPI(server string, security client.SecuritySource) (API, error) {
	value, err := client.NewClient(server, security)
	if err != nil {
		return nil, err
	}
	return &generatedAPI{client: value}, nil
}

func (a *generatedAPI) Snapshot(ctx context.Context, selection Selection) (Snapshot, error) {
	var (
		projects      []client.Project
		projectsErr   error
		harnessImages []client.HarnessImage
		initWG        sync.WaitGroup
	)
	initWG.Add(2)
	go func() {
		defer initWG.Done()
		projects, projectsErr = a.projects(ctx)
	}()
	go func() {
		defer initWG.Done()
		if capabilities, err := a.client.GetCapabilities(ctx); err == nil {
			if body, ok := capabilities.(*client.Capabilities); ok {
				harnessImages = body.HarnessImages
			}
		}
	}()
	initWG.Wait()
	if projectsErr != nil {
		return Snapshot{}, projectsErr
	}
	result := Snapshot{
		Projects:      projects,
		HarnessImages: harnessImages,
		LoadedAt:      time.Now(),
	}
	if len(projects) == 0 {
		return result, nil
	}
	// The board excludes deleted Capsules. Use the canonical lists when
	// showing them, or if an older daemon has no (complete) board.
	board, complete := a.board(ctx)
	count := 0
	for _, items := range board {
		count += len(items)
	}
	result.Capsules = make([]CapsuleDetail, 0, count)
	for _, project := range projects {
		items := board[project.ID]
		if !complete || selection.ShowDeleted {
			capsules, err := a.capsules(ctx, project)
			if err != nil {
				return Snapshot{}, err
			}
			for _, capsule := range capsules {
				result.Capsules = append(result.Capsules, summaryRow(project, capsule, items[capsule.ID]))
			}
			continue
		}
		// Keep launcher order stable when activity changes the board order.
		start := len(result.Capsules)
		for _, item := range items {
			result.Capsules = append(result.Capsules, summaryRow(project, item.Capsule, item))
		}
		rows := result.Capsules[start:]
		sort.Slice(rows, func(i, j int) bool {
			left, right := rows[i].Capsule, rows[j].Capsule
			if left.CreatedAt.Equal(right.CreatedAt) {
				return left.ID < right.ID
			}
			return left.CreatedAt.Before(right.CreatedAt)
		})
	}
	for i := range result.Capsules {
		row := &result.Capsules[i]
		if row.Capsule.ID != selection.CapsuleID {
			continue
		}
		if item := board[row.Project.ID][row.Capsule.ID]; item != nil {
			row.board = &boardRevision{run: item.CurrentRun, thread: item.Thread}
		}
		detail, err := a.detail(ctx, *row, selection)
		if err != nil {
			return Snapshot{}, fmt.Errorf("load Capsule %q: %w", safeInline(row.Capsule.Name), err)
		}
		result.Capsules[i] = detail
		break
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	return result, nil
}

func summaryRow(project client.Project, capsule client.Capsule, item *client.BoardItem) CapsuleDetail {
	row := CapsuleDetail{Project: project, Capsule: capsule, summaryOnly: true}
	if item != nil {
		row.Attention = string(item.NeedsYou.Or(""))
		row.ChildRollup = item.ChildRollup
		if link, ok := item.Link.Get(); ok {
			row.SubagentReport = string(link.LastReportStatus.Or(""))
			if link.ArchivedAt.Set {
				row.SubagentReport = "archived"
			}
		}
		if run, ok := item.CurrentRun.Get(); ok {
			row.Runs = []client.Run{run}
		}
		if th, ok := item.Thread.Get(); ok {
			row.PrimaryThreadID = th.ID
			row.Threads = []ThreadDetail{{Thread: th, summaryOnly: true}}
		}
	}
	return row
}

func (a *generatedAPI) board(ctx context.Context) (map[string]map[string]*client.BoardItem, bool) {
	rows := make(map[string]map[string]*client.BoardItem)
	params := client.GetBoardParams{Expand: client.NewOptGetBoardExpand(client.GetBoardExpandAll)}
	for range 100 {
		response, err := a.client.GetBoard(ctx, params)
		page, ok := response.(*client.BoardPage)
		if err != nil || !ok {
			return rows, false
		}
		for i := range page.Items {
			item := &page.Items[i]
			c := item.Capsule
			if rows[c.ProjectId] == nil {
				rows[c.ProjectId] = make(map[string]*client.BoardItem)
			}
			rows[c.ProjectId][c.ID] = item
		}
		next, _ := page.NextCursor.Get()
		if next == "" {
			return rows, !page.Truncated
		}
		if params.Cursor == page.NextCursor {
			return rows, false
		}
		params.Cursor = page.NextCursor
	}
	return rows, false
}

func (a *generatedAPI) projects(ctx context.Context) ([]client.Project, error) {
	var output []client.Project
	var cursor string
	for pageNumber := 0; pageNumber < 100; pageNumber++ {
		params := client.ListProjectsParams{Limit: client.NewOptInt(100)}
		if cursor != "" {
			params.Cursor = client.NewOptString(cursor)
		}
		response, err := a.client.ListProjects(ctx, params)
		if err != nil {
			return nil, transportError(err)
		}
		page, ok := response.(*client.ProjectPage)
		if !ok {
			return nil, responseError(response)
		}
		output = append(output, page.Items...)
		next, more := page.NextCursor.Get()
		if !more || next == "" {
			return output, nil
		}
		cursor = next
	}
	return nil, errors.New("project pagination limit exceeded")
}

func (a *generatedAPI) capsules(ctx context.Context, project client.Project) ([]client.Capsule, error) {
	var output []client.Capsule
	var cursor string
	for pageNumber := 0; pageNumber < 100; pageNumber++ {
		params := client.ListCapsulesParams{ProjectId: project.ID, Limit: client.NewOptInt(100)}
		if cursor != "" {
			params.Cursor = client.NewOptString(cursor)
		}
		response, err := a.client.ListCapsules(ctx, params)
		if err != nil {
			return nil, transportError(err)
		}
		page, ok := response.(*client.CapsulePage)
		if !ok {
			return nil, responseError(response)
		}
		output = append(output, page.Items...)
		next, more := page.NextCursor.Get()
		if !more || next == "" {
			return output, nil
		}
		cursor = next
	}
	return nil, errors.New("Capsule pagination limit exceeded")
}

func (a *generatedAPI) detail(
	ctx context.Context,
	detail CapsuleDetail,
	selection Selection,
) (CapsuleDetail, error) {
	c := detail.Capsule
	detail.summaryOnly = false
	prev := selection.Previous
	if prev == nil || prev.summaryOnly || prev.Capsule.ID != c.ID || prev.Capsule.ProjectId != c.ProjectId {
		prev = &CapsuleDetail{}
	}
	sameCapsule := prev.Capsule.ID == c.ID && prev.Capsule.ResourceVersion == c.ResourceVersion &&
		prev.Capsule.State == c.State && prev.Capsule.TimelineId == c.TimelineId
	if sameCapsule {
		detail.Moments, detail.Timeline, detail.Profiles = prev.Moments, prev.Timeline, prev.Profiles
	} else if err := a.loadCapsuleDetails(ctx, &detail); err != nil {
		return detail, err
	}
	sameRun := sameCapsule && detail.board != nil && prev.board != nil && detail.board.run == prev.board.run
	if sameRun {
		detail.Runs = prev.Runs
	} else {
		runs, err := a.runs(ctx, c.ID)
		if err != nil {
			return detail, fmt.Errorf("load Runs: %w", err)
		}
		detail.Runs = runs
	}
	if latest := detail.LatestRun(); latest != nil {
		if old := prev.LatestRun(); old != nil && *old == *latest && prev.EventError == "" {
			detail.Events = prev.Events
		} else if events, err := a.events(ctx, latest.ID); err != nil {
			detail.EventError = err.Error()
		} else {
			detail.Events = events
		}
	}

	// A non-primary Thread can change (including crypto-shredding) without
	// affecting the board. Revalidate its metadata before reusing blocks.
	if sameRun && detail.board.thread == prev.board.thread &&
		(selection.ThreadID == "" || selection.ThreadID == detail.board.thread.Value.ID) {
		detail.Threads = make([]ThreadDetail, len(prev.Threads))
		for i, old := range prev.Threads {
			detail.Threads[i] = ThreadDetail{Thread: old.Thread, summaryOnly: true}
		}
	} else {
		threads, err := a.threads(ctx, c.ID)
		if err != nil {
			return detail, fmt.Errorf("load Threads: %w", err)
		}
		detail.Threads = threads
	}
	for i := range detail.Threads {
		th := &detail.Threads[i]
		if th.Thread.ID != selection.ThreadID || th.Thread.State == client.ThreadStateDeleted {
			continue
		}
		for _, old := range prev.Threads {
			if !old.summaryOnly && old.TranscriptError == "" && old.Thread == th.Thread {
				*th = old
				return detail, nil
			}
		}
		th.summaryOnly = false
		a.loadThreadBlocks(ctx, th)
		break
	}
	return detail, nil
}

func (a *generatedAPI) loadCapsuleDetails(ctx context.Context, detail *CapsuleDetail) error {
	capsule := detail.Capsule
	moments, err := a.moments(ctx, capsule.ID)
	if err != nil {
		return fmt.Errorf("load Moments: %w", err)
	}
	detail.Moments = moments
	timelineResponse, err := a.client.GetTimeline(ctx, client.GetTimelineParams{
		TimelineId: capsule.TimelineId,
	})
	if err != nil {
		return fmt.Errorf("load Timeline: %w", transportError(err))
	}
	timeline, ok := timelineResponse.(*client.TimelineView)
	if !ok {
		return responseError(timelineResponse)
	}
	detail.Timeline = timeline
	// Only Ready Capsules have a live runtime resource to discover harness profiles from.
	if capsule.State == client.CapsuleStateReady {
		profileResponse, err := a.client.ListHarnessProfiles(
			ctx, client.ListHarnessProfilesParams{CapsuleId: capsule.ID},
		)
		if err != nil {
			return fmt.Errorf("load harness profiles: %w", transportError(err))
		}
		profiles, ok := profileResponse.(*client.HarnessProfilePage)
		if !ok {
			if _, unsupported := profileResponse.(*client.ListHarnessProfilesUnprocessableEntity); !unsupported {
				return responseError(profileResponse)
			}
		} else {
			detail.Profiles = profiles.Items
		}
	}
	return nil
}

func (a *generatedAPI) threads(ctx context.Context, capsuleID string) ([]ThreadDetail, error) {
	var output []ThreadDetail
	var cursor string
	for pageNumber := 0; pageNumber < 100; pageNumber++ {
		params := client.ListThreadsParams{CapsuleId: capsuleID, Limit: client.NewOptInt(100)}
		if cursor != "" {
			params.Cursor = client.NewOptString(cursor)
		}
		response, err := a.client.ListThreads(ctx, params)
		if err != nil {
			return nil, transportError(err)
		}
		page, ok := response.(*client.ThreadPage)
		if !ok {
			return nil, responseError(response)
		}
		for index := range page.Items {
			output = append(output, ThreadDetail{Thread: page.Items[index], summaryOnly: true})
		}
		next, more := page.NextCursor.Get()
		if !more || next == "" {
			sort.Slice(output, func(left, right int) bool {
				if output[left].Thread.UpdatedAt.Equal(output[right].Thread.UpdatedAt) {
					return output[left].Thread.ID > output[right].Thread.ID
				}
				return output[left].Thread.UpdatedAt.After(output[right].Thread.UpdatedAt)
			})
			return output, nil
		}
		cursor = next
	}
	return nil, errors.New("Thread pagination limit exceeded")
}

func (a *generatedAPI) loadThreadBlocks(ctx context.Context, detail *ThreadDetail) {
	const maxTranscript = 400
	response, err := a.client.ListThreadBlocks(ctx, client.ListThreadBlocksParams{
		ThreadId: detail.Thread.ID,
		Tail:     client.NewOptBool(true),
		Limit:    client.NewOptInt(maxTranscript),
	})
	if err != nil {
		detail.TranscriptCode = "transport"
		detail.TranscriptError = transportError(err).Error()
		return
	}
	switch value := response.(type) {
	case *client.ThreadBlockPage:
		detail.Blocks = value.Items
		if len(detail.Blocks) > maxTranscript {
			detail.Blocks = detail.Blocks[len(detail.Blocks)-maxTranscript:]
			detail.Truncated = true
		}
		detail.Cursor = value.NextCursor
		detail.More = value.More
		if value.More {
			detail.Truncated = true
		}
		if gap, ok := value.Gap.Get(); ok {
			detail.Gap = &gap
		}
	case *client.ListThreadBlocksLocked:
		detail.TranscriptCode = "transcript_locked"
		detail.TranscriptError = "Transcript key is missing or does not match"
	case *client.ListThreadBlocksConflict:
		detail.TranscriptCode = "transcript_corrupt"
		detail.TranscriptError = "Encrypted transcript is corrupt"
	default:
		detail.TranscriptCode = "read_error"
		detail.TranscriptError = responseError(response).Error()
	}
}

func (a *generatedAPI) runs(ctx context.Context, capsuleID string) ([]client.Run, error) {
	var output []client.Run
	var cursor string
	for pageNumber := 0; pageNumber < 100; pageNumber++ {
		params := client.ListRunsParams{CapsuleId: capsuleID, Limit: client.NewOptInt(100)}
		if cursor != "" {
			params.Cursor = client.NewOptString(cursor)
		}
		response, err := a.client.ListRuns(ctx, params)
		if err != nil {
			return nil, transportError(err)
		}
		page, ok := response.(*client.RunPage)
		if !ok {
			return nil, responseError(response)
		}
		output = append(output, page.Items...)
		next, more := page.NextCursor.Get()
		if !more || next == "" {
			sort.Slice(output, func(left, right int) bool {
				if output[left].CreatedAt.Equal(output[right].CreatedAt) {
					return output[left].ID > output[right].ID
				}
				return output[left].CreatedAt.After(output[right].CreatedAt)
			})
			return output, nil
		}
		cursor = next
	}
	return nil, errors.New("Run pagination limit exceeded")
}

func (a *generatedAPI) events(ctx context.Context, runID string) ([]client.RunEvent, error) {
	const limit = 8
	response, err := a.client.ListRunEvents(ctx, client.ListRunEventsParams{
		RunId: runID, Tail: client.NewOptBool(true), Limit: client.NewOptInt(limit),
	})
	if err != nil {
		return nil, transportError(err)
	}
	page, ok := response.(*client.RunEventPage)
	if !ok {
		return nil, responseError(response)
	}
	// More on a tail page means *older* events. Never replay the Run here.
	if len(page.Items) > limit {
		return append([]client.RunEvent(nil), page.Items[len(page.Items)-limit:]...), nil
	}
	return page.Items, nil
}

func (a *generatedAPI) moments(ctx context.Context, capsuleID string) ([]client.Moment, error) {
	var output []client.Moment
	var cursor string
	for pageNumber := 0; pageNumber < 100; pageNumber++ {
		params := client.ListMomentsParams{CapsuleId: capsuleID, Limit: client.NewOptInt(100)}
		if cursor != "" {
			params.Cursor = client.NewOptString(cursor)
		}
		response, err := a.client.ListMoments(ctx, params)
		if err != nil {
			return nil, transportError(err)
		}
		page, ok := response.(*client.MomentPage)
		if !ok {
			return nil, responseError(response)
		}
		output = append(output, page.Items...)
		next, more := page.NextCursor.Get()
		if !more || next == "" {
			sort.Slice(output, func(left, right int) bool {
				if output[left].CreatedAt.Equal(output[right].CreatedAt) {
					return output[left].ID > output[right].ID
				}
				return output[left].CreatedAt.After(output[right].CreatedAt)
			})
			return output, nil
		}
		cursor = next
	}
	return nil, errors.New("Moment pagination limit exceeded")
}

func (a *generatedAPI) Execute(ctx context.Context, request ActionRequest) (ActionResult, error) {
	key, err := replayKey()
	if err != nil {
		return ActionResult{}, err
	}
	switch request.Action {
	case ActionProjectCreate:
		input := &client.CreateProjectRequest{Name: request.Name}
		if request.RepositoryURL != "" {
			input.RepositoryUrl = client.NewOptString(request.RepositoryURL)
		}
		if request.Image != "" {
			input.ImageReference = client.NewOptString(request.Image)
		}
		if len(request.HarnessImages) > 0 {
			input.HarnessImages = make([]client.HarnessImage, 0, len(request.HarnessImages))
			for _, spec := range request.HarnessImages {
				item, err := domain.ParseHarnessImageSpec(spec)
				if err != nil {
					return ActionResult{}, err
				}
				input.HarnessImages = append(input.HarnessImages, client.HarnessImage{
					Name: item.Name, ImageReference: item.ImageReference,
				})
			}
		}
		response, err := a.client.CreateProject(
			ctx, input, client.CreateProjectParams{IdempotencyKey: key},
		)
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		created, ok := response.(*client.ProjectHeaders)
		if !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{Message: "Project created", ProjectID: created.Response.ID}, nil
	case ActionProjectApplyHarnesses:
		if request.ProjectID == "" {
			return ActionResult{}, errors.New("Project ID is required")
		}
		images := make([]client.HarnessImage, 0, len(request.HarnessImages))
		for _, spec := range request.HarnessImages {
			item, err := domain.ParseHarnessImageSpec(spec)
			if err != nil {
				return ActionResult{}, err
			}
			images = append(images, client.HarnessImage{
				Name: item.Name, ImageReference: item.ImageReference,
			})
		}
		response, err := a.client.PatchProject(
			ctx,
			&client.PatchProjectRequest{
				ExpectedResourceVersion: request.ResourceVersion,
				HarnessImages:           images,
			},
			client.PatchProjectParams{ProjectId: request.ProjectID},
		)
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		updated, ok := response.(*client.ProjectHeaders)
		if !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{Message: "Project harnesses updated", ProjectID: updated.Response.ID}, nil
	case ActionCreate:
		input := &client.CreateCapsuleRequest{Name: request.Name}
		if request.Harness != "" {
			input.Harness = client.NewOptString(request.Harness)
		}
		response, err := a.client.CreateCapsule(
			ctx,
			input,
			client.CreateCapsuleParams{ProjectId: request.ProjectID, IdempotencyKey: key},
		)
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		created, ok := response.(*client.CapsuleHeaders)
		if !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{Message: "Capsule creation requested", CapsuleID: created.Response.ID}, nil
	case ActionRunStart:
		response, err := a.client.StartRun(
			ctx,
			&client.StartRunRequest{Harness: request.Harness, Prompt: ""},
			client.StartRunParams{CapsuleId: request.CapsuleID, IdempotencyKey: key},
		)
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		started, ok := response.(*client.RunHeaders)
		if !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{
			Message: "Native harness starting", RunID: started.Response.ID,
			CapsuleID: request.CapsuleID,
		}, nil
	case ActionPause, ActionResume, ActionRetry, ActionDelete:
		input := &client.LifecycleMutationRequest{ExpectedResourceVersion: request.ResourceVersion}
		var response any
		if request.Action == ActionPause {
			response, err = a.client.PauseCapsule(
				ctx, input, client.PauseCapsuleParams{CapsuleId: request.CapsuleID, IdempotencyKey: key},
			)
		} else if request.Action == ActionRetry {
			response, err = a.client.RetryCapsule(
				ctx, input, client.RetryCapsuleParams{CapsuleId: request.CapsuleID, IdempotencyKey: key},
			)
		} else if request.Action == ActionResume {
			response, err = a.client.ResumeCapsule(
				ctx, input, client.ResumeCapsuleParams{CapsuleId: request.CapsuleID, IdempotencyKey: key},
			)
		} else {
			response, err = a.client.DeleteCapsule(
				ctx, input, client.DeleteCapsuleParams{CapsuleId: request.CapsuleID, IdempotencyKey: key},
			)
		}
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		if _, ok := response.(*client.CapsuleAcceptedHeaders); !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{Message: string(request.Action) + " requested"}, nil
	case ActionDiff:
		response, err := a.client.GetCapsuleGitDiff(
			ctx, client.GetCapsuleGitDiffParams{CapsuleId: request.CapsuleID},
		)
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		diff, ok := response.(*client.GitResult)
		if !ok {
			return ActionResult{}, responseError(response)
		}
		message := "Git diff"
		if diff.Truncated {
			message += " (truncated)"
		}
		return ActionResult{Message: message, Content: diff.Content}, nil
	case ActionMoment:
		response, err := a.client.CaptureMoment(
			ctx,
			&client.CaptureMomentRequest{
				Name: request.Name, ExpectedResourceVersion: request.ResourceVersion,
			},
			client.CaptureMomentParams{CapsuleId: request.CapsuleID, IdempotencyKey: key},
		)
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		if _, ok := response.(*client.Moment); !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{Message: "Moment captured"}, nil
	case ActionShard:
		response, err := a.client.CreateShard(
			ctx,
			&client.CreateDescendantRequest{Name: request.Name},
			client.CreateShardParams{MomentId: request.MomentID, IdempotencyKey: key},
		)
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		if _, ok := response.(*client.DescendantResult); !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{Message: "Shard creation requested"}, nil
	case ActionRewind:
		response, err := a.client.RewindCapsule(
			ctx,
			&client.RewindRequest{MomentId: request.MomentID, Name: request.Name},
			client.RewindCapsuleParams{CapsuleId: request.CapsuleID, IdempotencyKey: key},
		)
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		if _, ok := response.(*client.DescendantResult); !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{Message: "Rewind descendant requested"}, nil
	case ActionSeal:
		response, err := a.client.SealCapsule(
			ctx,
			&client.LifecycleMutationRequest{ExpectedResourceVersion: request.ResourceVersion},
			client.SealCapsuleParams{CapsuleId: request.CapsuleID, IdempotencyKey: key},
		)
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		if _, ok := response.(*client.SealResult); !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{Message: "Capsule sealed"}, nil
	case ActionThreadCreate:
		input := &client.CreateThreadRequest{
			Harness: request.Harness,
			Start:   client.NewOptBool(request.Start),
		}
		if request.Content != "" {
			input.FirstMessage = client.NewOptString(request.Content)
		}
		response, err := a.client.CreateThread(ctx, input, client.CreateThreadParams{
			CapsuleId: request.CapsuleID, IdempotencyKey: key,
		})
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		success, ok := response.(*client.ThreadMutationResultHeaders)
		if !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{
			Message: "Thread created", ThreadID: success.Response.Thread.ID,
		}, nil
	case ActionProjectThreadSpawn:
		input := &client.CreateProjectThreadRequest{Harness: request.Harness}
		if request.Content != "" {
			input.Prompt = client.NewOptString(request.Content)
		}
		if request.Name != "" {
			input.Name = client.NewOptString(request.Name)
		}
		response, err := a.client.CreateProjectThread(
			ctx, input, client.CreateProjectThreadParams{
				ProjectId: request.ProjectID, IdempotencyKey: key,
			},
		)
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		success, ok := response.(*client.ProjectThreadIntentHeaders)
		if !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{
			Message:   "Project Thread provisioning requested",
			ThreadID:  success.Response.ThreadId,
			CapsuleID: success.Response.CapsuleId,
		}, nil
	case ActionThreadStart, ActionThreadResume, ActionThreadCancel:
		input := &client.LifecycleMutationRequest{ExpectedResourceVersion: request.ResourceVersion}
		var response any
		if request.Action == ActionThreadStart {
			response, err = a.client.StartThread(ctx, input, client.StartThreadParams{
				ThreadId: request.ThreadID, IdempotencyKey: key,
			})
		} else if request.Action == ActionThreadResume {
			response, err = a.client.ResumeThread(ctx, input, client.ResumeThreadParams{
				ThreadId: request.ThreadID, IdempotencyKey: key,
			})
		} else {
			response, err = a.client.CancelThread(ctx, input, client.CancelThreadParams{
				ThreadId: request.ThreadID, IdempotencyKey: key,
			})
		}
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		success, ok := response.(*client.ThreadSessionMutationHeaders)
		if !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{
			Message:  string(request.Action) + " requested",
			ThreadID: success.Response.Thread.ID,
		}, nil
	case ActionThreadSend:
		response, err := a.client.SendThreadMessage(ctx, &client.SendThreadMessageRequest{
			ExpectedResourceVersion: request.ResourceVersion,
			Content:                 request.Content,
		}, client.SendThreadMessageParams{ThreadId: request.ThreadID, IdempotencyKey: key})
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		success, ok := response.(*client.ThreadSessionMutationHeaders)
		if !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{Message: "Message sent", ThreadID: success.Response.Thread.ID}, nil
	case ActionThreadRespond:
		input := &client.ThreadResponseRequest{
			ExpectedResourceVersion: request.ResourceVersion,
			ResponseTo:              request.ResponseTo,
		}
		if request.Choice != "" {
			input.Choice = client.NewOptString(request.Choice)
		} else {
			input.Input = client.NewOptString(request.Input)
		}
		response, err := a.client.RespondThread(ctx, input, client.RespondThreadParams{
			ThreadId: request.ThreadID, IdempotencyKey: key,
		})
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		success, ok := response.(*client.ThreadSessionMutationHeaders)
		if !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{Message: "Response sent", ThreadID: success.Response.Thread.ID}, nil
	case ActionThreadArchive, ActionThreadDelete:
		var response any
		if request.Action == ActionThreadArchive {
			response, err = a.client.ArchiveThread(
				ctx,
				&client.LifecycleMutationRequest{ExpectedResourceVersion: request.ResourceVersion},
				client.ArchiveThreadParams{ThreadId: request.ThreadID, IdempotencyKey: key},
			)
		} else {
			response, err = a.client.DeleteThread(
				ctx,
				&client.DeleteThreadRequest{
					ExpectedResourceVersion: request.ResourceVersion,
					Confirmation:            client.DeleteThreadRequestConfirmationCryptoShred,
				},
				client.DeleteThreadParams{ThreadId: request.ThreadID, IdempotencyKey: key},
			)
		}
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		success, ok := response.(*client.ThreadMutationHeaders)
		if !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{
			Message: string(request.Action) + " completed", ThreadID: success.Response.ID,
		}, nil
	case ActionProjectDelete:
		response, err := a.client.DeleteProject(
			ctx,
			&client.LifecycleMutationRequest{ExpectedResourceVersion: request.ResourceVersion},
			client.DeleteProjectParams{ProjectId: request.ProjectID, IdempotencyKey: key},
		)
		if err != nil {
			return ActionResult{}, transportError(err)
		}
		deleted, ok := response.(*client.ProjectHeaders)
		if !ok {
			return ActionResult{}, responseError(response)
		}
		return ActionResult{Message: "Project deletion requested", ProjectID: deleted.Response.ID}, nil
	default:
		return ActionResult{}, fmt.Errorf("unsupported dashboard action %q", request.Action)
	}
}

func replayKey() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate idempotency key: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}

func transportError(err error) error {
	var response *client.DefaultErrorStatusCode
	if errors.As(err, &response) {
		return fmt.Errorf("%s: %s", response.Response.Error.Code, response.Response.Error.Message)
	}
	return fmt.Errorf("API request failed: %w", err)
}

func responseError(response any) error {
	encoded, err := json.Marshal(response)
	if err == nil {
		var envelope client.ErrorEnvelope
		if json.Unmarshal(encoded, &envelope) == nil && envelope.Error.Code != "" {
			return fmt.Errorf("%s: %s", envelope.Error.Code, envelope.Error.Message)
		}
	}
	return fmt.Errorf("API returned unexpected %T", response)
}
