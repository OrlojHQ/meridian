package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestProjectServicesRemoveReportsAPIErrors(t *testing.T) {
	status, body := http.StatusNotFound, `{"error":{"code":"not_found","message":"resource not found"}}`
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		if request.Method != http.MethodDelete || request.URL.Path != "/projects/project-1/services/svc-1" {
			writer.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(writer, `{"error":{"code":"not_found","message":"resource not found"}}`)
			return
		}
		writer.WriteHeader(status)
		_, _ = io.WriteString(writer, body)
	}))
	defer server.Close()

	run := func() (string, error) {
		t.Helper()
		var output bytes.Buffer
		config := &cliConfig{server: server.URL, tokenFile: testAPITokenFile(t), stdout: &output}
		root := &cobra.Command{Use: "meridian", SilenceUsage: true, SilenceErrors: true}
		root.AddCommand(newProjectCommand(config))
		root.SetArgs([]string{"project", "services", "rm", "project-1", "svc-1"})
		err := root.Execute()
		return output.String(), err
	}

	output, err := run()
	if err == nil || !strings.Contains(err.Error(), "not_found") || strings.Contains(output, "Removed") {
		t.Fatalf("404 rm: output=%q err=%v", output, err)
	}
	status, body = http.StatusConflict, `{"error":{"code":"conflict","message":"resource version changed"}}`
	output, err = run()
	if err == nil || !strings.Contains(err.Error(), "conflict") || strings.Contains(output, "Removed") {
		t.Fatalf("409 rm: output=%q err=%v", output, err)
	}
	status, body = http.StatusNoContent, ""
	output, err = run()
	if err != nil || !strings.Contains(output, "Removed service svc-1") {
		t.Fatalf("204 rm: output=%q err=%v", output, err)
	}
}
