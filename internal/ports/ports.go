// Package ports defines the narrow boundaries used by the application layer.
package ports

import (
	"context"
	"errors"
	"github.com/OrlojHQ/meridian/internal/harnesssetup"
	"io"
	"net/http"
	"time"

	"github.com/OrlojHQ/meridian/internal/adapterproto"
	"github.com/OrlojHQ/meridian/internal/antigravityauth"
	"github.com/OrlojHQ/meridian/internal/coordproto"
	"github.com/OrlojHQ/meridian/internal/domain"
)

type Page struct {
	Offset int
	Limit  int
}

type Reader interface {
	ListBoardCapsules(context.Context, domain.UserID, domain.ProjectID, Page) ([]domain.Capsule, bool, error)
	BoardSummaries(context.Context, []domain.CapsuleID) (map[domain.CapsuleID]*BoardSummary, error)
	GetPreparationPolicy(context.Context, domain.ProjectID) (domain.PreparationPolicy, error)
	GetProjectThreadIntentByCapsule(context.Context, domain.CapsuleID) (domain.ProjectThreadIntent, error)
	GetPreparation(context.Context, domain.CapsuleID) (domain.Preparation, error)
	GetStartup(context.Context, domain.CapsuleID) (domain.StartupProgress, error)
	ProjectHarnessSetups(context.Context, domain.ProjectID) (map[string]string, error)
	ListProviderConnections(context.Context) ([]domain.ProviderConnection, error)
	GetProviderConnection(context.Context, string) (domain.ProviderConnection, error)
	// ProviderConnectionLive reports whether a Capsule that is starting,
	// ready, or paused belongs to a Project whose harness grant names this
	// connection.
	ProviderConnectionLive(context.Context, string) (bool, error)
	GetProjectProviderConnection(context.Context, domain.ProjectID, string) (string, error)
	ListHarnessSetups(context.Context) ([]domain.HarnessSetup, error)
	GetHarnessSetupRevision(context.Context, string) (domain.HarnessSetupRevision, error)
	ListHarnessSetupRevisions(context.Context, string) ([]domain.HarnessSetupRevision, error)
	GetPinnedHarnessSetup(context.Context, domain.CapsuleID, string) (string, error)
	ListPinnedHarnessSetups(context.Context, []domain.CapsuleID) (map[domain.CapsuleID][]domain.PinnedHarnessSetup, error)
	// GetUserProfile returns owner's workstation profile (ADR 0049). A user
	// who never saved one gets an empty profile with resource version zero.
	GetUserProfile(context.Context, domain.UserID) (domain.UserProfile, error)
	// GetHarnessSetupReport returns a revision's sealed import report, or
	// domain.ErrNotFound when it was saved without one.
	GetHarnessSetupReport(context.Context, string) (domain.HarnessSetupReport, error)
	// GetCapsuleProfilePin reports the profile identity a Capsule pinned;
	// false means the Capsule pinned none.
	GetCapsuleProfilePin(context.Context, domain.CapsuleID) (domain.CapsuleProfilePin, bool, error)
	GetProject(context.Context, domain.ProjectID) (domain.Project, error)
	// ListProjects lists owner's Projects; the empty owner lists every
	// owner's, for daemon-internal work.
	ListProjects(context.Context, domain.UserID, Page) ([]domain.Project, bool, error)
	ListProjectsInDeletion(context.Context) ([]domain.Project, error)
	ArtifactReferenced(context.Context, string) (bool, error)
	// Secret names are unique per owner (ADR 0046). The empty owner lists
	// every owner's secrets, for daemon-internal work; GetSecret always
	// needs the owner.
	GetSecret(context.Context, domain.UserID, string) (domain.Secret, error)
	ListSecrets(context.Context, domain.UserID, Page) ([]domain.Secret, bool, error)
	// GetGitHubConnection returns the owner's GitHub login, or
	// domain.ErrNotFound when they have not connected one (ADR 0051).
	GetGitHubConnection(context.Context, domain.UserID) (domain.GitHubConnection, error)
	// ListGitHubApps returns the Station's GitHub Apps, oldest first
	// (ADR 0061, ADR 0074). Each ciphertext is that App's sealed key.
	ListGitHubApps(context.Context) ([]domain.GitHubApp, error)
	// GetGitHubApp returns one stored App by row id, or domain.ErrNotFound.
	GetGitHubApp(context.Context, string) (domain.GitHubApp, error)
	// ListGitHubAppInstallations returns every App's installations.
	ListGitHubAppInstallations(context.Context) ([]domain.GitHubAppInstallation, error)
	// ListRepositoryAccessFailures returns owner's Capsules that are Failed
	// because a clone could not read the repository.
	ListRepositoryAccessFailures(context.Context, domain.UserID) ([]domain.Capsule, error)
	GetCapsule(context.Context, domain.CapsuleID) (domain.Capsule, error)
	ListCapsules(context.Context, domain.ProjectID, domain.CapsuleRole, Page) ([]domain.Capsule, bool, error)
	CountLiveCapsules(context.Context) (int, error)
	ListIdleCapsules(context.Context, time.Time, int) ([]domain.Capsule, error)
	ListRecoverableCapsules(context.Context) ([]domain.Capsule, error)
	GetRun(context.Context, domain.RunID) (domain.Run, error)
	ListRuns(context.Context, domain.CapsuleID, Page) ([]domain.Run, bool, error)
	LatestRun(context.Context, domain.CapsuleID) (domain.Run, error)
	ListRecoverableRuns(context.Context) ([]domain.Run, error)
	// ListLiveRefreshRuns is system-only. It selects up to limit started Runs
	// in Ready Capsules after (created_at, id), wrapping once, and optionally
	// returns just their recoverable Threads keyed by current Run.
	ListLiveRefreshRuns(ctx context.Context, after time.Time, afterID domain.RunID, limit int, withThreads bool) ([]domain.Run, map[domain.RunID]domain.Thread, error)
	ListRunEvents(context.Context, domain.RunID, int64, int) ([]domain.Event, bool, error)
	ListRunEventsTail(context.Context, domain.RunID, int) ([]domain.Event, bool, error)
	ListEvents(context.Context, string, string) ([]domain.Event, error)
	GetIdempotency(context.Context, domain.UserID, string, string) (IdempotencyRecord, error)
	GetTimeline(context.Context, domain.TimelineID) (domain.Timeline, error)
	ListTimelineAncestry(context.Context, domain.TimelineID) ([]domain.Timeline, error)
	GetMoment(context.Context, domain.MomentID) (domain.Moment, error)
	ListMoments(context.Context, domain.TimelineID, Page) ([]domain.Moment, bool, error)
	LatestMoment(context.Context, domain.TimelineID) (domain.Moment, error)
	GetSetupMomentCache(context.Context, domain.ProjectID, string) (domain.SetupMomentCache, error)
	HasValidSetupMomentCache(context.Context, domain.ProjectID, time.Time) (bool, error)
	HasActiveRun(context.Context, domain.CapsuleID) (bool, error)
	GetThread(context.Context, domain.ThreadID) (domain.Thread, error)
	GetThreadForRun(context.Context, domain.CapsuleID, domain.RunID) (domain.Thread, error)
	GetActiveThread(context.Context, domain.CapsuleID) (domain.Thread, error)
	ListThreads(context.Context, domain.CapsuleID, Page) ([]domain.Thread, bool, error)
	ListRecoverableThreads(context.Context) ([]domain.Thread, error)
	ListThreadMessages(context.Context, domain.ThreadID, int64, int) ([]domain.ThreadMessage, bool, error)
	ListThreadMessagesTail(context.Context, domain.ThreadID, int) ([]domain.ThreadMessage, bool, error)
	GetThreadMessage(context.Context, domain.ThreadID, domain.ThreadMessageID) (domain.ThreadMessage, error)
	ListThreadStatusMessagesDesc(context.Context, domain.ThreadID, int64, int) ([]domain.ThreadMessage, bool, error)
	GetThreadDelivery(context.Context, domain.ThreadMessageID) (domain.ThreadDelivery, error)
	FindUndeliveredUserMessage(context.Context, domain.ThreadID) (domain.ThreadMessage, error)
	// ListRunPrompts returns the user prompts delivered to a Run of the
	// Thread, in transcript order.
	ListRunPrompts(context.Context, domain.ThreadID, domain.RunID) ([]domain.ThreadMessageID, error)
	// HasPendingThreadDeliveries reports whether a delivery of the Thread's
	// messages is not yet acknowledged.
	HasPendingThreadDeliveries(context.Context, domain.ThreadID) (bool, error)
	// LatestThreadPromptSequence returns the sequence of the Thread's newest
	// user prompt, or 0 when it has none.
	LatestThreadPromptSequence(context.Context, domain.ThreadID) (int64, error)
	GetProjectThreadIntent(context.Context, domain.ProjectThreadIntentID) (domain.ProjectThreadIntent, error)
	GetProjectThreadIntentByKey(context.Context, domain.ProjectID, string) (domain.ProjectThreadIntent, error)
	ListProvisioningProjectThreadIntents(context.Context) ([]domain.ProjectThreadIntent, error)
	GetDelivery(context.Context, domain.DeliveryID) (domain.Delivery, error)
	GetDeliveryByIdempotency(context.Context, domain.CapsuleID, string) (domain.Delivery, error)
	ListDeliveries(context.Context, domain.CapsuleID, Page) ([]domain.Delivery, bool, error)
	ListRecoverableDeliveries(context.Context) ([]domain.Delivery, error)
	GetCoordinationGrant(context.Context, domain.CoordinationGrantID) (domain.CoordinationGrant, error)
	GetCoordinationGrantByRootThread(context.Context, domain.ThreadID) (domain.CoordinationGrant, error)
	GetCoordinationGrantByRootCapsule(context.Context, domain.CapsuleID) (domain.CoordinationGrant, error)
	ListActiveCoordinationGrants(ctx context.Context, stoppedSince time.Time) ([]domain.CoordinationGrant, error)
	GetThreadLink(context.Context, domain.ThreadLinkID) (domain.ThreadLink, error)
	GetThreadLinkByChildThread(context.Context, domain.ThreadID) (domain.ThreadLink, error)
	ListThreadLinksByParent(context.Context, domain.ThreadID) ([]domain.ThreadLink, error)
	ListThreadLinksByGrant(context.Context, domain.CoordinationGrantID) ([]domain.ThreadLink, error)
	CountThreadLinksByGrantSince(context.Context, domain.CoordinationGrantID, time.Time) (int, error)
	ListArchivableThreadLinks(context.Context, time.Time, int) ([]domain.ThreadLink, error)
	ListArchivedLiveThreadLinks(context.Context, int) ([]domain.ThreadLink, error)
	ListOrphanedSubagentLinks(context.Context, int) ([]domain.ThreadLink, error)
	GetCoordinationRequest(context.Context, domain.CapsuleID, string) (domain.CoordinationRequest, error)
	GetCoordinationRequestByID(context.Context, domain.CoordinationRequestID) (domain.CoordinationRequest, error)
	ListCoordinationRequests(context.Context, domain.CoordinationRequestState) ([]domain.CoordinationRequest, error)
	GetUser(context.Context, domain.UserID) (domain.User, error)
	GetInstallation(context.Context) (domain.Installation, error)
	GetUserByIdentity(ctx context.Context, issuer, subject string) (domain.User, error)
	GetUserSession(context.Context, string) (domain.UserSession, error)
	GetUserSessionByDigest(context.Context, [32]byte) (domain.UserSession, error)
	ListUserSessions(context.Context, domain.UserID) ([]domain.UserSession, error)
	ListUsers(context.Context) ([]domain.User, error)
	GetPersonalAccessToken(context.Context, string) (domain.PersonalAccessToken, error)
	GetPersonalAccessTokenByDigest(context.Context, [32]byte) (domain.PersonalAccessToken, error)
	ListPersonalAccessTokens(context.Context, domain.UserID) ([]domain.PersonalAccessToken, error)
	// ListAuditRecords lists records after a sequence, oldest first. A
	// non-empty user lists only that user's records; the empty user lists
	// every record.
	ListAuditRecords(ctx context.Context, user domain.UserID, after int64, limit int) ([]domain.AuditRecord, bool, error)
	GetProjectChecks(context.Context, domain.ProjectID) (domain.ProjectChecks, error)
	GetCheckControl(context.Context, domain.CapsuleID) (domain.CheckControl, error)
	GetCheckRun(context.Context, domain.CheckRunID) (domain.CheckRun, error)
	LatestCheckRun(context.Context, domain.CapsuleID) (domain.CheckRun, error)
	ActiveCheckRun(context.Context, domain.CapsuleID) (domain.CheckRun, error)
	ListCheckRuns(context.Context, domain.CapsuleID, Page) ([]domain.CheckRun, bool, error)
	ListCheckResults(context.Context, domain.CheckRunID) ([]domain.CheckResult, error)
	CountFailedCheckRuns(context.Context, domain.CapsuleID, int64) (int, error)
	ListDueCheckRuns(context.Context, time.Time, int) ([]domain.CheckRun, error)
	ListRunningCheckRuns(context.Context) ([]domain.CheckRun, error)
	ListReadyCheckedCapsules(context.Context, int) ([]domain.CapsuleID, error)
	CapsuleHasCheckGate(context.Context, domain.CapsuleID) (bool, error)
	LatestCheckRuns(context.Context, []domain.CapsuleID) (map[domain.CapsuleID]domain.CheckRun, error)
	LatestRemoteCI(context.Context, domain.CapsuleID) (domain.RemoteCIWatch, error)
	GetRemoteCI(context.Context, domain.RemoteCIWatchID) (domain.RemoteCIWatch, error)
	ListRemoteCIChecks(context.Context, domain.RemoteCIWatchID) ([]domain.RemoteCICheck, error)
	ListDueRemoteCI(context.Context, time.Time, int) ([]domain.RemoteCIWatch, error)
	CountRemoteCIFailures(context.Context, domain.CapsuleID, int64) (int, error)
	ListProcessedPRFeedback(context.Context, domain.CapsuleID, int64) (map[string]domain.PRFeedbackOutcome, error)
	// Routines (ADR 0057).
	GetRoutine(context.Context, domain.RoutineID) (domain.Routine, error)
	ListRoutines(context.Context, domain.ProjectID) ([]domain.Routine, error)
	ListOwnedRoutines(context.Context, domain.UserID) ([]domain.Routine, error)
	ListDueRoutines(context.Context, time.Time, int) ([]domain.Routine, error)
	GetRoutineFire(context.Context, domain.RoutineFireID) (domain.RoutineFire, error)
	GetRoutineFireAt(context.Context, domain.RoutineID, time.Time) (domain.RoutineFire, error)
	ListRoutineFires(context.Context, domain.RoutineID, Page) ([]domain.RoutineFire, bool, error)
	ListActiveRoutineFires(context.Context, int) ([]domain.RoutineFire, error)
	ActiveRoutineFire(context.Context, domain.RoutineID) (domain.RoutineFire, error)
	CountKeptRoutineCapsules(context.Context, domain.RoutineID) (int, error)
	RoutineFiresByCapsule(context.Context, []domain.CapsuleID) (map[domain.CapsuleID]domain.RoutineFire, error)
	// Working notes and Project notes (ADR 0060). A Project's scope has the
	// empty grant.
	GetNoteScope(context.Context, domain.ProjectID, domain.CoordinationGrantID) (domain.NoteScope, error)
	GetNoteScopeByID(context.Context, domain.NoteScopeID) (domain.NoteScope, error)
	ListOwnedNoteScopes(context.Context, domain.UserID) ([]domain.NoteScope, error)
	GetNote(context.Context, domain.NoteScopeID, string) (domain.Note, error)
	GetNoteByID(context.Context, domain.NoteID) (domain.Note, error)
	ListNotes(context.Context, domain.NoteScopeID) ([]domain.Note, error)
	GetNoteRevision(context.Context, domain.NoteID, int64) (domain.NoteRevision, error)
	ListNoteRevisions(context.Context, domain.NoteID, int) ([]domain.NoteRevision, error)
	ListScopeRevisionsSince(context.Context, domain.NoteScopeID, int64, int) ([]domain.NoteRevision, error)
	// CountNoteWrites counts a scope's agent revisions since a time: the
	// whole tree's, then one Capsule's.
	CountNoteWrites(context.Context, domain.NoteScopeID, domain.CapsuleID, time.Time) (int, int, error)
	GetNoteProposal(context.Context, domain.NoteProposalID) (domain.NoteProposal, error)
	GetNoteProposalByKey(context.Context, domain.CapsuleID, string) (domain.NoteProposal, error)
	ListNoteProposals(context.Context, domain.ProjectID, bool, int) ([]domain.NoteProposal, error)
	ListThreadNoteProposals(context.Context, domain.ThreadID, int) ([]domain.NoteProposal, error)
	ListExpiredNoteProposals(context.Context, time.Time, int) ([]domain.NoteProposal, error)
	GetThreadNotes(context.Context, domain.ThreadID) (domain.ThreadNotes, error)
	// Standing lead work queues (ADR 0071).
	GetWorkQueue(context.Context, domain.CoordinationGrantID) (domain.WorkQueue, error)
	GetWorkQueueItem(context.Context, domain.WorkQueueItemID) (domain.WorkQueueItem, error)
	ListWorkQueueItems(context.Context, domain.CoordinationGrantID) ([]domain.WorkQueueItem, error)
	GetWorkQueueItemByCapsule(context.Context, domain.CapsuleID) (domain.WorkQueueItem, error)
	GetWorkQueueItemByLink(context.Context, domain.ThreadLinkID) (domain.WorkQueueItem, error)
	CountWorkQueueLeadAddsSince(context.Context, domain.CoordinationGrantID, time.Time) (int, error)
	// MCP servers are owner-scoped (ADR 0075). The empty owner lists every
	// owner's servers, for daemon-internal work. GetMCPServer is by id.
	GetMCPServer(context.Context, domain.MCPServerID) (domain.MCPServer, error)
	GetMCPServerByName(context.Context, domain.UserID, string) (domain.MCPServer, error)
	ListMCPServers(context.Context, domain.UserID) ([]domain.MCPServer, error)
	ListProjectMCPServers(context.Context, domain.ProjectID) ([]domain.ProjectMCPServer, error)
	ListOwnerProjectMCPServers(context.Context, domain.UserID) ([]domain.ProjectMCPServer, error)
	ListCapsuleMCPServers(context.Context, domain.CapsuleID) ([]domain.CapsuleMCPServer, error)
	// Ephemeral companion services (ADR 0077).
	GetProjectService(context.Context, domain.ProjectServiceID) (domain.ProjectService, error)
	ListProjectServices(context.Context, domain.ProjectID) ([]domain.ProjectService, error)
	GetCapsuleService(context.Context, domain.CapsuleID, string) (domain.CapsuleService, error)
	ListCapsuleServices(context.Context, domain.CapsuleID) ([]domain.CapsuleService, error)
	// Ephemeral VM screen and proof-of-work media (ADR 0078).
	GetProjectScreenSettings(context.Context, domain.ProjectID) (domain.ProjectScreenSettings, error)
	GetCapsuleMediaArtifact(context.Context, domain.MediaArtifactID) (domain.CapsuleMediaArtifact, error)
	ListCapsuleMediaArtifacts(context.Context, domain.CapsuleID) ([]domain.CapsuleMediaArtifact, error)
}

