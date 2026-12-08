package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/providergateway"
	"github.com/OrlojHQ/meridian/internal/secrets"
)

// DepartedDeletion counts what DeleteDepartedMember started or removed.
type DepartedDeletion struct {
	Projects    int
	Secrets     int
	Connections int
	Setups      int
}

// requireBreakGlass admits only the break-glass admin. Moving or deleting a
// departed member's work is its job alone (ADR 0046): an admin who needs
// another member's work asks that member.
func requireBreakGlass(ctx context.Context) error {
	caller, err := principal.Require(ctx)
	if err != nil {
		return err
	}
	if caller.Kind() != principal.KindBreakGlass {
		return domain.ErrNotFound
	}
	return nil
}

// departed returns the departed member: they must exist and be disabled.
func departed(ctx context.Context, reader ports.Reader, id domain.UserID) (domain.User, error) {
	user, err := reader.GetUser(ctx, id)
	if err != nil {
		return domain.User{}, err
	}
	if user.DisabledAt.IsZero() {
		return domain.User{}, fmt.Errorf("%w: disable the member before moving or deleting their work", domain.ErrConflict)
	}
	return user, nil
}

func listOwnedSecrets(ctx context.Context, reader ports.Reader, owner domain.UserID) ([]domain.Secret, error) {
	var all []domain.Secret
	for offset := 0; ; {
		page, more, err := reader.ListSecrets(ctx, owner, ports.Page{Offset: offset, Limit: 100})
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if !more {
			return all, nil
		}
		offset += len(page)
	}
}

