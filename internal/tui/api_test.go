package tui

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OrlojHQ/meridian/pkg/client"
)

type testSecuritySource struct{}

func (testSecuritySource) BearerAuth(
	context.Context,
	client.OperationName,
) (client.BearerAuth, error) {
	return client.BearerAuth{Token: "test-token"}, nil
}

func TestSnapshotDoesNotQueryDeletedCapsuleRuntime(t *testing.T) {
	profileRequested := false
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/projects":
			_, _ = writer.Write([]byte(`{"items":[{"id":"project-1","name":"project","createdAt":"2026-08-25T00:00:00Z","updatedAt":"2026-08-25T00:00:00Z","resourceVersion":1}]}`))
		case "/projects/project-1/capsules":
			_, _ = writer.Write([]byte(`{"items":[{"id":"capsule-1","projectId":"project-1","timelineId":"timeline-1","name":"deleted","state":"Deleted","desiredState":"Deleted","restoreComplete":false,"createdAt":"2026-08-25T00:00:00Z","updatedAt":"2026-08-25T00:00:00Z","resourceVersion":2}]}`))
		case "/capsules/capsule-1/runs":
			_, _ = writer.Write([]byte(`{"items":[{"id":"run-1","capsuleId":"capsule-1","harness":"test","state":"Running","createdAt":"2026-08-25T00:00:00Z","startedAt":"2026-08-25T00:00:01Z","updatedAt":"2026-08-25T00:00:01Z","resourceVersion":2}]}`))
		case "/runs/run-1/events":
			writer.WriteHeader(http.StatusInternalServerError)
			_, _ = writer.Write([]byte(`{"error":{"code":"internal_error","message":"internal server error"}}`))
		case "/capsules/capsule-1/moments", "/capsules/capsule-1/threads":
			_, _ = writer.Write([]byte(`{"items":[]}`))
		case "/timelines/timeline-1":
			_, _ = writer.Write([]byte(`{"timeline":{"id":"timeline-1","projectId":"project-1","capsuleId":"capsule-1","reason":"root","createdAt":"2026-08-25T00:00:00Z"},"ancestry":[{"id":"timeline-1","projectId":"project-1","capsuleId":"capsule-1","reason":"root","createdAt":"2026-08-25T00:00:00Z"}]}`))
		case "/capsules/capsule-1/harness-profiles":
			profileRequested = true
			http.Error(writer, "runtime resource is gone", http.StatusInternalServerError)
		default:
			http.Error(writer, "unexpected request", http.StatusNotFound)
		}
	}))
	defer server.Close()

	api, err := NewAPI(server.URL, testSecuritySource{})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := api.Snapshot(t.Context(), Selection{CapsuleID: "capsule-1", ShowDeleted: true})
	if err != nil {
		t.Fatal(err)
	}
	if profileRequested {
		t.Fatal("deleted Capsule runtime profiles were requested")
	}
	if len(snapshot.Capsules) != 1 || snapshot.Capsules[0].Capsule.State != client.CapsuleStateDeleted {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	if snapshot.Capsules[0].EventError == "" {
		t.Fatal("Run event failure was not retained as a Capsule warning")
	}
}