type Transaction interface {
	PutPreparationPolicy(context.Context, domain.ProjectID, domain.PreparationPolicy) error
	PutPreparation(context.Context, domain.Preparation) error
	PutStartup(context.Context, domain.StartupProgress) error
	DeleteStartup(context.Context, domain.CapsuleID) error
	CollectDeletedHarnessSetups(context.Context) error
	SetProjectHarnessSetup(context.Context, domain.ProjectID, string, string) error
	PutProviderConnection(context.Context, domain.ProviderConnection) error
	// DeleteProviderConnection removes owner's revoked connection, its
	// project grants, and profile defaults that name it.
	DeleteProviderConnection(context.Context, string, domain.UserID) error
	GrantProviderConnection(context.Context, domain.ProjectID, string, string) error
	PutHarnessSetup(context.Context, domain.HarnessSetup) error
	InsertHarnessSetupRevision(context.Context, domain.HarnessSetupRevision) error
	ReplaceHarnessSetupRevisionEnvelope(context.Context, domain.HarnessSetupRevision) error
	PinHarnessSetup(context.Context, domain.CapsuleID, string, string) error
	// UnpinHarnessSetups removes every setup pin of a Capsule, before an
	// explicit profile update pins the current revisions.
	UnpinHarnessSetups(context.Context, domain.CapsuleID) error
	// PutUserProfile writes owner's profile and replaces its default
	// connections. expected is the stored resource version, zero to create;
	// a mismatch is domain.ErrConflict.
	PutUserProfile(context.Context, domain.UserProfile, domain.ResourceVersion) error
	// DeleteUserProfile removes owner's profile, for departed-member deletion.
	DeleteUserProfile(context.Context, domain.UserID) error
	InsertHarnessSetupReport(context.Context, domain.HarnessSetupReport) error
	ReplaceHarnessSetupReportEnvelope(context.Context, domain.HarnessSetupReport) error
	// PutCapsuleProfilePin writes or replaces a Capsule's profile identity.
	PutCapsuleProfilePin(context.Context, domain.CapsuleProfilePin) error
	// DeleteCapsuleProfilePin removes it, for a profile update to a profile
	// without an identity.
	DeleteCapsuleProfilePin(context.Context, domain.CapsuleID) error
	Reader
	InsertProject(context.Context, domain.Project) error
	UpdateProject(context.Context, domain.Project, domain.ResourceVersion) error
	UpdateProjectState(context.Context, domain.Project, domain.ResourceVersion) error
	PurgeProjectContents(context.Context, domain.Project, time.Time) (domain.Project, []string, error)
	InsertSecret(context.Context, domain.Secret) error
	UpdateSecret(context.Context, domain.Secret, domain.ResourceVersion) error
	DeleteSecret(context.Context, domain.UserID, string, domain.ResourceVersion) error
	InsertGitHubConnection(context.Context, domain.GitHubConnection) error
	UpdateGitHubConnection(context.Context, domain.GitHubConnection, domain.ResourceVersion) error
	// DeleteGitHubConnection removes the owner's connection and its envelope.
	// A missing row is domain.ErrNotFound.
	DeleteGitHubConnection(context.Context, domain.UserID) error
	// PutGitHubApp inserts an App at version 1 or replaces the row with the
	// same id when the stored version is one less. A mismatch, or a second
	// App for the same owner login, is domain.ErrConflict.
	PutGitHubApp(context.Context, domain.GitHubApp) error
	// DeleteGitHubApp removes one App and its installations when the stored
	// version matches. A mismatch is domain.ErrConflict.
	DeleteGitHubApp(context.Context, string, domain.ResourceVersion) error
	// ReplaceGitHubAppInstallations replaces the installations of one App.
	ReplaceGitHubAppInstallations(context.Context, string, []domain.GitHubAppInstallation) error
	InsertCapsule(context.Context, domain.Capsule) error
	UpdateCapsule(context.Context, domain.Capsule, domain.ResourceVersion) error
	TouchCapsuleActivity(context.Context, domain.CapsuleID, time.Time) error
	InsertTimeline(context.Context, domain.Timeline) error
	InsertMoment(context.Context, domain.Moment) error
	PutSetupMomentCache(context.Context, domain.SetupMomentCache) error
	InsertRun(context.Context, domain.Run) error
	UpdateRun(context.Context, domain.Run, domain.ResourceVersion) error
	AppendEvent(context.Context, domain.Event) error
	PutIdempotency(context.Context, IdempotencyRecord) error
	InsertThread(context.Context, domain.Thread) error
	UpdateThread(context.Context, domain.Thread, domain.ResourceVersion) error
	AppendThreadMessage(context.Context, domain.ThreadMessage) error
	InsertThreadDelivery(context.Context, domain.ThreadDelivery) error
	AcknowledgeThreadDelivery(context.Context, domain.ThreadMessageID, time.Time) error
	RewrapThreadKey(
		context.Context,
		domain.ThreadID,
		domain.ResourceVersion,
		[]byte,
		string,
		uint32,
		time.Time,
	) error
	CryptoShredThread(context.Context, domain.ThreadID, domain.ResourceVersion, time.Time) error
	InsertProjectThreadIntent(context.Context, domain.ProjectThreadIntent) error
	UpdateProjectThreadIntent(
		context.Context,
		domain.ProjectThreadIntent,
		domain.ResourceVersion,
	) error
	InsertDelivery(context.Context, domain.Delivery) error
	UpdateDelivery(context.Context, domain.Delivery, domain.ResourceVersion) error
	ApplyDeliveryApproval(context.Context, domain.Delivery, domain.ResourceVersion) error
	InsertCoordinationGrant(context.Context, domain.CoordinationGrant) error
	UpdateCoordinationGrant(context.Context, domain.CoordinationGrant, domain.ResourceVersion) error
	InsertThreadLink(context.Context, domain.ThreadLink) error
	UpdateThreadLink(context.Context, domain.ThreadLink, domain.ResourceVersion) error
	PromoteCapsule(context.Context, domain.Capsule, domain.ResourceVersion) error
	InsertCoordinationRequest(context.Context, domain.CoordinationRequest) error
	UpdateCoordinationRequest(context.Context, domain.CoordinationRequest, domain.ResourceVersion) error
	AppendAuditRecord(context.Context, domain.AuditRecord) error
	// ClaimInstallation binds owner's identity and turns on team mode.
	ClaimInstallation(ctx context.Context, issuer string, owner domain.User, at time.Time) error
	InsertUser(context.Context, domain.User) error
	UpdateUserProfile(ctx context.Context, id domain.UserID, displayName, email string) error
	RebindUserIdentity(context.Context, domain.User, domain.User, time.Time) error
	InsertUserSession(context.Context, domain.UserSession) error
	TouchUserSession(ctx context.Context, id string, at time.Time) error
	RevokeUserSession(ctx context.Context, id string, at time.Time) error
	// SetUserDisabled disables a member at at, or re-enables one when at is
	// zero.
	SetUserDisabled(ctx context.Context, id domain.UserID, at time.Time) error
	SetUserRole(ctx context.Context, id domain.UserID, role domain.UserRole) error
	// RevokeUserCredentials revokes every live session and token of a
	// member and reports how many.
	RevokeUserCredentials(ctx context.Context, id domain.UserID, at time.Time) (int, error)
	// TransferOwnership moves every owned row except provider connections
	// from one member to another, and drops Project grants of the source's
	// connections, which cannot follow (ADR 0046, ADR 0038).
	TransferOwnership(ctx context.Context, from, to domain.UserID) error
	InsertPersonalAccessToken(context.Context, domain.PersonalAccessToken) error
	TouchPersonalAccessToken(ctx context.Context, id string, at time.Time) error
	RevokePersonalAccessToken(ctx context.Context, id string, at time.Time) error
	// PruneAuditRecords deletes records older than before, for retention.
	PruneAuditRecords(ctx context.Context, before time.Time) (int, error)
	PutProjectChecks(context.Context, domain.ProjectChecks) error
	PutCheckControl(context.Context, domain.CheckControl) error
	InsertCheckRun(context.Context, domain.CheckRun) error
	UpdateCheckRun(context.Context, domain.CheckRun, domain.ResourceVersion) error
	ReplaceCheckResults(context.Context, domain.CheckRunID, []domain.CheckResult) error
	CancelQueuedCheckRuns(context.Context, domain.CapsuleID, time.Time) error
	InsertDeliveryCheckGate(context.Context, domain.DeliveryID, domain.CapsuleID, time.Time) error
	DeleteDeliveryCheckGates(context.Context, domain.CapsuleID) error
	InsertRemoteCI(context.Context, domain.RemoteCIWatch) error
	UpdateRemoteCI(context.Context, domain.RemoteCIWatch, domain.ResourceVersion) error
	ReplaceRemoteCIChecks(context.Context, domain.RemoteCIWatchID, []domain.RemoteCICheck) error
	SupersedeRemoteCI(context.Context, domain.CapsuleID, string) error
	RecordPRFeedback(context.Context, domain.CapsuleID, int64, string, domain.PRFeedbackOutcome, time.Time) error
	InsertRoutine(context.Context, domain.Routine) error
	UpdateRoutine(context.Context, domain.Routine, domain.ResourceVersion) error
	DeleteRoutine(context.Context, domain.RoutineID) error
	InsertRoutineFire(context.Context, domain.RoutineFire) error
	UpdateRoutineFire(context.Context, domain.RoutineFire, domain.ResourceVersion) error
	// PutNoteScope inserts a scope when expected is zero.
	PutNoteScope(context.Context, domain.NoteScope, domain.ResourceVersion) error
	InsertNote(context.Context, domain.Note) error
	UpdateNote(context.Context, domain.Note, domain.ResourceVersion) error
	InsertNoteRevision(context.Context, domain.NoteRevision) error
	PruneNoteRevisions(context.Context, domain.NoteID, int) error
	DropNoteContent(context.Context, domain.NoteID) error
	ShredNoteScope(context.Context, domain.NoteScope, time.Time) error
	InsertNoteProposal(context.Context, domain.NoteProposal) error
	UpdateNoteProposal(context.Context, domain.NoteProposal, domain.ResourceVersion) error
	PutThreadNotes(context.Context, domain.ThreadNotes) error
	// Standing lead work queues (ADR 0071). expected == 0 inserts.
	PutWorkQueue(context.Context, domain.WorkQueue, domain.ResourceVersion) error
	InsertWorkQueueItem(context.Context, domain.WorkQueueItem) error
	UpdateWorkQueueItem(context.Context, domain.WorkQueueItem, domain.ResourceVersion) error
	// MCP servers (ADR 0075).
	InsertMCPServer(context.Context, domain.MCPServer) error
	UpdateMCPServer(context.Context, domain.MCPServer, domain.ResourceVersion) error
	DeleteMCPServer(context.Context, domain.MCPServerID, domain.ResourceVersion) error
	ReplaceProjectMCPServers(context.Context, domain.ProjectID, []domain.ProjectMCPServer) error
	InsertCapsuleMCPServers(context.Context, []domain.CapsuleMCPServer) error
	// Ephemeral companion services (ADR 0077).
	InsertProjectService(context.Context, domain.ProjectService) error
	UpdateProjectService(context.Context, domain.ProjectService, domain.ResourceVersion) error
	DeleteProjectService(context.Context, domain.ProjectServiceID, domain.ResourceVersion) error
	InsertCapsuleServices(context.Context, []domain.CapsuleService) error
	UpdateCapsuleServiceState(context.Context, domain.CapsuleID, string, domain.CapsuleServiceState, string, time.Time) error
	// Ephemeral VM screen and proof-of-work media (ADR 0078).
	UpdateProjectScreenSettings(context.Context, domain.ProjectID, domain.ProjectScreenSettings, domain.ResourceVersion, time.Time) error
	InsertCapsuleMediaArtifact(context.Context, domain.CapsuleMediaArtifact) error
	DeleteCapsuleMediaArtifact(context.Context, domain.MediaArtifactID) (string, error)
	DeleteCapsuleMediaArtifactsByCapsule(context.Context, domain.CapsuleID) ([]string, error)
}

