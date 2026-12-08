package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/mcpgateway"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/secrets"
)

const defaultMCPIdle = 5 * time.Minute

// MCPServerInput is a create or replace of one user-owned MCP server.
// Env and Files are plaintext only for this call. Nil maps on update mean
// "leave the sealed values alone" when ReplaceEnv/ReplaceFiles are false.
type MCPServerInput struct {
	Name            string
	Image           string
	Command         []string
	Args            []string
	IdleTimeout     time.Duration
	Env             map[string]string
	Files           map[string][]byte
	ToolPolicies    map[string]domain.MCPToolPolicy
	ReplaceEnv      bool
	ReplaceFiles    bool
	RefreshDigest   bool
	Probe           bool
	ExpectedVersion domain.ResourceVersion
}

// MCPServerView is safe to return from the API. It has no secret values.
type MCPServerView struct {
	Server    domain.MCPServer
	EnvKeys   []string
	FilePaths []string
	Projects  []domain.ProjectID
	Status    domain.MCPServerRuntimeStatus
	ExpiresAt time.Time
}

// ConfigureMCPGateway enables /mcp-gateway/ and ephemeral wakeups.
// origin is the HTTPS origin Capsules use. trust is nil when that origin is
// publicly trusted and the API listener serves the route.
func (s *Service) ConfigureMCPGateway(gateway *mcpgateway.Gateway, runtime ports.MCPRuntime, origin string, trust func() (string, error)) error {
	if gateway == nil {
		return fmt.Errorf("%w: MCP gateway is required", domain.ErrInvalid)
	}
	if origin != "" {
		if !strings.HasPrefix(origin, "https://") {
			return fmt.Errorf("%w: MCP gateway origin must be HTTPS", domain.ErrInvalid)
		}
		s.mcpURL = strings.TrimRight(origin, "/") + "/mcp-gateway"
	}
	s.mcpGateway = gateway
	s.mcpRuntime = runtime
	s.mcpTrust = trust
	gateway.Broker().SetSecretOpener(s.openMCPSecrets)
	gateway.Broker().SetAuditor(s.auditMCPCall)
	return nil
}

// MCPGateway returns the handler, or nil.
func (s *Service) MCPGateway() *mcpgateway.Gateway { return s.mcpGateway }

// MCPGatewayOnAPIListener reports whether the API listener serves /mcp-gateway/.
func (s *Service) MCPGatewayOnAPIListener() bool {
	return s.mcpGateway != nil && s.mcpTrust == nil && s.mcpURL != ""
}

// CloseMCPGateway stops warm containers and revokes leases.
func (s *Service) CloseMCPGateway() {
	if s.mcpGateway != nil {
		s.mcpGateway.Close()
	}
}

// RevokeCapsuleMCP drops a Capsule's gateway lease and any container tied to it.
func (s *Service) RevokeCapsuleMCP(id domain.CapsuleID) {
	if s.mcpGateway != nil {
		s.mcpGateway.RevokeCapsule(id)
	}
}

func (s *Service) auditMCPCall(record mcpgateway.CallRecord) {
	result := domain.AuditAllowed
	if !record.OK {
		result = domain.AuditFailed
	}
	ctx := principal.WithSystem(context.Background())
	_ = s.store.Transact(ctx, func(tx ports.Transaction) error {
		if err := tx.AppendAuditRecord(ctx, domain.AuditRecord{
			RecordedAt: s.clock.Now().UTC(), PrincipalKind: "system",
			UserID: record.OwnerUserID, CapsuleID: record.CapsuleID,
			Action: domain.AuditMCPServerCall, ObjectType: "mcp_server",
			ObjectID: string(record.ServerID) + "/" + record.Tool, Result: result,
		}); err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]any{
			"tool": record.Tool, "coldStart": record.ColdStart,
			"durationMs": record.Duration.Milliseconds(), "ok": record.OK,
		})
		if err != nil {
			return err
		}
		return tx.AppendEvent(ctx, domain.Event{
			ID: domain.EventID(s.ids.NewID()), AggregateType: "mcp_server",
			AggregateID: string(record.ServerID), Type: "mcp.call",
			Timestamp: s.clock.Now().UTC(), Data: payload,
		})
	})
}

