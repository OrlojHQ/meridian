package domain

import "time"

// AuditResult is the outcome an audit record states.
type AuditResult string

const (
	AuditAllowed AuditResult = "allowed"
	AuditDenied  AuditResult = "denied"
	AuditFailed  AuditResult = "failed"
)

// AuditAction names a recorded action (ADR 0046). Actions are fixed names,
// never caller text.
type AuditAction string

const (
	AuditSecretPut              AuditAction = "secret.put"
	AuditSecretDelete           AuditAction = "secret.delete"
	AuditConnectionPut          AuditAction = "provider_connection.put"
	AuditConnectionSignIn       AuditAction = "provider_connection.sign_in"
	AuditConnectionDisconnect   AuditAction = "provider_connection.disconnect"
	AuditConnectionDelete       AuditAction = "provider_connection.delete"
	AuditProjectSecretsGrant    AuditAction = "project.grant_secrets"
	AuditProjectConnectionGrant AuditAction = "project.grant_connection"
	AuditDeliveryCreate         AuditAction = "delivery.create"
	AuditDeliveryApprove        AuditAction = "delivery.approve"
	AuditDeliveryReject         AuditAction = "delivery.reject"
	AuditSpawnApprove           AuditAction = "coordination_request.approve"
	AuditSpawnDeny              AuditAction = "coordination_request.deny"
	AuditGrantUpdate            AuditAction = "coordination_grant.update"
	AuditGrantRevoke            AuditAction = "coordination_grant.revoke"
	AuditCrossOwnerAccess       AuditAction = "access.cross_owner"
	// Workstation profiles (ADR 0049). They record ids only, never the git
	// identity or file paths.
	AuditProfileImport             AuditAction = "profile.import"
	AuditProfileDefaultConnections AuditAction = "profile.default_connections"
	AuditCapsuleProfileUpdate      AuditAction = "capsule.profile_update"
	// Project checks record that the list changed, not the commands.
	AuditProjectChecksUpdate AuditAction = "project.checks_update"
	// GitHub connection (ADR 0051). Records the connection id only.
	AuditGitHubConnect    AuditAction = "github_connection.connect"
	AuditGitHubDisconnect AuditAction = "github_connection.disconnect"
	// GitHub App (ADR 0061). Records the station row only, never a key.
	AuditGitHubAppCreate AuditAction = "github_app.create"
	AuditGitHubAppDelete AuditAction = "github_app.delete"
	// The Capsule GitHub access switch. The record names the profile owner.
	AuditProfileGitHubAccess AuditAction = "profile.github_access"
	// The Capsule auto-approve tool permissions switch (ADR 0068). The record
	// names the profile owner.
	AuditProfileToolApproval AuditAction = "profile.tool_approval"
	// A workspace shell was opened. The record names the Capsule, not the
	// commands typed in it.
	AuditCapsuleShell AuditAction = "capsule.shell"
	// Composer attachments were written into the Capsule workspace. The
	// record names the Capsule, not the file names or bytes.
	AuditWorkspaceWrite AuditAction = "capsule.workspace_write"
	// The Capsule's display name changed. The record names the Capsule, not the text.
	AuditCapsuleRename AuditAction = "capsule.rename"
	// Routines (ADR 0057). Records name the routine, never
	// its prompt. A clock fire is recorded as the system principal.
	AuditRoutineCreate AuditAction = "routine.create"
	AuditRoutineUpdate AuditAction = "routine.update"
	AuditRoutineDelete AuditAction = "routine.delete"
	AuditRoutineRun    AuditAction = "routine.run"
	AuditRoutineFire   AuditAction = "routine.fire"

	// Working notes and Project notes (ADR 0060). Records carry ids only,
	// never note or proposal text.
	AuditNoteWrite          AuditAction = "note.write"
	AuditNoteDelete         AuditAction = "note.delete"
	AuditNotePurge          AuditAction = "note.delete_with_history"
	AuditNoteRestore        AuditAction = "note.restore"
	AuditNoteShred          AuditAction = "note.shred"
	AuditNotePromote        AuditAction = "note.promote"
	AuditNoteApprove        AuditAction = "note_proposal.approve"
	AuditNoteReject         AuditAction = "note_proposal.reject"
	AuditNoteDeliveryUpdate AuditAction = "project.notes_delivery"

	// Closed-loop subagent pull requests (ADR 0070). Records carry ids only,
	// never PR comments, reviewer logins, or CI logs.
	AuditSubagentPRReviewWake   AuditAction = "subagent_pr.review_wake"
	AuditSubagentPRConflictWake AuditAction = "subagent_pr.conflict_wake"
	AuditSubagentPRTerminalWake AuditAction = "subagent_pr.terminal_wake"
	AuditSubagentPRCleanup      AuditAction = "subagent_pr.cleanup"

	// Ephemeral Station MCP servers (ADR 0075). Records carry ids, tool
	// names, and outcomes only — never arguments, outputs, or secret values.
	AuditMCPServerCreate    AuditAction = "mcp_server.create"
	AuditMCPServerUpdate    AuditAction = "mcp_server.update"
	AuditMCPServerDelete    AuditAction = "mcp_server.delete"
	AuditMCPServerProbe     AuditAction = "mcp_server.probe"
	AuditMCPServerStop      AuditAction = "mcp_server.stop"
	AuditMCPServerCall      AuditAction = "mcp_server.call"
	AuditMCPOAuthConnect    AuditAction = "mcp_server.oauth_connect"
	AuditMCPOAuthDisconnect AuditAction = "mcp_server.oauth_disconnect"
	AuditProjectMCPGrant    AuditAction = "project.grant_mcp"

	// Ephemeral companion services (ADR 0077). Records carry ids only,
	// never passwords, secret env values, or init SQL content.
	AuditProjectServiceCreate AuditAction = "project_service.create"
	AuditProjectServiceUpdate AuditAction = "project_service.update"
	AuditProjectServiceDelete AuditAction = "project_service.delete"
	AuditCapsuleServiceReset  AuditAction = "capsule_service.reset"

	// Ephemeral VM screen and proof-of-work media (ADR 0078). Records carry
	// ids and modes only, never URLs, captions, screenshots, or recordings.
	AuditProjectScreenUpdate AuditAction = "project.screen_update"
	AuditCapsuleScreenStart  AuditAction = "capsule_screen.start"
	AuditCapsuleScreenStop   AuditAction = "capsule_screen.stop"
	AuditCapsuleScreenAttach AuditAction = "capsule_screen.attach"
	AuditCapsuleMediaCreate  AuditAction = "capsule_media.create"
	AuditCapsuleMediaDelete  AuditAction = "capsule_media.delete"
)

