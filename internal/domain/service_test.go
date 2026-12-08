package domain

import (
	"testing"
	"time"
)

func TestValidServiceNameAndPort(t *testing.T) {
	validNames := []string{"postgres", "redis", "minio", "a", "my-db-1", "svc123"}
	for _, name := range validNames {
		if !ValidServiceName(name) {
			t.Fatalf("expected %q to be valid", name)
		}
	}
	invalidNames := []string{"", "Postgres", "-db", "db-", "my_db", "localhost", "capsule", "meridian", "capsuled", "a23456789012345678901234567890123"}
	for _, name := range invalidNames {
		if ValidServiceName(name) {
			t.Fatalf("expected %q to be invalid", name)
		}
	}

	if !ValidServicePort(5432) || !ValidServicePort(6379) || !ValidServicePort(9000) || !ValidServicePort(1024) || !ValidServicePort(65535) {
		t.Fatal("expected standard high ports to be valid")
	}
	for _, bad := range []uint16{0, 80, 443, 1023, ReservedCapsuledPort, ReservedCapsuledPodPort} {
		if ValidServicePort(bad) {
			t.Fatalf("expected port %d to be rejected", bad)
		}
	}
}

func TestProjectServiceValidate(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	pinned := "postgres@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	valid := ProjectService{
		ID:              "svc-1",
		ProjectID:       "proj-1",
		Name:            "postgres",
		Preset:          ServicePresetPostgres,
		Image:           "postgres:16-alpine",
		ResolvedImage:   pinned,
		Port:            5432,
		MemoryMB:        512,
		InitSQL:         "CREATE EXTENSION IF NOT EXISTS pgcrypto;",
		Enabled:         true,
		ResourceVersion: 1,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid service failed validation: %v", err)
	}

	unpinned := valid
	unpinned.ResolvedImage = "postgres:16-alpine"
	if err := unpinned.Validate(); err == nil {
		t.Fatal("unpinned resolved image was accepted")
	}

	badPort := valid
	badPort.Port = 7777
	if err := badPort.Validate(); err == nil {
		t.Fatal("reserved capsuled port 7777 was accepted")
	}

	badSQL := valid
	badSQL.Preset = ServicePresetRedis
	if err := badSQL.Validate(); err == nil {
		t.Fatal("init_sql on non-postgres service was accepted")
	}

	badTmpfs := valid
	badTmpfs.InitSQL = ""
	badTmpfs.TmpfsPaths = []string{"/etc/secret"}
	if err := badTmpfs.Validate(); err == nil {
		t.Fatal("disallowed tmpfs path was accepted")
	}

	goodCustom := valid
	goodCustom.Preset = ServicePresetCustom
	goodCustom.InitSQL = ""
	goodCustom.TmpfsPaths = []string{"/data", "/var/cache/app"}
	goodCustom.CapsuleEnv = map[string]string{"MY_SVC_URL": "http://<host>:<port>"}
	if err := goodCustom.Validate(); err != nil {
		t.Fatalf("valid custom service failed: %v", err)
	}
}

func TestComputeServiceCapsuleEnv(t *testing.T) {
	pg := ComputeServiceCapsuleEnv(ServicePresetPostgres, "postgres", 5432, map[string]string{"PGPASSWORD": "secret"}, nil, true)
	if pg["DATABASE_URL"] != "postgres://meridian:secret@postgres:5432/meridian?sslmode=disable" {
		t.Fatalf("DATABASE_URL = %q", pg["DATABASE_URL"])
	}
	if pg["PGHOST"] != "postgres" || pg["PGPORT"] != "5432" || pg["PGUSER"] != "meridian" || pg["PGPASSWORD"] != "secret" || pg["PGDATABASE"] != "meridian" {
		t.Fatalf("unexpected postgres env: %#v", pg)
	}

	redis := ComputeServiceCapsuleEnv(ServicePresetRedis, "redis", 6379, nil, nil, true)
	if redis["REDIS_URL"] != "redis://redis:6379/0" || redis["REDIS_HOST"] != "redis" || redis["REDIS_PORT"] != "6379" {
		t.Fatalf("unexpected redis env: %#v", redis)
	}

	custom := ComputeServiceCapsuleEnv(ServicePresetCustom, "mailpit", 8025, nil, map[string]string{
		"SMTP_URL": "http://<host>:<port>/api",
	}, true)
	if custom["MAILPIT_HOST"] != "mailpit" || custom["MAILPIT_PORT"] != "8025" || custom["SMTP_URL"] != "http://mailpit:8025/api" {
		t.Fatalf("unexpected custom env: %#v", custom)
	}
}

func TestFirstOfPresetPrefersDefaultName(t *testing.T) {
	cases := []struct {
		preset                 ServicePreset
		defaultName, otherName string
		port                   uint16
		creds                  map[string]string
		defaultKey, otherKey   string
	}{
		{ServicePresetPostgres, "postgres", "analytics", 5432, map[string]string{"PGPASSWORD": "pw"}, "DATABASE_URL", "ANALYTICS_URL"},
		{ServicePresetRedis, "redis", "cache", 6379, nil, "REDIS_URL", "CACHE_URL"},
		{ServicePresetMinIO, "minio", "assets", 9000, map[string]string{"AWS_ACCESS_KEY_ID": "ak", "AWS_SECRET_ACCESS_KEY": "sk"}, "S3_ENDPOINT", "ASSETS_ENDPOINT"},
	}
	for _, tc := range cases {
		first := FirstOfPreset(map[string]ServicePreset{tc.otherName: tc.preset, tc.defaultName: tc.preset})
		if !first[tc.defaultName] || first[tc.otherName] {
			t.Fatalf("%s first = %#v, want default name %q", tc.preset, first, tc.defaultName)
		}
		defaultEnv := ComputeServiceCapsuleEnv(tc.preset, tc.defaultName, tc.port, tc.creds, nil, first[tc.defaultName])
		otherEnv := ComputeServiceCapsuleEnv(tc.preset, tc.otherName, tc.port, tc.creds, nil, first[tc.otherName])
		if defaultEnv[tc.defaultKey] == "" || otherEnv[tc.otherKey] == "" {
			t.Fatalf("%s env default=%#v other=%#v", tc.preset, defaultEnv, otherEnv)
		}
		if defaultEnv[tc.defaultKey] == otherEnv[tc.otherKey] {
			t.Fatalf("%s env values are not distinct: %q", tc.preset, defaultEnv[tc.defaultKey])
		}
	}

	// Neither name is the preset default, so alphabetical order still wins.
	fallback := FirstOfPreset(map[string]ServicePreset{
		"warehouse": ServicePresetPostgres,
		"analytics": ServicePresetPostgres,
	})
	if !fallback["analytics"] || fallback["warehouse"] {
		t.Fatalf("alphabetical fallback = %#v", fallback)
	}
}
