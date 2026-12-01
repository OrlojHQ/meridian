package domain

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCapsuleTransitionTable(t *testing.T) {
	states := []CapsuleState{
		CapsuleCreating, CapsulePreparing, CapsuleReady, CapsulePaused,
		CapsuleFailed, CapsuleSealed, CapsuleDeleting, CapsuleDeleted,
	}
	legal := map[[2]CapsuleState]bool{
		{CapsuleCreating, CapsulePreparing}: true,
		{CapsuleCreating, CapsuleFailed}:    true,
		{CapsuleCreating, CapsuleDeleting}:  true,
		{CapsulePreparing, CapsuleReady}:    true,
		{CapsulePreparing, CapsuleFailed}:   true,
		{CapsulePreparing, CapsuleDeleting}: true,
		{CapsuleReady, CapsulePaused}:       true,
		{CapsuleReady, CapsuleFailed}:       true,
		{CapsuleReady, CapsuleSealed}:       true,
		{CapsuleReady, CapsuleDeleting}:     true,
		{CapsulePaused, CapsuleReady}:       true,
		{CapsulePaused, CapsuleFailed}:      true,
		{CapsulePaused, CapsuleSealed}:      true,
		{CapsulePaused, CapsuleDeleting}:    true,
		{CapsuleFailed, CapsuleCreating}:    true,
		{CapsuleFailed, CapsulePreparing}:   true,
		{CapsuleFailed, CapsuleReady}:       true,
		{CapsuleFailed, CapsulePaused}:      true,
		{CapsuleFailed, CapsuleDeleting}:    true,
		{CapsuleDeleting, CapsuleDeleted}:   true,
		{CapsuleDeleting, CapsuleFailed}:    true,
		{CapsuleSealed, CapsuleDeleting}:    true,
	}
	for _, from := range states {
		for _, to := range states {
			want := from == to || legal[[2]CapsuleState{from, to}]
			if got := CanTransition(from, to); got != want {
				t.Errorf("CanTransition(%s, %s) = %t, want %t", from, to, got, want)
			}
		}
	}
}

func TestTerminalCapsulesRejectMutations(t *testing.T) {
	for _, state := range []CapsuleState{CapsuleSealed, CapsuleDeleted} {
		capsule := Capsule{State: state}
		if err := capsule.CanMutate(); !errors.Is(err, ErrIllegalTransition) {
			t.Errorf("%s CanMutate error = %v", state, err)
		}
		if err := capsule.Transition(CapsuleReady, time.Now()); !errors.Is(err, ErrIllegalTransition) {
			t.Errorf("%s transition error = %v", state, err)
		}
	}
}

func TestRunTransitionTableAndTerminalStates(t *testing.T) {
	states := []RunState{
		RunQueued, RunStarting, RunRunning, RunSucceeded, RunFailed, RunCancelling, RunCancelled,
	}
	legal := map[[2]RunState]bool{
		{RunQueued, RunStarting}:      true,
		{RunQueued, RunCancelling}:    true,
		{RunQueued, RunFailed}:        true,
		{RunStarting, RunRunning}:     true,
		{RunStarting, RunSucceeded}:   true,
		{RunStarting, RunFailed}:      true,
		{RunStarting, RunCancelling}:  true,
		{RunStarting, RunCancelled}:   true,
		{RunRunning, RunSucceeded}:    true,
		{RunRunning, RunFailed}:       true,
		{RunRunning, RunCancelling}:   true,
		{RunRunning, RunCancelled}:    true,
		{RunCancelling, RunCancelled}: true,
		{RunCancelling, RunFailed}:    true,
	}
	for _, from := range states {
		for _, to := range states {
			want := from == to || legal[[2]RunState{from, to}]
			if got := CanTransitionRun(from, to); got != want {
				t.Errorf("CanTransitionRun(%s, %s) = %t, want %t", from, to, got, want)
			}
		}
	}
	for _, terminal := range []RunState{RunSucceeded, RunFailed, RunCancelled} {
		run := Run{State: terminal, ResourceVersion: 1}
		if err := run.Transition(RunRunning, time.Now()); !errors.Is(err, ErrIllegalTransition) {
			t.Errorf("%s transition error = %v", terminal, err)
		}
	}
}

