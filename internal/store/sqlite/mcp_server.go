package sqlite

import (
	"context"
	"encoding/json"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
)

func (r *repository) GetMCPServer(ctx context.Context, id domain.MCPServerID) (domain.MCPServer, error) {
	return scanMCPServer(r.q.QueryRowContext(ctx, mcpServerSelect+` WHERE id = ?`, id))
}

func (r *repository) GetMCPServerByName(ctx context.Context, owner domain.UserID, name string) (domain.MCPServer, error) {
	if owner == "" {
		return domain.MCPServer{}, domain.ErrInvalid
	}
	return scanMCPServer(r.q.QueryRowContext(ctx, mcpServerSelect+` WHERE owner_user_id = ? AND name = ?`, owner, name))
}

func (r *repository) ListMCPServers(ctx context.Context, owner domain.UserID) ([]domain.MCPServer, error) {
	query := mcpServerSelect + ` ORDER BY name`
	var args []any
	if owner != "" {
		query = mcpServerSelect + ` WHERE owner_user_id = ? ORDER BY name`
		args = append(args, owner)
	}
	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	var items []domain.MCPServer
	for rows.Next() {
		item, err := scanMCPServer(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *repository) InsertMCPServer(ctx context.Context, item domain.MCPServer) error {
	if err := item.Validate(); err != nil {
		return err
	}
	if item.ResourceVersion != 1 {
		return domain.ErrInvalid
	}
	command, args, catalog, policies, err := encodeMCPServer(item)
	if err != nil {
		return err
	}
	_, err = r.q.ExecContext(ctx, `
		INSERT INTO mcp_servers (
			id, owner_user_id, name, image, resolved_image, command_json, args_json,
			idle_timeout_seconds, envelope_version, kek_id, kek_version,
			env_nonce, env_ciphertext, files_nonce, files_ciphertext,
			catalog_json, catalog_probed_at, tool_policies_json,
			resource_version, created_at, updated_at,
			oauth_status, oauth_authorize_url, oauth_token_url, oauth_client_id, oauth_scopes,
			oauth_injection, oauth_kek_id, oauth_kek_version, oauth_nonce, oauth_ciphertext, oauth_expires_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		item.ID, item.OwnerUserID, item.Name, item.Image, item.ResolvedImage, command, args,
		int(item.IdleTimeout/time.Second), item.EnvelopeVersion, item.KEKID, item.KEKVersion,
		nullBytes(item.EnvNonce), nullBytes(item.EnvCiphertext), nullBytes(item.FilesNonce), nullBytes(item.FilesCiphertext),
		catalog, formatOptionalTime(item.CatalogProbedAt), policies,
		item.ResourceVersion, formatTime(item.CreatedAt), formatTime(item.UpdatedAt),
		item.OAuthStatus, item.OAuthAuthorizeURL, item.OAuthTokenURL, item.OAuthClientID, item.OAuthScopes,
		item.OAuthInjection, item.OAuthKEKID, item.OAuthKEKVersion,
		nullBytes(item.OAuthNonce), nullBytes(item.OAuthCiphertext), formatOptionalTime(item.OAuthExpiresAt),
	)
	return mapError(err)
}

func (r *repository) UpdateMCPServer(ctx context.Context, item domain.MCPServer, expected domain.ResourceVersion) error {
	if err := item.Validate(); err != nil {
		return err
	}
	if item.ResourceVersion != expected+1 {
		return domain.ErrInvalid
	}
	command, args, catalog, policies, err := encodeMCPServer(item)
	if err != nil {
		return err
	}
	result, err := r.q.ExecContext(ctx, `
		UPDATE mcp_servers SET
			image = ?, resolved_image = ?, command_json = ?, args_json = ?,
			idle_timeout_seconds = ?, envelope_version = ?, kek_id = ?, kek_version = ?,
			env_nonce = ?, env_ciphertext = ?, files_nonce = ?, files_ciphertext = ?,
			catalog_json = ?, catalog_probed_at = ?, tool_policies_json = ?,
			resource_version = ?, updated_at = ?,
			oauth_status = ?, oauth_authorize_url = ?, oauth_token_url = ?, oauth_client_id = ?,
			oauth_scopes = ?, oauth_injection = ?, oauth_kek_id = ?, oauth_kek_version = ?,
			oauth_nonce = ?, oauth_ciphertext = ?, oauth_expires_at = ?
		WHERE id = ? AND owner_user_id = ? AND resource_version = ?`,
		item.Image, item.ResolvedImage, command, args,
		int(item.IdleTimeout/time.Second), item.EnvelopeVersion, item.KEKID, item.KEKVersion,
		nullBytes(item.EnvNonce), nullBytes(item.EnvCiphertext), nullBytes(item.FilesNonce), nullBytes(item.FilesCiphertext),
		catalog, formatOptionalTime(item.CatalogProbedAt), policies,
		item.ResourceVersion, formatTime(item.UpdatedAt),
		item.OAuthStatus, item.OAuthAuthorizeURL, item.OAuthTokenURL, item.OAuthClientID,
		item.OAuthScopes, item.OAuthInjection, item.OAuthKEKID, item.OAuthKEKVersion,
		nullBytes(item.OAuthNonce), nullBytes(item.OAuthCiphertext), formatOptionalTime(item.OAuthExpiresAt),
		item.ID, item.OwnerUserID, expected,
	)
	return expectOneRow(result, err)
}

func (r *repository) DeleteMCPServer(ctx context.Context, id domain.MCPServerID, expected domain.ResourceVersion) error {
	result, err := r.q.ExecContext(ctx, `
		DELETE FROM mcp_servers WHERE id = ? AND resource_version = ?`, id, expected)
	return expectOneRow(result, err)
}

func (r *repository) ListProjectMCPServers(ctx context.Context, project domain.ProjectID) ([]domain.ProjectMCPServer, error) {
	return r.listProjectMCPServers(ctx, `WHERE project_id = ? ORDER BY created_at`, project)
}

func (r *repository) ListOwnerProjectMCPServers(ctx context.Context, owner domain.UserID) ([]domain.ProjectMCPServer, error) {
	if owner == "" {
		return r.listProjectMCPServers(ctx, `ORDER BY created_at`)
	}
	return r.listProjectMCPServers(ctx, `
		WHERE mcp_server_id IN (SELECT id FROM mcp_servers WHERE owner_user_id = ?)
		ORDER BY created_at`, owner)
}

func (r *repository) listProjectMCPServers(ctx context.Context, where string, args ...any) ([]domain.ProjectMCPServer, error) {
	rows, err := r.q.QueryContext(ctx, `
		SELECT project_id, mcp_server_id, policy_overrides_json, created_at
		FROM project_mcp_servers `+where, args...)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	var items []domain.ProjectMCPServer
	for rows.Next() {
		var item domain.ProjectMCPServer
		var policies, created string
		if err := rows.Scan(&item.ProjectID, &item.MCPServerID, &policies, &created); err != nil {
			return nil, mapError(err)
		}
		item.PolicyOverrides, err = decodeToolPolicies(policies)
		if err != nil {
			return nil, err
		}
		item.CreatedAt, err = parseTime(created)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *repository) ReplaceProjectMCPServers(ctx context.Context, project domain.ProjectID, items []domain.ProjectMCPServer) error {
	if _, err := r.q.ExecContext(ctx, `DELETE FROM project_mcp_servers WHERE project_id = ?`, project); err != nil {
		return mapError(err)
	}
	for _, item := range items {
		if item.ProjectID != project || item.MCPServerID == "" || item.CreatedAt.IsZero() {
			return domain.ErrInvalid
		}
		if err := domainValidatePolicies(item.PolicyOverrides); err != nil {
			return err
		}
		encoded, err := json.Marshal(nonNilPolicies(item.PolicyOverrides))
		if err != nil {
			return err
		}
		if _, err := r.q.ExecContext(ctx, `
			INSERT INTO project_mcp_servers (project_id, mcp_server_id, policy_overrides_json, created_at)
			VALUES (?, ?, ?, ?)`,
			item.ProjectID, item.MCPServerID, string(encoded), formatTime(item.CreatedAt),
		); err != nil {
			return mapError(err)
		}
	}
	return nil
}

func (r *repository) ListCapsuleMCPServers(ctx context.Context, capsule domain.CapsuleID) ([]domain.CapsuleMCPServer, error) {
	rows, err := r.q.QueryContext(ctx, `
		SELECT capsule_id, mcp_server_id, server_name, created_at
		FROM capsule_mcp_servers WHERE capsule_id = ? ORDER BY server_name`, capsule)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	var items []domain.CapsuleMCPServer
	for rows.Next() {
		var item domain.CapsuleMCPServer
		var created string
		if err := rows.Scan(&item.CapsuleID, &item.MCPServerID, &item.ServerName, &created); err != nil {
			return nil, mapError(err)
		}
		item.CreatedAt, err = parseTime(created)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *repository) InsertCapsuleMCPServers(ctx context.Context, items []domain.CapsuleMCPServer) error {
	for _, item := range items {
		if item.CapsuleID == "" || item.MCPServerID == "" || !domain.ValidMCPServerName(item.ServerName) || item.CreatedAt.IsZero() {
			return domain.ErrInvalid
		}
		if _, err := r.q.ExecContext(ctx, `
			INSERT INTO capsule_mcp_servers (capsule_id, mcp_server_id, server_name, created_at)
			VALUES (?, ?, ?, ?)`,
			item.CapsuleID, item.MCPServerID, item.ServerName, formatTime(item.CreatedAt),
		); err != nil {
			return mapError(err)
		}
	}
	return nil
}

const mcpServerSelect = `
	SELECT id, owner_user_id, name, image, resolved_image, command_json, args_json,
		idle_timeout_seconds, envelope_version, kek_id, kek_version,
		env_nonce, env_ciphertext, files_nonce, files_ciphertext,
		catalog_json, catalog_probed_at, tool_policies_json,
		resource_version, created_at, updated_at,
		oauth_status, oauth_authorize_url, oauth_token_url, oauth_client_id, oauth_scopes,
		oauth_injection, oauth_kek_id, oauth_kek_version, oauth_nonce, oauth_ciphertext, oauth_expires_at
	FROM mcp_servers`

func scanMCPServer(row scanner) (domain.MCPServer, error) {
	var item domain.MCPServer
	var command, args, catalog, probed, policies, created, updated, oauthExpires string
	var idle int
	var envNonce, envCipher, filesNonce, filesCipher, oauthNonce, oauthCipher []byte
	err := row.Scan(
		&item.ID, &item.OwnerUserID, &item.Name, &item.Image, &item.ResolvedImage, &command, &args,
		&idle, &item.EnvelopeVersion, &item.KEKID, &item.KEKVersion,
		&envNonce, &envCipher, &filesNonce, &filesCipher,
		&catalog, &probed, &policies,
		&item.ResourceVersion, &created, &updated,
		&item.OAuthStatus, &item.OAuthAuthorizeURL, &item.OAuthTokenURL, &item.OAuthClientID, &item.OAuthScopes,
		&item.OAuthInjection, &item.OAuthKEKID, &item.OAuthKEKVersion, &oauthNonce, &oauthCipher, &oauthExpires,
	)
	if err != nil {
		return domain.MCPServer{}, mapError(err)
	}
	item.IdleTimeout = time.Duration(idle) * time.Second
	item.EnvNonce, item.EnvCiphertext = envNonce, envCipher
	item.FilesNonce, item.FilesCiphertext = filesNonce, filesCipher
	item.OAuthNonce, item.OAuthCiphertext = oauthNonce, oauthCipher
	if err := json.Unmarshal([]byte(command), &item.Command); err != nil {
		return domain.MCPServer{}, domain.ErrCorrupt
	}
	if err := json.Unmarshal([]byte(args), &item.Args); err != nil {
		return domain.MCPServer{}, domain.ErrCorrupt
	}
	if err := json.Unmarshal([]byte(catalog), &item.Catalog); err != nil {
		return domain.MCPServer{}, domain.ErrCorrupt
	}
	item.ToolPolicies, err = decodeToolPolicies(policies)
	if err != nil {
		return domain.MCPServer{}, err
	}
	item.CreatedAt, err = parseTime(created)
	if err != nil {
		return domain.MCPServer{}, err
	}
	item.UpdatedAt, err = parseTime(updated)
	if err != nil {
		return domain.MCPServer{}, err
	}
	item.CatalogProbedAt, err = parseOptionalTime(probed)
	if err != nil {
		return domain.MCPServer{}, err
	}
	item.OAuthExpiresAt, err = parseOptionalTime(oauthExpires)
	if err != nil {
		return domain.MCPServer{}, err
	}
	if item.Command == nil {
		item.Command = []string{}
	}
	if item.Args == nil {
		item.Args = []string{}
	}
	return item, nil
}

func encodeMCPServer(item domain.MCPServer) (command, args, catalog, policies string, err error) {
	rawCommand, err := json.Marshal(nonNilStrings(item.Command))
	if err != nil {
		return "", "", "", "", err
	}
	rawArgs, err := json.Marshal(nonNilStrings(item.Args))
	if err != nil {
		return "", "", "", "", err
	}
	rawCatalog, err := json.Marshal(item.Catalog)
	if err != nil {
		return "", "", "", "", err
	}
	rawPolicies, err := json.Marshal(nonNilPolicies(item.ToolPolicies))
	if err != nil {
		return "", "", "", "", err
	}
	return string(rawCommand), string(rawArgs), string(rawCatalog), string(rawPolicies), nil
}

func decodeToolPolicies(raw string) (map[string]domain.MCPToolPolicy, error) {
	if raw == "" {
		return map[string]domain.MCPToolPolicy{}, nil
	}
	var policies map[string]domain.MCPToolPolicy
	if err := json.Unmarshal([]byte(raw), &policies); err != nil {
		return nil, domain.ErrCorrupt
	}
	if policies == nil {
		policies = map[string]domain.MCPToolPolicy{}
	}
	return policies, nil
}

func nonNilPolicies(policies map[string]domain.MCPToolPolicy) map[string]domain.MCPToolPolicy {
	if policies == nil {
		return map[string]domain.MCPToolPolicy{}
	}
	return policies
}

func nullBytes(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return value
}

func domainValidatePolicies(policies map[string]domain.MCPToolPolicy) error {
	for name, policy := range policies {
		if name == "" || !policy.Valid() {
			return domain.ErrInvalid
		}
	}
	return nil
}