// CreateMCPServer resolves the image, probes the catalog, and stores the server.
func (s *Service) CreateMCPServer(ctx context.Context, input MCPServerInput) (MCPServerView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return MCPServerView{}, err
	}
	owner, err := ownerOf(ctx)
	if err != nil {
		return MCPServerView{}, err
	}
	if s.mcpRuntime == nil || s.secretKey == nil {
		return MCPServerView{}, fmt.Errorf("%w: ephemeral MCP servers need the Docker runtime", domain.ErrUnsupported)
	}
	if domain.ReservedMCPServerName(input.Name) {
		return MCPServerView{}, fmt.Errorf("%w: MCP server name %q is reserved for a built-in server", domain.ErrConflict, input.Name)
	}
	defer secrets.ZeroMCPSecrets(secrets.MCPSecrets{Files: input.Files})
	server := domain.MCPServer{
		ID: domain.MCPServerID(s.ids.NewID()), OwnerUserID: owner, Name: input.Name, Image: input.Image,
		Command: input.Command, Args: input.Args, IdleTimeout: input.IdleTimeout,
		ToolPolicies: input.ToolPolicies,
	}
	server, err = s.prepareMCPServer(ctx, server, secrets.MCPSecrets{Env: input.Env, Files: input.Files}, true)
	if err != nil {
		return MCPServerView{}, err
	}
	server.ResourceVersion = 1
	server.CreatedAt, server.UpdatedAt = s.clock.Now().UTC(), s.clock.Now().UTC()
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		existing, listErr := tx.ListMCPServers(ctx, owner)
		if listErr != nil {
			return listErr
		}
		if len(existing) >= domain.MaxMCPServersPerOwner {
			return fmt.Errorf("%w: MCP server limit reached", domain.ErrResourceExhausted)
		}
		if err := server.Validate(); err != nil {
			return err
		}
		if err := tx.InsertMCPServer(ctx, server); err != nil {
			return err
		}
		return s.audit(ctx, tx, domain.AuditMCPServerCreate, "mcp_server", string(server.ID))
	})
	if err != nil {
		return MCPServerView{}, err
	}
	return s.mcpView(ctx, server)
}

func (s *Service) prepareMCPServer(ctx context.Context, server domain.MCPServer, sealed secrets.MCPSecrets, probe bool) (domain.MCPServer, error) {
	if !domain.ValidMCPServerName(server.Name) || !domain.ValidMCPImageReference(server.Image) {
		return domain.MCPServer{}, fmt.Errorf("%w: MCP server name or image is invalid", domain.ErrInvalid)
	}
	// A negative duration asks for the default. Zero is the Capsule lifetime.
	if server.IdleTimeout < 0 {
		server.IdleTimeout = defaultMCPIdle
	}
	resolved, err := s.mcpRuntime.ResolveImage(ctx, server.Image, false)
	if err != nil {
		return domain.MCPServer{}, err
	}
	server.ResolvedImage = resolved
	server, err = s.sealMCP(server, sealed)
	if err != nil {
		return domain.MCPServer{}, err
	}
	if !probe || s.mcpGateway == nil {
		return server, nil
	}
	catalog, err := s.mcpGateway.Broker().Probe(ctx, server)
	if err != nil {
		return domain.MCPServer{}, fmt.Errorf("%w: probe MCP server: %v", domain.ErrInvalid, err)
	}
	server.Catalog = catalog
	server.CatalogProbedAt = s.clock.Now().UTC()
	if server.ToolPolicies == nil {
		server.ToolPolicies = map[string]domain.MCPToolPolicy{}
	}
	for _, tool := range catalog.Tools {
		if _, ok := server.ToolPolicies[tool.Name]; !ok {
			server.ToolPolicies[tool.Name] = domain.MCPToolAsk
		}
	}
	return server, nil
}