func TestTimelineValidationRejectsInvalidLineageShapes(t *testing.T) {
	root := Timeline{
		ID: "timeline", ProjectID: "project", CapsuleID: "capsule",
		Reason: TimelineRoot, CreatedAt: time.Now(),
	}
	if err := root.Validate(); err != nil {
		t.Fatal(err)
	}
	root.ForkedFromMomentID = "moment"
	if err := root.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("root fork validation = %v", err)
	}
	root.Reason = TimelineShard
	root.ForkedFromMomentID = ""
	if err := root.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("descendant validation = %v", err)
	}
}

func TestThreadTransitionTableAndCryptoShred(t *testing.T) {
	states := []ThreadState{ThreadActive, ThreadPaused, ThreadArchived, ThreadDeleted}
	legal := map[[2]ThreadState]bool{
		{ThreadActive, ThreadPaused}:    true,
		{ThreadActive, ThreadArchived}:  true,
		{ThreadActive, ThreadDeleted}:   true,
		{ThreadPaused, ThreadActive}:    true,
		{ThreadPaused, ThreadArchived}:  true,
		{ThreadPaused, ThreadDeleted}:   true,
		{ThreadArchived, ThreadDeleted}: true,
	}
	for _, from := range states {
		for _, to := range states {
			want := from == to || legal[[2]ThreadState{from, to}]
			if got := CanTransitionThread(from, to); got != want {
				t.Errorf("CanTransitionThread(%s, %s) = %t, want %t", from, to, got, want)
			}
		}
	}
	now := time.Now()
	thread := Thread{
		State: ThreadActive, WrappedDEK: []byte("wrapped"), CurrentRunID: "run",
		ResourceVersion: 1,
	}
	if err := thread.Transition(ThreadDeleted, now); err != nil {
		t.Fatal(err)
	}
	if thread.WrappedDEK != nil || thread.CurrentRunID != "" || thread.DeletedAt.IsZero() ||
		thread.ResourceVersion != 2 {
		t.Fatalf("crypto-shredded Thread = %#v", thread)
	}
}

func TestThreadMessageSequenceShape(t *testing.T) {
	now := time.Now().UTC()
	for blockCount := 1; blockCount <= 128; blockCount++ {
		message := ThreadMessage{
			ID: "message", ThreadID: "thread", Sequence: 42,
			Role: ThreadRoleAssistant, Kind: ThreadMessageResponse, CreatedAt: now,
		}
		for sequence := 1; sequence <= blockCount; sequence++ {
			message.Blocks = append(message.Blocks, ThreadBlock{
				ID: "block", ThreadID: message.ThreadID, MessageID: message.ID,
				MessageSequence: message.Sequence, Sequence: int64(sequence),
				Kind: ThreadBlockText, EnvelopeVersion: 1,
				Ciphertext: []byte("ciphertext"), CreatedAt: now,
			})
		}
		if err := message.Validate(); err != nil {
			t.Fatalf("block count %d: %v", blockCount, err)
		}
		message.Blocks[len(message.Blocks)-1].Sequence++
		if err := message.Validate(); !errors.Is(err, ErrInvalid) {
			t.Fatalf("out-of-order block count %d: %v", blockCount, err)
		}
	}
}