type Store interface {
	View(context.Context, func(Reader) error) error
	Transact(context.Context, func(Transaction) error) error
	Close() error
}

// StationMCPServer is one pinned Station MCP server name (ADR 0075).
type StationMCPServer struct {
	Name string `json:"name"`
}

// StationMCPDelivery is handed to a Capsule so its harness can reach the
// Station MCP gateway. Lease is a gateway credential, not an MCP secret.
type StationMCPDelivery struct {
	GatewayURL string             `json:"gatewayUrl"`
	Lease      string             `json:"lease,omitempty"`
	CA         string             `json:"ca,omitempty"`
	Servers    []StationMCPServer `json:"servers,omitempty"`
}

// MCPLaunch is one ephemeral MCP container (ADR 0075). Image must already be
// a digest-pinned reference. Env and Files are injected only into that
// container. Callers must not log them.
type MCPLaunch struct {
	InstanceID  string
	Image       string
	Command     []string
	Args        []string
	Env         map[string]string
	Files       map[string][]byte
	Owner       string
	Server      string
	MemoryBytes int64
	NanoCPUs    int64
	PIDs        int64
	// Idle is how long the caller keeps this process. Runtimes that enforce
	// their own TTL (Agent Sandbox ShutdownTime) use it so the controller
	// does not delete a process the broker still considers warm. Zero means
	// the process lives until the caller stops it.
	Idle time.Duration
}