func (s *Service) sealMCP(server domain.MCPServer, payload secrets.MCPSecrets) (domain.MCPServer, error) {
	nonce, cipher, filesNonce, filesCipher, version, err := s.secretKey.SealMCP(server, payload)
	if err != nil {
		return domain.MCPServer{}, err
	}
	server.EnvelopeVersion = version
	server.KEKID = ""
	server.KEKVersion = 0
	server.EnvNonce, server.EnvCiphertext = nonce, cipher
	server.FilesNonce, server.FilesCiphertext = filesNonce, filesCipher
	if version != 0 {
		server.KEKID = s.secretKey.ID
		server.KEKVersion = s.secretKey.Version
	}
	return server, nil
}

// ListMCPServers returns the caller's servers without secret values.
func (s *Service) ListMCPServers(ctx context.Context) ([]MCPServerView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	owner, err := ownerOf(ctx)
	if err != nil {
		return nil, err
	}
	var servers []domain.MCPServer
	var bindings []domain.ProjectMCPServer
	err = s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		servers, err = reader.ListMCPServers(ctx, owner)
		if err != nil {
			return err
		}
		bindings, err = reader.ListOwnerProjectMCPServers(ctx, owner)
		return err
	})
	if err != nil {
		return nil, err
	}
	views := make([]MCPServerView, 0, len(servers))
	for _, server := range servers {
		view, err := s.mcpView(ctx, server)
		if err != nil {
			return nil, err
		}
		for _, binding := range bindings {
			if binding.MCPServerID == server.ID {
				view.Projects = append(view.Projects, binding.ProjectID)
			}
		}
		views = append(views, view)
	}
	return views, nil
}

// GetMCPServer returns one server by id.
func (s *Service) GetMCPServer(ctx context.Context, id domain.MCPServerID) (MCPServerView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return MCPServerView{}, err
	}
	if _, err := ownerOf(ctx); err != nil {
		return MCPServerView{}, err
	}
	var server domain.MCPServer
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		server, err = reader.GetMCPServer(ctx, id)
		return err
	})
	if err != nil {
		return MCPServerView{}, err
	}
	return s.mcpView(ctx, server)
}

func (s *Service) mcpView(ctx context.Context, server domain.MCPServer) (MCPServerView, error) {
	view := MCPServerView{Server: server, Status: domain.MCPStatusSleeping}
	view.Server.EnvCiphertext = nil
	view.Server.EnvNonce = nil
	view.Server.FilesCiphertext = nil
	view.Server.FilesNonce = nil
	view.Server.OAuthCiphertext = nil
	view.Server.OAuthNonce = nil
	if s.secretKey != nil && (len(server.EnvCiphertext) > 0 || len(server.FilesCiphertext) > 0) {
		opened, err := s.secretKey.OpenMCP(server)
		if err != nil {
			return MCPServerView{}, err
		}
		defer secrets.ZeroMCPSecrets(opened)
		for key := range opened.Env {
			view.EnvKeys = append(view.EnvKeys, key)
		}
		for path := range opened.Files {
			view.FilePaths = append(view.FilePaths, path)
		}
		sort.Strings(view.EnvKeys)
		sort.Strings(view.FilePaths)
	}
	if s.mcpGateway != nil {
		view.Status, view.ExpiresAt = s.mcpGateway.Broker().Runtime(server.OwnerUserID, server.ID)
	}
	return view, nil
}