func TestImageForHarnessAllowlist(t *testing.T) {
	project := Project{ImageReference: "meridian-capsule:dev"}
	image, err := project.ImageForHarness("mock")
	if err != nil || image != "meridian-capsule:dev" {
		t.Fatalf("default image = %q, %v", image, err)
	}

	project.HarnessImages = []HarnessImage{
		{Name: "opencode", ImageReference: "meridian-capsule-opencode:dev"},
		{Name: "mock", ImageReference: "meridian-capsule:dev"},
	}
	image, err = project.ImageForHarness("opencode")
	if err != nil || image != "meridian-capsule-opencode:dev" {
		t.Fatalf("allowlisted image = %q, %v", image, err)
	}
	if _, err := project.ImageForHarness("pi"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown harness error = %v", err)
	}
	if _, err := ParseHarnessImageSpec("opencode"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bare name error = %v", err)
	}
	items, err := ParseHarnessImageSpecs("opencode=meridian-capsule-opencode:dev, mock=meridian-capsule:dev")
	if err != nil || len(items) != 2 || items[0].Name != "opencode" {
		t.Fatalf("specs = %#v, %v", items, err)
	}
	byName := func(items []HarnessPack) map[string]string {
		images := make(map[string]string, len(items))
		for _, item := range items {
			images[item.Name] = item.ImageReference
		}
		return images
	}
	catalog := InstallationHarnessImages("meridian-capsule:dev", "")
	var order []string
	for _, item := range catalog {
		order = append(order, item.Name)
	}
	if strings.Join(order, ",") != "opencode,pi,claude,codex,dsh,agy,grok" {
		t.Fatalf("catalog order = %v; clients preselect the first entry", order)
	}
	if _, ok := byName(catalog)["mock"]; ok {
		t.Fatal("mock is test-only and must not be in the installation catalog")
	}
	if got := byName(catalog); got["opencode"] != "meridian-capsule-opencode:dev" || got["pi"] != "meridian-capsule-pi:dev" ||
		got["claude"] != "meridian-capsule-claude:dev" || got["codex"] != "meridian-capsule-codex:dev" ||
		got["dsh"] != "meridian-capsule-dsh:dev" || got["grok"] != "meridian-capsule-grok:dev" {
		t.Fatalf("catalog = %#v", catalog)
	}
	if got := byName(InstallationHarnessImages("ghcr.io/orlojhq/meridian-capsule:v1.2.3", "")); got["opencode"] != "ghcr.io/orlojhq/meridian-capsule-opencode:v1.2.3" ||
		got["pi"] != "ghcr.io/orlojhq/meridian-capsule-pi:v1.2.3" ||
		got["claude"] != "ghcr.io/orlojhq/meridian-capsule-claude:v1.2.3" ||
		got["codex"] != "ghcr.io/orlojhq/meridian-capsule-codex:v1.2.3" ||
		got["dsh"] != "ghcr.io/orlojhq/meridian-capsule-dsh:v1.2.3" ||
		got["grok"] != "ghcr.io/orlojhq/meridian-capsule-grok:v1.2.3" {
		t.Fatalf("published catalog = %#v", got)
	}
	const pinnedCapsule = "ghcr.io/orlojhq/meridian-capsule@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if got := byName(InstallationHarnessImages(pinnedCapsule, "v1.2.3")); got["opencode"] != "ghcr.io/orlojhq/meridian-capsule-opencode:v1.2.3" {
		t.Fatalf("digest-pinned catalog = %#v", got)
	}
	if got := byName(InstallationHarnessImages(pinnedCapsule, "")); got["opencode"] != "ghcr.io/orlojhq/meridian-capsule-opencode:dev" {
		t.Fatalf("digest-only catalog = %#v", got)
	}
	if got := byName(InstallationHarnessImages("localhost:5000/orloj/meridian-capsule:v9", "")); got["opencode"] != "localhost:5000/orloj/meridian-capsule-opencode:v9" {
		t.Fatalf("mirrored catalog = %#v", got)
	}
	if DefaultCapsuleImage("dev") != LocalCapsuleImage ||
		DefaultCapsuleImage("1.2.3-next") != LocalCapsuleImage ||
		DefaultCapsuleImage("1.2.3") != "ghcr.io/orlojhq/meridian-capsule:v1.2.3" ||
		DefaultCapsuleImage("v1.2.3") != "ghcr.io/orlojhq/meridian-capsule:v1.2.3" {
		t.Fatalf("defaults = %q %q %q %q", DefaultCapsuleImage("dev"), DefaultCapsuleImage("1.2.3-next"), DefaultCapsuleImage("1.2.3"), DefaultCapsuleImage("v1.2.3"))
	}
	if RegistryQualifiedImage("meridian-capsule:dev") ||
		!RegistryQualifiedImage("ghcr.io/orlojhq/meridian-capsule:v1.2.3") ||
		!RegistryQualifiedImage("localhost:5000/orloj/meridian-capsule:v9") {
		t.Fatal("registry qualification mismatch")
	}
}