// MCPProcess is a running MCP container's stdio. Close stops and removes the
// container and deletes any secret mounts.
type MCPProcess interface {
	Stdin() io.WriteCloser
	Stdout() io.Reader
	Close() error
}

// MCPRuntime runs ephemeral Station MCP workloads. Docker and Agent Sandbox
// both implement it. The daemon uses the one that matches the Station provider.
type MCPRuntime interface {
	// ResolveImage pins ref to name@sha256:…. forcePull pulls a tagged
	// reference before inspecting it. A digest reference is never pulled.
	ResolveImage(ctx context.Context, ref string, forcePull bool) (string, error)
	Start(ctx context.Context, launch MCPLaunch) (MCPProcess, error)
	Stop(ctx context.Context, instanceID string) error
	CleanupOrphans(ctx context.Context) error
}

// CapsuleServiceLaunch describes one ephemeral companion service container or
// Kubernetes native sidecar launched alongside a Capsule (ADR 0077). Image must
// already be digest-pinned. Env holds container environment variables (including
// ephemeral credentials and opened custom secrets) and must never be logged.
type CapsuleServiceLaunch struct {
	Name       string
	Preset     domain.ServicePreset
	Image      string
	Port       uint16
	MemoryMB   int
	Env        map[string]string
	TmpfsPaths []string
	InitSQL    string
}

