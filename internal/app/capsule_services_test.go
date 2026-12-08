package app

import (
	"strings"
	"testing"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/secrets"
)

func TestBuildCapsuleServiceLaunchesGivesEachServiceEnv(t *testing.T) {
	key, err := secrets.OpenOrCreateKey(secrets.DefaultKeyPath(t.TempDir()), true)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()

	const capsuleID = domain.CapsuleID("cap-two-presets")
	pins := []domain.CapsuleService{
		sealServicePin(t, key, capsuleID, "analytics", domain.ServicePresetPostgres, 5432, map[string]string{"PGPASSWORD": "pw-analytics"}),
		sealServicePin(t, key, capsuleID, "postgres", domain.ServicePresetPostgres, 5432, map[string]string{"PGPASSWORD": "pw-postgres"}),
		sealServicePin(t, key, capsuleID, "cache", domain.ServicePresetRedis, 6379, nil),
		sealServicePin(t, key, capsuleID, "redis", domain.ServicePresetRedis, 6379, nil),
		sealServicePin(t, key, capsuleID, "assets", domain.ServicePresetMinIO, 9000, map[string]string{
			"AWS_ACCESS_KEY_ID": "ak-assets", "AWS_SECRET_ACCESS_KEY": "sk-assets",
		}),
		sealServicePin(t, key, capsuleID, "minio", domain.ServicePresetMinIO, 9000, map[string]string{
			"AWS_ACCESS_KEY_ID": "ak-minio", "AWS_SECRET_ACCESS_KEY": "sk-minio",
		}),
	}
	launches, merged, _, err := buildCapsuleServiceLaunches(pins, key)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]ports.CapsuleServiceLaunch{}
	for _, launch := range launches {
		byName[launch.Name] = launch
	}

	if !strings.Contains(merged["DATABASE_URL"], "pw-postgres") || merged["PGPASSWORD"] != "pw-postgres" {
		t.Fatalf("default postgres lost unprefixed env: %#v", merged)
	}
	if !strings.Contains(merged["ANALYTICS_URL"], "pw-analytics") || merged["ANALYTICS_HOST"] != "analytics" {
		t.Fatalf("analytics env = %#v", merged)
	}
	if byName["postgres"].Env["POSTGRES_PASSWORD"] != "pw-postgres" || byName["analytics"].Env["POSTGRES_PASSWORD"] != "pw-analytics" {
		t.Fatalf("container passwords = postgres:%q analytics:%q", byName["postgres"].Env["POSTGRES_PASSWORD"], byName["analytics"].Env["POSTGRES_PASSWORD"])
	}

	if merged["REDIS_URL"] != "redis://redis:6379/0" || merged["CACHE_URL"] != "redis://cache:6379/0" {
		t.Fatalf("redis env = REDIS_URL:%q CACHE_URL:%q", merged["REDIS_URL"], merged["CACHE_URL"])
	}

	if merged["S3_ENDPOINT"] != "http://minio:9000" || merged["AWS_ACCESS_KEY_ID"] != "ak-minio" || merged["AWS_SECRET_ACCESS_KEY"] != "sk-minio" {
		t.Fatalf("default minio lost unprefixed env: %#v", merged)
	}
	if merged["ASSETS_ENDPOINT"] != "http://assets:9000" || merged["ASSETS_ACCESS_KEY_ID"] != "ak-assets" || merged["ASSETS_SECRET_ACCESS_KEY"] != "sk-assets" {
		t.Fatalf("assets env = %#v", merged)
	}
	if byName["minio"].Env["MINIO_ROOT_USER"] != "ak-minio" || byName["assets"].Env["MINIO_ROOT_PASSWORD"] != "sk-assets" {
		t.Fatalf("minio container env minio=%#v assets=%#v", byName["minio"].Env, byName["assets"].Env)
	}
}

func TestMinIOLaunchDisablesBrowser(t *testing.T) {
	key, err := secrets.OpenOrCreateKey(secrets.DefaultKeyPath(t.TempDir()), true)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Zero()
	const capsuleID = domain.CapsuleID("cap-minio")
	pins := []domain.CapsuleService{
		sealServicePin(t, key, capsuleID, "assets", domain.ServicePresetMinIO, 9000, map[string]string{
			"AWS_ACCESS_KEY_ID": "ak-assets", "AWS_SECRET_ACCESS_KEY": "sk-assets",
		}),
		sealServicePin(t, key, capsuleID, "minio", domain.ServicePresetMinIO, 9000, map[string]string{
			"AWS_ACCESS_KEY_ID": "ak-minio", "AWS_SECRET_ACCESS_KEY": "sk-minio",
		}),
	}
	launches, _, _, err := buildCapsuleServiceLaunches(pins, key)
	if err != nil {
		t.Fatal(err)
	}
	if len(launches) != 2 {
		t.Fatalf("launches = %d", len(launches))
	}
	for _, launch := range launches {
		if launch.Env["MINIO_BROWSER"] != "off" {
			t.Fatalf("%s MINIO_BROWSER = %q", launch.Name, launch.Env["MINIO_BROWSER"])
		}
	}
}

func sealServicePin(
	t *testing.T,
	key *secrets.InstallationKey,
	capsuleID domain.CapsuleID,
	name string,
	preset domain.ServicePreset,
	port uint16,
	creds map[string]string,
) domain.CapsuleService {
	t.Helper()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	pin := domain.CapsuleService{
		CapsuleID:     capsuleID,
		Name:          name,
		Preset:        preset,
		ResolvedImage: "img@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Port:          port,
		MemoryMB:      256,
		State:         domain.CapsuleServiceStarting,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if len(creds) == 0 {
		return pin
	}
	nonce, ciphertext, version, err := key.SealCapsuleServiceEnv(capsuleID, name, "ephemeral-creds", creds)
	if err != nil {
		t.Fatal(err)
	}
	pin.CredEnvelopeVersion = version
	pin.CredKEKID = key.ID
	pin.CredKEKVersion = key.Version
	pin.CredNonce = nonce
	pin.CredCiphertext = ciphertext
	return pin
}