func TestMapCapsuleProtocolError(t *testing.T) {
	if got := MapCapsuleProtocolError(422, "git_failed"); !errors.Is(got, ErrWorkspaceGit) {
		t.Fatalf("git_failed = %v", got)
	}
	if errors.Is(MapCapsuleProtocolError(422, "git_failed"), ErrIllegalTransition) {
		t.Fatal("git_failed must not be an illegal lifecycle transition")
	}
	if errors.Is(MapCapsuleProtocolError(422, "git_failed"), ErrWorkspaceNoRepository) {
		t.Fatal("git_failed must not report a missing repository")
	}
	// An older supervisor reports a failed delivery inspection, including a
	// workspace with no repository, as delivery_state_unavailable.
	deliveryState := MapCapsuleProtocolError(422, "delivery_state_unavailable")
	if !errors.Is(deliveryState, ErrWorkspaceGit) || errors.Is(deliveryState, ErrIllegalTransition) {
		t.Fatalf("delivery_state_unavailable = %v", deliveryState)
	}
	noRepository := MapCapsuleProtocolError(422, "git_no_repository")
	if !errors.Is(noRepository, ErrWorkspaceNoRepository) || !errors.Is(noRepository, ErrWorkspaceGit) {
		t.Fatalf("git_no_repository = %v", noRepository)
	}
	if errors.Is(noRepository, ErrIllegalTransition) {
		t.Fatal("git_no_repository must not be an illegal lifecycle transition")
	}
	if got := MapCapsuleProtocolError(422, "structured_interaction_unavailable"); !errors.Is(got, ErrUnsupported) {
		t.Fatalf("structured_interaction_unavailable = %v", got)
	}
	if got := MapCapsuleProtocolError(422, "harness_configuration_invalid"); !errors.Is(got, ErrUnsupported) {
		t.Fatalf("harness_configuration_invalid = %v", got)
	}
	if got := MapCapsuleProtocolError(422, "secrets_unresolved"); !errors.Is(got, ErrIllegalTransition) {
		t.Fatalf("other 422 = %v", got)
	}
	if got := MapCapsuleProtocolError(404, "missing"); !errors.Is(got, ErrNotFound) {
		t.Fatalf("404 = %v", got)
	}
	if got := MapCapsuleProtocolError(500, "internal"); got != nil {
		t.Fatalf("unmapped status = %v", got)
	}
}

func TestOfficialPacksFollowTheInstallationRelease(t *testing.T) {
	packs := InstallationHarnessImages("ghcr.io/orlojhq/meridian-capsule:v0.4.1", "")
	current := "ghcr.io/orlojhq/meridian-capsule-codex:v0.4.1"
	for _, tc := range []struct {
		name, image, want string
	}{
		{"older release follows", "ghcr.io/orlojhq/meridian-capsule-codex:v0.4.0", current},
		{"prerelease follows", "ghcr.io/orlojhq/meridian-capsule-codex:v0.5.0-rc.1", current},
		{"same release", current, current},
		{"digest pin is kept", "ghcr.io/orlojhq/meridian-capsule-codex:v0.4.0@sha256:" + strings.Repeat("a", 64), "ghcr.io/orlojhq/meridian-capsule-codex:v0.4.0@sha256:" + strings.Repeat("a", 64)},
		{"custom tag is kept", "ghcr.io/orlojhq/meridian-capsule-codex:my-fork", "ghcr.io/orlojhq/meridian-capsule-codex:my-fork"},
		{"other registry is kept", "example.test/meridian-capsule-codex:v0.4.0", "example.test/meridian-capsule-codex:v0.4.0"},
		{"other repository is kept", "ghcr.io/orlojhq/meridian-capsule-claude:v0.4.0", "ghcr.io/orlojhq/meridian-capsule-claude:v0.4.0"},
		{"incomplete version is kept", "ghcr.io/orlojhq/meridian-capsule-codex:v0.4", "ghcr.io/orlojhq/meridian-capsule-codex:v0.4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveHarnessImage(packs, HarnessImage{Name: "codex", ImageReference: tc.image}); got != tc.want {
				t.Fatalf("ResolveHarnessImage(%s) = %s, want %s", tc.image, got, tc.want)
			}
		})
	}
	// A pack is matched by name too: another harness never adopts codex.
	if got := ResolveHarnessImage(packs, HarnessImage{Name: "custom", ImageReference: "ghcr.io/orlojhq/meridian-capsule-codex:v0.4.0"}); got != "ghcr.io/orlojhq/meridian-capsule-codex:v0.4.0" {
		t.Fatalf("custom harness adopted the codex pack: %s", got)
	}
	// A daemon without a catalog uses every reference as written.
	if got := ResolveHarnessImage(nil, HarnessImage{Name: "codex", ImageReference: "ghcr.io/orlojhq/meridian-capsule-codex:v0.4.0"}); got != "ghcr.io/orlojhq/meridian-capsule-codex:v0.4.0" {
		t.Fatalf("no catalog changed the image: %s", got)
	}
	// Modes come from the current pack, so an older dsh pack still has no terminal.
	old := HarnessImage{Name: "dsh", ImageReference: "ghcr.io/orlojhq/meridian-capsule-dsh:v0.4.0"}
	if !NativeUnsupported(packs, old) || StructuredUnsupported(packs, old) {
		t.Fatal("an older official dsh pack lost the catalog's interaction modes")
	}
}
