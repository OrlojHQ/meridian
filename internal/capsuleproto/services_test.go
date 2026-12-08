package capsuleproto

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestConfigureServicesEnvAndPreviewExclusion(t *testing.T) {
	workspace := t.TempDir()
	token := strings.Repeat("a", 32)
	server, err := NewServer(ServerConfig{
		Token:     token,
		Workspace: workspace,
		PreviewPortDiscovery: func() ([]uint16, error) {
			return []uint16{3000, 5432, 6379, 8080}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	client, err := NewClient(ts.URL, token, ts.Client())
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := client.ConfigureServices(ctx, ServicesConfigRequest{
		Env: map[string]string{
			"DATABASE_URL": "postgres://meridian:pw@postgres:5432/meridian?sslmode=disable",
			"REDIS_URL":    "redis://redis:6379/0",
		},
		ExcludedPreviewPorts: []uint16{5432, 6379},
	}); err != nil {
		t.Fatalf("ConfigureServices: %v", err)
	}

	// Verify excluded preview ports are filtered out.
	ports, err := client.PreviewPorts(ctx)
	if err != nil {
		t.Fatalf("PreviewPorts: %v", err)
	}
	if len(ports.Items) != 2 || ports.Items[0].Port != 3000 || ports.Items[1].Port != 8080 {
		t.Fatalf("expected [3000, 8080], got %+v", ports)
	}

	// Verify service env reaches RunChecks.
	checkRes, err := client.RunChecks(ctx, CheckRunRequest{
		Checks: []CheckCommand{{
			Name:           "env-check",
			Argv:           []string{"/bin/sh", "-c", "printf '%s|%s' \"$DATABASE_URL\" \"$REDIS_URL\""},
			TimeoutSeconds: 10,
		}},
	})
	if err != nil {
		t.Fatalf("RunChecks: %v", err)
	}
	if len(checkRes.Results) != 1 || checkRes.Results[0].ExitCode != 0 {
		t.Fatalf("check failed: %+v", checkRes)
	}
	if !strings.Contains(checkRes.Results[0].Output, "redis://redis:6379/0") ||
		!strings.Contains(checkRes.Results[0].Output, "postgres:5432/meridian") {
		t.Fatalf("expected service env in check output, got %q", checkRes.Results[0].Output)
	}

	// Reject reserved MERIDIAN_ env variable injection.
	if err := client.ConfigureServices(ctx, ServicesConfigRequest{
		Env: map[string]string{"MERIDIAN_CAPSULE_TOKEN": "bad"},
	}); err == nil {
		t.Fatal("expected MERIDIAN_ env key to be rejected")
	}
}

func TestCheckServicesProbes(t *testing.T) {
	// Mock Redis TCP listener
	redisLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer redisLn.Close()
	go func() {
		for {
			conn, err := redisLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 32)
				_, _ = c.Read(buf)
				_, _ = c.Write([]byte("+PONG\r\n"))
			}(conn)
		}
	}()

	// Mock Postgres SSLRequest listener
	pgLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pgLn.Close()
	go func() {
		for {
			conn, err := pgLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 8)
				_, _ = c.Read(buf)
				_, _ = c.Write([]byte{'N'})
			}(conn)
		}
	}()

	// Mock MinIO HTTP listener
	minioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/minio/health/live" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer minioSrv.Close()

	redisPort := uint16(redisLn.Addr().(*net.TCPAddr).Port)
	pgPort := uint16(pgLn.Addr().(*net.TCPAddr).Port)
	minioPort := uint16(minioSrv.Listener.Addr().(*net.TCPAddr).Port)

	workspace := t.TempDir()
	token := strings.Repeat("b", 32)
	server, err := NewServer(ServerConfig{Token: token, Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	client, err := NewClient(ts.URL, token, ts.Client())
	if err != nil {
		t.Fatal(err)
	}

	previous := probeHost
	probeHost = func(string) string { return "127.0.0.1" }
	defer func() { probeHost = previous }()
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")

	resp, err := client.CheckServices(context.Background(), ServiceProbeRequest{
		Targets: []ServiceProbeTarget{
			{Name: "redis", Preset: "redis", Port: redisPort},
			{Name: "postgres", Preset: "postgres", Port: pgPort},
			{Name: "minio", Preset: "minio", Port: minioPort},
		},
	})
	if err != nil {
		t.Fatalf("CheckServices: %v", err)
	}
	if len(resp.Results) != 3 {
		t.Fatalf("expected 3 results, got %+v", resp.Results)
	}
	for _, r := range resp.Results {
		if !r.Ready {
			t.Fatalf("expected service probe ready, got %+v", r)
		}
	}
}

func TestCheckServicesRejectsHostileTargets(t *testing.T) {
	token := strings.Repeat("c", 32)
	server, err := NewServer(ServerConfig{Token: token, Workspace: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	client, err := NewClient(ts.URL, token, ts.Client())
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []ServiceProbeTarget{
		{Name: "169.254.169.254#", Preset: "minio", Port: 9000},
		{Name: "169.254.169.254", Preset: "custom", Port: 9000},
		{Name: "example.com", Preset: "custom", Port: 9000},
		{Name: "minio?x=", Preset: "minio", Port: 9000},
		{Name: "user@minio", Preset: "minio", Port: 9000},
		{Name: "1db", Preset: "postgres", Port: 5432},
		{Name: "localhost", Preset: "custom", Port: 9000},
		{Name: "capsule", Preset: "custom", Port: 7777},
		{Name: "capsule", Preset: "custom", Port: 7778},
		{Name: "capsule", Preset: "custom", Port: 80},
		{Name: "capsule", Preset: "unknown", Port: 9000},
	} {
		if _, err := client.CheckServices(context.Background(), ServiceProbeRequest{
			Targets: []ServiceProbeTarget{target},
		}); err == nil {
			t.Fatalf("target %+v was probed", target)
		}
	}
}

func TestServiceEnvPolicyAndLayering(t *testing.T) {
	for _, key := range []string{
		"PATH", "HOME", "LD_PRELOAD", "LD_LIBRARY_PATH", "BASH_ENV", "DOCKER_HOST",
		"GIT_SSH_COMMAND", "HTTP_PROXY", "https_proxy", "SSL_CERT_FILE", "meridian_token",
		"MERIDIAN_CAPSULE_TOKEN", "GH_TOKEN",
	} {
		if err := validateServiceEnvConfig(map[string]string{key: "x"}, nil); err == nil {
			t.Fatalf("service variable %s was accepted", key)
		}
	}
	if err := validateServiceEnvConfig(map[string]string{"DATABASE_URL": "postgres://db"}, nil); err != nil {
		t.Fatalf("DATABASE_URL rejected: %v", err)
	}
	layered := layerServiceEnv(
		map[string]string{"ANTHROPIC_API_KEY": "service", "DATABASE_URL": "db", "GIT_DIR": "x"},
		map[string]string{"ANTHROPIC_API_KEY": "harness"},
	)
	if _, ok := layered["ANTHROPIC_API_KEY"]; ok || layered["DATABASE_URL"] != "db" || layered["GIT_DIR"] != "" {
		t.Fatalf("layered = %#v", layered)
	}
	env := setupEnvironment(
		setupEnvironment([]string{"ANTHROPIC_API_KEY=harness", "TERM=xterm"}, layered),
		map[string]string{"OPENAI_BASE_URL": "gateway"},
	)
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "ANTHROPIC_API_KEY=harness") || strings.Contains(joined, "ANTHROPIC_API_KEY=service") ||
		!strings.Contains(joined, "DATABASE_URL=db") {
		t.Fatalf("env = %q", env)
	}
}
