// Package githubci reads check runs and commit statuses for one commit.
// The poller calls Reader. A later webhook or GitHub App can submit the same
// Snapshot without this package. Tokens are request headers only: they are
// removed before the body is read and they are never put in an error or a URL.
package githubci

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const defaultAPI = "https://api.github.com"

// StatusError is a GitHub HTTP status. Reason is set only when the login
// itself is unusable. A 403 or 404 for one repository leaves Reason empty so
// the login is not retired.
type StatusError struct {
	Status int
	Reason string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("GitHub API request failed with status %d", e.Status)
}

func (e *StatusError) GitHubAuthStatus() (int, string) { return e.Status, e.Reason }

// Check is one check run or commit status. Detail is a short tail, already
// bounded. It is not a log archive.
type Check struct {
	Name       string
	Source     string
	Conclusion string
	URL        string
	Detail     string
}

// Snapshot is one reading of a commit. ApplyRemoteCI stores it. Nothing here
// is a credential.
type Snapshot struct {
	Checks []Check
}

// Reader reads CI for one commit. Implementations must not log the token.
type Reader interface {
	ReadCommit(ctx context.Context, token, owner, repo, sha string) (Snapshot, error)
}

// PullRequest is the lifecycle state of a GitHub pull request.
type PullRequest struct {
	Number         int64
	URL            string
	State          string // open, draft, merged, closed
	HeadSHA        string
	BaseRef        string
	BaseSHA        string
	Mergeable      *bool
	MergeableState string
	AuthorLogin    string
}

// PRFeedback is one GitHub pull request review, inline review comment, or PR
// conversation comment (ADR 0070).
type PRFeedback struct {
	ID        string
	Kind      string // "review", "review_comment", "issue_comment"
	Author    string
	AuthorBot bool
	State     string
	Path      string
	Line      int
	Body      string
	CreatedAt time.Time
}

// PullRequestReader optionally reads PR lifecycle state and discovers PRs for
// a pushed commit. Implementations must not log the token.
type PullRequestReader interface {
	ReadPullRequest(ctx context.Context, token, owner, repo string, number int64) (PullRequest, error)
	FindPullRequestForCommit(ctx context.Context, token, owner, repo, sha string) (*PullRequest, error)
}

// PullRequestFeedbackReader optionally reads PR reviews/comments and verifies
// reviewer repository permissions (ADR 0070).
type PullRequestFeedbackReader interface {
	ListPullRequestFeedback(ctx context.Context, token, owner, repo string, number int64) ([]PRFeedback, error)
	CollaboratorPermission(ctx context.Context, token, owner, repo, login string) (string, error)
}

// Editor replaces the server-owned checks section of a pull request body.
// A reader may also implement it. The section contains no log output.
type Editor interface {
	WriteChecksSection(ctx context.Context, token, owner, repo string, number int64, section string) error
}

// Client talks to the GitHub API. Tests point APIBase at a stand-in.
type Client struct {
	HTTP    *http.Client
	APIBase string
}

func New(httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	copy := *httpClient
	copy.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Client{HTTP: &copy, APIBase: defaultAPI}
}

