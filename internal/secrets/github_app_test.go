package secrets_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/secrets"
)

func TestOpenGitHubAppRejectsAShortNonce(t *testing.T) {
	key, err := secrets.OpenOrCreateKey(filepath.Join(t.TempDir(), "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(key.Zero)
	_, err = key.OpenGitHubApp(domain.GitHubApp{
		ID: domain.GitHubAppLegacyRowID, AppID: 1, Slug: "meridian", ResourceVersion: 1,
		KEKID: key.ID, KEKVersion: key.Version, EnvelopeVersion: secrets.GitHubAppEnvelopeVersion(),
		Nonce: []byte{1}, Ciphertext: []byte{1, 2, 3},
	})
	if !errors.Is(err, domain.ErrCorrupt) {
		t.Fatalf("err = %v", err)
	}
}

// Each App's envelope binds its row id, so one App's key cannot be read as
// another's after a Station holds several (ADR 0074).
func TestGitHubAppEnvelopeDoesNotOpenUnderAnotherRow(t *testing.T) {
	key, err := secrets.OpenOrCreateKey(filepath.Join(t.TempDir(), "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(key.Zero)
	app := domain.GitHubApp{ID: "gha_user", AppID: 1, Slug: "meridian", ResourceVersion: 1}
	nonce, ciphertext, err := key.SealGitHubApp(app, secrets.GitHubAppSecrets{PrivateKey: "pem"})
	if err != nil {
		t.Fatal(err)
	}
	app.KEKID, app.KEKVersion, app.EnvelopeVersion = key.ID, key.Version, secrets.GitHubAppEnvelopeVersion()
	app.Nonce, app.Ciphertext = nonce, ciphertext
	if opened, err := key.OpenGitHubApp(app); err != nil || opened.PrivateKey != "pem" {
		t.Fatalf("own row = %+v %v", opened, err)
	}
	moved := app
	moved.ID = "gha_org"
	if _, err := key.OpenGitHubApp(moved); !errors.Is(err, domain.ErrKeyMismatch) {
		t.Fatalf("moved row = %v", err)
	}
	bad := app
	bad.ID = "bad id"
	if _, _, err := key.SealGitHubApp(bad, secrets.GitHubAppSecrets{PrivateKey: "pem"}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("invalid row id = %v", err)
	}
}
