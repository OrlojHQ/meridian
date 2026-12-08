package secrets

import (
	"errors"
	"testing"

	"github.com/OrlojHQ/meridian/internal/domain"
)

func TestSealAndOpenServiceEnvAADBinding(t *testing.T) {
	key, err := newKey()
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	nonce, cipher, ver, err := key.SealProjectServiceEnv("proj-1", "svc-1", "custom-api", map[string]string{"API_SECRET": "top-secret"})
	if err != nil {
		t.Fatal(err)
	}
	svc := domain.ProjectService{
		ID:              "svc-1",
		ProjectID:       "proj-1",
		Name:            "custom-api",
		EnvelopeVersion: ver,
		KEKID:           key.ID,
		KEKVersion:      key.Version,
		EnvNonce:        nonce,
		EnvCiphertext:   cipher,
	}
	opened, err := key.OpenProjectServiceEnv(svc)
	if err != nil {
		t.Fatal(err)
	}
	if opened["API_SECRET"] != "top-secret" {
		t.Fatalf("opened = %#v", opened)
	}

	// Cross-project tamper must fail.
	tampered := svc
	tampered.ProjectID = "proj-2"
	if _, err := key.OpenProjectServiceEnv(tampered); !errors.Is(err, domain.ErrKeyMismatch) {
		t.Fatalf("expected ErrKeyMismatch for tampered project, got %v", err)
	}

	// Capsule ephemeral creds round-trip and kind separation.
	cnonce, ccipher, cver, err := key.SealCapsuleServiceEnv("cap-1", "postgres", "ephemeral-creds", map[string]string{"PGPASSWORD": "pw"})
	if err != nil {
		t.Fatal(err)
	}
	creds, err := key.OpenCapsuleServiceEnv("cap-1", "postgres", "ephemeral-creds", cver, key.ID, key.Version, cnonce, ccipher)
	if err != nil || creds["PGPASSWORD"] != "pw" {
		t.Fatalf("capsule open = %#v, %v", creds, err)
	}
	if _, err := key.OpenCapsuleServiceEnv("cap-1", "postgres", "custom-env", cver, key.ID, key.Version, cnonce, ccipher); !errors.Is(err, domain.ErrKeyMismatch) {
		t.Fatalf("expected ErrKeyMismatch for wrong kind, got %v", err)
	}
}

func TestServiceEnvelopeRejectsCorruptNonceAndUnsafeSecrets(t *testing.T) {
	key, err := newKey()
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	nonce, cipher, ver, err := key.SealCapsuleServiceEnv("cap-1", "postgres", "ephemeral-creds", map[string]string{"PGPASSWORD": "pw"})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{nil, nonce[:4], append(append([]byte(nil), nonce...), 0)} {
		if _, err := key.OpenCapsuleServiceEnv("cap-1", "postgres", "ephemeral-creds", ver, key.ID, key.Version, bad, cipher); !errors.Is(err, domain.ErrCorrupt) {
			t.Fatalf("nonce length %d: got %v, want ErrCorrupt", len(bad), err)
		}
	}
	for _, bad := range [][]byte{cipher[:4], {1, 2, 3}} {
		if _, err := key.OpenCapsuleServiceEnv("cap-1", "postgres", "ephemeral-creds", ver, key.ID, key.Version, nonce, bad); !errors.Is(err, domain.ErrCorrupt) {
			t.Fatalf("ciphertext length %d: got %v, want ErrCorrupt", len(bad), err)
		}
	}
	for _, env := range []map[string]string{
		{"MERIDIAN_TOKEN": "x"},
		{"meridian_token": "x"},
		{"API_KEY": "line\nbreak"},
		{"API_KEY": "nul\x00"},
		{"1BAD": "x"},
	} {
		if _, _, _, err := key.SealProjectServiceEnv("proj-1", "svc-1", "custom-api", env); !errors.Is(err, domain.ErrInvalid) {
			t.Fatalf("env %q: got %v, want ErrInvalid", env, err)
		}
	}
}
