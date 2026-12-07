// Package domain contains Meridian's provider-independent lifecycle model.
package domain

import (
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// UserID identifies a member (ADR 0046). It is opaque outside the users
// table.
type UserID string

// BootstrapOwnerID is the bootstrap owner, the only user in single-user
// mode. Migration 0023 creates this users row and stamps it on every row
// that existed before ownership.
const BootstrapOwnerID UserID = "usr_bootstrap_owner"

type ProjectID string
type CapsuleID string
type TimelineID string
type MomentID string
type MomentKind string
type RunID string
type ThreadID string
type ProjectThreadIntentID string
type ThreadMessageID string
type ThreadBlockID string
type EventID string
type ResourceVersion int64
type SecretID string
type SecretPurpose string
type DeliveryID string
type DeliveryState string
type DeliveryAction string

const (
	SecretGitHTTPS   SecretPurpose = "git_https"
	SecretGitPush    SecretPurpose = "git_push"
	SecretGitHubAPI  SecretPurpose = "github_api"
	SecretHarnessEnv SecretPurpose = "harness_env"
)

const MaxHarnessImages = 16

const (
	LocalCapsuleImage         = "meridian-capsule:dev"
	OfficialCapsuleRepository = "ghcr.io/orlojhq/meridian-capsule"
)

// DefaultCapsuleImage is the installation Capsule image for a meridiand binary.
// Release versions advertise the matching GHCR tag so operators do not build
// pack images locally. Development and snapshot builds keep the local :dev tag.
func DefaultCapsuleImage(version string) string {
	if tag := OfficialImageTag(version); tag != "" {
		return OfficialCapsuleRepository + ":" + tag
	}
	return LocalCapsuleImage
}

// OfficialImageTag is the GHCR tag for a stamped meridiand version, or empty
// when the binary is not a published release.
func OfficialImageTag(version string) string {
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	if version == "" || version == "dev" || strings.HasSuffix(version, "-next") {
		return ""
	}
	if version[0] < '0' || version[0] > '9' || strings.ContainsAny(version, "/@ \t\r\n") {
		return ""
	}
	return "v" + version
}

// RegistryQualifiedImage is a reference Docker may pull. Short local names such
// as meridian-capsule:dev are never fetched from Docker Hub.
func RegistryQualifiedImage(ref string) bool {
	registry, _, _, _ := splitImageRef(ref)
	if registry == "" {
		return false
	}
	host, _, _ := strings.Cut(registry, "/")
	return strings.ContainsAny(host, ".:") || host == "localhost"
}

type HarnessImage struct {
	Name           string `json:"name"`
	ImageReference string `json:"imageReference"`
}

type Project struct {
	// OwnerUserID is the user who owns this row (ADR 0046). Its JSON is only
	// the idempotency outcome: internal/httpapi maps this type to its own
	// response, which does not expose owners.
	OwnerUserID         UserID `json:",omitempty"`
	ID                  ProjectID
	Name                string
	RepositoryURL       string
	Setup               []string
	ImageReference      string
	HarnessImages       []HarnessImage
	GitSecretName       string
	HarnessSecretNames  []string
	GitPushSecretName   string
	GitHubAPISecretName string
	CommitAuthorName    string
	CommitAuthorEmail   string
	DefaultBaseBranch   string
	// RequiredIsolation is the minimum isolation class every Capsule in this
	// Project must run behind (ADR 0050). Empty means no requirement. It is
	// set at creation and never updated.
	RequiredIsolation IsolationClass
	// LazyNpxMCP opts this Project into the in-Capsule lazy stdio wrapper
	// for imported unauthenticated npx MCP servers (ADR 0076).
	LazyNpxMCP      bool
	State           ProjectState
	Failure         string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	ResourceVersion ResourceVersion
}

// ProjectState is the deletion lifecycle of a Project. Empty is treated as
// active by storage scans of rows written before the state column existed.
type ProjectState string

const (
	ProjectActive   ProjectState = "active"
	ProjectDeleting ProjectState = "deleting"
	ProjectFailed   ProjectState = "failed"
	ProjectDeleted  ProjectState = "deleted"
)

func (s ProjectState) Valid() bool {
	switch s {
	case ProjectActive, ProjectDeleting, ProjectFailed, ProjectDeleted:
		return true
	default:
		return false
	}
}

func ValidHarnessName(name string) bool {
	return name != "" && len(name) <= 128 && !strings.ContainsAny(name, "/\\\x00\r\n")
}

func ValidImageReference(image string) bool {
	return image != "" && len(image) <= 1024 && !strings.ContainsAny(image, "\x00\r\n")
}

func ParseHarnessImageSpec(spec string) (HarnessImage, error) {
	spec = strings.TrimSpace(spec)
	name, image, ok := strings.Cut(spec, "=")
	item := HarnessImage{Name: strings.TrimSpace(name), ImageReference: strings.TrimSpace(image)}
	if !ok || !ValidHarnessName(item.Name) || !ValidImageReference(item.ImageReference) {
		return HarnessImage{}, fmt.Errorf("%w: harness image must be name=image", ErrInvalid)
	}
	return item, nil
}

func ParseHarnessImageSpecs(raw string) ([]HarnessImage, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n'
	})
	items := make([]HarnessImage, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		item, err := ParseHarnessImageSpec(part)
		if err != nil {
			return nil, err
		}
		if _, exists := seen[item.Name]; exists {
			return nil, fmt.Errorf("%w: duplicate harness image %q", ErrInvalid, item.Name)
		}
		seen[item.Name] = struct{}{}
		items = append(items, item)
	}
	if len(items) > MaxHarnessImages {
		return nil, fmt.Errorf("%w: too many harness images", ErrInvalid)
	}
	return items, nil
}