// UpdateMCPServer replaces image, command, secrets, or tool policies.
// Image resolution and catalog probes run before the write transaction so
// a registry pull does not hold SQLite's writer lock.
func (s *Service) UpdateMCPServer(ctx context.Context, id domain.MCPServerID, input MCPServerInput) (MCPServerView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return MCPServerView{}, err
	}
	owner, err := ownerOf(ctx)
	if err != nil {
		return MCPServerView{}, err
	}
	if s.secretKey == nil {
		return MCPServerView{}, domain.ErrUnsupported
	}
	defer secrets.ZeroMCPSecrets(secrets.MCPSecrets{Files: input.Files})
	var current domain.MCPServer
	err = s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		current, err = reader.GetMCPServer(ctx, id)
		return err
	})
	if err != nil {
		return MCPServerView{}, err
	}
	if current.OwnerUserID != owner {
		return MCPServerView{}, domain.ErrNotFound
	}
	if current.ResourceVersion != input.ExpectedVersion {
		return MCPServerView{}, domain.ErrConflict
	}
	imageChanged := input.Image != "" && input.Image != current.Image
	commandChanged := input.Command != nil && !slices.Equal(input.Command, current.Command)
	argsChanged := input.Args != nil && !slices.Equal(input.Args, current.Args)
	idleChanged := input.IdleTimeout >= 0 && input.IdleTimeout != current.IdleTimeout
	stopWarm := imageChanged || commandChanged || argsChanged || idleChanged || input.ReplaceEnv || input.ReplaceFiles || input.RefreshDigest
	if input.Image != "" {
		current.Image = input.Image
	}
	if input.Command != nil {
		current.Command = input.Command
	}
	if input.Args != nil {
		current.Args = input.Args
	}
	if input.IdleTimeout >= 0 {
		current.IdleTimeout = input.IdleTimeout
	}
	if input.ToolPolicies != nil {
		current.ToolPolicies = input.ToolPolicies
	}
	opened, err := s.secretKey.OpenMCP(current)
	if err != nil {
		return MCPServerView{}, err
	}
	defer secrets.ZeroMCPSecrets(opened)
	if input.ReplaceEnv {
		opened.Env = input.Env
	}
	if input.ReplaceFiles {
		opened.Files = input.Files
	}
	if imageChanged || input.RefreshDigest {
		if s.mcpRuntime == nil {
			return MCPServerView{}, domain.ErrUnsupported
		}
		force := input.RefreshDigest && !domain.ValidPinnedImage(current.Image)
		resolved, err := s.mcpRuntime.ResolveImage(ctx, current.Image, force)
		if err != nil {
			return MCPServerView{}, err
		}
		current.ResolvedImage = resolved
	}
	current, err = s.sealMCP(current, opened)
	if err != nil {
		return MCPServerView{}, err
	}
	if input.Probe || imageChanged || input.RefreshDigest {
		if s.mcpGateway == nil {
			return MCPServerView{}, domain.ErrUnsupported
		}
		catalog, err := s.mcpGateway.Broker().Probe(ctx, current)
		if err != nil {
			return MCPServerView{}, fmt.Errorf("%w: probe MCP server: %v", domain.ErrInvalid, err)
		}
		current.Catalog = catalog
		current.CatalogProbedAt = s.clock.Now().UTC()
	}
	previous := current.ResourceVersion
	current.ResourceVersion++
	current.UpdatedAt = s.clock.Now().UTC()
	if err := current.Validate(); err != nil {
		return MCPServerView{}, err
	}
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		row, err := tx.GetMCPServer(ctx, id)
		if err != nil {
			return err
		}
		if row.OwnerUserID != owner {
			return domain.ErrNotFound
		}
		if row.ResourceVersion != previous {
			return domain.ErrConflict
		}
		if err := tx.UpdateMCPServer(ctx, current, previous); err != nil {
			return err
		}
		return s.audit(ctx, tx, domain.AuditMCPServerUpdate, "mcp_server", string(id))
	})
	if err != nil {
		return MCPServerView{}, err
	}
	if stopWarm && s.mcpGateway != nil {
		s.mcpGateway.Broker().StopServer(owner, id)
	}
	return s.mcpView(ctx, current)
}

// ProbeMCPServer refreshes the cached catalog and, when refreshDigest is set, the pinned image.
func (s *Service) ProbeMCPServer(ctx context.Context, id domain.MCPServerID, refreshDigest bool, expected domain.ResourceVersion) (MCPServerView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return MCPServerView{}, err
	}
	return s.UpdateMCPServer(ctx, id, MCPServerInput{
		Probe: true, RefreshDigest: refreshDigest, ExpectedVersion: expected, IdleTimeout: -1,
	})
}

// DeleteMCPServer removes a server, its pins, and any warm container.
func (s *Service) DeleteMCPServer(ctx context.Context, id domain.MCPServerID, expected domain.ResourceVersion) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	owner, err := ownerOf(ctx)
	if err != nil {
		return err
	}
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		server, err := tx.GetMCPServer(ctx, id)
		if err != nil {
			return err
		}
		if server.OwnerUserID != owner || server.ResourceVersion != expected {
			if server.OwnerUserID != owner {
				return domain.ErrNotFound
			}
			return domain.ErrConflict
		}
		if err := tx.DeleteMCPServer(ctx, id, expected); err != nil {
			return err
		}
		return s.audit(ctx, tx, domain.AuditMCPServerDelete, "mcp_server", string(id))
	})
	if err == nil && s.mcpGateway != nil {
		s.mcpGateway.Broker().StopServer(owner, id)
	}
	return err
}

