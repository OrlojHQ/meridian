package secrets

import (
	"fmt"

	"github.com/OrlojHQ/meridian/internal/domain"
)

const serviceEnvelopeVersion uint16 = 1

type serviceEnvPayload struct {
	Env map[string]string `json:"env"`
}

// SealProjectServiceEnv encrypts custom secret env vars for a Project service.
// Empty maps return nils and envelope version 0. AAD binds project, service id, and name.
func (k *InstallationKey) SealProjectServiceEnv(
	projectID domain.ProjectID,
	serviceID domain.ProjectServiceID,
	name string,
	env map[string]string,
) (nonce, ciphertext []byte, version uint16, err error) {
	if k == nil || projectID == "" || serviceID == "" || !domain.ValidServiceName(name) {
		return nil, nil, 0, domain.ErrInvalid
	}
	if err := validateServiceSecretEnv(env); err != nil {
		return nil, nil, 0, err
	}
	if len(env) == 0 {
		return nil, nil, 0, nil
	}
	nonce, ciphertext, err = k.sealJSON(projectServiceAAD(projectID, serviceID, name), serviceEnvPayload{Env: env})
	if err != nil {
		return nil, nil, 0, err
	}
	return nonce, ciphertext, serviceEnvelopeVersion, nil
}

// OpenProjectServiceEnv decrypts custom secret env vars for a Project service.
func (k *InstallationKey) OpenProjectServiceEnv(svc domain.ProjectService) (map[string]string, error) {
	if len(svc.EnvCiphertext) == 0 {
		return nil, nil
	}
	if k == nil || svc.KEKID != k.ID || svc.KEKVersion != k.Version || svc.EnvelopeVersion != serviceEnvelopeVersion {
		return nil, domain.ErrKeyMismatch
	}
	var payload serviceEnvPayload
	if err := k.openJSON(projectServiceAAD(svc.ProjectID, svc.ID, svc.Name), svc.EnvNonce, svc.EnvCiphertext, &payload); err != nil {
		return nil, err
	}
	return payload.Env, nil
}

// SealCapsuleServiceEnv encrypts either custom secrets ("custom-env") or ephemeral
// per-Capsule generated credentials ("ephemeral-creds") bound to capsuleID + name + kind.
func (k *InstallationKey) SealCapsuleServiceEnv(
	capsuleID domain.CapsuleID,
	name, kind string,
	env map[string]string,
) (nonce, ciphertext []byte, version uint16, err error) {
	if k == nil || capsuleID == "" || !domain.ValidServiceName(name) || (kind != "custom-env" && kind != "ephemeral-creds") {
		return nil, nil, 0, domain.ErrInvalid
	}
	if len(env) == 0 {
		return nil, nil, 0, nil
	}
	if err := validateServiceSecretEnv(env); err != nil {
		return nil, nil, 0, err
	}
	nonce, ciphertext, err = k.sealJSON(capsuleServiceAAD(capsuleID, name, kind), serviceEnvPayload{Env: env})
	if err != nil {
		return nil, nil, 0, err
	}
	return nonce, ciphertext, serviceEnvelopeVersion, nil
}

// OpenCapsuleServiceEnv decrypts a Capsule service secret map ("custom-env" or "ephemeral-creds").
func (k *InstallationKey) OpenCapsuleServiceEnv(
	capsuleID domain.CapsuleID,
	name, kind string,
	envelopeVersion uint16,
	kekID string,
	kekVersion uint32,
	nonce, ciphertext []byte,
) (map[string]string, error) {
	if len(ciphertext) == 0 {
		return nil, nil
	}
	if k == nil || kekID != k.ID || kekVersion != k.Version || envelopeVersion != serviceEnvelopeVersion {
		return nil, domain.ErrKeyMismatch
	}
	var payload serviceEnvPayload
	if err := k.openJSON(capsuleServiceAAD(capsuleID, name, kind), nonce, ciphertext, &payload); err != nil {
		return nil, err
	}
	return payload.Env, nil
}

func validateServiceSecretEnv(env map[string]string) error {
	if err := domain.ValidateServiceEnvMap(env); err != nil {
		return fmt.Errorf("%w: invalid service secret env entry", domain.ErrInvalid)
	}
	for _, val := range env {
		if val == "" {
			return fmt.Errorf("%w: invalid service secret env entry", domain.ErrInvalid)
		}
	}
	return nil
}

func projectServiceAAD(projectID domain.ProjectID, serviceID domain.ProjectServiceID, name string) []byte {
	return []byte(fmt.Sprintf("meridian.project-service.v1\x00%s\x00%s\x00%s\x00%d",
		projectID, serviceID, name, serviceEnvelopeVersion))
}

func capsuleServiceAAD(capsuleID domain.CapsuleID, name, kind string) []byte {
	return []byte(fmt.Sprintf("meridian.capsule-service.v1\x00%s\x00%s\x00%s\x00%d",
		capsuleID, name, kind, serviceEnvelopeVersion))
}
