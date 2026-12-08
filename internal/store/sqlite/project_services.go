package sqlite

import (
	"context"
	"encoding/json"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
)

const projectServiceSelect = `
	SELECT id, project_id, name, preset, image, resolved_image, port,
		env_json, capsule_env_json, envelope_version, kek_id, kek_version,
		env_nonce, env_ciphertext, memory_mb, tmpfs_paths_json, init_sql,
		enabled, resource_version, created_at, updated_at
	FROM project_services`

func (r *repository) GetProjectService(ctx context.Context, id domain.ProjectServiceID) (domain.ProjectService, error) {
	return scanProjectService(r.q.QueryRowContext(ctx, projectServiceSelect+` WHERE id = ?`, id))
}

func (r *repository) ListProjectServices(ctx context.Context, projectID domain.ProjectID) ([]domain.ProjectService, error) {
	rows, err := r.q.QueryContext(ctx, projectServiceSelect+` WHERE project_id = ? ORDER BY name`, projectID)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	var items []domain.ProjectService
	for rows.Next() {
		item, err := scanProjectService(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *repository) InsertProjectService(ctx context.Context, item domain.ProjectService) error {
	if err := item.Validate(); err != nil {
		return err
	}
	if item.ResourceVersion != 1 {
		return domain.ErrInvalid
	}
	envJSON, capsuleEnvJSON, tmpfsJSON, err := encodeServiceMaps(item.Env, item.CapsuleEnv, item.TmpfsPaths)
	if err != nil {
		return err
	}
	_, err = r.q.ExecContext(ctx, `
		INSERT INTO project_services (
			id, project_id, name, preset, image, resolved_image, port,
			env_json, capsule_env_json, envelope_version, kek_id, kek_version,
			env_nonce, env_ciphertext, memory_mb, tmpfs_paths_json, init_sql,
			enabled, resource_version, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		item.ID, item.ProjectID, item.Name, item.Preset, item.Image, item.ResolvedImage, int(item.Port),
		envJSON, capsuleEnvJSON, item.EnvelopeVersion, item.KEKID, item.KEKVersion,
		nullBytes(item.EnvNonce), nullBytes(item.EnvCiphertext), item.MemoryMB, tmpfsJSON, item.InitSQL,
		boolInt(item.Enabled), item.ResourceVersion, formatTime(item.CreatedAt), formatTime(item.UpdatedAt),
	)
	return mapError(err)
}

func (r *repository) UpdateProjectService(ctx context.Context, item domain.ProjectService, expected domain.ResourceVersion) error {
	if err := item.Validate(); err != nil {
		return err
	}
	if item.ResourceVersion != expected+1 {
		return domain.ErrInvalid
	}
	envJSON, capsuleEnvJSON, tmpfsJSON, err := encodeServiceMaps(item.Env, item.CapsuleEnv, item.TmpfsPaths)
	if err != nil {
		return err
	}
	result, err := r.q.ExecContext(ctx, `
		UPDATE project_services SET
			name = ?, preset = ?, image = ?, resolved_image = ?, port = ?,
			env_json = ?, capsule_env_json = ?, envelope_version = ?, kek_id = ?, kek_version = ?,
			env_nonce = ?, env_ciphertext = ?, memory_mb = ?, tmpfs_paths_json = ?, init_sql = ?,
			enabled = ?, resource_version = ?, updated_at = ?
		WHERE id = ? AND project_id = ? AND resource_version = ?`,
		item.Name, item.Preset, item.Image, item.ResolvedImage, int(item.Port),
		envJSON, capsuleEnvJSON, item.EnvelopeVersion, item.KEKID, item.KEKVersion,
		nullBytes(item.EnvNonce), nullBytes(item.EnvCiphertext), item.MemoryMB, tmpfsJSON, item.InitSQL,
		boolInt(item.Enabled), item.ResourceVersion, formatTime(item.UpdatedAt),
		item.ID, item.ProjectID, expected,
	)
	return expectOneRow(result, err)
}

func (r *repository) DeleteProjectService(ctx context.Context, id domain.ProjectServiceID, expected domain.ResourceVersion) error {
	result, err := r.q.ExecContext(ctx, `
		DELETE FROM project_services WHERE id = ? AND resource_version = ?`, id, expected)
	return expectOneRow(result, err)
}

const capsuleServiceSelect = `
	SELECT capsule_id, name, preset, resolved_image, port, memory_mb,
		env_json, capsule_env_json, tmpfs_paths_json, init_sql,
		envelope_version, kek_id, kek_version, env_nonce, env_ciphertext,
		cred_envelope_version, cred_kek_id, cred_kek_version, cred_nonce, cred_ciphertext,
		state, failure_message, created_at, updated_at
	FROM capsule_services`

func (r *repository) GetCapsuleService(ctx context.Context, capsuleID domain.CapsuleID, name string) (domain.CapsuleService, error) {
	return scanCapsuleService(r.q.QueryRowContext(ctx, capsuleServiceSelect+` WHERE capsule_id = ? AND name = ?`, capsuleID, name))
}

func (r *repository) ListCapsuleServices(ctx context.Context, capsuleID domain.CapsuleID) ([]domain.CapsuleService, error) {
	rows, err := r.q.QueryContext(ctx, capsuleServiceSelect+` WHERE capsule_id = ? ORDER BY name`, capsuleID)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	var items []domain.CapsuleService
	for rows.Next() {
		item, err := scanCapsuleService(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *repository) InsertCapsuleServices(ctx context.Context, items []domain.CapsuleService) error {
	for _, item := range items {
		if err := item.Validate(); err != nil {
			return err
		}
		envJSON, capsuleEnvJSON, tmpfsJSON, err := encodeServiceMaps(item.Env, item.CapsuleEnv, item.TmpfsPaths)
		if err != nil {
			return err
		}
		if _, err := r.q.ExecContext(ctx, `
			INSERT INTO capsule_services (
				capsule_id, name, preset, resolved_image, port, memory_mb,
				env_json, capsule_env_json, tmpfs_paths_json, init_sql,
				envelope_version, kek_id, kek_version, env_nonce, env_ciphertext,
				cred_envelope_version, cred_kek_id, cred_kek_version, cred_nonce, cred_ciphertext,
				state, failure_message, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			item.CapsuleID, item.Name, item.Preset, item.ResolvedImage, int(item.Port), item.MemoryMB,
			envJSON, capsuleEnvJSON, tmpfsJSON, item.InitSQL,
			item.EnvelopeVersion, item.KEKID, item.KEKVersion, nullBytes(item.EnvNonce), nullBytes(item.EnvCiphertext),
			item.CredEnvelopeVersion, item.CredKEKID, item.CredKEKVersion, nullBytes(item.CredNonce), nullBytes(item.CredCiphertext),
			item.State, item.FailureMessage, formatTime(item.CreatedAt), formatTime(item.UpdatedAt),
		); err != nil {
			return mapError(err)
		}
	}
	return nil
}

func (r *repository) UpdateCapsuleServiceState(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	name string,
	state domain.CapsuleServiceState,
	failureMessage string,
	updatedAt time.Time,
) error {
	if capsuleID == "" || !domain.ValidServiceName(name) || !state.Valid() || updatedAt.IsZero() {
		return domain.ErrInvalid
	}
	bounded := domain.BoundServiceFailure(failureMessage)
	result, err := r.q.ExecContext(ctx, `
		UPDATE capsule_services SET state = ?, failure_message = ?, updated_at = ?
		WHERE capsule_id = ? AND name = ?`,
		state, bounded, formatTime(updatedAt.UTC()), capsuleID, name,
	)
	return expectOneRow(result, err)
}

func scanProjectService(row scanner) (domain.ProjectService, error) {
	var item domain.ProjectService
	var port, enabled int
	var envJSON, capsuleEnvJSON, tmpfsJSON, created, updated string
	var envNonce, envCipher []byte
	err := row.Scan(
		&item.ID, &item.ProjectID, &item.Name, &item.Preset, &item.Image, &item.ResolvedImage, &port,
		&envJSON, &capsuleEnvJSON, &item.EnvelopeVersion, &item.KEKID, &item.KEKVersion,
		&envNonce, &envCipher, &item.MemoryMB, &tmpfsJSON, &item.InitSQL,
		&enabled, &item.ResourceVersion, &created, &updated,
	)
	if err != nil {
		return domain.ProjectService{}, mapError(err)
	}
	item.Port = uint16(port)
	item.Enabled = enabled != 0
	item.EnvNonce = envNonce
	item.EnvCiphertext = envCipher
	item.Env, item.CapsuleEnv, item.TmpfsPaths, err = decodeServiceMaps(envJSON, capsuleEnvJSON, tmpfsJSON)
	if err != nil {
		return domain.ProjectService{}, err
	}
	if item.CreatedAt, err = parseTime(created); err != nil {
		return domain.ProjectService{}, err
	}
	if item.UpdatedAt, err = parseTime(updated); err != nil {
		return domain.ProjectService{}, err
	}
	return item, nil
}

func scanCapsuleService(row scanner) (domain.CapsuleService, error) {
	var item domain.CapsuleService
	var port int
	var envJSON, capsuleEnvJSON, tmpfsJSON, created, updated string
	var envNonce, envCipher, credNonce, credCipher []byte
	err := row.Scan(
		&item.CapsuleID, &item.Name, &item.Preset, &item.ResolvedImage, &port, &item.MemoryMB,
		&envJSON, &capsuleEnvJSON, &tmpfsJSON, &item.InitSQL,
		&item.EnvelopeVersion, &item.KEKID, &item.KEKVersion, &envNonce, &envCipher,
		&item.CredEnvelopeVersion, &item.CredKEKID, &item.CredKEKVersion, &credNonce, &credCipher,
		&item.State, &item.FailureMessage, &created, &updated,
	)
	if err != nil {
		return domain.CapsuleService{}, mapError(err)
	}
	item.Port = uint16(port)
	item.EnvNonce = envNonce
	item.EnvCiphertext = envCipher
	item.CredNonce = credNonce
	item.CredCiphertext = credCipher
	item.Env, item.CapsuleEnv, item.TmpfsPaths, err = decodeServiceMaps(envJSON, capsuleEnvJSON, tmpfsJSON)
	if err != nil {
		return domain.CapsuleService{}, err
	}
	if item.CreatedAt, err = parseTime(created); err != nil {
		return domain.CapsuleService{}, err
	}
	if item.UpdatedAt, err = parseTime(updated); err != nil {
		return domain.CapsuleService{}, err
	}
	return item, nil
}

func encodeServiceMaps(env, capsuleEnv map[string]string, tmpfs []string) (string, string, string, error) {
	if env == nil {
		env = map[string]string{}
	}
	if capsuleEnv == nil {
		capsuleEnv = map[string]string{}
	}
	if tmpfs == nil {
		tmpfs = []string{}
	}
	eb, err := json.Marshal(env)
	if err != nil {
		return "", "", "", err
	}
	cb, err := json.Marshal(capsuleEnv)
	if err != nil {
		return "", "", "", err
	}
	tb, err := json.Marshal(tmpfs)
	if err != nil {
		return "", "", "", err
	}
	return string(eb), string(cb), string(tb), nil
}

func decodeServiceMaps(envJSON, capsuleEnvJSON, tmpfsJSON string) (map[string]string, map[string]string, []string, error) {
	env := map[string]string{}
	if envJSON != "" {
		if err := json.Unmarshal([]byte(envJSON), &env); err != nil {
			return nil, nil, nil, domain.ErrCorrupt
		}
	}
	capsuleEnv := map[string]string{}
	if capsuleEnvJSON != "" {
		if err := json.Unmarshal([]byte(capsuleEnvJSON), &capsuleEnv); err != nil {
			return nil, nil, nil, domain.ErrCorrupt
		}
	}
	tmpfs := []string{}
	if tmpfsJSON != "" {
		if err := json.Unmarshal([]byte(tmpfsJSON), &tmpfs); err != nil {
			return nil, nil, nil, domain.ErrCorrupt
		}
	}
	return env, capsuleEnv, tmpfs, nil
}

// HasSealedServiceEnvelopes reports whether any Project or Capsule companion
// service row holds a sealed envelope. The daemon must not create a fresh
// installation key while one exists: the envelopes would become unreadable.
func (s *Store) HasSealedServiceEnvelopes(ctx context.Context) (bool, error) {
	var found int
	err := s.readDB.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM project_services WHERE length(env_ciphertext) > 0)
		    OR EXISTS (SELECT 1 FROM capsule_services
		               WHERE length(env_ciphertext) > 0 OR length(cred_ciphertext) > 0)`,
	).Scan(&found)
	if err != nil {
		return false, mapError(err)
	}
	return found != 0, nil
}