// StopMCPServer stops one warm server. StopAll stops every server the caller owns.
func (s *Service) StopMCPServer(ctx context.Context, id domain.MCPServerID) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	owner, err := ownerOf(ctx)
	if err != nil {
		return err
	}
	if _, err := s.GetMCPServer(ctx, id); err != nil {
		return err
	}
	if s.mcpGateway != nil {
		s.mcpGateway.Broker().StopServer(owner, id)
	}
	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		return s.audit(ctx, tx, domain.AuditMCPServerStop, "mcp_server", string(id))
	})
}

// StopAllMCPServers stops every warm container the caller owns.
func (s *Service) StopAllMCPServers(ctx context.Context) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	owner, err := ownerOf(ctx)
	if err != nil {
		return err
	}
	views, err := s.ListMCPServers(ctx)
	if err != nil {
		return err
	}
	if s.mcpGateway != nil {
		for _, view := range views {
			s.mcpGateway.Broker().StopServer(owner, view.Server.ID)
		}
	}
	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		return s.audit(ctx, tx, domain.AuditMCPServerStop, "mcp_server", string(owner))
	})
}

// SetProjectMCPServers replaces the Project's authorized servers.
func (s *Service) SetProjectMCPServers(ctx context.Context, projectID domain.ProjectID, servers []domain.ProjectMCPServer) error {
	if err := requirePrincipal(ctx); err != nil {
		return err
	}
	owner, err := ownerOf(ctx)
	if err != nil {
		return err
	}
	now := s.clock.Now().UTC()
	return s.store.Transact(ctx, func(tx ports.Transaction) error {
		project, err := tx.GetProject(ctx, projectID)
		if err != nil {
			return err
		}
		if project.OwnerUserID != owner {
			return domain.ErrNotFound
		}
		for i := range servers {
			server, err := tx.GetMCPServer(ctx, servers[i].MCPServerID)
			if err != nil {
				return err
			}
			if server.OwnerUserID != owner {
				return domain.ErrNotFound
			}
			servers[i].ProjectID = projectID
			servers[i].CreatedAt = now
		}
		if err := tx.ReplaceProjectMCPServers(ctx, projectID, servers); err != nil {
			return err
		}
		return s.audit(ctx, tx, domain.AuditProjectMCPGrant, "project", string(projectID))
	})
}

// ListProjectMCPServers returns the Project's authorizations.
func (s *Service) ListProjectMCPServers(ctx context.Context, projectID domain.ProjectID) ([]domain.ProjectMCPServer, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	if _, err := ownerOf(ctx); err != nil {
		return nil, err
	}
	var items []domain.ProjectMCPServer
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		items, err = reader.ListProjectMCPServers(ctx, projectID)
		return err
	})
	return items, err
}

type mcpSelectionKey struct{}

// ContextWithMCPServers limits the servers pinned by the next Capsule create
// in ctx. Nil is not used; pass an empty slice to pin none.
func ContextWithMCPServers(ctx context.Context, ids []domain.MCPServerID) context.Context {
	return context.WithValue(ctx, mcpSelectionKey{}, &ids)
}

func mcpSelectionFrom(ctx context.Context) *[]domain.MCPServerID {
	ids, _ := ctx.Value(mcpSelectionKey{}).(*[]domain.MCPServerID)
	return ids
}

