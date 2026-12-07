package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadMCPSecretsSharesStdinAndKeepsMultilineFiles(t *testing.T) {
	stdin := strings.NewReader("alpha\nbeta\n-----BEGIN-----\nline two\n-----END-----\n")
	env, files, err := readMCPSecrets(stdin, []string{"ONE", "TWO"}, []string{"/secrets/key"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if env["ONE"] != "alpha" || env["TWO"] != "beta" {
		t.Fatalf("env = %v", env)
	}
	if files["/secrets/key"] != "-----BEGIN-----\nline two\n-----END-----\n" {
		t.Fatalf("file = %q", files["/secrets/key"])
	}
}

func TestReadMCPSecretsLoadsALocalFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token.json")
	if err := os.WriteFile(path, []byte("{\n  \"token\": \"not-a-real-secret\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, files, err := readMCPSecrets(strings.NewReader(""), nil, nil, []string{"/secrets/token=" + path})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(files["/secrets/token"], "not-a-real-secret") || !strings.Contains(files["/secrets/token"], "\n") {
		t.Fatalf("file = %q", files["/secrets/token"])
	}
	if _, _, err := readMCPSecrets(strings.NewReader(""), nil, []string{"/a", "/b"}, nil); err == nil {
		t.Fatal("two stdin files were accepted")
	}
}