// CapsuleServiceResult reports the readiness outcome for one companion service.
type CapsuleServiceResult struct {
	Name           string
	State          domain.CapsuleServiceState
	FailureMessage string
}

// ServiceRuntime manages ephemeral companion services on the active Station
// provider (Docker or Kubernetes Agent Sandbox; ADR 0077).
type ServiceRuntime interface {
	// ResolveImage pins ref to name@sha256:….
	ResolveImage(ctx context.Context, ref string, forcePull bool) (string, error)
	// StartCapsuleServices starts or reconciles a Capsule's companion services
	// (used on Resume or recovery) and pushes the Capsule service environment to capsuled.
	StartCapsuleServices(ctx context.Context, capsuleID domain.CapsuleID, resourceID string, services []CapsuleServiceLaunch, capsuleEnv map[string]string) ([]CapsuleServiceResult, error)
	// StopCapsuleServices stops and removes all companion services for a Capsule (e.g. on Pause).
	StopCapsuleServices(ctx context.Context, capsuleID domain.CapsuleID, resourceID string) error
	// ResetCapsuleService recreates one companion service fresh without rebuilding the Capsule.
	ResetCapsuleService(ctx context.Context, capsuleID domain.CapsuleID, resourceID string, service CapsuleServiceLaunch, capsuleEnv map[string]string, excludedPorts []uint16) (CapsuleServiceResult, error)
	// CleanupOrphanServices removes leaked companion containers, networks, or init files.
	CleanupOrphanServices(ctx context.Context) error
}

// ScreenLaunch describes one ephemeral meridian-screen browser container or
// Kubernetes Sandbox bound 1:1 to a Capsule (ADR 0078). It carries no token:
// the runtime returns a meridiand-initiated tunnel connection whose origin
// authenticates the screen.
type ScreenLaunch struct {
	InstanceID  string
	CapsuleID   domain.CapsuleID
	OwnerUserID domain.UserID
	Image       string
	EgressMode  domain.ScreenEgress
	MemoryBytes int64
	NanoCPUs    int64
	PIDs        int64
	IdleTimeout time.Duration
}

// ScreenInstance is a running meridian-screen workload. Conn is the one
// meridiand-initiated connection the screen tunnel runs over (attached stdio
// on Docker, pinned mutual TLS on Kubernetes); Close removes the workload.
type ScreenInstance struct {
	InstanceID string
	Conn       io.ReadWriteCloser
	Close      func() error
}

// ScreenRuntime manages scale-to-zero meridian-screen workloads on Docker or
// Kubernetes Agent Sandbox (ADR 0078).
type ScreenRuntime interface {
	ResolveImage(ctx context.Context, ref string, forcePull bool) (string, error)
	Start(ctx context.Context, launch ScreenLaunch) (ScreenInstance, error)
	Stop(ctx context.Context, instanceID string) error
	CleanupOrphans(ctx context.Context) error
}