// TransferDepartedMember moves a departed member's Projects and everything
// under them, their secrets, and their harness setups to another member, in
// one transaction. Secret and setup revision envelopes bind their owner, so
// each is re-wrapped for the new owner at the same resource version. A secret
// or setup revision that does not open under the installation key moves
// unchanged and stays unreadable. Provider connections do
// not move: a personal login stays with its account holder (ADR 0038), so
// Project grants of those connections are dropped and the new owner grants
// their own. The target must not already hold a secret of the same name.
func (s *Service) TransferDepartedMember(ctx context.Context, from, to domain.UserID) error {
	if err := requireBreakGlass(ctx); err != nil {
		return err
	}
	caller, _ := principal.From(ctx)
	system := principal.WithSystem(ctx)
	return s.store.Transact(system, func(tx ports.Transaction) error {
		if _, err := departed(system, tx, from); err != nil {
			return err
		}
		target, err := tx.GetUser(system, to)
		if err != nil {
			return err
		}
		if !target.DisabledAt.IsZero() || to == from {
			return fmt.Errorf("%w: the receiving member must be another, enabled member", domain.ErrConflict)
		}
		moving, err := listOwnedSecrets(system, tx, from)
		if err != nil {
			return err
		}
		var clashes []string
		for _, secret := range moving {
			if _, err := tx.GetSecret(system, to, secret.Name); err == nil {
				clashes = append(clashes, secret.Name)
			} else if !errors.Is(err, domain.ErrNotFound) {
				return err
			}
		}
		if len(clashes) > 0 {
			sort.Strings(clashes)
			return fmt.Errorf("%w: the receiving member already has secrets named %s", domain.ErrConflict, strings.Join(clashes, ", "))
		}
		if len(moving) > 0 && s.secretKey == nil {
			return domain.ErrUnsupported
		}
		// A secret that does not open under the installation key was already
		// unusable, as at startup re-wrap. It moves with the member's work
		// unchanged and stays unreadable, rather than blocking the transfer.
		payloads := make([]secrets.Payload, len(moving))
		readable := make([]bool, len(moving))
		for index, secret := range moving {
			if payloads[index], err = s.secretKey.Open(secret); err == nil {
				readable[index] = true
			}
		}
		setups, err := tx.ListHarnessSetups(system)
		if err != nil {
			return err
		}
		var revisions []domain.HarnessSetupRevision
		var bundles [][]byte
		// Import reports bind the owner too (ADR 0049); each readable one is
		// re-sealed with its revision.
		reports := map[string][]byte{}
		defer func() {
			for _, plain := range bundles {
				wipe(plain)
			}
			for _, plain := range reports {
				wipe(plain)
			}
		}()
		for _, setup := range setups {
			if setup.OwnerUserID != from {
				continue
			}
			listed, err := tx.ListHarnessSetupRevisions(system, setup.ID)
			if err != nil {
				return err
			}
			for _, item := range listed {
				if s.secretKey == nil {
					return domain.ErrUnsupported
				}
				revision, err := tx.GetHarnessSetupRevision(system, item.ID)
				if err != nil {
					return err
				}
				plain, err := s.secretKey.OpenSetup(setupEnvelopeID(revision), revision.KeyID, revision.Nonce, revision.Ciphertext)
				if err != nil {
					// An envelope that does not open under the installation key
					// was already unusable, as at startup re-wrap. It moves
					// with its setup unchanged and stays unreadable, rather
					// than blocking the departed member's work for good.
					continue
				}
				revisions = append(revisions, revision)
				bundles = append(bundles, plain)
				if sealed, err := tx.GetHarnessSetupReport(system, revision.ID); err == nil {
					if report, err := s.secretKey.OpenSetup(reportEnvelopeID(revision), sealed.KeyID, sealed.Nonce, sealed.Ciphertext); err == nil {
						reports[revision.ID] = report
					}
				} else if !errors.Is(err, domain.ErrNotFound) {
					return err
				}
			}
		}

		// Notes keys bind their owner (ADR 0060). Each readable one is
		// re-wrapped for the new owner in this transaction; the store turns
		// Project-note delivery off and rejects pending proposals.
		noteKeys, err := s.openOwnedNoteKeys(system, tx, from)
		if err != nil {
			return err
		}
		defer func() {
			for _, key := range noteKeys {
				wipe(key.dek)
			}
		}()
		mcpServers, err := tx.ListMCPServers(system, from)
		if err != nil {
			return err
		}
		if len(mcpServers) > 0 {
			held, err := tx.ListMCPServers(system, to)
			if err != nil {
				return err
			}
			names := map[string]bool{}
			for _, server := range held {
				names[server.Name] = true
			}
			var clashes []string
			for _, server := range mcpServers {
				if names[server.Name] {
					clashes = append(clashes, server.Name)
				}
			}
			if len(clashes) > 0 {
				sort.Strings(clashes)
				return fmt.Errorf("%w: the receiving member already has MCP servers named %s", domain.ErrConflict, strings.Join(clashes, ", "))
			}
		}
		mcpPayloads := make([]secrets.MCPSecrets, len(mcpServers))
		mcpReadable := make([]bool, len(mcpServers))
		if len(mcpServers) > 0 && s.secretKey == nil {
			return domain.ErrUnsupported
		}
		for index, server := range mcpServers {
			if len(server.EnvCiphertext) == 0 && len(server.FilesCiphertext) == 0 {
				continue
			}
			opened, err := s.secretKey.OpenMCP(server)
			if err != nil {
				continue
			}
			mcpReadable[index] = true
			mcpPayloads[index] = opened
		}
		defer func() {
			for _, payload := range mcpPayloads {
				secrets.ZeroMCPSecrets(payload)
			}
		}()
		oauthPayloads := make([]secrets.MCPOAuthSecret, len(mcpServers))
		oauthReadable := make([]bool, len(mcpServers))
		for index, server := range mcpServers {
			if len(server.OAuthCiphertext) == 0 {
				continue
			}
			opened, err := s.secretKey.OpenMCPOAuth(server)
			if err != nil {
				continue
			}
			oauthReadable[index] = true
			oauthPayloads[index] = opened
		}
		if err := tx.TransferOwnership(system, from, to); err != nil {
			return err
		}
		if err := s.rewrapNoteKeysTx(system, tx, noteKeys); err != nil {
			return err
		}
		for index, server := range mcpServers {
			if !mcpReadable[index] && !oauthReadable[index] {
				continue
			}
			next := server
			next.OwnerUserID = to
			if mcpReadable[index] {
				next, err = s.sealMCP(next, mcpPayloads[index])
				if err != nil {
					return err
				}
			}
			if oauthReadable[index] {
				nonce, cipher, err := s.secretKey.SealMCPOAuth(next, oauthPayloads[index])
				if err != nil {
					return err
				}
				next.OAuthNonce, next.OAuthCiphertext = nonce, cipher
				next.OAuthKEKID = s.secretKey.ID
				next.OAuthKEKVersion = s.secretKey.Version
			}
			previous := next.ResourceVersion
			next.ResourceVersion++
			next.UpdatedAt = s.clock.Now().UTC()
			if err := tx.UpdateMCPServer(system, next, previous); err != nil {
				return err
			}
		}
		for index, secret := range moving {
			if !readable[index] {
				continue
			}
			next := secret
			next.OwnerUserID = to
			if next.Nonce, next.Ciphertext, err = s.secretKey.Seal(next, payloads[index]); err != nil {
				return err
			}
			if err := tx.UpdateSecret(system, next, secret.ResourceVersion); err != nil {
				return err
			}
		}
		for index, revision := range revisions {
			revision.OwnerUserID = to
			revision.KeyID = s.secretKey.ID
			revision.Nonce, revision.Ciphertext, err = s.secretKey.SealSetup(setupEnvelopeID(revision), bundles[index])
			if err != nil {
				return err
			}
			if err := tx.ReplaceHarnessSetupRevisionEnvelope(system, revision); err != nil {
				return err
			}
			if report, ok := reports[revision.ID]; ok {
				sealed := domain.HarnessSetupReport{RevisionID: revision.ID, KeyID: s.secretKey.ID}
				if sealed.Nonce, sealed.Ciphertext, err = s.secretKey.SealSetup(reportEnvelopeID(revision), report); err != nil {
					return err
				}
				if err := tx.ReplaceHarnessSetupReportEnvelope(system, sealed); err != nil {
					return err
				}
			}
		}

		record, ok := auditRecordFor(principal.With(ctx, caller), s.clock.Now(), domain.AuditMemberTransfer,
			"user", string(from)+":"+string(to), domain.AuditAllowed)
		if !ok {
			return principal.ErrMissing
		}
		return tx.AppendAuditRecord(system, record)
	})
}