func (c *Client) ReadCommit(ctx context.Context, token, owner, repo, sha string) (Snapshot, error) {
	if !slug(owner) || !slug(repo) || !objectID(sha) {
		return Snapshot{}, errors.New("invalid GitHub CI request")
	}
	var runs struct {
		CheckRuns []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			HTMLURL    string `json:"html_url"`
			Output     struct {
				Title   string `json:"title"`
				Summary string `json:"summary"`
			} `json:"output"`
		} `json:"check_runs"`
	}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) +
		"/commits/" + url.PathEscape(sha) + "/check-runs?per_page=100"
	if err := c.get(ctx, path, token, &runs); err != nil {
		return Snapshot{}, err
	}
	var combined struct {
		Statuses []struct {
			Context     string `json:"context"`
			State       string `json:"state"`
			Description string `json:"description"`
			TargetURL   string `json:"target_url"`
		} `json:"statuses"`
	}
	statusPath := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) +
		"/commits/" + url.PathEscape(sha) + "/status"
	if err := c.get(ctx, statusPath, token, &combined); err != nil {
		var status *StatusError
		if !errors.As(err, &status) || status.Status != http.StatusNotFound {
			return Snapshot{}, err
		}
	}
	snapshot := Snapshot{}
	for _, run := range runs.CheckRuns {
		if len(snapshot.Checks) >= 100 {
			break
		}
		conclusion := classifyRun(run.Status, run.Conclusion)
		detail := strings.TrimSpace(run.Output.Summary)
		if detail == "" {
			detail = strings.TrimSpace(run.Output.Title)
		}
		if conclusion == "failure" || conclusion == "timed_out" || conclusion == "cancelled" || conclusion == "action_required" {
			if notes := c.annotations(ctx, token, owner, repo, run.ID); notes != "" {
				detail = notes
			}
		}
		snapshot.Checks = append(snapshot.Checks, Check{
			Name: boundName(run.Name), Source: "check_run", Conclusion: conclusion,
			URL: safeURL(run.HTMLURL), Detail: tail(detail),
		})
	}
	for _, item := range combined.Statuses {
		if len(snapshot.Checks) >= 100 {
			break
		}
		snapshot.Checks = append(snapshot.Checks, Check{
			Name: boundName(item.Context), Source: "status", Conclusion: classifyStatus(item.State),
			URL: safeURL(item.TargetURL), Detail: tail(item.Description),
		})
	}
	return snapshot, nil
}