// ScreenPreviewRuntime is an optional internal-only preview tunnel used strictly
// by a Capsule's own throwaway meridian-screen container (ADR 0078). Unlike host
// browser previews (ADR 0009), it preserves Cookie, Set-Cookie, Authorization,
// Location redirects, and WebSocket upgrades inside that isolated browser.
type ScreenPreviewRuntime interface {
	ForwardScreenPreviewHTTP(ctx context.Context, resourceID string, port uint16, req *http.Request) (PreviewResponse, error)
	AttachScreenPreview(ctx context.Context, resourceID string, port uint16, path string, header http.Header) (RuntimeAttachment, string, error)
}

// IdempotencyRecord is one caller's outcome. Owner is the caller's user, or
// empty for daemon-internal work (ADR 0046).
type IdempotencyRecord struct {
	Owner     domain.UserID
	Scope     string
	Key       string
	Outcome   []byte
	CreatedAt time.Time
}

type Clock interface {
	Now() time.Time
}

type IDSource interface {
	NewID() string
}

type ReconcileQueue interface {
	Enqueue(context.Context, domain.CapsuleID) error
}

// Observer receives only bounded operational dimensions. Implementations must
// not add object identifiers, repository data, paths, content, or error text.
type Observer interface {
	ObserveReconcile(time.Duration, string)
	ProviderOperation(string, string, string, time.Duration)
	Retry(string)
	Cleanup(string, string)
	RunTransition(string, string)
	EventBackpressure(string)
	EventGap()
	Snapshot(time.Duration, int64, string)
	ArtifactFailure(string)
}

type ProviderCapabilities struct {
	Version    string
	Attach     bool
	Run        bool
	Git        bool
	Pause      bool
	Snapshot   bool
	Clone      bool
	Preview    bool
	Structured bool
	Browse     bool
	Delivery   bool
	// Coordination reports a Capsule-local mailbox for lead Threads.
	Coordination bool
	// UpgradeImage reports in-place official pack image upgrades (ADR 0064).
	UpgradeImage bool
	// Isolation is the isolation class the provider actually verified, never
	// a stronger claim than the runtime proves (ADR 0050). Every provider
	// reports one; the contract test rejects an empty class.
	Isolation domain.IsolationClass
}

type RuntimeRunRequest struct {
	Connection *harnesssetup.Connection   `json:"connection,omitempty"`
	Setup      *harnesssetup.RuntimeSetup `json:"setup,omitempty"`
	// Git is the commit identity the Capsule pinned (ADR 0049).
	Git *harnesssetup.GitIdentity `json:"git,omitempty"`
	// GitHub is a short-lived installation token for this repository
	// (ADR 0061). Nil when the App is not set up, not installed, or the
	// owner turned Capsule GitHub access off. It is never the user's login.
	GitHub *harnesssetup.GitHubAccess `json:"github,omitempty"`
	// StationMCP is the Capsule's pinned Station MCP servers and a gateway
	// lease (ADR 0075). Nil when the Capsule pinned none.
	StationMCP *StationMCPDelivery `json:"stationMcp,omitempty"`
	RunID      domain.RunID
	ResourceID string
	Harness    string
	Prompt     string
	Columns    uint16
	Rows       uint16
	Secrets    map[string]string
}

type RuntimeRun struct {
	State      domain.RunState
	ExitStatus int
	HasExit    bool
	Failure    string
	Cursor     uint64
	PTY        bool
	Structured bool
	// Negotiated says the structured adapter finished its hello handshake, so
	// Models, Effort and Notes are final. Before then they read false even for
	// an adapter that supports them.
	Negotiated bool
	// Models says the structured adapter negotiated models frames.
	Models bool
	// Effort says it also negotiated reasoning effort.
	Effort bool
	// Notes says the adapter negotiated the notes index.
	Notes bool
}

type RuntimeStructuredStartRequest struct {
	Connection *harnesssetup.Connection   `json:"connection,omitempty"`
	Setup      *harnesssetup.RuntimeSetup `json:"setup,omitempty"`
	Git        *harnesssetup.GitIdentity  `json:"git,omitempty"`
	// GitHub is a short-lived installation token for this repository (ADR 0061).
	GitHub *harnesssetup.GitHubAccess `json:"github,omitempty"`
	// Notes are written as files before the harness starts (ADR 0060).
	Notes      *coordproto.NotesDelivery `json:"notes,omitempty"`
	StationMCP *StationMCPDelivery       `json:"stationMcp,omitempty"`
	RunID      domain.RunID
	ResourceID string
	Harness    string
	Frame      adapterproto.Frame
	Secrets    map[string]string
}

type RuntimeStructuredSendRequest struct {
	ResourceID string
	RunID      domain.RunID
	Frame      adapterproto.Frame
}

type RuntimeStructuredEvent struct {
	Sequence uint64
	Frame    adapterproto.Frame
}

type RuntimeStructuredEvents struct {
	Items      []RuntimeStructuredEvent
	NextCursor uint64
	Gap        bool
}

type RuntimeHarnessProfile struct {
	Name        string
	Structured  bool
	AdapterKind string
	Protocol    string
	PTY         bool
}

type RuntimeEvent struct {
	Sequence uint64
	Type     string
	Metadata []byte
}

type RuntimeEvents struct {
	Items      []RuntimeEvent
	NextCursor uint64
	Gap        bool
}

type GitResult struct {
	Content   string
	Truncated bool
}

// GitPatchRequest asks capsuled for a bounded format-patch plus working-tree
// diff, or for content-free git metadata when IncludePatch is false.
type GitPatchRequest struct {
	BaseCommit   string
	MaxBytes     int
	IncludePatch bool
}

type GitPatchResult struct {
	Patch        string
	Truncated    bool
	Head         string
	BaseCommit   string
	FilesChanged int
	Insertions   int
	Deletions    int
}

type WorkspaceFileEntry struct {
	Name       string
	Type       string
	Size       int64
	Executable bool
}

type WorkspaceFilePage struct {
	Path      string
	Items     []WorkspaceFileEntry
	NextAfter string
}

type WorkspaceFile struct {
	Path       string
	Content    []byte
	Size       int64
	Executable bool
}

// WorkspaceBrowser is optional and exposes only the bounded, supervisor-owned
// browser. Implementations must not access provider filesystems directly.
// WriteWorkspaceFile creates one composer attachment inside the Capsule and
// nowhere else.
type WorkspaceBrowser interface {
	ListWorkspaceFiles(context.Context, string, string, string, int) (WorkspaceFilePage, error)
	ReadWorkspaceFile(context.Context, string, string) (WorkspaceFile, error)
	WriteWorkspaceFile(context.Context, string, string, []byte) error
}

type DeliveryInspection struct {
	CapsuleResourceVersion domain.ResourceVersion
	HEAD                   string
	Branch                 string
	Dirty                  bool
	OriginURL              string
	DefaultBranch          string
	Tree                   string
	// AheadCount is commits on HEAD that are not on the default branch's
	// remote head. UnpushedCount is commits not on the same-named remote
	// branch. HasDeliverableChanges is true when a new delivery would publish
	// commits or worktree changes, excluding files the supervisor writes.
	AheadCount            int
	UnpushedCount         int
	HasDeliverableChanges bool
}

type DeliveryCommitRequest struct {
	ResourceID   string
	Message      string
	AuthorName   string
	AuthorEmail  string
	ExpectedHEAD string
	ExpectedTree string
}

type DeliveryCommitResult struct {
	Commit string
	Tree   string
}

