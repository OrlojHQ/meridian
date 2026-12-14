package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OrlojHQ/meridian/pkg/client"
	"github.com/spf13/cobra"
)

func TestWriteProjectJSONOmitsUnsetOptionalFields(t *testing.T) {
	var output bytes.Buffer
	config := cliConfig{json: true, stdout: &output}

	if err := config.writeProject(client.Project{
		ID: "project-id", Name: "project", ResourceVersion: 1,
	}); err != nil {
		t.Fatal(err)
	}

	var value map[string]any
	if err := json.Unmarshal(output.Bytes(), &value); err != nil {
		t.Fatalf("invalid JSON output %q: %v", output.String(), err)
	}
	if _, ok := value["repositoryUrl"]; ok {
		t.Fatalf("unset repositoryUrl encoded in %s", output.String())
	}
}

func TestWriteCapsuleJSONIncludesLauncherHarness(t *testing.T) {
	var output bytes.Buffer
	config := cliConfig{json: true, stdout: &output}
	if err := config.writeCapsule(client.Capsule{
		ID: "capsule-id", ProjectId: "project-id", Name: "review",
		Harness: client.NewOptString("opencode"), State: client.CapsuleStateReady,
		DesiredState: client.CapsuleIntentReady, ResourceVersion: 1,
	}); err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(output.Bytes(), &value); err != nil {
		t.Fatalf("invalid JSON output %q: %v", output.String(), err)
	}
	if value["harness"] != "opencode" {
		t.Fatalf("launcher harness output = %#v", value)
	}
}

func TestProjectCreateDefaultsFromCurrentWorktree(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty"))
	root := filepath.Join(t.TempDir(), "sample-project")
	runMainGit(t, "", "init", "-q", root)
	runMainGit(t, root, "remote", "add", "origin", "git@github.com:Example/sample-project.git")
	t.Chdir(root)

	name, repositoryURL, err := projectCreateDefaults(
		context.Background(), nil, "", false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if name != "sample-project" ||
		repositoryURL != "https://github.com/Example/sample-project.git" {
		t.Fatal("expected project name and portable HTTPS origin from the worktree")
	}
}

func TestCommandUsageAndFirstRun(t *testing.T) {
	t.Setenv("MERIDIAN_TOKEN_FILE", filepath.Join(t.TempDir(), "missing", "installation.token"))
	for _, tc := range []struct{ args, want string }{
		{"--json project lsit", "project list"},
		{"thread link xx", "thread links"},
		{"capsule bogus", "unknown command"},
		{"--json capsule files lsit", "files list"},
		{"capsule list --role sub", "Usage: meridian capsule list PROJECT_ID"},
		{"project list", "start meridiand"},
		{"tui --harness claude", "--token-file"},
		{"harness revoke invalid", "--expected-version"},
		{"project", ""}, {"help capsule files", ""}, {"thread --help", ""},
	} {
		t.Run(tc.args, func(t *testing.T) {
			var out bytes.Buffer
			root := newRootCommand()
			root.SetOut(&out)
			root.SetArgs(strings.Fields(tc.args))
			err := root.Execute()
			if tc.want == "" {
				if err != nil || !strings.Contains(out.String(), "Usage:") ||
					!strings.Contains(out.String(), "[command]") || strings.Contains(out.String(), " [flags]\n") {
					t.Fatalf("help: %v %q", err, out.String())
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || out.Len() != 0 {
				t.Fatalf("expected %q with no stdout, got %v, %q", tc.want, err, out.String())
			}
		})
	}
}

func TestLoginWithoutDeviceSupportDistinguishesStationAndProvider(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"error":{"code":"unsupported","message":"provider capability unsupported"}}`)
	}))
	defer server.Close()
	cmd := newLoginCommand(&cliConfig{server: server.URL})
	cmd.SetArgs([]string{})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.Execute()
	for _, hint := range []string{"meridiand", "Account", "harness connect"} {
		if err == nil || !strings.Contains(err.Error(), hint) {
			t.Fatalf("missing %q in login guidance: %v", hint, err)
		}
	}
}

func TestCapsuleTextIncludesPublicFailure(t *testing.T) {
	var out bytes.Buffer
	c := cliConfig{stdout: &out}
	if err := c.writeCapsule(client.Capsule{Failure: client.NewOptString("missing image\nretry")}); err != nil ||
		!strings.Contains(out.String(), `failure="missing image\nretry"`) {
		t.Fatalf("failure: %v, %q", err, out.String())
	}
}

func TestLinksDistinguishLastReportFromCurrentPhase(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[{"id":"link","grantId":"grant","parentThreadId":"lead","parentCapsuleId":"p","childThreadId":"child","childCapsuleId":"c","childIntentId":"intent","depth":1,"name":"worker","harness":"claude","state":"active","phase":"idle","reportSeq":1,"reportDeliveredSeq":1,"lastReportStatus":"blocked","lastReportReason":"model_unavailable","messagesForwarded":0,"operatorMessages":0,"createdAt":"2026-11-07T00:00:00Z","updatedAt":"2026-11-07T00:00:00Z","resourceVersion":1}]}`)
	}))
	defer server.Close()
	for _, asJSON := range []bool{false, true} {
		var out bytes.Buffer
		cmd := newThreadLinksCommand(&cliConfig{server: server.URL, tokenFile: testAPITokenFile(t), stdout: &out, json: asJSON})
		cmd.SetArgs([]string{"lead"})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		if asJSON {
			if !json.Valid(out.Bytes()) || !strings.Contains(out.String(), `"lastReportStatus":"blocked"`) {
				t.Fatalf("JSON: %s", out.String())
			}
		} else if !strings.Contains(out.String(), "phase=idle") || !strings.Contains(out.String(), "last-report=blocked\treport-reason=model_unavailable") {
			t.Fatalf("text: %s", out.String())
		}
	}
}

