package githubci

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReadCommitCombinesChecksAndStatuses(t *testing.T) {
	var sawToken bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.String(), "token") || strings.Contains(r.Header.Get("Authorization"), "ghp_") == false && r.URL.Path != "" {
		}
		if auth := r.Header.Get("Authorization"); auth != "Bearer ghp_testtokenvalue" {
			t.Errorf("authorization = %q", auth)
		}
		sawToken = true
		switch {
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"check_runs": []map[string]any{{
					"id": 9, "name": "build", "status": "completed", "conclusion": "failure",
					"html_url": "https://github.com/orloj/meridian/runs/9",
					"output":   map[string]string{"title": "build", "summary": "summary line"},
				}},
			})
		case strings.Contains(r.URL.Path, "/annotations"):
			_ = json.NewEncoder(w).Encode([]map[string]string{{"message": "assertion failed"}})
		case strings.HasSuffix(r.URL.Path, "/status"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statuses": []map[string]any{{
					"context": "ci/lint", "state": "success", "description": "ok",
					"target_url": "https://example.com/lint",
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := New(server.Client())
	client.APIBase = server.URL
	snapshot, err := client.ReadCommit(context.Background(), "ghp_testtokenvalue", "orloj", "meridian", strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	if !sawToken || len(snapshot.Checks) != 2 {
		t.Fatalf("checks = %#v", snapshot.Checks)
	}
	if snapshot.Checks[0].Conclusion != "failure" || !strings.Contains(snapshot.Checks[0].Detail, "assertion failed") {
		t.Fatalf("check = %#v", snapshot.Checks[0])
	}
	if snapshot.Checks[1].Name != "ci/lint" || snapshot.Checks[1].Conclusion != "success" {
		t.Fatalf("status = %#v", snapshot.Checks[1])
	}
}

func TestReadCommitKeeps403OffTheLogin(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"Resource protected by organization SAML enforcement"}`, http.StatusForbidden)
	}))
	defer server.Close()
	client := New(server.Client())
	client.APIBase = server.URL
	_, err := client.ReadCommit(context.Background(), "ghp_testtokenvalue", "orloj", "meridian", strings.Repeat("b", 40))
	status, ok := err.(*StatusError)
	if !ok || status.Status != http.StatusForbidden || status.Reason != "" {
		t.Fatalf("err = %#v", err)
	}
	if strings.Contains(err.Error(), "ghp_") || strings.Contains(err.Error(), "SAML") {
		t.Fatalf("error leaked detail: %v", err)
	}
}

func TestReadCommitMarks401AsTheLogin(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
	}))
	defer server.Close()
	client := New(server.Client())
	client.APIBase = server.URL
	_, err := client.ReadCommit(context.Background(), "ghp_testtokenvalue", "orloj", "meridian", strings.Repeat("c", 40))
	status, ok := err.(*StatusError)
	if !ok || status.Status != http.StatusUnauthorized || status.Reason != "invalid" {
		t.Fatalf("err = %#v", err)
	}
}

func TestWriteChecksSectionReplacesTheMarkerOnly(t *testing.T) {
	var patched string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(r.URL.RawQuery, "token") || strings.Contains(string(body), "ghp_") {
			t.Errorf("token leaked into %s %s", r.URL, body)
		}
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"body": "Please review.\n\n<!-- meridian-checks -->\nold\n<!-- /meridian-checks -->\n",
			})
			return
		}
		patched = string(body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client := New(server.Client())
	client.APIBase = server.URL
	section := "<!-- meridian-checks -->\n## Meridian checks\n\n- failure `build`\n<!-- /meridian-checks -->\n"
	if err := client.WriteChecksSection(context.Background(), "ghp_testtokenvalue", "orloj", "meridian", 7, section); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patched, "Please review.") || !strings.Contains(patched, "failure `build`") || strings.Contains(patched, "old") {
		t.Fatalf("patched = %s", patched)
	}
}

func TestReadPullRequestAndFindForCommit(t *testing.T) {
	sha := strings.Repeat("d", 40)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/orloj/meridian/pulls/12":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 12, "html_url": "https://github.com/orloj/meridian/pull/12",
				"state": "closed", "merged": true, "head": map[string]string{"sha": sha},
			})
		case "/repos/orloj/meridian/commits/" + sha + "/pulls":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"number": 9, "html_url": "https://github.com/orloj/meridian/pull/9", "state": "closed", "head": map[string]string{"sha": sha}},
				{"number": 12, "html_url": "https://github.com/orloj/meridian/pull/12", "state": "open", "head": map[string]string{"sha": sha}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := New(server.Client())
	client.APIBase = server.URL

	pr, err := client.ReadPullRequest(context.Background(), "ghs_tok", "orloj", "meridian", 12)
	if err != nil || pr.Number != 12 || pr.State != "merged" || pr.HeadSHA != sha {
		t.Fatalf("ReadPullRequest = %+v, %v", pr, err)
	}
	found, err := client.FindPullRequestForCommit(context.Background(), "ghs_tok", "orloj", "meridian", sha)
	if err != nil || found == nil || found.Number != 12 || found.State != "open" {
		t.Fatalf("FindPullRequestForCommit = %+v, %v", found, err)
	}
}

func TestReadPullRequestMergeabilityFeedbackAndCollaboratorPermission(t *testing.T) {
	head := strings.Repeat("a", 40)
	base := strings.Repeat("b", 40)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/orloj/meridian/pulls/77":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":          77,
				"html_url":        "https://github.com/orloj/meridian/pull/77",
				"state":           "open",
				"mergeable":       false,
				"mergeable_state": "dirty",
				"user":            map[string]string{"login": "meridian-app[bot]"},
				"head":            map[string]string{"sha": head},
				"base":            map[string]string{"ref": "main", "sha": base},
			})
		case "/repos/orloj/meridian/pulls/77/reviews":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id": 101, "state": "CHANGES_REQUESTED", "body": "Please fix error handling",
					"submitted_at": "2026-11-28T10:00:00Z",
					"user":         map[string]string{"login": "alice", "type": "User"},
				},
				{
					"id": 102, "state": "PENDING", "body": "draft comment",
					"submitted_at": "2026-11-28T10:01:00Z",
					"user":         map[string]string{"login": "alice", "type": "User"},
				},
			})
		case "/repos/orloj/meridian/pulls/77/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id": 201, "path": "internal/app/remote_ci.go", "line": 42, "body": "Check nil here",
					"created_at": "2026-11-28T09:59:00Z",
					"user":       map[string]string{"login": "alice", "type": "User"},
				},
			})
		case "/repos/orloj/meridian/issues/77/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id": 301, "body": "automated status",
					"created_at": "2026-11-28T10:02:00Z",
					"user":       map[string]string{"login": "codecov[bot]", "type": "Bot"},
				},
			})
		case "/repos/orloj/meridian/collaborators/alice/permission":
			_ = json.NewEncoder(w).Encode(map[string]string{"permission": "write"})
		case "/repos/orloj/meridian/collaborators/mallory/permission":
			_ = json.NewEncoder(w).Encode(map[string]string{"permission": "read"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := New(server.Client())
	client.APIBase = server.URL

	pr, err := client.ReadPullRequest(context.Background(), "ghs_tok", "orloj", "meridian", 77)
	if err != nil {
		t.Fatal(err)
	}
	if pr.BaseRef != "main" || pr.BaseSHA != base || pr.Mergeable == nil || *pr.Mergeable || pr.MergeableState != "dirty" || pr.AuthorLogin != "meridian-app[bot]" {
		t.Fatalf("pr = %+v", pr)
	}

	feedback, err := client.ListPullRequestFeedback(context.Background(), "ghs_tok", "orloj", "meridian", 77)
	if err != nil {
		t.Fatal(err)
	}
	if len(feedback) != 3 {
		t.Fatalf("feedback len = %d, want 3: %+v", len(feedback), feedback)
	}
	// Chronological order: inline comment (09:59), review (10:00), bot issue comment (10:02).
	if feedback[0].ID != "review_comment:201" || feedback[0].Path != "internal/app/remote_ci.go" || feedback[0].Line != 42 {
		t.Fatalf("feedback[0] = %+v", feedback[0])
	}
	if feedback[1].ID != "review:101" || feedback[1].State != "CHANGES_REQUESTED" || feedback[1].AuthorBot {
		t.Fatalf("feedback[1] = %+v", feedback[1])
	}
	if feedback[2].ID != "issue_comment:301" || !feedback[2].AuthorBot {
		t.Fatalf("feedback[2] = %+v", feedback[2])
	}

	perm, err := client.CollaboratorPermission(context.Background(), "ghs_tok", "orloj", "meridian", "alice")
	if err != nil || perm != "write" {
		t.Fatalf("alice permission = %q, %v", perm, err)
	}
	perm, err = client.CollaboratorPermission(context.Background(), "ghs_tok", "orloj", "meridian", "mallory")
	if err != nil || perm != "read" {
		t.Fatalf("mallory permission = %q, %v", perm, err)
	}
}