func TestExecuteRetryCapsule(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil || req.Method != http.MethodPost || req.URL.Path != "/capsules/c1/retry" ||
			req.Header.Get("Idempotency-Key") == "" || !strings.Contains(string(body), `"expectedResourceVersion":7`) {
			t.Errorf("retry request: %s %s %s %v", req.Method, req.URL.Path, body, err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"id":"c1","projectId":"p","timelineId":"tl","name":"demo","state":"Creating","desiredState":"Ready","restoreComplete":false,"createdAt":"2026-08-25T00:00:00Z","updatedAt":"2026-08-25T00:00:00Z","resourceVersion":8}`)
	}))
	defer server.Close()
	api, err := NewAPI(server.URL, testSecuritySource{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := api.Execute(t.Context(), ActionRequest{Action: ActionRetry, CapsuleID: "c1", ResourceVersion: 7})
	if err != nil || got.Message != "retry requested" {
		t.Fatalf("retry: %+v, %v", got, err)
	}
}

func TestExecuteProjectDelete(t *testing.T) {
	var method, path, key, body string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		method = request.Method
		path = request.URL.Path
		key = request.Header.Get("Idempotency-Key")
		payload, _ := io.ReadAll(request.Body)
		body = string(payload)
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusAccepted)
		_, _ = writer.Write([]byte(`{"id":"project-1","name":"demo","setup":[],"harnessImages":[],"harnessSecretNames":[],"state":"deleting","createdAt":"2026-11-10T00:00:00Z","updatedAt":"2026-11-10T00:00:00Z","resourceVersion":5}`))
	}))
	defer server.Close()
	api, err := NewAPI(server.URL, testSecuritySource{})
	if err != nil {
		t.Fatal(err)
	}
	result, err := api.Execute(context.Background(), ActionRequest{
		Action: ActionProjectDelete, ProjectID: "project-1", ResourceVersion: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPost || path != "/projects/project-1/delete" || key == "" ||
		!strings.Contains(body, `"expectedResourceVersion":4`) || result.ProjectID != "project-1" {
		t.Fatalf("delete = %s %s key=%s body=%s result=%#v", method, path, key, body, result)
	}
}

func TestSnapshotUsesTailBlocksAndSkipsProfilesForNonReadyCapsules(t *testing.T) {
	var (
		readyProfiles  atomic.Int32
		pausedProfiles atomic.Int32
		blockCalls     atomic.Int32
		sawTail        atomic.Bool
		sawLimit400    atomic.Bool
	)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/capabilities":
			_, _ = writer.Write([]byte(`{"providerVersion":"docker/v1","isolation":"container","attach":false,"run":false,"structured":true,"git":false,"pause":true,"snapshot":false,"clone":false,"preview":false,"browse":false,"delivery":false,"resourceMetrics":false}`))
		case "/projects":
			_, _ = writer.Write([]byte(`{"items":[{"id":"project-1","name":"project","createdAt":"2026-08-25T00:00:00Z","updatedAt":"2026-08-25T00:00:00Z","resourceVersion":1}]}`))
		case "/projects/project-1/capsules":
			_, _ = writer.Write([]byte(`{"items":[
				{"id":"capsule-ready","projectId":"project-1","timelineId":"timeline-1","name":"ready","state":"Ready","desiredState":"Ready","restoreComplete":true,"createdAt":"2026-08-25T00:00:00Z","updatedAt":"2026-08-25T00:00:00Z","resourceVersion":2},
				{"id":"capsule-paused","projectId":"project-1","timelineId":"timeline-2","name":"paused","state":"Paused","desiredState":"Paused","restoreComplete":true,"createdAt":"2026-08-25T00:00:00Z","updatedAt":"2026-08-25T00:00:00Z","resourceVersion":2}
			]}`))
		case "/capsules/capsule-ready/runs", "/capsules/capsule-paused/runs",
			"/capsules/capsule-ready/moments", "/capsules/capsule-paused/moments",
			"/capsules/capsule-paused/threads":
			_, _ = writer.Write([]byte(`{"items":[]}`))
		case "/capsules/capsule-ready/threads":
			_, _ = writer.Write([]byte(`{"items":[{"id":"thread-1","capsuleId":"capsule-ready","state":"active","harness":"mock","encryptedAtRest":true,"messageCount":10,"encryptedBytes":64,"createdAt":"2026-08-25T00:00:00Z","updatedAt":"2026-08-25T00:00:00Z","resourceVersion":1}]}`))
		case "/threads/thread-1/blocks":
			blockCalls.Add(1)
			if request.URL.Query().Get("tail") == "true" {
				sawTail.Store(true)
			}
			if request.URL.Query().Get("limit") == "400" {
				sawLimit400.Store(true)
			}
			_, _ = writer.Write([]byte(`{"items":[{"id":"b-10","messageId":"m-10","messageSequence":10,"sequence":1,"role":"assistant","messageKind":"response","kind":"text","content":"latest","createdAt":"2026-08-25T00:00:00Z"}],"nextCursor":10,"more":false}`))
		case "/timelines/timeline-1", "/timelines/timeline-2":
			_, _ = writer.Write([]byte(`{"timeline":{"id":"timeline-1","projectId":"project-1","capsuleId":"capsule-ready","reason":"root","createdAt":"2026-08-25T00:00:00Z"},"ancestry":[{"id":"timeline-1","projectId":"project-1","capsuleId":"capsule-ready","reason":"root","createdAt":"2026-08-25T00:00:00Z"}]}`))
		case "/capsules/capsule-ready/harness-profiles":
			readyProfiles.Add(1)
			_, _ = writer.Write([]byte(`{"items":[{"name":"mock","structured":true,"pty":false}]}`))
		case "/capsules/capsule-paused/harness-profiles":
			pausedProfiles.Add(1)
			_, _ = writer.Write([]byte(`{"items":[]}`))
		default:
			http.Error(writer, "unexpected request: "+request.URL.Path, http.StatusNotFound)
		}
	}))
	defer server.Close()

	api, err := NewAPI(server.URL, testSecuritySource{})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := api.Snapshot(t.Context(), Selection{})
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Capsules) != 2 {
		t.Fatalf("capsules = %d, want 2", len(snapshot.Capsules))
	}
	if snapshot.Capsules[0].Capsule.ID != "capsule-ready" || snapshot.Capsules[1].Capsule.ID != "capsule-paused" {
		t.Fatalf("order mismatch: %s, %s", snapshot.Capsules[0].Capsule.ID, snapshot.Capsules[1].Capsule.ID)
	}
	if readyProfiles.Load() != 0 || blockCalls.Load() != 0 {
		t.Fatal("legacy overview fetched runtime or transcript details")
	}
	if _, err := api.Snapshot(t.Context(), Selection{CapsuleID: "capsule-paused"}); err != nil {
		t.Fatal(err)
	}
	if _, err := api.Snapshot(t.Context(), Selection{CapsuleID: "capsule-ready", ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}
	if readyProfiles.Load() != 1 || pausedProfiles.Load() != 0 {
		t.Fatalf("profiles ready=%d paused=%d, want ready=1 paused=0", readyProfiles.Load(), pausedProfiles.Load())
	}
	if blockCalls.Load() != 1 || !sawTail.Load() || !sawLimit400.Load() {
		t.Fatalf("blocks calls=%d tail=%v limit400=%v, want 1/true/true", blockCalls.Load(), sawTail.Load(), sawLimit400.Load())
	}
}
