package docker

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
)

func (p *Provider) PreparationIdentity(ctx context.Context, id string) (ports.PreparationIdentity, error) {
	ctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer cancel()
	var value capsuleproto.PreparationIdentity
	err := p.callRuntime(ctx, id, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		value, callErr = supervisor.PreparationIdentity(ctx)
		return callErr
	})
	return ports.PreparationIdentity{SourceRevision: value.SourceRevision, Platform: value.Platform}, err
}

func (p *Provider) ResolvePreparation(
	ctx context.Context,
	id, repositoryURL string,
	credential *ports.GitHTTPSCredential,
) (ports.PreparationIdentity, error) {
	ctx, cancel := context.WithTimeout(ctx, p.config.OperationTimeout)
	defer cancel()
	req := capsuleproto.ResolvePreparationRequest{RepositoryURL: repositoryURL}
	if credential != nil {
		req.GitCredential = &capsuleproto.GitHTTPSCredential{
			Username: credential.Username,
			Password: credential.Password,
		}
		defer func() {
			req.GitCredential.Username = ""
			req.GitCredential.Password = ""
		}()
	}
	var value capsuleproto.PreparationIdentity
	err := p.callRuntime(ctx, id, true, func(supervisor *capsuleproto.Client) error {
		var callErr error
		value, callErr = supervisor.ResolvePreparation(ctx, req)
		return callErr
	})
	if err != nil {
		var protocolErr *capsuleproto.Error
		if errors.As(err, &protocolErr) && protocolErr.Status == http.StatusNotFound {
			return ports.PreparationIdentity{}, domain.ErrUnsupported
		}
		if repositoryAccess(err) {
			return ports.PreparationIdentity{}, domain.RepositoryAccessFromURL(repositoryURL)
		}
		return ports.PreparationIdentity{}, err
	}
	return ports.PreparationIdentity{SourceRevision: value.SourceRevision, Platform: value.Platform}, nil
}

func (p *Provider) PrepareWorkspace(ctx context.Context, id string, request ports.CreateCapsuleRequest) error {
	ctx, cancel := context.WithTimeout(ctx, p.config.SetupTimeout)
	defer cancel()
	supervisor, cached, err := p.runtimeClientChecked(ctx, id)
	if err != nil {
		return err
	}
	prepareRequest := capsuleproto.PrepareRequest{
		Force:         request.ForcePreparation,
		RepositoryURL: request.RepositoryURL,
		Destination:   workspace,
		Setup:         append([]string(nil), request.Setup...),
	}
	if request.GitCredential != nil {
		prepareRequest.GitCredential = &capsuleproto.GitHTTPSCredential{
			Username: request.GitCredential.Username,
			Password: request.GitCredential.Password,
		}
		defer func() {
			prepareRequest.GitCredential.Username = ""
			prepareRequest.GitCredential.Password = ""
		}()
	}
	if _, err := supervisor.Prepare(ctx, prepareRequest); err != nil {
		if cached && isTransportError(ctx, err) {
			p.invalidateRuntimeClient(id)
			if _, _, refreshErr := p.runtimeClientChecked(ctx, id); refreshErr != nil {
				return refreshErr
			}
		}
		if repositoryAccess(err) {
			return domain.RepositoryAccessFromURL(request.RepositoryURL)
		}
		status, statusErr := supervisor.Status(context.Background())
		if statusErr == nil && status.Error != "" {
			return fmt.Errorf("Capsule setup failed: %s", domain.RedactFailureText(status.Error))
		}
		return fmt.Errorf("Capsule setup failed: %s", domain.RedactFailureText(err.Error()))
	}
	return nil
}

func (p *Provider) FinishPreparation(ctx context.Context, id string, setup []string, revision, key string) error {
	ctx, cancel := context.WithTimeout(ctx, p.config.SetupTimeout)
	defer cancel()
	return p.callRuntime(ctx, id, false, func(supervisor *capsuleproto.Client) error {
		return supervisor.FinishPreparation(ctx, capsuleproto.FinishPreparationRequest{Setup: setup, SourceRevision: revision, Key: key})
	})
}
