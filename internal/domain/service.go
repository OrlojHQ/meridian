package domain

import (
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/serviceenv"
)

// ProjectServiceID identifies one ephemeral companion service declared on a Project (ADR 0077).
type ProjectServiceID string

// ServicePreset identifies the hardened launch preset for a companion service.
type ServicePreset string

const (
	ServicePresetPostgres ServicePreset = "postgres"
	ServicePresetRedis    ServicePreset = "redis"
	ServicePresetMinIO    ServicePreset = "minio"
	ServicePresetCustom   ServicePreset = "custom"
)

func (p ServicePreset) Valid() bool {
	switch p {
	case ServicePresetPostgres, ServicePresetRedis, ServicePresetMinIO, ServicePresetCustom:
		return true
	default:
		return false
	}
}

// CapsuleServiceState is the observed lifecycle state of one Capsule companion service.
type CapsuleServiceState string

const (
	CapsuleServiceStarting CapsuleServiceState = "starting"
	CapsuleServiceReady    CapsuleServiceState = "ready"
	CapsuleServiceStopped  CapsuleServiceState = "stopped"
	CapsuleServiceFailed   CapsuleServiceState = "failed"
)

func (s CapsuleServiceState) Valid() bool {
	switch s {
	case CapsuleServiceStarting, CapsuleServiceReady, CapsuleServiceStopped, CapsuleServiceFailed:
		return true
	default:
		return false
	}
}

const (
	DefaultMaxCapsuleServices     = 4
	DefaultMaxCompanionContainers = 32
	DefaultServiceMemoryMB        = 512
	MinServiceMemoryMB            = 64
	MaxServiceMemoryMB            = 2048
	MaxServiceTmpfsPaths          = 2
	MaxServiceInitSQLBytes        = 64 << 10
	MaxServiceEnvEntries          = 32
	MaxServiceEnvValueBytes       = 4096
	MaxServiceFailureBytes        = 512

	ReservedCapsuledPort     uint16 = 7777
	ReservedCapsuledPodPort  uint16 = 7778
	DefaultPostgresServiceDB        = "meridian"
	DefaultPostgresUser             = "meridian"
	DefaultMinIORegion              = "us-east-1"
)

// ServicePresetSpec describes the built-in defaults for one companion service preset.
type ServicePresetSpec struct {
	Preset       ServicePreset
	DefaultName  string
	DefaultImage string
	DefaultPort  uint16
	DefaultMemMB int
}

var servicePresets = map[ServicePreset]ServicePresetSpec{
	ServicePresetPostgres: {
		Preset:       ServicePresetPostgres,
		DefaultName:  "postgres",
		DefaultImage: "postgres:16-alpine",
		DefaultPort:  5432,
		DefaultMemMB: 512,
	},
	ServicePresetRedis: {
		Preset:       ServicePresetRedis,
		DefaultName:  "redis",
		DefaultImage: "redis:7-alpine",
		DefaultPort:  6379,
		DefaultMemMB: 256,
	},
	ServicePresetMinIO: {
		Preset:       ServicePresetMinIO,
		DefaultName:  "minio",
		DefaultImage: "minio/minio:RELEASE.2025-04-22T22-12-26Z",
		DefaultPort:  9000,
		DefaultMemMB: 512,
	},
	ServicePresetCustom: {
		Preset:       ServicePresetCustom,
		DefaultName:  "",
		DefaultImage: "",
		DefaultPort:  0,
		DefaultMemMB: DefaultServiceMemoryMB,
	},
}

// ServicePresetInfo returns the catalog defaults for preset.
func ServicePresetInfo(preset ServicePreset) (ServicePresetSpec, bool) {
	spec, ok := servicePresets[preset]
	return spec, ok
}