// AuditRecord is one append-only audit line. It holds ids only: no secret
// value, prompt, transcript text, diff, or file content.
type AuditRecord struct {
	Sequence      int64
	RecordedAt    time.Time
	PrincipalKind string
	// UserID is the acting user, or the owner a Capsule acted for. It is
	// empty for the system and break-glass principals.
	UserID     UserID
	CapsuleID  CapsuleID
	Action     AuditAction
	ObjectType string
	ObjectID   string
	Result     AuditResult
}

// UserRole is a member's role (ADR 0046).
type UserRole string

const (
	UserMember UserRole = "member"
	UserAdmin  UserRole = "admin"
)

// User is a member of the installation. A member is identified by
// (Issuer, Subject); DisplayName and Email are refreshed at each sign-in
// for display and never authorize anything (ADR 0046).
type User struct {
	ID          UserID
	Issuer      string
	Subject     string
	DisplayName string
	Email       string
	Role        UserRole
	DisabledAt  time.Time
	CreatedAt   time.Time
}

// InstallationMode is single-user until the installation is claimed.
type InstallationMode string

const (
	SingleUserMode InstallationMode = "single_user"
	TeamMode       InstallationMode = "team"
)

// Installation is the installation's one identity row.
type Installation struct {
	Mode       InstallationMode
	OIDCIssuer string
	ClaimedAt  time.Time
}

// UserSession is a browser session. Only the digest of its token is kept.
type UserSession struct {
	ID          string
	TokenDigest [32]byte
	UserID      UserID
	CreatedAt   time.Time
	LastUsedAt  time.Time
	ExpiresAt   time.Time
	RevokedAt   time.Time
}

// PersonalAccessToken lets a member's CLI and TUI act as that member. Only
// the digest of its value is kept.
type PersonalAccessToken struct {
	ID          string
	TokenDigest [32]byte
	UserID      UserID
	Name        string
	ReadOnly    bool
	CreatedAt   time.Time
	LastUsedAt  time.Time
	ExpiresAt   time.Time
	RevokedAt   time.Time
}

const (
	AuditMemberIdentityRebind AuditAction = "user.rebind_identity"
	AuditMemberDisable        AuditAction = "user.disable"
	AuditMemberEnable         AuditAction = "user.enable"
	AuditMemberRole           AuditAction = "user.role"
	AuditMemberRevoke         AuditAction = "user.revoke_credentials"
	AuditMemberTransfer       AuditAction = "user.transfer_objects"
	AuditMemberDelete         AuditAction = "user.delete_objects"
	AuditTokenCreate          AuditAction = "token.create"
	AuditTokenRevoke          AuditAction = "token.revoke"
	AuditSignIn               AuditAction = "auth.sign_in"
	AuditSignOut              AuditAction = "auth.sign_out"
	AuditSessionRevoke        AuditAction = "session.revoke"
	AuditInstallationClaim    AuditAction = "installation.claim"
	AuditBreakGlassUse        AuditAction = "break_glass.use"
)