func (s *Service) pinCapsuleMCP(ctx context.Context, tx ports.Transaction, capsule domain.Capsule, requested *[]domain.MCPServerID) error {
	bindings, err := tx.ListProjectMCPServers(ctx, capsule.ProjectID)
	if err != nil {
		return err
	}
	allowed := map[domain.MCPServerID]domain.MCPServer{}
	for _, binding := range bindings {
		server, err := tx.GetMCPServer(ctx, binding.MCPServerID)
		if err != nil {
			return err
		}
		allowed[server.ID] = server
	}
	var chosen []domain.MCPServer
	if requested == nil {
		for _, server := range allowed {
			chosen = append(chosen, server)
		}
	} else {
		seen := map[domain.MCPServerID]bool{}
		for _, id := range *requested {
			server, ok := allowed[id]
			if !ok || seen[id] {
				return fmt.Errorf("%w: MCP server is not authorized for this Project", domain.ErrInvalid)
			}
			seen[id] = true
			chosen = append(chosen, server)
		}
	}
	sort.Slice(chosen, func(i, j int) bool { return chosen[i].Name < chosen[j].Name })
	pins := make([]domain.CapsuleMCPServer, 0, len(chosen))
	now := s.clock.Now().UTC()
	for _, server := range chosen {
		pins = append(pins, domain.CapsuleMCPServer{
			CapsuleID: capsule.ID, MCPServerID: server.ID, ServerName: server.Name, CreatedAt: now,
		})
	}
	return tx.InsertCapsuleMCPServers(ctx, pins)
}

// CapsuleStationMCP is the pinned Station MCP summary for a Capsule page.
func (s *Service) CapsuleStationMCP(ctx context.Context, id domain.CapsuleID) ([]StationMCPStatus, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	var pins []domain.CapsuleMCPServer
	var owner domain.UserID
	err := s.store.View(ctx, func(reader ports.Reader) error {
		capsule, err := reader.GetCapsule(ctx, id)
		if err != nil {
			return err
		}
		owner = capsule.OwnerUserID
		pins, err = reader.ListCapsuleMCPServers(ctx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]StationMCPStatus, 0, len(pins))
	for _, pin := range pins {
		status := domain.MCPStatusSleeping
		if s.mcpGateway != nil {
			status, _ = s.mcpGateway.Broker().Runtime(owner, pin.MCPServerID)
		}
		out = append(out, StationMCPStatus{Name: pin.ServerName, Status: string(status)})
	}
	return out, nil
}

// StationMCPStatus is a content-free pinned server summary.
type StationMCPStatus struct {
	Name   string
	Status string
}

func (s *Service) stationMCPDelivery(ctx context.Context, capsule domain.Capsule) (*ports.StationMCPDelivery, error) {
	if s.mcpGateway == nil || s.mcpURL == "" {
		return nil, nil
	}
	var pins []domain.CapsuleMCPServer
	var screenSettings domain.ProjectScreenSettings
	err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		pins, err = reader.ListCapsuleMCPServers(ctx, capsule.ID)
		if err != nil {
			return err
		}
		if s.ScreenAvailable() {
			screenSettings, err = reader.GetProjectScreenSettings(ctx, capsule.ProjectID)
			if err != nil && !errors.Is(err, domain.ErrNotFound) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var allowVirtual []string
	if s.ScreenAvailable() && screenSettings.Enabled {
		allowVirtual = append(allowVirtual, domain.ScreenMCPServerName)
	}
	if len(pins) == 0 && len(allowVirtual) == 0 {
		return nil, nil
	}
	allowed := make([]domain.MCPServerID, 0, len(pins))
	servers := make([]ports.StationMCPServer, 0, len(pins)+len(allowVirtual))
	for _, pin := range pins {
		allowed = append(allowed, pin.MCPServerID)
		servers = append(servers, ports.StationMCPServer{Name: pin.ServerName})
	}
	for _, vname := range allowVirtual {
		servers = append(servers, ports.StationMCPServer{Name: vname})
	}
	token, err := s.mcpGateway.Issue(mcpgateway.Lease{
		OwnerUserID:  capsule.OwnerUserID,
		CapsuleID:    capsule.ID,
		ProjectID:    capsule.ProjectID,
		Allowed:      allowed,
		AllowVirtual: allowVirtual,
	})
	if err != nil {
		return nil, err
	}
	var ca string
	if s.mcpTrust != nil {
		ca, err = s.mcpTrust()
		if err != nil {
			return nil, err
		}
	}
	return &ports.StationMCPDelivery{GatewayURL: s.mcpURL, Lease: token, CA: ca, Servers: servers}, nil
}