// ProjectService is one companion backing service configured on a Project (ADR 0077).
type ProjectService struct {
	ID              ProjectServiceID
	ProjectID       ProjectID
	Name            string
	Preset          ServicePreset
	Image           string
	ResolvedImage   string
	Port            uint16
	Env             map[string]string
	CapsuleEnv      map[string]string
	EnvelopeVersion uint16
	KEKID           string
	KEKVersion      uint32
	EnvNonce        []byte
	EnvCiphertext   []byte
	MemoryMB        int
	TmpfsPaths      []string
	InitSQL         string
	Enabled         bool
	ResourceVersion ResourceVersion
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// CapsuleService is an immutable service pin recorded when a Capsule is created (ADR 0077).
type CapsuleService struct {
	CapsuleID           CapsuleID
	Name                string
	Preset              ServicePreset
	ResolvedImage       string
	Port                uint16
	MemoryMB            int
	Env                 map[string]string
	CapsuleEnv          map[string]string
	TmpfsPaths          []string
	InitSQL             string
	EnvelopeVersion     uint16
	KEKID               string
	KEKVersion          uint32
	EnvNonce            []byte
	EnvCiphertext       []byte
	CredEnvelopeVersion uint16
	CredKEKID           string
	CredKEKVersion      uint32
	CredNonce           []byte
	CredCiphertext      []byte
	State               CapsuleServiceState
	FailureMessage      string
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// ValidServiceName accepts DNS-1123 labels of 1..32 chars that start with a
// letter, excluding reserved hostnames. The name also derives Capsule variable
// prefixes (my-db → MY_DB_HOST), so a name whose prefix lands in a reserved
// or sensitive variable family (meridian-db → MERIDIAN_DB_*, docker →
// DOCKER_HOST) is rejected, and a leading digit would make the variable
// name invalid.
func ValidServiceName(name string) bool {
	if len(name) == 0 || len(name) > 32 {
		return false
	}
	switch name {
	case "localhost", "capsule", "meridian", "capsuled":
		return false
	}
	for i, r := range name {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if i == 0 && !(r >= 'a' && r <= 'z') {
			return false
		}
		if i == len(name)-1 && !isAlnum {
			return false
		}
		if !isAlnum && r != '-' {
			return false
		}
	}
	prefix := ServiceEnvPrefix(name)
	for _, suffix := range []string{"_HOST", "_PORT", "_URL", "_ENDPOINT"} {
		if serviceenv.Blocked(prefix + suffix) {
			return false
		}
	}
	return true
}

// ValidServicePort enforces non-privileged TCP ports that do not collide with capsuled.
func ValidServicePort(port uint16) bool {
	if port < 1024 {
		return false
	}
	return port != ReservedCapsuledPort && port != ReservedCapsuledPodPort
}

// ValidServiceTmpfsPath validates an optional writable tmpfs mount path for custom services.
func ValidServiceTmpfsPath(p string) bool {
	if p == "" || len(p) > 256 || strings.ContainsAny(p, "\x00\r\n,:") {
		return false
	}
	if !strings.HasPrefix(p, "/") {
		return false
	}
	cleaned := path.Clean(p)
	if cleaned != p || cleaned == "/" || cleaned == "/tmp" {
		return false
	}
	blockedPrefixes := []string{
		"/proc", "/sys", "/dev", "/etc", "/usr", "/bin", "/sbin", "/lib", "/lib64", "/var/run", "/run", "/workspace",
	}
	for _, prefix := range blockedPrefixes {
		if cleaned == prefix || strings.HasPrefix(cleaned, prefix+"/") {
			return false
		}
	}
	return true
}

// ValidateServiceEnvMap validates environment variables for a companion
// service container.
func ValidateServiceEnvMap(env map[string]string) error {
	if len(env) > MaxServiceEnvEntries {
		return fmt.Errorf("%w: too many service environment variables", ErrInvalid)
	}
	for key, val := range env {
		if !serviceenv.ValidName(key) {
			return fmt.Errorf("%w: invalid service environment variable name %q", ErrInvalid, key)
		}
		if strings.HasPrefix(strings.ToUpper(key), "MERIDIAN_") {
			return fmt.Errorf("%w: service environment variable %q uses reserved prefix", ErrInvalid, key)
		}
		if len(val) > MaxServiceEnvValueBytes || strings.ContainsAny(val, "\x00\r\n") {
			return fmt.Errorf("%w: invalid service environment variable value for %q", ErrInvalid, key)
		}
	}
	return nil
}

// ValidateServiceCapsuleEnvMap validates the variable templates a service
// injects into Capsule processes. Beyond the container rules it refuses
// loader, shell, path, proxy, Docker, and Git variables (serviceenv.Blocked).
func ValidateServiceCapsuleEnvMap(env map[string]string) error {
	if err := ValidateServiceEnvMap(env); err != nil {
		return err
	}
	for key := range env {
		if serviceenv.Blocked(key) {
			return fmt.Errorf("%w: service Capsule variable %q is reserved", ErrInvalid, key)
		}
	}
	return nil
}

// ValidServiceEnvelope reports whether nonce, ciphertext, and their metadata
// form a complete sealed envelope or are all empty.
func ValidServiceEnvelope(version uint16, kekID string, kekVersion uint32, nonce, ciphertext []byte) bool {
	if len(nonce) == 0 && len(ciphertext) == 0 {
		return true
	}
	return len(nonce) > 0 && len(ciphertext) > 0 && version != 0 && kekID != "" && kekVersion != 0
}

func (s ProjectService) Validate() error {
	if s.ID == "" || s.ProjectID == "" {
		return fmt.Errorf("%w: invalid project service identity", ErrInvalid)
	}
	if err := s.ValidateSpec(); err != nil {
		return err
	}
	if !ValidPinnedImage(s.ResolvedImage) {
		return fmt.Errorf("%w: service resolved image must be digest-pinned", ErrInvalid)
	}
	if !ValidServiceEnvelope(s.EnvelopeVersion, s.KEKID, s.KEKVersion, s.EnvNonce, s.EnvCiphertext) {
		return fmt.Errorf("%w: invalid service secret envelope", ErrInvalid)
	}
	if s.ResourceVersion < 1 || s.CreatedAt.IsZero() || s.UpdatedAt.IsZero() {
		return fmt.Errorf("%w: invalid project service metadata", ErrInvalid)
	}
	return nil
}

// ValidateSpec checks the user-supplied fields of a service: everything but
// identity, the resolved digest, the sealed envelope, and metadata. Callers
// run it before resolving an image so a bad request fails without a registry
// round trip.
func (s ProjectService) ValidateSpec() error {
	if !ValidServiceName(s.Name) || !s.Preset.Valid() {
		return fmt.Errorf("%w: invalid project service identity", ErrInvalid)
	}
	if !ValidMCPImageReference(s.Image) {
		return fmt.Errorf("%w: service image reference is invalid", ErrInvalid)
	}
	if !ValidServicePort(s.Port) {
		return fmt.Errorf("%w: service port %d must be between 1024 and 65535 and not 7777 or 7778", ErrInvalid, s.Port)
	}
	if s.MemoryMB < MinServiceMemoryMB || s.MemoryMB > MaxServiceMemoryMB {
		return fmt.Errorf("%w: service memory must be between %d and %d MiB", ErrInvalid, MinServiceMemoryMB, MaxServiceMemoryMB)
	}
	if err := ValidateServiceEnvMap(s.Env); err != nil {
		return err
	}
	if err := ValidateServiceCapsuleEnvMap(s.CapsuleEnv); err != nil {
		return err
	}
	if len(s.TmpfsPaths) > MaxServiceTmpfsPaths {
		return fmt.Errorf("%w: at most %d tmpfs paths are allowed", ErrInvalid, MaxServiceTmpfsPaths)
	}
	if len(s.TmpfsPaths) > 0 && s.Preset != ServicePresetCustom {
		return fmt.Errorf("%w: tmpfs paths are only supported for custom services", ErrInvalid)
	}
	seenPaths := make(map[string]bool, len(s.TmpfsPaths))
	for _, p := range s.TmpfsPaths {
		if !ValidServiceTmpfsPath(p) || seenPaths[p] {
			return fmt.Errorf("%w: invalid or duplicate service tmpfs path %q", ErrInvalid, p)
		}
		seenPaths[p] = true
	}
	if s.InitSQL != "" {
		if s.Preset != ServicePresetPostgres {
			return fmt.Errorf("%w: init_sql is only supported for postgres services", ErrInvalid)
		}
		if len(s.InitSQL) > MaxServiceInitSQLBytes || strings.ContainsRune(s.InitSQL, '\x00') {
			return fmt.Errorf("%w: init_sql exceeds size limit or contains NUL bytes", ErrInvalid)
		}
	}
	return nil
}

func (s CapsuleService) Validate() error {
	if s.CapsuleID == "" || !ValidServiceName(s.Name) || !s.Preset.Valid() || !s.State.Valid() {
		return fmt.Errorf("%w: invalid capsule service", ErrInvalid)
	}
	if !ValidPinnedImage(s.ResolvedImage) || !ValidServicePort(s.Port) {
		return fmt.Errorf("%w: invalid capsule service image or port", ErrInvalid)
	}
	if s.MemoryMB < MinServiceMemoryMB || s.MemoryMB > MaxServiceMemoryMB {
		return fmt.Errorf("%w: invalid capsule service memory", ErrInvalid)
	}
	if err := ValidateServiceEnvMap(s.Env); err != nil {
		return err
	}
	if err := ValidateServiceCapsuleEnvMap(s.CapsuleEnv); err != nil {
		return err
	}
	if len(s.TmpfsPaths) > MaxServiceTmpfsPaths {
		return fmt.Errorf("%w: too many capsule service tmpfs paths", ErrInvalid)
	}
	if len(s.TmpfsPaths) > 0 && s.Preset != ServicePresetCustom {
		return fmt.Errorf("%w: tmpfs paths are only supported for custom services", ErrInvalid)
	}
	if !ValidServiceEnvelope(s.EnvelopeVersion, s.KEKID, s.KEKVersion, s.EnvNonce, s.EnvCiphertext) ||
		!ValidServiceEnvelope(s.CredEnvelopeVersion, s.CredKEKID, s.CredKEKVersion, s.CredNonce, s.CredCiphertext) {
		return fmt.Errorf("%w: invalid capsule service secret envelope", ErrInvalid)
	}
	for _, p := range s.TmpfsPaths {
		if !ValidServiceTmpfsPath(p) {
			return fmt.Errorf("%w: invalid capsule service tmpfs path", ErrInvalid)
		}
	}
	if s.InitSQL != "" && (s.Preset != ServicePresetPostgres || len(s.InitSQL) > MaxServiceInitSQLBytes || strings.ContainsRune(s.InitSQL, '\x00')) {
		return fmt.Errorf("%w: invalid capsule service init_sql", ErrInvalid)
	}
	if len(s.FailureMessage) > MaxServiceFailureBytes {
		return fmt.Errorf("%w: capsule service failure message exceeds limit", ErrInvalid)
	}
	if s.CreatedAt.IsZero() || s.UpdatedAt.IsZero() {
		return fmt.Errorf("%w: invalid capsule service timestamps", ErrInvalid)
	}
	return nil
}

// ServiceEnvPrefix converts a service DNS label ("my-db") to an uppercase env var prefix ("MY_DB").
func ServiceEnvPrefix(name string) string {
	return strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// ComputeServiceCapsuleEnv builds the environment variables injected into a Capsule for one service.
// host is the portable service name (e.g. "postgres"), which resolves via Docker DNS on the
// internal services network and via PodSpec.HostAliases (127.0.0.1) on Kubernetes.
func ComputeServiceCapsuleEnv(
	preset ServicePreset,
	name string,
	port uint16,
	creds map[string]string,
	templates map[string]string,
	isFirstOfPreset bool,
) map[string]string {
	out := make(map[string]string)
	portStr := strconv.Itoa(int(port))
	prefix := ServiceEnvPrefix(name)

	switch preset {
	case ServicePresetPostgres:
		user := DefaultPostgresUser
		db := DefaultPostgresServiceDB
		password := creds["PGPASSWORD"]
		url := fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=disable", user, password, name, portStr, db)
		if isFirstOfPreset {
			out["DATABASE_URL"] = url
			out["PGHOST"] = name
			out["PGPORT"] = portStr
			out["PGUSER"] = user
			out["PGPASSWORD"] = password
			out["PGDATABASE"] = db
		}
		if name != "postgres" {
			out[prefix+"_URL"] = url
			out[prefix+"_HOST"] = name
			out[prefix+"_PORT"] = portStr
		}
	case ServicePresetRedis:
		url := fmt.Sprintf("redis://%s:%s/0", name, portStr)
		if isFirstOfPreset {
			out["REDIS_URL"] = url
			out["REDIS_HOST"] = name
			out["REDIS_PORT"] = portStr
		}
		if name != "redis" {
			out[prefix+"_URL"] = url
			out[prefix+"_HOST"] = name
			out[prefix+"_PORT"] = portStr
		}
	case ServicePresetMinIO:
		endpoint := fmt.Sprintf("http://%s:%s", name, portStr)
		accessKey := creds["AWS_ACCESS_KEY_ID"]
		secretKey := creds["AWS_SECRET_ACCESS_KEY"]
		if isFirstOfPreset {
			out["S3_ENDPOINT"] = endpoint
			out["AWS_ACCESS_KEY_ID"] = accessKey
			out["AWS_SECRET_ACCESS_KEY"] = secretKey
			out["AWS_REGION"] = DefaultMinIORegion
		}
		if name != "minio" {
			out[prefix+"_ENDPOINT"] = endpoint
			out[prefix+"_HOST"] = name
			out[prefix+"_PORT"] = portStr
			out[prefix+"_ACCESS_KEY_ID"] = accessKey
			out[prefix+"_SECRET_ACCESS_KEY"] = secretKey
		}
	case ServicePresetCustom:
		out[prefix+"_HOST"] = name
		out[prefix+"_PORT"] = portStr
		out[prefix+"_URL"] = fmt.Sprintf("http://%s:%s", name, portStr)
	}

	// Expand custom templates (<host>, <port>) after preset defaults.
	for key, tmpl := range templates {
		expanded := strings.ReplaceAll(tmpl, "<host>", name)
		expanded = strings.ReplaceAll(expanded, "<port>", portStr)
		out[key] = expanded
	}
	return out
}

// ServiceInjectedEnvNames returns the sorted list of Capsule env var names a
// service will inject. isFirstOfPreset says whether the service owns the
// preset's unprefixed names (FirstOfPreset).
func ServiceInjectedEnvNames(preset ServicePreset, name string, templates map[string]string, isFirstOfPreset bool) []string {
	computed := ComputeServiceCapsuleEnv(preset, name, 5432, map[string]string{
		"PGPASSWORD":            "x",
		"AWS_ACCESS_KEY_ID":     "x",
		"AWS_SECRET_ACCESS_KEY": "x",
	}, templates, isFirstOfPreset)
	keys := make([]string, 0, len(computed))
	for k := range computed {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// BoundServiceFailure redacts and caps a service failure diagnostic before persistence or display.
func BoundServiceFailure(raw string) string {
	redacted := RedactFailureText(strings.TrimSpace(raw))
	if len(redacted) > MaxServiceFailureBytes {
		redacted = redacted[:MaxServiceFailureBytes]
	}
	return redacted
}

// FirstOfPreset reports, for each service name, whether it owns the preset's
// unprefixed Capsule variables (DATABASE_URL, REDIS_URL, S3_ENDPOINT, ...).
// The service whose name equals the preset's default name wins, so a
// default-named Postgres still receives DATABASE_URL when another Postgres
// sorts earlier. When no service uses the default name, the alphabetically
// first name of that preset wins.
func FirstOfPreset(services map[string]ServicePreset) map[string]bool {
	names := make([]string, 0, len(services))
	for name := range services {
		names = append(names, name)
	}
	sort.Strings(names)
	chosen := make(map[ServicePreset]string, len(names))
	for _, name := range names {
		preset := services[name]
		if _, ok := chosen[preset]; !ok {
			chosen[preset] = name
		}
		spec, ok := servicePresets[preset]
		if ok && spec.DefaultName != "" && name == spec.DefaultName {
			chosen[preset] = name
		}
	}
	out := make(map[string]bool, len(names))
	for _, name := range names {
		out[name] = chosen[services[name]] == name
	}
	return out
}
