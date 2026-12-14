package capsuleproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/internal/coordproto"
)

func TestGitLargeEscapedResponsesAndTruncation(t *testing.T) {
	workspace := t.TempDir()
	runGitFixture(t, workspace)
	client, closeServer := browseTestClient(t, workspace)
	defer closeServer()
	ctx := t.Context()

	// Each '<' expands to six bytes on the wire. Neither the ordinary
	// 64 KiB client limit nor the raw patch budget can decode that JSON.
	tracked := filepath.Join(workspace, "tracked.txt")
	edit := bytes.Repeat([]byte("<"), 64<<10)
	if err := os.WriteFile(tracked, edit, 0o600); err != nil {
		t.Fatal(err)
	}
	diff, err := client.GitDiff(ctx)
	if err != nil || diff.Truncated || !strings.Contains(diff.Content, string(edit)) {
		t.Fatalf("diff: bytes=%d truncated=%t err=%v", len(diff.Content), diff.Truncated, err)
	}
	patch, err := client.GitPatch(ctx, GitPatchRequest{IncludePatch: true, MaxBytes: 128 << 10})
	if err != nil || patch.Truncated || !strings.Contains(patch.Patch, string(edit)) {
		t.Fatalf("patch: bytes=%d truncated=%t err=%v", len(patch.Patch), patch.Truncated, err)
	}

	// Exceed both raw caps by more than a pipe buffer. A writer that stops
	// copying on overflow kills Git with SIGPIPE instead of returning a prefix.
	edit = append(edit, bytes.Repeat([]byte("x"), coordproto.MaxPatchBytes+1<<20)...)
	if err := os.WriteFile(tracked, edit, 0o600); err != nil {
		t.Fatal(err)
	}
	diff, err = client.GitDiff(ctx)
	if err != nil || !diff.Truncated || int64(len(diff.Content)) != defaultOutputLimit {
		t.Fatalf("large diff: bytes=%d truncated=%t err=%v", len(diff.Content), diff.Truncated, err)
	}
	for _, limit := range []int{0, coordproto.MaxPatchBytes} {
		patch, err := client.GitPatch(ctx, GitPatchRequest{IncludePatch: true, MaxBytes: limit})
		want := max(limit, coordproto.DefaultPatchBytes)
		if err != nil || !patch.Truncated || len(patch.Patch) != want || patch.FilesChanged != 1 {
			t.Fatalf("patch limit %d: bytes=%d truncated=%t files=%d err=%v",
				limit, len(patch.Patch), patch.Truncated, patch.FilesChanged, err)
		}
	}

	for i := range 320 {
		name := fmt.Sprintf("%03d-%s", i, strings.Repeat("&", 220))
		if err := os.WriteFile(filepath.Join(workspace, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	status, err := client.GitStatus(ctx)
	if err != nil || status.Truncated || !strings.Contains(status.Content, "319-&&") {
		t.Fatalf("status: bytes=%d truncated=%t err=%v", len(status.Content), status.Truncated, err)
	}
}

func TestGitPrefixDoesNotSplitUTF8(t *testing.T) {
	for limit, want := range map[int]string{1: "a", 2: "a", 3: "a", 4: "a", 5: "a🌑", 6: "a🌑b"} {
		prefix := prefixWriter{max: limit}
		for _, value := range []byte("a🌑b") {
			_, _ = prefix.Write([]byte{value})
		}
		if got := prefix.gitText(); got != want || prefix.truncated != (limit < 6) {
			t.Errorf("budget %d: got %q, truncated=%t", limit, got, prefix.truncated)
		}
	}
}

func TestGitFailureAfterTruncation(t *testing.T) {
	workspace := t.TempDir()
	runGitFixture(t, workspace)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nprintf 'overflow'\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	server, err := NewServer(ServerConfig{Token: testToken, Workspace: workspace, DiffLimit: 1})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := newAuthenticatedTestServer(t, server)
	client, _ := NewClient(httpServer.URL, testToken, httpServer.Client())
	var protocolError *Error
	if _, err := client.GitDiff(t.Context()); !errors.As(err, &protocolError) || protocolError.Code != "git_failed" {
		t.Fatalf("Git failure after overflow = %v", err)
	}
}

func TestGitReportsWorkspaceWithoutRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "notes.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	client, closeServer := browseTestClient(t, workspace)
	defer closeServer()

	calls := map[string]func() error{
		"status": func() error { _, err := client.GitStatus(context.Background()); return err },
		"diff":   func() error { _, err := client.GitDiff(context.Background()); return err },
		"patch": func() error {
			_, err := client.GitPatch(context.Background(), GitPatchRequest{})
			return err
		},
	}
	for name, call := range calls {
		var protocolError *Error
		if err := call(); !errors.As(err, &protocolError) ||
			protocolError.Status != http.StatusUnprocessableEntity ||
			protocolError.Code != "git_no_repository" {
			t.Fatalf("%s without a repository = %v", name, err)
		}
	}
}

func TestGitFailureInsideRepositoryStaysGitFailed(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	workspace := t.TempDir()
	// A .git that is not a repository makes git fail without the workspace
	// looking repository-less.
	if err := os.WriteFile(filepath.Join(workspace, ".git"), []byte("not a gitdir\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	client, closeServer := browseTestClient(t, workspace)
	defer closeServer()

	var protocolError *Error
	if _, err := client.GitStatus(context.Background()); !errors.As(err, &protocolError) ||
		protocolError.Code != "git_failed" {
		t.Fatalf("broken .git = %v", err)
	}
}