func (p Project) ImageForHarness(harness string) (string, error) {
	harness = strings.TrimSpace(harness)
	if !ValidHarnessName(harness) {
		return "", fmt.Errorf("%w: harness pack is invalid", ErrInvalid)
	}
	if len(p.HarnessImages) == 0 {
		if len(p.ImageReference) > 1024 || strings.ContainsAny(p.ImageReference, "\x00\r\n") {
			return "", fmt.Errorf("%w: image reference is invalid", ErrInvalid)
		}
		return p.ImageReference, nil
	}
	for _, item := range p.HarnessImages {
		if item.Name == harness {
			return item.ImageReference, nil
		}
	}
	return "", fmt.Errorf("%w: harness %q is not allowlisted on this Project", ErrInvalid, harness)
}

func (p Project) HarnessNames() []string {
	names := make([]string, 0, len(p.HarnessImages))
	for _, item := range p.HarnessImages {
		names = append(names, item.Name)
	}
	return names
}

type HarnessInteractionMode string

const (
	HarnessInteractionNative     HarnessInteractionMode = "native"
	HarnessInteractionStructured HarnessInteractionMode = "structured"
)

// HarnessPack is an installation-known harness pack. InteractionModes lists
// the session kinds the pack's trusted profile supports. It is nil when the
// pack ships no trusted profile under its name, so the repository's harness
// configuration decides and nothing is known before a Capsule exists.
type HarnessPack struct {
	HarnessImage
	InteractionModes []HarnessInteractionMode
}

// RejectsStructured reports whether the pack is known to have no structured
// session profile.
func (p HarnessPack) RejectsStructured() bool {
	return p.InteractionModes != nil && !slices.Contains(p.InteractionModes, HarnessInteractionStructured)
}

// StructuredUnsupported reports whether packs declares that the harness name
// and image pair cannot run a structured session. A pair outside the
// installation catalog, such as a custom image, is not known to reject it.
// An official pack at another release tag is the catalog pack (ADR 0041).
func StructuredUnsupported(packs []HarnessPack, image HarnessImage) bool {
	if pack, ok := CatalogPack(packs, image); ok {
		return pack.RejectsStructured()
	}
	return false
}

// NativeUnsupported reports whether packs declares that the harness name and
// image pair has no terminal profile, with the same catalog rule as
// StructuredUnsupported.
func NativeUnsupported(packs []HarnessPack, image HarnessImage) bool {
	if pack, ok := CatalogPack(packs, image); ok {
		return pack.InteractionModes != nil && !slices.Contains(pack.InteractionModes, HarnessInteractionNative)
	}
	return false
}

// CatalogPack returns the installation catalog pack that image is a copy of:
// the same harness name and either the same reference, or the same official
// repository at another release tag such as v0.4.0. A digest-pinned or
// custom-tagged reference is an operator's choice and matches only exactly.
func CatalogPack(packs []HarnessPack, image HarnessImage) (HarnessPack, bool) {
	registry, name, tag, digest := splitImageRef(image.ImageReference)
	for _, pack := range packs {
		if pack.Name != image.Name {
			continue
		}
		if pack.ImageReference == image.ImageReference {
			return pack, true
		}
		packRegistry, packName, _, packDigest := splitImageRef(pack.ImageReference)
		if digest == "" && packDigest == "" && releaseTag(tag) &&
			registry == packRegistry && name == packName {
			return pack, true
		}
	}
	return HarnessPack{}, false
}

// ResolveHarnessImage is the image a new Capsule uses for a Project's pack.
// An official pack saved at any release tag follows the daemon's catalog
// (ADR 0041), so new Capsules run the capsuled and harness released with this
// daemon. Existing Capsules keep the image digest they were created with.
// Anything else, including a custom image, is used as written.
func ResolveHarnessImage(packs []HarnessPack, image HarnessImage) string {
	if pack, ok := CatalogPack(packs, image); ok {
		return pack.ImageReference
	}
	return image.ImageReference
}

// OfficialPackUpgradeTarget returns the installation catalog pack that an
// existing Capsule's ImageReference should upgrade to under ADR 0041 and ADR
// 0064. Both the Project's allowlisted entry for that harness and the Capsule's
// current ImageReference must resolve to the same official catalog pack (no
// digest pin, release tag on the official repository), and the target reference
// must differ from the Capsule's current reference.
func OfficialPackUpgradeTarget(packs []HarnessPack, project Project, currentImageRef string) (HarnessPack, bool) {
	if strings.TrimSpace(currentImageRef) == "" {
		return HarnessPack{}, false
	}
	for _, allowed := range project.HarnessImages {
		allowedPack, ok := CatalogPack(packs, allowed)
		if !ok {
			continue
		}
		currentPack, ok := CatalogPack(packs, HarnessImage{Name: allowed.Name, ImageReference: currentImageRef})
		if !ok || currentPack.Name != allowedPack.Name || currentPack.ImageReference != allowedPack.ImageReference {
			continue
		}
		if currentImageRef == allowedPack.ImageReference {
			return HarnessPack{}, false
		}
		return allowedPack, true
	}
	return HarnessPack{}, false
}

// ImageReleaseTag returns the release tag of a pack image reference (such as
// "v0.17.0"), or the reference itself when no release tag is present.
func ImageReleaseTag(ref string) string {
	_, _, tag, digest := splitImageRef(ref)
	if digest == "" && tag != "" {
		return tag
	}
	return ref
}