// DeliveryPushRequest pushes one exact commit. Gateway is set for a push
// through the Station Git gateway (ADR 0054); GitCredential only for the
// in-Capsule push of --delivery-push=capsule.
type DeliveryPushRequest struct {
	ResourceID     string
	SourceCommit   string
	DestinationRef string
	ExpectedOldRef *string
	GitCredential  GitHTTPSCredential
	Gateway        *GitGatewayPush
}

// GitGatewayPush is the gateway address, the CA its certificate chains to
// (empty when publicly trusted), and the one-time capability for one push.
type GitGatewayPush struct {
	URL        string
	CA         string
	Username   string
	Capability string
}

type DeliveryPushResult struct {
	Commit         string
	DestinationRef string
}

// DeliveryRuntime is optional. Credentials are supplied for one exact push
// operation and must never be retained by an implementation.
type DeliveryRuntime interface {
	InspectDelivery(context.Context, string) (DeliveryInspection, error)
	CommitDelivery(context.Context, DeliveryCommitRequest) (DeliveryCommitResult, error)
	PushDelivery(context.Context, DeliveryPushRequest) (DeliveryPushResult, error)
}

type RuntimeAttachment interface {
	Read(context.Context) (binary bool, value []byte, err error)
	Write(ctx context.Context, binary bool, value []byte) error
	Close() error
}

// ShellRuntime is the on-demand workspace shell. It is optional: a runtime
// that does not implement it has no Terminal shell.
type ShellRuntime interface {
	StartShell(context.Context, string, uint16, uint16, *harnesssetup.GitHubAccess) error
	AttachShell(context.Context, string) (RuntimeAttachment, error)
}

// CapsuleRuntime is deliberately separate from CapsuleProvider lifecycle.
type CapsuleRuntime interface {
	StartRun(context.Context, RuntimeRunRequest) (RuntimeRun, error)
	GetRun(context.Context, string, domain.RunID) (RuntimeRun, error)
	CancelRun(context.Context, string, domain.RunID) (RuntimeRun, error)
	RunEvents(context.Context, string, domain.RunID, uint64) (RuntimeEvents, error)
	AttachRun(context.Context, string, domain.RunID, uint64) (RuntimeAttachment, error)
	GitStatus(context.Context, string) (GitResult, error)
	GitDiff(context.Context, string) (GitResult, error)
	GitPatch(context.Context, string, GitPatchRequest) (GitPatchResult, error)
}

// HarnessProfileRuntime exposes validated Capsule-local profile metadata
// independently from either native or structured session execution.
type HarnessProfileRuntime interface {
	HarnessProfiles(context.Context, string) ([]RuntimeHarnessProfile, error)
}

// StructuredRuntime is optional and deliberately separate from PTY attachment.
// Frames retain their typed metadata for the later application/API boundary;
// callers must not copy frame content into lifecycle events or logs.
type StructuredRuntime interface {
	HarnessProfileRuntime
	StartStructured(context.Context, RuntimeStructuredStartRequest) (RuntimeRun, error)
	GetStructured(context.Context, string, domain.RunID) (RuntimeRun, error)
	SendStructured(context.Context, RuntimeStructuredSendRequest) error
	StructuredEvents(context.Context, string, domain.RunID, uint64) (RuntimeStructuredEvents, error)
	CancelStructured(context.Context, string, domain.RunID) (RuntimeRun, error)
}

// StructuredEventWaiter is an optional extension of StructuredRuntime that
// long-polls capsuled for new structured frames up to wait before returning.
type StructuredEventWaiter interface {
	StructuredEventsWait(context.Context, string, domain.RunID, uint64, time.Duration) (RuntimeStructuredEvents, error)
}

// HarnessSignInRuntime is optional. It runs a harness's own login program
// in a sign-in Capsule (ADR 0062): a Capsule created with no repository,
// secrets, setup, or connection. FinishHarnessSignIn returns the profile the
// program wrote; an implementation never retains the code or the files.
type HarnessSignInRuntime interface {
	StartHarnessSignIn(ctx context.Context, resourceID, harness string) (authorizationURL string, err error)
	FinishHarnessSignIn(ctx context.Context, resourceID, code string) ([]antigravityauth.File, error)
	CancelHarnessSignIn(ctx context.Context, resourceID string) error
}

// ErrHarnessSignInRejected means the login program refused the code, so the
// user must start again.
var ErrHarnessSignInRejected = errors.New("the sign-in code was not accepted")

// CoordinationRuntime is optional. It relays the Capsule-local coordination
// mailbox; meridiand always pulls, and the Capsule never reaches the public
// API or holds a credential.
type CoordinationRuntime interface {
	ConfigureCoordination(context.Context, string, coordproto.Config) error
	PollCoordination(context.Context, string, uint64, uint64, time.Duration) (coordproto.Poll, error)
	ReplyCoordination(context.Context, string, []coordproto.Reply) error
	NotifyCoordination(context.Context, string, coordproto.Notification) error
}

type PreviewPort struct {
	Port uint16
}

type PreviewResponse struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// PreviewRuntime is an optional, deliberately narrow Capsule-local ingress
// boundary. Implementations must resolve only the supplied owned resource and
// must connect only to the requested port inside that resource.
type PreviewRuntime interface {
	DiscoverPreviewPorts(context.Context, string) ([]PreviewPort, error)
	ForwardPreviewHTTP(context.Context, string, uint16, *http.Request) (PreviewResponse, error)
	AttachPreview(context.Context, string, uint16, string, http.Header) (RuntimeAttachment, string, error)
}

type SnapshotMetadata struct {
	ImageDigest     string
	GitBranch       string
	GitHEAD         string
	GitDirtySummary string
}

type WorkspaceCapture struct {
	Archive  io.ReadCloser
	Metadata SnapshotMetadata
}

// WorkspaceSnapshotter is deliberately separate from lifecycle and Run APIs.
type WorkspaceSnapshotter interface {
	CaptureWorkspace(context.Context, string) (WorkspaceCapture, error)
	RestoreWorkspace(context.Context, string, string, int64, io.Reader) error
}

type PublishedArtifact struct {
	Digest string
	Size   int64
}

type ArtifactStore interface {
	Publish(context.Context, io.Reader) (PublishedArtifact, error)
	Open(context.Context, string) (io.ReadCloser, int64, error)
}

// StreamingArtifactStore is an optional ArtifactStore extension that verifies
// SHA-256 on the fly in a single read pass when streaming large archives to a
// Capsule that independently verifies the archive digest before extraction.
type StreamingArtifactStore interface {
	OpenStreaming(context.Context, string) (io.ReadCloser, int64, error)
}

type ProviderState string

const (
	ProviderPreparing ProviderState = "preparing"
	ProviderReady     ProviderState = "ready"
	ProviderPaused    ProviderState = "paused"
	ProviderDeleted   ProviderState = "deleted"
	// ProviderStopped is a runtime that still exists with its workspace but
	// is not running, such as a container stopped by an engine restart.
	// Resume starts it again and waits for its supervisor. Providers whose
	// control plane restarts runtimes on its own never report it.
	ProviderStopped ProviderState = "stopped"
)

type ProviderResource struct {
	ID          string
	State       ProviderState
	ImageDigest string
	// Reason is a short provider-generated description of a Stopped
	// resource, such as "exit code 137". It never carries runtime output.
	Reason string
}