// personalLogin reports a connection that is one person's own account
// sign-in (ADR 0036, ADR 0038), which never passes to someone else.
func personalLogin(connection domain.ProviderConnection) bool {
	return connection.Provider == providergateway.ChatGPT || connection.CredentialKind == providergateway.CredentialOAuth
}

// RevokePersonalLogins revokes owner's personal Claude and ChatGPT logins,
// including the ChatGPT upstream refresh token. It runs before the
// bootstrap owner's identity is recovered, so the replacement identity
// never inherits another person's account. API-key connections stay.
func (s *Service) RevokePersonalLogins(ctx context.Context, owner domain.UserID) (int, error) {
	if err := requireSystem(ctx); err != nil {
		return 0, err
	}
	var connections []domain.ProviderConnection
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		all, err := reader.ListProviderConnections(ctx)
		for _, connection := range all {
			if connection.OwnerUserID == owner && !connection.Revoked && personalLogin(connection) {
				connections = append(connections, connection)
			}
		}
		return err
	}); err != nil {
		return 0, err
	}
	for index, connection := range connections {
		if _, err := s.PutProviderConnection(ctx, connection.ID, ConnectionInput{
			Name: connection.Name, Provider: connection.Provider, Revoked: true,
			CredentialKind: connection.CredentialKind, ExpectedResourceVersion: connection.ResourceVersion,
		}); err != nil {
			return index, fmt.Errorf("revoke a personal provider login: %w", err)
		}
	}
	return len(connections), nil
}