type githubPRPayload struct {
	Number         int64  `json:"number"`
	HTMLURL        string `json:"html_url"`
	State          string `json:"state"`
	Draft          bool   `json:"draft"`
	Merged         bool   `json:"merged"`
	MergedA        string `json:"merged_at"`
	Mergeable      *bool  `json:"mergeable"`
	MergeableState string `json:"mergeable_state"`
	User           struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"base"`
}

func (p githubPRPayload) toPullRequest() PullRequest {
	state := "open"
	switch {
	case p.Merged || p.MergedA != "":
		state = "merged"
	case strings.EqualFold(p.State, "closed"):
		state = "closed"
	case p.Draft:
		state = "draft"
	}
	head := strings.ToLower(strings.TrimSpace(p.Head.SHA))
	if !objectID(head) {
		head = ""
	}
	baseSHA := strings.ToLower(strings.TrimSpace(p.Base.SHA))
	if !objectID(baseSHA) {
		baseSHA = ""
	}
	baseRef := boundSingleLine(p.Base.Ref, 256)
	mergeableState := strings.ToLower(boundSingleLine(p.MergeableState, 32))
	author := boundSingleLine(p.User.Login, 100)
	var mergeable *bool
	if p.Mergeable != nil {
		v := *p.Mergeable
		mergeable = &v
	}
	return PullRequest{
		Number:         p.Number,
		URL:            safeURL(p.HTMLURL),
		State:          state,
		HeadSHA:        head,
		BaseRef:        baseRef,
		BaseSHA:        baseSHA,
		Mergeable:      mergeable,
		MergeableState: mergeableState,
		AuthorLogin:    author,
	}
}

func (c *Client) ReadPullRequest(ctx context.Context, token, owner, repo string, number int64) (PullRequest, error) {
	if !slug(owner) || !slug(repo) || number <= 0 {
		return PullRequest{}, errors.New("invalid GitHub pull request lookup")
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(owner), url.PathEscape(repo), number)
	var body githubPRPayload
	if err := c.get(ctx, path, token, &body); err != nil {
		return PullRequest{}, err
	}
	if body.Number <= 0 {
		body.Number = number
	}
	return body.toPullRequest(), nil
}

func (c *Client) FindPullRequestForCommit(ctx context.Context, token, owner, repo, sha string) (*PullRequest, error) {
	if !slug(owner) || !slug(repo) || !objectID(sha) {
		return nil, errors.New("invalid GitHub commit pull request lookup")
	}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) +
		"/commits/" + url.PathEscape(sha) + "/pulls?per_page=10"
	var items []githubPRPayload
	if err := c.get(ctx, path, token, &items); err != nil {
		var status *StatusError
		if errors.As(err, &status) && status.Status == http.StatusNotFound {
			return nil, nil
		}
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}
	var best *PullRequest
	for _, raw := range items {
		if raw.Number <= 0 {
			continue
		}
		pr := raw.toPullRequest()
		if best == nil {
			copyPR := pr
			best = &copyPR
		}
		if pr.State == "open" || pr.State == "draft" {
			copyPR := pr
			return &copyPR, nil
		}
		if pr.State == "merged" && best.State != "merged" {
			copyPR := pr
			best = &copyPR
		}
	}
	return best, nil
}

func (c *Client) WriteChecksSection(ctx context.Context, token, owner, repo string, number int64, section string) error {
	if !slug(owner) || !slug(repo) || number <= 0 || section == "" {
		return errors.New("invalid GitHub CI request")
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(owner), url.PathEscape(repo), number)
	var current struct {
		Body string `json:"body"`
	}
	if err := c.get(ctx, path, token, &current); err != nil {
		return err
	}
	next := replaceSection(current.Body, section)
	if next == current.Body {
		return nil
	}
	if len(next) > 64<<10 {
		return errors.New("pull request body is too long")
	}
	return c.patch(ctx, path, token, map[string]string{"body": next})
}

type githubUserPayload struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

func isBotAuthor(user githubUserPayload) bool {
	return strings.EqualFold(strings.TrimSpace(user.Type), "Bot") ||
		strings.HasSuffix(strings.ToLower(strings.TrimSpace(user.Login)), "[bot]")
}

func (c *Client) ListPullRequestFeedback(ctx context.Context, token, owner, repo string, number int64) ([]PRFeedback, error) {
	if !slug(owner) || !slug(repo) || number <= 0 {
		return nil, errors.New("invalid GitHub pull request feedback lookup")
	}
	base := fmt.Sprintf("/repos/%s/%s", url.PathEscape(owner), url.PathEscape(repo))

	var reviews []struct {
		ID          int64             `json:"id"`
		State       string            `json:"state"`
		Body        string            `json:"body"`
		SubmittedAt string            `json:"submitted_at"`
		User        githubUserPayload `json:"user"`
	}
	if err := c.get(ctx, fmt.Sprintf("%s/pulls/%d/reviews?per_page=100", base, number), token, &reviews); err != nil {
		return nil, err
	}

	var reviewComments []struct {
		ID           int64             `json:"id"`
		Path         string            `json:"path"`
		Line         int               `json:"line"`
		OriginalLine int               `json:"original_line"`
		Body         string            `json:"body"`
		CreatedAt    string            `json:"created_at"`
		User         githubUserPayload `json:"user"`
	}
	if err := c.get(ctx, fmt.Sprintf("%s/pulls/%d/comments?per_page=100", base, number), token, &reviewComments); err != nil {
		return nil, err
	}

	var issueComments []struct {
		ID        int64             `json:"id"`
		Body      string            `json:"body"`
		CreatedAt string            `json:"created_at"`
		User      githubUserPayload `json:"user"`
	}
	if err := c.get(ctx, fmt.Sprintf("%s/issues/%d/comments?per_page=100", base, number), token, &issueComments); err != nil {
		return nil, err
	}

	items := make([]PRFeedback, 0, len(reviews)+len(reviewComments)+len(issueComments))
	for _, r := range reviews {
		if r.ID <= 0 {
			continue
		}
		state := strings.ToUpper(boundSingleLine(r.State, 32))
		body := boundFeedbackBody(r.Body)
		if state == "PENDING" || state == "DISMISSED" {
			continue
		}
		if state != "CHANGES_REQUESTED" && body == "" {
			continue
		}
		at, _ := time.Parse(time.RFC3339, r.SubmittedAt)
		items = append(items, PRFeedback{
			ID:        fmt.Sprintf("review:%d", r.ID),
			Kind:      "review",
			Author:    boundSingleLine(r.User.Login, 100),
			AuthorBot: isBotAuthor(r.User),
			State:     state,
			Body:      body,
			CreatedAt: at.UTC(),
		})
	}
	for _, rc := range reviewComments {
		if rc.ID <= 0 {
			continue
		}
		body := boundFeedbackBody(rc.Body)
		if body == "" {
			continue
		}
		line := rc.Line
		if line <= 0 {
			line = rc.OriginalLine
		}
		at, _ := time.Parse(time.RFC3339, rc.CreatedAt)
		items = append(items, PRFeedback{
			ID:        fmt.Sprintf("review_comment:%d", rc.ID),
			Kind:      "review_comment",
			Author:    boundSingleLine(rc.User.Login, 100),
			AuthorBot: isBotAuthor(rc.User),
			Path:      boundSingleLine(rc.Path, 256),
			Line:      line,
			Body:      body,
			CreatedAt: at.UTC(),
		})
	}
	for _, ic := range issueComments {
		if ic.ID <= 0 {
			continue
		}
		body := boundFeedbackBody(ic.Body)
		if body == "" {
			continue
		}
		at, _ := time.Parse(time.RFC3339, ic.CreatedAt)
		items = append(items, PRFeedback{
			ID:        fmt.Sprintf("issue_comment:%d", ic.ID),
			Kind:      "issue_comment",
			Author:    boundSingleLine(ic.User.Login, 100),
			AuthorBot: isBotAuthor(ic.User),
			Body:      body,
			CreatedAt: at.UTC(),
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].CreatedAt.Before(items[j].CreatedAt)
		}
		return items[i].ID < items[j].ID
	})
	return items, nil
}

func (c *Client) CollaboratorPermission(ctx context.Context, token, owner, repo, login string) (string, error) {
	if !slug(owner) || !slug(repo) || !slug(login) {
		return "", errors.New("invalid GitHub collaborator lookup")
	}
	path := fmt.Sprintf("/repos/%s/%s/collaborators/%s/permission",
		url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(login))
	var payload struct {
		Permission string `json:"permission"`
	}
	if err := c.get(ctx, path, token, &payload); err != nil {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(payload.Permission)), nil
}

func (c *Client) annotations(ctx context.Context, token, owner, repo string, id int64) string {
	if id <= 0 {
		return ""
	}
	path := fmt.Sprintf("/repos/%s/%s/check-runs/%d/annotations?per_page=20",
		url.PathEscape(owner), url.PathEscape(repo), id)
	var notes []struct {
		Message string `json:"message"`
	}
	if err := c.get(ctx, path, token, &notes); err != nil {
		return ""
	}
	lines := make([]string, 0, len(notes))
	for _, note := range notes {
		message := strings.TrimSpace(note.Message)
		if message != "" {
			lines = append(lines, message)
		}
	}
	return strings.Join(lines, "\n")
}

func (c *Client) get(ctx context.Context, path, token string, output any) error {
	endpoint, err := c.endpoint(path)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return errors.New("GitHub request failed")
	}
	return c.do(request, token, output)
}

func (c *Client) patch(ctx context.Context, path, token string, body any) error {
	endpoint, err := c.endpoint(path)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return errors.New("GitHub request failed")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return errors.New("GitHub request failed")
	}
	request.Header.Set("Content-Type", "application/json")
	return c.do(request, token, nil)
}

func (c *Client) do(request *http.Request, token string, output any) error {
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := c.HTTP.Do(request)
	request.Header.Del("Authorization")
	if err != nil {
		return errors.New("GitHub request failed")
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return errors.New("GitHub request failed")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return classify(response.StatusCode, payload)
	}
	if output == nil || len(payload) == 0 {
		return nil
	}
	if err := json.Unmarshal(payload, output); err != nil {
		return errors.New("invalid GitHub response")
	}
	return nil
}

func (c *Client) endpoint(path string) (string, error) {
	base := c.APIBase
	if base == "" {
		base = defaultAPI
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" || parsed.User != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return "", errors.New("invalid GitHub URL")
	}
	if strings.Contains(path, "://") || strings.Contains(path, "..") {
		return "", errors.New("invalid GitHub URL")
	}
	ref, err := url.Parse(path)
	if err != nil {
		return "", errors.New("invalid GitHub URL")
	}
	return parsed.ResolveReference(ref).String(), nil
}

func classify(status int, payload []byte) error {
	parsed := &StatusError{Status: status}
	if status == http.StatusUnauthorized {
		parsed.Reason = "invalid"
		if bytes.Contains(bytes.ToLower(payload), []byte("expired")) {
			parsed.Reason = "expired"
		}
	}
	return parsed
}

func classifyRun(status, conclusion string) string {
	status = strings.ToLower(status)
	conclusion = strings.ToLower(conclusion)
	if status != "completed" {
		return "pending"
	}
	switch conclusion {
	case "success", "skipped", "neutral", "timed_out", "cancelled", "action_required":
		return conclusion
	default:
		return "failure"
	}
}

func classifyStatus(state string) string {
	switch strings.ToLower(state) {
	case "success":
		return "success"
	case "pending":
		return "pending"
	case "error":
		return "failure"
	case "failure":
		return "failure"
	default:
		return "pending"
	}
}

func slug(value string) bool {
	if value == "" || len(value) > 100 {
		return false
	}
	for _, character := range value {
		if character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' ||
			character >= '0' && character <= '9' || character == '-' || character == '_' || character == '.' {
			continue
		}
		return false
	}
	return true
}

func objectID(value string) bool {
	if len(value) != 40 {
		return false
	}
	for _, character := range value {
		if !unicode.Is(unicode.ASCII_Hex_Digit, character) {
			return false
		}
	}
	return true
}

func boundSingleLine(value string, limit int) string {
	value = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(value, "\r", " "), "\n", " "))
	if !utf8.ValidString(value) {
		value = strings.ToValidUTF8(value, "")
	}
	if limit > 0 && len(value) > limit {
		value = value[:limit]
		for len(value) > 0 && !utf8.ValidString(value) {
			value = value[:len(value)-1]
		}
	}
	return value
}

func boundFeedbackBody(value string) string {
	value = strings.TrimSpace(value)
	if !utf8.ValidString(value) {
		value = strings.ToValidUTF8(value, "")
	}
	const limit = 8 << 10
	if len(value) <= limit {
		return value
	}
	value = value[:limit]
	for len(value) > 0 && !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value
}

func boundName(name string) string {
	name = strings.TrimSpace(strings.ReplaceAll(name, "\n", " "))
	if name == "" {
		return "ci"
	}
	if len(name) > 128 {
		name = name[:128]
	}
	return name
}

func safeURL(value string) string {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Host == "" || len(value) > 2048 {
		return ""
	}
	return parsed.String()
}

func tail(value string) string {
	value = strings.TrimSpace(value)
	if !utf8.ValidString(value) {
		value = strings.ToValidUTF8(value, "")
	}
	const limit = 4 << 10
	if len(value) <= limit {
		return value
	}
	return value[len(value)-limit:]
}

const (
	markerStart = "<!-- meridian-checks -->"
	markerEnd   = "<!-- /meridian-checks -->"
)

func replaceSection(body, section string) string {
	if start := strings.Index(body, markerStart); start >= 0 {
		end := strings.Index(body[start:], markerEnd)
		if end >= 0 {
			end += start + len(markerEnd)
			body = strings.TrimSpace(body[:start] + body[end:])
		}
	}
	body = strings.TrimRight(body, "\n")
	if body == "" {
		return section
	}
	return body + "\n\n" + section
}