// releaseTag accepts the tags OfficialImageTag produces for published
// releases: v0.4.1, or a prerelease such as v0.5.0-rc.1.
func releaseTag(tag string) bool {
	core, prerelease, hasPrerelease := strings.Cut(strings.TrimPrefix(tag, "v"), "-")
	if !strings.HasPrefix(tag, "v") || hasPrerelease && prerelease == "" {
		return false
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if part == "" || strings.Trim(part, "0123456789") != "" {
			return false
		}
	}
	return strings.Trim(prerelease, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ.-") == ""
}

// InstallationHarnessImages is the daemon-advertised catalog of official
// harness packs. Spawn still uses only names applied on a Project.
// packTag overrides the tag copied from defaultImage so a digest-pinned
// Capsule image can still advertise release-tagged official packs.
func InstallationHarnessImages(defaultImage, packTag string) []HarnessPack {
	defaultImage = strings.TrimSpace(defaultImage)
	if defaultImage == "" {
		defaultImage = LocalCapsuleImage
	}
	// The official packs install a native and a structured profile under the
	// pack name in images/capsule-<pack>/project.yaml, and a repository cannot
	// define profiles under a trusted name. The test harness is not part of
	// this catalog; tests and local end-to-end configuration allowlist it
	// explicitly.
	official := func(name string, modes ...HarnessInteractionMode) HarnessPack {
		if len(modes) == 0 {
			modes = []HarnessInteractionMode{HarnessInteractionNative, HarnessInteractionStructured}
		}
		return HarnessPack{
			HarnessImage: HarnessImage{
				Name:           name,
				ImageReference: officialPackImage(defaultImage, "meridian-capsule-"+name, packTag),
			},
			InteractionModes: modes,
		}
	}
	// Clients preselect the first entry.
	return []HarnessPack{
		official("opencode"),
		official("pi"),
		official("claude"),
		official("codex"),
		// The published DeepSeek Harness CLI ships no terminal UI.
		official("dsh", HarnessInteractionStructured),
		official("agy"),
		official("grok"),
	}
}

func officialPackImage(defaultImage, repository, packTag string) string {
	registry, _, derivedTag, _ := splitImageRef(defaultImage)
	tag := strings.TrimSpace(packTag)
	if tag == "" {
		tag = derivedTag
	}
	if tag == "" {
		tag = "dev"
	}
	if registry != "" {
		return registry + "/" + repository + ":" + tag
	}
	return repository + ":" + tag
}

func splitImageRef(ref string) (registry, name, tag, digest string) {
	ref = strings.TrimSpace(ref)
	if index := strings.LastIndex(ref, "@"); index >= 0 {
		digest = ref[index+1:]
		ref = ref[:index]
	}
	if index := strings.LastIndex(ref, ":"); index >= 0 && !strings.Contains(ref[index+1:], "/") {
		tag = ref[index+1:]
		ref = ref[:index]
	}
	if index := strings.LastIndex(ref, "/"); index >= 0 {
		return ref[:index], ref[index+1:], tag, digest
	}
	return "", ref, tag, digest
}

type ProposedBy string

const (
	DeliveryProposed   DeliveryState = "proposed"
	DeliveryQueued     DeliveryState = "queued"
	DeliveryCommitting DeliveryState = "committing"
	DeliveryPushing    DeliveryState = "pushing"
	DeliveryOpeningPR  DeliveryState = "opening_pr"
	DeliverySucceeded  DeliveryState = "succeeded"
	DeliveryFailed     DeliveryState = "failed"
	DeliveryRejected   DeliveryState = "rejected"

	DeliveryPush            DeliveryAction = "push"
	DeliveryOpenPullRequest DeliveryAction = "open_pull_request"

	ProposedByAgent    ProposedBy = "agent"
	ProposedByOperator ProposedBy = "operator"
)

// Delivery binds an explicit approval to exact reviewed Git objects. It
// contains bounded metadata only; credentials, diffs, and source content are
// deliberately absent. A proposed Delivery has no approval facts until the
// operator approves it.
type Delivery struct {
	ID                      DeliveryID
	CapsuleID               CapsuleID
	ProjectID               ProjectID
	State                   DeliveryState
	Action                  DeliveryAction
	ProposedBy              ProposedBy
	Approved                bool
	ApprovedAt              time.Time
	ExpectedCapsuleVersion  ResourceVersion
	ExpectedHEAD            string
	ExpectedTree            string
	RemoteBranch            string
	DestinationRef          string
	BaseBranch              string
	CommitMessage           string
	PullRequestTitle        string
	PullRequestBody         string
	ResultCommitSHA         string
	ResultPullRequestURL    string
	ResultPullRequestNumber int64
	Failure                 string
	IdempotencyKey          string
	CreatedAt               time.Time
	UpdatedAt               time.Time
	ResourceVersion         ResourceVersion
}

func (s DeliveryState) Valid() bool {
	switch s {
	case DeliveryProposed, DeliveryQueued, DeliveryCommitting, DeliveryPushing,
		DeliveryOpeningPR, DeliverySucceeded, DeliveryFailed, DeliveryRejected:
		return true
	default:
		return false
	}
}

func (s DeliveryState) Terminal() bool {
	return s == DeliverySucceeded || s == DeliveryFailed || s == DeliveryRejected
}

func (s DeliveryState) Executable() bool {
	return s == DeliveryQueued || s == DeliveryCommitting || s == DeliveryPushing ||
		s == DeliveryOpeningPR
}

func (p ProposedBy) Valid() bool {
	return p == ProposedByAgent || p == ProposedByOperator
}

func (a DeliveryAction) Valid() bool {
	return a == DeliveryPush || a == DeliveryOpenPullRequest
}

func CanTransitionDelivery(from, to DeliveryState) bool {
	if from == to {
		return true
	}
	if to == DeliveryFailed && from.Executable() {
		return true
	}
	switch from {
	case DeliveryProposed:
		return to == DeliveryQueued || to == DeliveryRejected
	case DeliveryQueued:
		return to == DeliveryCommitting || to == DeliveryPushing
	case DeliveryCommitting:
		return to == DeliveryPushing
	case DeliveryPushing:
		return to == DeliveryOpeningPR || to == DeliverySucceeded
	case DeliveryOpeningPR:
		return to == DeliverySucceeded
	default:
		return false
	}
}

func (d *Delivery) Transition(to DeliveryState, now time.Time) error {
	if !to.Valid() || !CanTransitionDelivery(d.State, to) {
		return fmt.Errorf("%w: Delivery %s to %s", ErrIllegalTransition, d.State, to)
	}
	d.State = to
	d.UpdatedAt = now.UTC()
	d.ResourceVersion++
	return nil
}

func (d Delivery) Validate() error {
	if d.ID == "" || d.CapsuleID == "" || d.ProjectID == "" || !d.State.Valid() ||
		!d.Action.Valid() || !d.ProposedBy.Valid() ||
		d.RemoteBranch == "" || d.DestinationRef != "refs/heads/"+d.RemoteBranch ||
		d.IdempotencyKey == "" || d.CreatedAt.IsZero() || d.UpdatedAt.IsZero() ||
		d.ResourceVersion <= 0 {
		return fmt.Errorf("%w: invalid Delivery", ErrInvalid)
	}
	unapproved := d.State == DeliveryProposed || d.State == DeliveryRejected
	if unapproved {
		if d.Approved || !d.ApprovedAt.IsZero() || d.ExpectedCapsuleVersion != 0 ||
			d.ExpectedHEAD != "" || d.ExpectedTree != "" {
			return fmt.Errorf("%w: proposed Delivery must not carry approval facts", ErrInvalid)
		}
	} else if !d.Approved || d.ApprovedAt.IsZero() || d.ExpectedCapsuleVersion <= 0 ||
		d.ExpectedHEAD == "" || d.ExpectedTree == "" {
		return fmt.Errorf("%w: approved Delivery is missing approval facts", ErrInvalid)
	}
	if len(d.ExpectedHEAD) > 128 || len(d.ExpectedTree) > 128 ||
		len(d.RemoteBranch) > 255 || len(d.BaseBranch) > 255 ||
		len(d.CommitMessage) > 16<<10 || len(d.PullRequestTitle) > 512 ||
		len(d.PullRequestBody) > 64<<10 || len(d.Failure) > 512 ||
		len(d.IdempotencyKey) > 200 || d.ResultPullRequestNumber < 0 {
		return fmt.Errorf("%w: Delivery metadata exceeds limits", ErrInvalid)
	}
	if d.Action == DeliveryPush &&
		(d.PullRequestTitle != "" || d.PullRequestBody != "" ||
			d.ResultPullRequestURL != "" || d.ResultPullRequestNumber != 0) {
		return fmt.Errorf("%w: push Delivery contains pull request metadata", ErrInvalid)
	}
	if d.State == DeliverySucceeded && d.ResultCommitSHA == "" {
		return fmt.Errorf("%w: succeeded Delivery has no resulting commit", ErrInvalid)
	}
	if (d.State == DeliveryFailed) != (d.Failure != "") {
		return fmt.Errorf("%w: invalid Delivery failure", ErrInvalid)
	}
	return nil
}

// Secret contains only an authenticated ciphertext envelope and metadata.
// Plaintext values must never cross the persistence port.
type Secret struct {
	// OwnerUserID is the user who owns this row (ADR 0046). Its JSON is only
	// the idempotency outcome: internal/httpapi maps this type to its own
	// response, which does not expose owners.
	OwnerUserID     UserID `json:",omitempty"`
	ID              SecretID
	Name            string
	Purpose         SecretPurpose
	EnvelopeVersion uint16
	KEKID           string
	KEKVersion      uint32
	Nonce           []byte
	Ciphertext      []byte
	CreatedAt       time.Time
	UpdatedAt       time.Time
	ResourceVersion ResourceVersion
}

func (p SecretPurpose) Valid() bool {
	switch p {
	case SecretGitHTTPS, SecretGitPush, SecretGitHubAPI, SecretHarnessEnv:
		return true
	default:
		return false
	}
}

func (s Secret) Validate() error {
	if s.ID == "" || s.Name == "" || !s.Purpose.Valid() || s.EnvelopeVersion == 0 ||
		s.KEKID == "" || s.KEKVersion == 0 || len(s.Nonce) != 12 ||
		len(s.Ciphertext) == 0 || s.CreatedAt.IsZero() || s.UpdatedAt.IsZero() ||
		s.ResourceVersion <= 0 {
		return fmt.Errorf("%w: invalid named secret envelope", ErrInvalid)
	}
	return nil
}

type CapsuleState string

const (
	CapsuleCreating  CapsuleState = "Creating"
	CapsulePreparing CapsuleState = "Preparing"
	CapsuleReady     CapsuleState = "Ready"
	CapsulePaused    CapsuleState = "Paused"
	CapsuleFailed    CapsuleState = "Failed"
	CapsuleSealed    CapsuleState = "Sealed"
	CapsuleDeleting  CapsuleState = "Deleting"
	CapsuleDeleted   CapsuleState = "Deleted"
)

type CapsuleIntent string

const (
	IntentReady   CapsuleIntent = "Ready"
	IntentPaused  CapsuleIntent = "Paused"
	IntentDeleted CapsuleIntent = "Deleted"
	IntentSealed  CapsuleIntent = "Sealed"
)

type Capsule struct {
	// OwnerUserID is the user who owns this row (ADR 0046). Its JSON is only
	// the idempotency outcome: internal/httpapi maps this type to its own
	// response, which does not expose owners.
	OwnerUserID        UserID `json:",omitempty"`
	Preparation        *PreparationProgress
	ID                 CapsuleID
	ProjectID          ProjectID
	TimelineID         TimelineID
	Name               string
	LauncherHarness    string
	State              CapsuleState
	DesiredState       CapsuleIntent
	ProviderResourceID string
	OriginMomentID     MomentID
	RestoreComplete    bool
	Maintenance        string
	Failure            string
	FailureCode        PullFailureCode
	ImageReference     string
	Startup            *StartupProgress
	Role               CapsuleRole
	LeadThreadID       ThreadID
	LinkID             ThreadLinkID
	// PromotedAt is set once a subagent becomes a main Capsule.
	PromotedAt time.Time
	// ExpiresAt is the estimated idle-deletion deadline reported by a provider
	// with an idle runtime lifetime (such as Kubernetes Agent Sandbox). It is
	// computed at read time and never persisted in SQLite.
	ExpiresAt       time.Time `json:",omitempty"`
	LastActivityAt  time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
	ResourceVersion ResourceVersion
}

func (c Capsule) WorkspaceImage(project Project) string {
	if strings.TrimSpace(c.ImageReference) != "" {
		return c.ImageReference
	}
	return project.ImageReference
}

type TimelineReason string

const (
	TimelineRoot   TimelineReason = "root"
	TimelineShard  TimelineReason = "shard"
	TimelineRewind TimelineReason = "rewind"
)

type Timeline struct {
	ID                 TimelineID
	ProjectID          ProjectID
	CapsuleID          CapsuleID
	ForkedFromMomentID MomentID
	Reason             TimelineReason
	CreatedAt          time.Time
}

type Moment struct {
	ID               MomentID
	ProjectID        ProjectID
	CapsuleID        CapsuleID
	TimelineID       TimelineID
	ParentMomentID   MomentID
	Name             string
	ArchiveSHA256    string
	ArchiveSize      int64
	ManifestSHA256   string
	ImageDigest      string
	ProjectSetupHash string
	GitBranch        string
	GitHEAD          string
	GitDirtySummary  string
	CreatedAt        time.Time
	Final            bool
	Kind             MomentKind
}

const (
	MomentTimeline   MomentKind = "timeline"
	MomentSetupCache MomentKind = "setup_cache"
)

// SetupMomentCache is the single replaceable cache root for a Project.
// Its Moment is internal and immutable; replacing the root makes the prior
// internal Moment unreachable by cache lookup and eligible for later CAS GC.
type SetupMomentCache struct {
	ProjectID  ProjectID
	ConfigHash string
	MomentID   MomentID
	CreatedAt  time.Time
}

func (r TimelineReason) Valid() bool {
	return r == TimelineRoot || r == TimelineShard || r == TimelineRewind
}

func (t Timeline) Validate() error {
	if t.ID == "" || t.ProjectID == "" || t.CapsuleID == "" || !t.Reason.Valid() {
		return fmt.Errorf("%w: invalid Timeline", ErrInvalid)
	}
	if t.Reason == TimelineRoot && t.ForkedFromMomentID != "" {
		return fmt.Errorf("%w: root Timeline cannot have a fork Moment", ErrInvalid)
	}
	if t.Reason != TimelineRoot && t.ForkedFromMomentID == "" {
		return fmt.Errorf("%w: descendant Timeline requires a fork Moment", ErrInvalid)
	}
	return nil
}

func (m Moment) Validate() error {
	kind := m.Kind
	if kind == "" {
		kind = MomentTimeline
	}
	if m.ID == "" || m.ProjectID == "" || m.CapsuleID == "" || m.TimelineID == "" ||
		m.Name == "" || len(m.Name) > 128 || !validSHA256(m.ArchiveSHA256) ||
		!validSHA256(m.ManifestSHA256) || m.ArchiveSize < 0 || m.ImageDigest == "" ||
		!validSHA256(m.ProjectSetupHash) ||
		(kind != MomentTimeline && kind != MomentSetupCache) {
		return fmt.Errorf("%w: invalid Moment", ErrInvalid)
	}
	return nil
}

func (c SetupMomentCache) Validate() error {
	if c.ProjectID == "" || c.MomentID == "" || !validSHA256(c.ConfigHash) ||
		c.CreatedAt.IsZero() {
		return fmt.Errorf("%w: invalid setup Moment cache", ErrInvalid)
	}
	return nil
}

func validSHA256(value string) bool {
	if len(value) != 64 || value != strings.ToLower(value) {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32
}

type Event struct {
	ID              EventID
	Sequence        int64
	AggregateType   string
	AggregateID     string
	Type            string
	Timestamp       time.Time
	ResourceVersion ResourceVersion
	Data            []byte
}

type RunState string

const (
	RunQueued     RunState = "Queued"
	RunStarting   RunState = "Starting"
	RunRunning    RunState = "Running"
	RunSucceeded  RunState = "Succeeded"
	RunFailed     RunState = "Failed"
	RunCancelling RunState = "Cancelling"
	RunCancelled  RunState = "Cancelled"
)

type Run struct {
	ID              RunID
	CapsuleID       CapsuleID
	Harness         string
	State           RunState
	ExitStatus      int
	HasExitStatus   bool
	Failure         string
	EventCursor     uint64
	CreatedAt       time.Time
	StartedAt       time.Time
	FinishedAt      time.Time
	UpdatedAt       time.Time
	ResourceVersion ResourceVersion
}

// ThreadState is the durable lifecycle of an explicit structured agent thread.
// Only Active threads accept appended messages.
type ThreadState string

const (
	ThreadActive   ThreadState = "active"
	ThreadPaused   ThreadState = "paused"
	ThreadArchived ThreadState = "archived"
	ThreadDeleted  ThreadState = "deleted"
)

type Thread struct {
	ID              ThreadID
	CapsuleID       CapsuleID
	State           ThreadState
	CurrentRunID    RunID
	AdapterID       string
	WrappedDEK      []byte
	KEKID           string
	KEKVersion      uint32
	EnvelopeVersion uint16
	MessageCount    int64
	EncryptedBytes  int64
	CreatedAt       time.Time
	UpdatedAt       time.Time
	DeletedAt       time.Time
	ResourceVersion ResourceVersion
	// PinnedAt is set while the operator has pinned this Thread (ADR 0059).
	// It is presentation only: it grants nothing and no authorization check
	// reads it. Only a live Thread of a main Capsule carries one.
	PinnedAt time.Time
}

type ThreadMessageRole string

const (
	ThreadRoleSystem    ThreadMessageRole = "system"
	ThreadRoleUser      ThreadMessageRole = "user"
	ThreadRoleAssistant ThreadMessageRole = "assistant"
	ThreadRoleTool      ThreadMessageRole = "tool"
)

type ThreadMessageKind string

const (
	ThreadMessagePrompt     ThreadMessageKind = "prompt"
	ThreadMessageResponse   ThreadMessageKind = "response"
	ThreadMessageToolCall   ThreadMessageKind = "tool_call"
	ThreadMessageToolResult ThreadMessageKind = "tool_result"
	ThreadMessageStatus     ThreadMessageKind = "status"
)

type ThreadBlockKind string

const (
	ThreadBlockText       ThreadBlockKind = "text"
	ThreadBlockJSON       ThreadBlockKind = "json"
	ThreadBlockToolCall   ThreadBlockKind = "tool_call"
	ThreadBlockToolResult ThreadBlockKind = "tool_result"
	ThreadBlockError      ThreadBlockKind = "error"
)

// ThreadMessage and ThreadBlock contain encrypted envelopes only. Plaintext
// transcript content must never cross the persistence port.
type ThreadMessage struct {
	ID        ThreadMessageID
	ThreadID  ThreadID
	Sequence  int64
	Role      ThreadMessageRole
	Kind      ThreadMessageKind
	CreatedAt time.Time
	Blocks    []ThreadBlock
}

type ThreadBlock struct {
	ID              ThreadBlockID
	ThreadID        ThreadID
	MessageID       ThreadMessageID
	MessageSequence int64
	Sequence        int64
	Kind            ThreadBlockKind
	EnvelopeVersion uint16
	Ciphertext      []byte
	CreatedAt       time.Time
}

// ThreadDelivery is a content-free durable acknowledgement for one controller
// frame. ControllerID is stable across retries and is also used by capsuled as
// defense-in-depth deduplication.
type ThreadDelivery struct {
	ThreadID     ThreadID
	MessageID    ThreadMessageID
	RunID        RunID
	ControllerID string
	DeliveredAt  time.Time
	CreatedAt    time.Time
}

type ProjectThreadIntentState string

const (
	ProjectThreadProvisioning ProjectThreadIntentState = "provisioning"
	ProjectThreadReady        ProjectThreadIntentState = "ready"
	ProjectThreadFailed       ProjectThreadIntentState = "failed"
)

// ProjectThreadIntent is the durable bridge between a Project-level session
// request and the ordinary Capsule-scoped Thread aggregate. PendingMessage is
// always an authenticated transcript envelope; plaintext never crosses the
// persistence port.
type ProjectThreadIntent struct {
	ID              ProjectThreadIntentID
	ProjectID       ProjectID
	CapsuleID       CapsuleID
	ThreadID        ThreadID
	RunID           RunID
	MessageID       ThreadMessageID
	CapsuleName     string
	RequestedName   string
	Harness         string
	IdempotencyKey  string
	State           ProjectThreadIntentState
	FailureCode     string
	FailureMessage  string
	WrappedDEK      []byte
	KEKID           string
	KEKVersion      uint32
	EnvelopeVersion uint16
	PendingMessage  ThreadMessage
	CreatedAt       time.Time
	UpdatedAt       time.Time
	ResourceVersion ResourceVersion
}

func (s ProjectThreadIntentState) Valid() bool {
	return s == ProjectThreadProvisioning || s == ProjectThreadReady || s == ProjectThreadFailed
}

func (i ProjectThreadIntent) Validate() error {
	if i.ID == "" || i.ProjectID == "" || i.CapsuleID == "" || i.ThreadID == "" ||
		i.RunID == "" || i.MessageID == "" || i.CapsuleName == "" ||
		len(i.CapsuleName) > 128 || len(i.RequestedName) > 128 ||
		i.Harness == "" || len(i.Harness) > 128 || i.IdempotencyKey == "" ||
		len(i.IdempotencyKey) > 200 || !i.State.Valid() || i.KEKID == "" ||
		i.KEKVersion == 0 || i.EnvelopeVersion == 0 || i.CreatedAt.IsZero() ||
		i.UpdatedAt.IsZero() || i.ResourceVersion <= 0 {
		return fmt.Errorf("%w: invalid Project Thread intent", ErrInvalid)
	}
	if i.PendingMessage.ID != i.MessageID || i.PendingMessage.ThreadID != i.ThreadID ||
		i.PendingMessage.Sequence != 1 || i.PendingMessage.Role != ThreadRoleUser ||
		i.PendingMessage.Kind != ThreadMessagePrompt {
		return fmt.Errorf("%w: invalid Project Thread pending message", ErrInvalid)
	}
	if err := i.PendingMessage.Validate(); err != nil {
		return err
	}
	switch i.State {
	case ProjectThreadProvisioning, ProjectThreadFailed:
		if len(i.WrappedDEK) != 64 {
			return fmt.Errorf("%w: missing Project Thread key envelope", ErrInvalid)
		}
	case ProjectThreadReady:
		if len(i.WrappedDEK) != 0 {
			return fmt.Errorf("%w: promoted Project Thread retained a duplicate key envelope", ErrInvalid)
		}
	}
	if len(i.FailureCode) > 64 || len(i.FailureMessage) > 256 ||
		(i.State == ProjectThreadFailed) != (i.FailureCode != "") {
		return fmt.Errorf("%w: invalid Project Thread failure metadata", ErrInvalid)
	}
	return nil
}

var (
	ErrNotFound          = errors.New("not found")
	ErrConflict          = errors.New("resource version conflict")
	ErrIllegalTransition = errors.New("illegal lifecycle transition")
	ErrInvalid           = errors.New("invalid input")
	ErrUnsupported       = errors.New("provider capability unsupported")
	ErrForbidden         = errors.New("forbidden")
	// ErrStartTimeout is a Capsule that did not become ready within the
	// provider's start budget. Retrying would only extend that budget.
	ErrStartTimeout      = errors.New("startup timed out")
	ErrResourceExhausted = errors.New("resource capacity exhausted")
	ErrCorrupt           = errors.New("artifact corruption")
	ErrTranscriptCorrupt = errors.New("transcript corruption")
	ErrKeyMismatch       = errors.New("transcript key mismatch")
	// ErrWorkspaceGit is a failed git status/diff/patch inside a Capsule.
	// It is not a lifecycle transition: Changes must not show
	// ErrIllegalTransition for capsuled git_failed.
	ErrWorkspaceGit = errors.New("workspace git command failed")
	// ErrRepositoryAccess is a clone the station must not retry. The public
	// message names the repository and never includes git output.
	ErrRepositoryAccess = errors.New("repository access denied")
	// ErrWorkspaceNoRepository is a workspace with no Git repository, such as
	// a Project created without one. It is an ErrWorkspaceGit, so callers
	// that only check for that keep working.
	ErrWorkspaceNoRepository = fmt.Errorf("%w: workspace has no Git repository", ErrWorkspaceGit)
	// ErrRuntimeStopped is a Capsule runtime that stopped outside Meridian
	// (for example a container engine restart) while its Capsule was Ready.
	// Its supervisor and process registry are gone. It is an
	// ErrIllegalTransition, so callers that only check for that still see an
	// inactive runtime; a paused runtime is not stopped.
	ErrRuntimeStopped = fmt.Errorf("%w: Capsule runtime stopped", ErrIllegalTransition)
	// ErrRuntimeDeleted is a Capsule runtime whose underlying provider resource
	// was deleted outside Meridian (for example after an idle TTL expired).
	// Both the runtime and its workspace are gone.
	ErrRuntimeDeleted = fmt.Errorf("%w: Capsule runtime was removed", ErrIllegalTransition)
	// ErrHarnessUnresponsive is a stop the harness did not answer. Meridian
	// ended the session anyway, so the Run is already terminal; the error
	// tells the caller the harness process may not have exited cleanly.
	ErrHarnessUnresponsive = errors.New("The harness did not stop; the session was ended.")
	// ErrNoGitHubToken is a token refresh sent to a Capsule that holds no
	// GitHub token: no session or shell there was given GitHub access. The
	// Station stops refreshing it instead of adding a token (ADR 0061).
	ErrNoGitHubToken = errors.New("capsule holds no GitHub token")
)

// MapCapsuleProtocolError translates a capsuled HTTP status and protocol code
// into a domain error. Unmapped statuses return nil so the caller keeps the
// original protocol error.
func MapCapsuleProtocolError(status int, code string) error {
	switch code {
	case "harness_dependency_install_failed":
		return ErrHarnessDependencies
	case "git_failed", "delivery_state_unavailable":
		return ErrWorkspaceGit
	case "git_no_repository":
		return ErrWorkspaceNoRepository
	case "repository_access":
		return ErrRepositoryAccess
	case "github_token_absent":
		return ErrNoGitHubToken
	case "models_unsupported", "effort_unsupported":
		return ErrUnsupported
	}
	switch status {
	case 404:
		return ErrNotFound
	case 429:
		return ErrResourceExhausted
	case 409:
		return ErrConflict
	case 400:
		return ErrInvalid
	case 422:
		if code == "structured_interaction_unavailable" ||
			strings.HasPrefix(code, "harness_configuration_") {
			return ErrUnsupported
		}
		return ErrIllegalTransition
	}
	return nil
}

func (s CapsuleState) Valid() bool {
	switch s {
	case CapsuleCreating, CapsulePreparing, CapsuleReady, CapsulePaused,
		CapsuleFailed, CapsuleSealed, CapsuleDeleting, CapsuleDeleted:
		return true
	default:
		return false
	}
}

func (s CapsuleState) Terminal() bool {
	return s == CapsuleSealed || s == CapsuleDeleted
}

func (s RunState) Valid() bool {
	switch s {
	case RunQueued, RunStarting, RunRunning, RunSucceeded, RunFailed, RunCancelling, RunCancelled:
		return true
	default:
		return false
	}
}

func (s RunState) Terminal() bool {
	return s == RunSucceeded || s == RunFailed || s == RunCancelled
}

func (s ThreadState) Valid() bool {
	switch s {
	case ThreadActive, ThreadPaused, ThreadArchived, ThreadDeleted:
		return true
	default:
		return false
	}
}

func (r ThreadMessageRole) Valid() bool {
	switch r {
	case ThreadRoleSystem, ThreadRoleUser, ThreadRoleAssistant, ThreadRoleTool:
		return true
	default:
		return false
	}
}

func (k ThreadMessageKind) Valid() bool {
	switch k {
	case ThreadMessagePrompt, ThreadMessageResponse, ThreadMessageToolCall,
		ThreadMessageToolResult, ThreadMessageStatus:
		return true
	default:
		return false
	}
}

func (k ThreadBlockKind) Valid() bool {
	switch k {
	case ThreadBlockText, ThreadBlockJSON, ThreadBlockToolCall, ThreadBlockToolResult, ThreadBlockError:
		return true
	default:
		return false
	}
}

// Pinnable reports whether a Thread in this state may carry a pin. Archiving
// or deleting a Thread clears its pin (ADR 0059).
func (s ThreadState) Pinnable() bool {
	return s == ThreadActive || s == ThreadPaused
}

func CanTransitionThread(from, to ThreadState) bool {
	if from == to {
		return true
	}
	switch from {
	case ThreadActive:
		return to == ThreadPaused || to == ThreadArchived || to == ThreadDeleted
	case ThreadPaused:
		return to == ThreadActive || to == ThreadArchived || to == ThreadDeleted
	case ThreadArchived:
		return to == ThreadDeleted
	default:
		return false
	}
}

func (t *Thread) Transition(to ThreadState, now time.Time) error {
	if !to.Valid() {
		return fmt.Errorf("%w: unknown Thread state", ErrInvalid)
	}
	if !CanTransitionThread(t.State, to) {
		return fmt.Errorf("%w: Thread lifecycle transition", ErrIllegalTransition)
	}
	t.State = to
	t.UpdatedAt = now.UTC()
	t.ResourceVersion++
	if !to.Pinnable() {
		t.PinnedAt = time.Time{}
	}
	if to == ThreadDeleted {
		t.DeletedAt = now.UTC()
		t.WrappedDEK = nil
		t.CurrentRunID = ""
	}
	return nil
}

func (t Thread) Validate() error {
	if t.ID == "" || t.CapsuleID == "" || !t.State.Valid() ||
		len(t.AdapterID) == 0 || len(t.AdapterID) > 128 ||
		t.ResourceVersion <= 0 || t.MessageCount < 0 || t.EncryptedBytes < 0 ||
		t.CreatedAt.IsZero() || t.UpdatedAt.IsZero() {
		return fmt.Errorf("%w: invalid Thread", ErrInvalid)
	}
	if !t.PinnedAt.IsZero() && !t.State.Pinnable() {
		return fmt.Errorf("%w: only a live Thread can be pinned", ErrInvalid)
	}
	if t.State == ThreadDeleted {
		if len(t.WrappedDEK) != 0 || t.DeletedAt.IsZero() {
			return fmt.Errorf("%w: invalid deleted Thread", ErrInvalid)
		}
		return nil
	}
	if len(t.WrappedDEK) == 0 || t.KEKID == "" || len(t.KEKID) > 128 ||
		t.KEKVersion == 0 || t.EnvelopeVersion == 0 || !t.DeletedAt.IsZero() {
		return fmt.Errorf("%w: invalid Thread key envelope", ErrInvalid)
	}
	return nil
}

func (m ThreadMessage) Validate() error {
	if m.ID == "" || m.ThreadID == "" || m.Sequence <= 0 ||
		!m.Role.Valid() || !m.Kind.Valid() || m.CreatedAt.IsZero() ||
		len(m.Blocks) == 0 {
		return fmt.Errorf("%w: invalid ThreadMessage", ErrInvalid)
	}
	for index := range m.Blocks {
		block := &m.Blocks[index]
		if block.ID == "" || block.ThreadID != m.ThreadID || block.MessageID != m.ID ||
			block.MessageSequence != m.Sequence || block.Sequence != int64(index+1) ||
			!block.Kind.Valid() || block.EnvelopeVersion == 0 ||
			len(block.Ciphertext) == 0 || block.CreatedAt.IsZero() {
			return fmt.Errorf("%w: invalid ThreadBlock", ErrInvalid)
		}
	}
	return nil
}

func CanTransitionRun(from, to RunState) bool {
	if from == to {
		return true
	}
	switch from {
	case RunQueued:
		return to == RunStarting || to == RunCancelling || to == RunFailed
	case RunStarting:
		return to == RunRunning || to == RunSucceeded || to == RunFailed || to == RunCancelling || to == RunCancelled
	case RunRunning:
		return to == RunSucceeded || to == RunFailed || to == RunCancelling || to == RunCancelled
	case RunCancelling:
		return to == RunCancelled || to == RunFailed
	default:
		return false
	}
}

func (r *Run) Transition(to RunState, now time.Time) error {
	if !to.Valid() {
		return fmt.Errorf("%w: unknown Run state %q", ErrInvalid, to)
	}
	if !CanTransitionRun(r.State, to) {
		return fmt.Errorf("%w: Run %s to %s", ErrIllegalTransition, r.State, to)
	}
	r.State = to
	r.UpdatedAt = now.UTC()
	r.ResourceVersion++
	if to == RunStarting && r.StartedAt.IsZero() {
		r.StartedAt = now.UTC()
	}
	if to.Terminal() {
		r.FinishedAt = now.UTC()
	}
	return nil
}

func CanTransition(from, to CapsuleState) bool {
	if from == to {
		return true
	}
	switch from {
	case CapsuleCreating:
		return to == CapsulePreparing || to == CapsuleFailed || to == CapsuleDeleting
	case CapsulePreparing:
		return to == CapsuleReady || to == CapsuleFailed || to == CapsuleDeleting
	case CapsuleReady:
		return to == CapsulePaused || to == CapsuleFailed || to == CapsuleSealed || to == CapsuleDeleting
	case CapsulePaused:
		return to == CapsuleReady || to == CapsuleFailed || to == CapsuleSealed || to == CapsuleDeleting
	case CapsuleFailed:
		return to == CapsuleCreating || to == CapsulePreparing || to == CapsuleReady ||
			to == CapsulePaused || to == CapsuleDeleting
	case CapsuleDeleting:
		return to == CapsuleDeleted || to == CapsuleFailed
	case CapsuleSealed:
		// Project deletion cleans a sealed Capsule's owned container. The
		// public Capsule delete API still rejects terminal states.
		return to == CapsuleDeleting
	case CapsuleDeleted:
		return false
	default:
		return false
	}
}

func (c *Capsule) Transition(to CapsuleState, now time.Time) error {
	if !to.Valid() {
		return fmt.Errorf("%w: unknown state %q", ErrInvalid, to)
	}
	if !CanTransition(c.State, to) {
		return fmt.Errorf("%w: %s to %s", ErrIllegalTransition, c.State, to)
	}
	c.State = to
	c.UpdatedAt = now.UTC()
	c.ResourceVersion++
	return nil
}

func (c Capsule) CanMutate() error {
	if c.State.Terminal() {
		return fmt.Errorf("%w: capsule is %s", ErrIllegalTransition, c.State)
	}
	if c.Maintenance != "" {
		return fmt.Errorf("%w: capsule maintenance %q is active", ErrConflict, c.Maintenance)
	}
	return nil
}