func TestProjectCreateDefaultsRespectExplicitValues(t *testing.T) {
	name, repositoryURL, err := projectCreateDefaults(
		context.Background(), []string{"custom"}, "Example/project", true,
	)
	if err != nil {
		t.Fatal(err)
	}
	if name != "custom" || repositoryURL != "https://github.com/Example/project" {
		t.Fatalf("defaults = %q, %q", name, repositoryURL)
	}
}

func runMainGit(t *testing.T, directory string, arguments ...string) {
	t.Helper()
	command := exec.Command("git", arguments...)
	if directory != "" {
		command.Dir = directory
	}
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", arguments, err, output)
	}
}

func TestProjectApplyHarnessAllowlistsCustomImageByProfileName(t *testing.T) {
	const project = `{"id":"project-1","name":"demo","setup":[],"imageReference":"capsule:dev",` +
		`"harnessImages":[{"name":"mock","imageReference":"capsule:dev"},` +
		`{"name":"mock-structured","imageReference":"capsule:old"}],"harnessSecretNames":[],` +
		`"createdAt":"2026-08-24T12:00:00Z","updatedAt":"2026-08-24T12:00:00Z","resourceVersion":7}`
	var patched string
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		paths = append(paths, request.Method+" "+request.URL.Path)
		if request.Method == http.MethodPatch {
			value, _ := io.ReadAll(request.Body)
			patched = string(value)
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, project)
	}))
	defer server.Close()
	var output bytes.Buffer
	config := &cliConfig{server: server.URL, tokenFile: testAPITokenFile(t), json: true, stdout: &output}
	root := &cobra.Command{Use: "meridian", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(newProjectCommand(config))
	root.SetArgs([]string{"project", "apply-harness", "project-1", "mock-structured=capsule:dev"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(paths, ",") != "GET /projects/project-1,PATCH /projects/project-1" {
		t.Fatalf("requests = %v", paths)
	}
	if !strings.Contains(patched, `"expectedResourceVersion":7`) ||
		!strings.Contains(patched, `"harnessImages":[{"name":"mock","imageReference":"capsule:dev"},`+
			`{"name":"mock-structured","imageReference":"capsule:dev"}]`) {
		t.Fatalf("patch request = %s", patched)
	}
	root.SetArgs([]string{"project", "apply-harness", "project-1", "mock-structured="})
	if err := root.Execute(); err == nil {
		t.Fatal("empty custom image reference was accepted")
	}
}

func TestProjectCreateSendsRequiredIsolation(t *testing.T) {
	const project = `{"id":"project-1","name":"demo","setup":[],` +
		`"harnessImages":[{"name":"mock","imageReference":"capsule:dev"}],` +
		`"requiredIsolation":"sandbox","harnessSecretNames":[],` +
		`"createdAt":"2026-11-15T12:00:00Z","updatedAt":"2026-11-15T12:00:00Z","resourceVersion":1,` +
		`"state":"active","failure":""}`
	var created string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		value, _ := io.ReadAll(request.Body)
		created = string(value)
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(writer, project)
	}))
	defer server.Close()
	var output bytes.Buffer
	config := &cliConfig{server: server.URL, tokenFile: testAPITokenFile(t), json: true, stdout: &output}
	root := &cobra.Command{Use: "meridian", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(newProjectCommand(config))
	root.SetArgs([]string{"project", "create", "demo", "--require-isolation", "sandbox"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(created, `"requiredIsolation":"sandbox"`) {
		t.Fatalf("create request = %s", created)
	}
	if !strings.Contains(output.String(), `"requiredIsolation":"sandbox"`) {
		t.Fatalf("project output = %s", output.String())
	}

	// An unknown class is refused locally with the domain error.
	root.SetArgs([]string{"project", "create", "demo", "--require-isolation", "vm"})
	if err := root.Execute(); err == nil ||
		!strings.Contains(err.Error(), `unknown isolation class "vm"`) {
		t.Fatalf("unknown class error = %v", err)
	}
}