type CreateCapsuleRequest struct {
	ForcePreparation bool
	CapsuleID        domain.CapsuleID
	RepositoryURL    string
	Setup            []string
	ImageReference   string
	Restore          bool
	GitCredential    *GitHTTPSCredential
	// ReportStartup receives bounded startup phases while Create is running.
	// It may be nil. Implementations must not pass registry or runtime text,
	// and the callback must return quickly.
	ReportStartup func(StartupReport)
	// Services are the Capsule's pinned ephemeral companion services (ADR 0077).
	Services []CapsuleServiceLaunch
	// ServiceEnv is the computed environment map injected into capsuled
	// child processes (Setup, Runs, Shell, Checks) for this Capsule's services.
	ServiceEnv map[string]string
	// ExcludedPreviewPorts are reserved companion service ports excluded from
	// capsuled's preview port discovery (ADR 0077).
	ExcludedPreviewPorts []uint16
}

// StartupReport is numeric startup progress plus a fixed phase vocabulary.
type StartupReport struct {
	Phase        domain.StartupPhase
	Phases       []domain.StartupPhase
	CurrentBytes int64
	TotalBytes   int64
}

// StartupPublisher remembers the phases a provider has committed to and
// reports only those, in canonical order.
type StartupPublisher struct {
	Report func(StartupReport)
	phases []domain.StartupPhase
}

func (p *StartupPublisher) SetPhases(phases []domain.StartupPhase) {
	if p == nil {
		return
	}
	p.phases = append([]domain.StartupPhase(nil), phases...)
}

func (p *StartupPublisher) HasPhases() bool {
	return p != nil && len(p.phases) > 0
}

func (p *StartupPublisher) Progress(phase domain.StartupPhase, current, total int64) {
	if p == nil || p.Report == nil || !phase.Valid() {
		return
	}
	if len(p.phases) == 0 {
		p.phases = domain.IncludePhase(nil, phase)
	} else {
		p.phases = domain.IncludePhase(p.phases, phase)
	}
	p.Report(StartupReport{
		Phase:        phase,
		Phases:       append([]domain.StartupPhase(nil), p.phases...),
		CurrentBytes: current,
		TotalBytes:   total,
	})
}

type GitHTTPSCredential struct {
	Username string
	Password string
}

type CapsuleProvider interface {
	Capabilities(context.Context) (ProviderCapabilities, error)
	Create(context.Context, CreateCapsuleRequest) (ProviderResource, error)
	Get(context.Context, string) (ProviderResource, error)
	Pause(context.Context, string) (ProviderResource, error)
	Resume(context.Context, string) (ProviderResource, error)
	Delete(context.Context, string) error
	// ResourceID names the resource Create makes for a Capsule. Deletion uses
	// it when Create failed after allocating resources but before Meridian
	// recorded their ID, so a failed setup cannot leak them.
	ResourceID(domain.CapsuleID) string
}

// RuntimeLifetime is optional. Providers whose runtimes expire after an idle
// lifetime (such as Kubernetes Agent Sandbox) implement it so the application
// layer can push expiry forward on authenticated activity and active Runs, and
// report remaining lifetime without provider-specific logic in internal/app.
type RuntimeLifetime interface {
	// ExtendLifetime pushes the runtime's idle expiry forward to at least
	// now + IdleTTL(). Implementations throttle repeated updates for the same
	// resource unless the resource is nearing expiry, and return
	// domain.ErrRuntimeDeleted when the resource no longer exists.
	ExtendLifetime(ctx context.Context, resourceID string) error
	// IdleTTL reports the configured idle lifetime before the provider deletes
	// an inactive runtime.
	IdleTTL() time.Duration
	// RuntimeExpiresAt returns the provider's last known expiry deadline for
	// resourceID, if cached in memory.
	RuntimeExpiresAt(resourceID string) (time.Time, bool)
}

// ImagePrepuller is optional. Providers that manage host-local OCI images
// (such as Docker) implement it so the daemon can pre-pull allowlisted
// official pack images in the background after an upgrade (ADR 0064).
type ImagePrepuller interface {
	ImageAvailable(ctx context.Context, imageReference string) (bool, error)
	PrepullImage(ctx context.Context, imageReference string) error
}

// UpgradeCapsuleRequest describes an in-place image upgrade of an existing
// idle Capsule runtime, keeping its persistent workspace and home volumes
// without rerunning preparation (ADR 0064).
type UpgradeCapsuleRequest struct {
	CapsuleID      domain.CapsuleID
	ResourceID     string
	ImageReference string
	// PreviousImageReference is the reference the Capsule ran before, which
	// a provider may release once nothing uses it.
	PreviousImageReference string
	Paused                 bool
	ReportStartup          func(StartupReport)
}

// ImageUpgrader is optional. Providers that support in-place image upgrades
// advertise Capabilities.UpgradeImage and implement this interface (ADR 0064).
type ImageUpgrader interface {
	// UpgradeImage swaps the runtime's image. An error means the old runtime
	// was kept or restored, unless the error says restoring it failed.
	UpgradeImage(ctx context.Context, request UpgradeCapsuleRequest) (ProviderResource, error)
	// RecoverUpgrade settles a runtime an UpgradeImage interrupted by a
	// daemon restart left behind, and reports whether the runtime now runs
	// request.ImageReference.
	RecoverUpgrade(ctx context.Context, request UpgradeCapsuleRequest) (ProviderResource, bool, error)
}

// WorkspacePreparer separates source checkout from dependency setup. Calls execute
// only inside the provider-owned Capsule and never receive harness credentials.
type WorkspacePreparer interface {
	PreparationIdentity(context.Context, string) (PreparationIdentity, error)
	FinishPreparation(context.Context, string, []string, string, string) error
}

// PreClonePreparationResolver is an optional WorkspacePreparer extension that
// resolves a repository's remote HEAD inside an empty Capsule before cloning so
// setup-cache hits can restore directly without cloning first (ADR 0019).
type PreClonePreparationResolver interface {
	ResolvePreparation(ctx context.Context, resourceID, repositoryURL string, credential *GitHTTPSCredential) (PreparationIdentity, error)
	PrepareWorkspace(ctx context.Context, resourceID string, request CreateCapsuleRequest) error
}

type PreparationIdentity struct {
	SourceRevision string
	Platform       string
}

// CheckCommand is one argv the Capsule supervisor runs. It is never a shell
// line. Timeout is the per-command limit.
type CheckCommand struct {
	Name    string
	Argv    []string
	Timeout time.Duration
}

// CheckRequest is one suite. OutputLimit is the retained tail, in bytes.
type CheckRequest struct {
	Commands    []CheckCommand
	OutputLimit int64
}

// CheckCommandResult is one command's outcome. Output is the redacted tail
// and is untrusted repository text.
type CheckCommandResult struct {
	Name      string
	Argv      []string
	ExitCode  int
	Duration  time.Duration
	TimedOut  bool
	Truncated bool
	Output    []byte
}

// CheckExecution is what the supervisor observed, including the worktree
// identity before and after the commands. Stale means the tree changed
// while the commands ran.
type CheckExecution struct {
	HeadBefore string
	TreeBefore string
	HeadAfter  string
	TreeAfter  string
	Stale      bool
	Results    []CheckCommandResult
}

// CheckSuggestion is a repository file the operator may accept. It is not
// applied by reading it.
type CheckSuggestion struct {
	Checks  []CheckCommand
	Ignored bool
}

// CheckRuntime runs Project checks inside an existing Capsule. It grants
// nothing the harness does not already have.
type CheckRuntime interface {
	RunChecks(context.Context, string, CheckRequest) (CheckExecution, error)
	SuggestChecks(context.Context, string) (CheckSuggestion, error)
}