// DeleteDepartedMember deletes a departed member's work: it starts deletion
// of each of their Projects (which removes everything under them as usual),
// crypto-shreds their secrets, revokes their provider connections, and
// deletes their harness setups. The member's row and audit records stay.
// It can be repeated until nothing is left.
func (s *Service) DeleteDepartedMember(ctx context.Context, from domain.UserID) (DepartedDeletion, error) {
	if err := requireBreakGlass(ctx); err != nil {
		return DepartedDeletion{}, err
	}
	caller, _ := principal.From(ctx)
	system := principal.WithSystem(ctx)
	var projects []domain.Project
	var owned []domain.Secret
	var connections []domain.ProviderConnection
	var setups []domain.HarnessSetup
	if err := s.store.View(system, func(reader ports.Reader) error {
		if _, err := departed(system, reader, from); err != nil {
			return err
		}
		for offset := 0; ; {
			page, more, err := reader.ListProjects(system, from, ports.Page{Offset: offset, Limit: 100})
			if err != nil {
				return err
			}
			projects = append(projects, page...)
			if !more {
				break
			}
			offset += len(page)
		}
		var err error
		if owned, err = listOwnedSecrets(system, reader, from); err != nil {
			return err
		}
		all, err := reader.ListProviderConnections(system)
		if err != nil {
			return err
		}
		for _, connection := range all {
			if connection.OwnerUserID == from && !connection.Revoked {
				connections = append(connections, connection)
			}
		}
		allSetups, err := reader.ListHarnessSetups(system)
		if err != nil {
			return err
		}
		for _, setup := range allSetups {
			if setup.OwnerUserID == from && !setup.Deleted {
				setups = append(setups, setup)
			}
		}
		return nil
	}); err != nil {
		return DepartedDeletion{}, err
	}
	var result DepartedDeletion
	for _, project := range projects {
		if project.State == domain.ProjectDeleting {
			continue
		}
		if _, err := s.deleteProject(system, project.ID, project.ResourceVersion, "", false); err != nil {
			return result, fmt.Errorf("delete a departed member's Project: %w", err)
		}
		result.Projects++
	}
	for _, secret := range owned {
		if err := s.store.Transact(system, func(tx ports.Transaction) error {
			return tx.DeleteSecret(system, from, secret.Name, secret.ResourceVersion)
		}); err != nil {
			return result, fmt.Errorf("delete a departed member's secret: %w", err)
		}
		result.Secrets++
	}
	for _, connection := range connections {
		if _, err := s.PutProviderConnection(system, connection.ID, ConnectionInput{
			Name: connection.Name, Provider: connection.Provider, Revoked: true,
			ExpectedResourceVersion: connection.ResourceVersion,
		}); err != nil {
			return result, fmt.Errorf("revoke a departed member's connection: %w", err)
		}
		result.Connections++
	}
	for _, setup := range setups {
		if _, err := s.MutateHarnessSetup(system, setup.ID, SetupMutation{
			Deleted: true, ExpectedResourceVersion: setup.ResourceVersion,
		}, "departed-delete:"+setup.ID+":"+fmt.Sprint(setup.ResourceVersion)); err != nil {
			return result, fmt.Errorf("delete a departed member's harness setup: %w", err)
		}
		result.Setups++
	}
	// The profile names the departed member, so it is deleted, not moved
	// (ADR 0049). The GitHub login is personal in the same way (ADR 0051).
	if err := s.store.Transact(system, func(tx ports.Transaction) error {
		return tx.DeleteUserProfile(system, from)
	}); err != nil {
		return result, fmt.Errorf("delete a departed member's profile: %w", err)
	}
	if err := s.store.Transact(system, func(tx ports.Transaction) error {
		err := tx.DeleteGitHubConnection(system, from)
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		return err
	}); err != nil {
		return result, fmt.Errorf("delete a departed member's GitHub connection: %w", err)
	}
	record, ok := auditRecordFor(principal.With(ctx, caller), s.clock.Now(), domain.AuditMemberDelete,
		"user", string(from), domain.AuditAllowed)
	if ok {
		_ = s.store.Transact(system, func(tx ports.Transaction) error {
			return tx.AppendAuditRecord(system, record)
		})
	}
	return result, nil
}
