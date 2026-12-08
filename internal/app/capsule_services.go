package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
	"github.com/OrlojHQ/meridian/internal/principal"
	"github.com/OrlojHQ/meridian/internal/secrets"
)

type serviceSelectionKey struct{}

// ContextWithServices limits the companion services pinned by the next Capsule
// create in ctx. Passing an empty slice opts out of all companion services.
func ContextWithServices(ctx context.Context, names []string) context.Context {
	copied := append([]string(nil), names...)
	return context.WithValue(ctx, serviceSelectionKey{}, &copied)
}

func serviceSelectionFrom(ctx context.Context) *[]string {
	names, _ := ctx.Value(serviceSelectionKey{}).(*[]string)
	return names
}

// CapsuleServiceView is the API-safe status of one pinned Capsule companion service.
type CapsuleServiceView struct {
	Service         domain.CapsuleService
	InjectedEnvVars []string
}

func randomServiceToken(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// pinCapsuleServices snapshots a Project's enabled companion services (or the
// caller's requested subset) into capsule_services with fresh ephemeral credentials.
func (s *Service) pinCapsuleServices(
	ctx context.Context,
	tx ports.Transaction,
	capsule domain.Capsule,
	requested *[]string,
) error {
	projectServices, err := tx.ListProjectServices(ctx, capsule.ProjectID)
	if err != nil {
		return err
	}
	if len(projectServices) == 0 {
		if requested != nil && len(*requested) > 0 {
			return fmt.Errorf("%w: requested companion service is not configured on this Project", domain.ErrInvalid)
		}
		return nil
	}

	byName := make(map[string]domain.ProjectService, len(projectServices))
	for _, svc := range projectServices {
		byName[svc.Name] = svc
	}

	var chosen []domain.ProjectService
	if requested == nil {
		for _, svc := range projectServices {
			if svc.Enabled {
				chosen = append(chosen, svc)
			}
		}
	} else {
		seen := make(map[string]bool, len(*requested))
		for _, name := range *requested {
			svc, ok := byName[name]
			if !ok || seen[name] {
				return fmt.Errorf("%w: companion service %q is not configured on this Project", domain.ErrInvalid, name)
			}
			seen[name] = true
			chosen = append(chosen, svc)
		}
	}
	if len(chosen) == 0 {
		return nil
	}
	sort.Slice(chosen, func(i, j int) bool { return chosen[i].Name < chosen[j].Name })

	now := s.clock.Now().UTC()
	pins := make([]domain.CapsuleService, 0, len(chosen))
	for _, svc := range chosen {
		pin := domain.CapsuleService{
			CapsuleID:     capsule.ID,
			Name:          svc.Name,
			Preset:        svc.Preset,
			ResolvedImage: svc.ResolvedImage,
			Port:          svc.Port,
			MemoryMB:      svc.MemoryMB,
			Env:           copyStringMap(svc.Env),
			CapsuleEnv:    copyStringMap(svc.CapsuleEnv),
			TmpfsPaths:    append([]string(nil), svc.TmpfsPaths...),
			InitSQL:       svc.InitSQL,
			State:         domain.CapsuleServiceStarting,
			CreatedAt:     now,
			UpdatedAt:     now,
		}

		// Re-seal custom secret env vars under the Capsule's own AAD. Without
		// the installation key they cannot be opened, so the pin fails closed
		// instead of booting the service without its secrets.
		if len(svc.EnvCiphertext) > 0 {
			if s.secretKey == nil {
				return fmt.Errorf("%w: installation credential key is unavailable to open service %q secrets", domain.ErrKeyMismatch, svc.Name)
			}
			opened, err := s.secretKey.OpenProjectServiceEnv(svc)
			if err != nil {
				return fmt.Errorf("open project service secrets: %w", err)
			}
			nonce, cipher, ver, err := s.secretKey.SealCapsuleServiceEnv(capsule.ID, svc.Name, "custom-env", opened)
			clear(opened)
			if err != nil {
				return err
			}
			pin.EnvelopeVersion = ver
			pin.KEKID = s.secretKey.ID
			pin.KEKVersion = s.secretKey.Version
			pin.EnvNonce = nonce
			pin.EnvCiphertext = cipher
		}

		// Generate per-Capsule ephemeral credentials for stateful presets.
		creds, err := generatePresetCredentials(svc.Preset)
		if err != nil {
			return err
		}
		if len(creds) > 0 {
			// Ephemeral credentials are only ever stored sealed. A Station
			// without an installation key cannot run credentialed presets.
			if s.secretKey == nil {
				return fmt.Errorf("%w: installation credential key is unavailable to seal service %q credentials", domain.ErrUnsupported, svc.Name)
			}
			nonce, cipher, ver, err := s.secretKey.SealCapsuleServiceEnv(capsule.ID, svc.Name, "ephemeral-creds", creds)
			clear(creds)
			if err != nil {
				return err
			}
			pin.CredEnvelopeVersion = ver
			pin.CredKEKID = s.secretKey.ID
			pin.CredKEKVersion = s.secretKey.Version
			pin.CredNonce = nonce
			pin.CredCiphertext = cipher
		}

		pins = append(pins, pin)
	}
	return tx.InsertCapsuleServices(ctx, pins)
}

// matchServiceSelectionReplay refuses an idempotent replay whose explicit
// companion service selection differs from what the first request pinned.
// A request without a selection took the Project defaults, which may have
// changed since, so it matches any pin.
func matchServiceSelectionReplay(
	ctx context.Context,
	reader ports.Reader,
	capsuleID domain.CapsuleID,
	requested *[]string,
) error {
	if requested == nil {
		return nil
	}
	pins, err := reader.ListCapsuleServices(ctx, capsuleID)
	if err != nil {
		return err
	}
	pinned := make([]string, 0, len(pins))
	for _, pin := range pins {
		pinned = append(pinned, pin.Name)
	}
	wanted := append([]string(nil), (*requested)...)
	sort.Strings(pinned)
	sort.Strings(wanted)
	if len(pinned) != len(wanted) {
		return fmt.Errorf("%w: Idempotency-Key was used with a different request", domain.ErrConflict)
	}
	for i := range pinned {
		if pinned[i] != wanted[i] {
			return fmt.Errorf("%w: Idempotency-Key was used with a different request", domain.ErrConflict)
		}
	}
	return nil
}

// pinDescendantServices pins companion services onto a Fork or Rewind
// descendant. A descendant of a Capsule keeps that Capsule's selection, less
// any service the Project no longer declares; one with no source Capsule
// takes the Project's enabled services. Credentials are always fresh.
func (s *Service) pinDescendantServices(
	ctx context.Context,
	tx ports.Transaction,
	capsule domain.Capsule,
	source domain.CapsuleID,
) error {
	if source == "" {
		return s.pinCapsuleServices(ctx, tx, capsule, nil)
	}
	sourcePins, err := tx.ListCapsuleServices(ctx, source)
	if err != nil {
		return err
	}
	declared, err := tx.ListProjectServices(ctx, capsule.ProjectID)
	if err != nil {
		return err
	}
	present := make(map[string]bool, len(declared))
	for _, svc := range declared {
		present[svc.Name] = true
	}
	names := make([]string, 0, len(sourcePins))
	for _, pin := range sourcePins {
		if present[pin.Name] {
			names = append(names, pin.Name)
		}
	}
	return s.pinCapsuleServices(ctx, tx, capsule, &names)
}

func generatePresetCredentials(preset domain.ServicePreset) (map[string]string, error) {
	switch preset {
	case domain.ServicePresetPostgres:
		pw, err := randomServiceToken(24)
		if err != nil {
			return nil, err
		}
		return map[string]string{"PGPASSWORD": pw}, nil
	case domain.ServicePresetMinIO:
		access, err := randomServiceToken(12)
		if err != nil {
			return nil, err
		}
		secret, err := randomServiceToken(24)
		if err != nil {
			return nil, err
		}
		return map[string]string{
			"AWS_ACCESS_KEY_ID":     "mrd" + access,
			"AWS_SECRET_ACCESS_KEY": secret,
		}, nil
	default:
		return nil, nil
	}
}

// buildCapsuleServiceLaunches converts pinned CapsuleService rows into provider
// launch specs, the merged Capsule environment map, and excluded preview ports.
func buildCapsuleServiceLaunches(
	pins []domain.CapsuleService,
	secretKey *secrets.InstallationKey,
) ([]ports.CapsuleServiceLaunch, map[string]string, []uint16, error) {
	if len(pins) == 0 {
		return nil, nil, nil, nil
	}
	sorted := append([]domain.CapsuleService(nil), pins...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	launches := make([]ports.CapsuleServiceLaunch, 0, len(sorted))
	mergedCapsuleEnv := make(map[string]string)
	excludedPorts := make([]uint16, 0, len(sorted))
	presets := make(map[string]domain.ServicePreset, len(sorted))
	for _, pin := range sorted {
		presets[pin.Name] = pin.Preset
	}
	firstOfPreset := domain.FirstOfPreset(presets)

	for _, pin := range sorted {
		// A sealed envelope that cannot be opened fails the launch: a service
		// must never boot with an empty password or without its secrets.
		if (len(pin.EnvCiphertext) > 0 || len(pin.CredCiphertext) > 0) && secretKey == nil {
			return nil, nil, nil, fmt.Errorf("%w: installation credential key is unavailable to open service %q secrets", domain.ErrKeyMismatch, pin.Name)
		}
		containerEnv := copyStringMap(pin.Env)
		if len(pin.EnvCiphertext) > 0 {
			opened, err := secretKey.OpenCapsuleServiceEnv(
				pin.CapsuleID, pin.Name, "custom-env",
				pin.EnvelopeVersion, pin.KEKID, pin.KEKVersion,
				pin.EnvNonce, pin.EnvCiphertext,
			)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("open capsule service custom secrets: %w", err)
			}
			for k, v := range opened {
				containerEnv[k] = v
			}
		}

		var creds map[string]string
		if len(pin.CredCiphertext) > 0 {
			var err error
			creds, err = secretKey.OpenCapsuleServiceEnv(
				pin.CapsuleID, pin.Name, "ephemeral-creds",
				pin.CredEnvelopeVersion, pin.CredKEKID, pin.CredKEKVersion,
				pin.CredNonce, pin.CredCiphertext,
			)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("open capsule service credentials: %w", err)
			}
		}
		if (pin.Preset == domain.ServicePresetPostgres && creds["PGPASSWORD"] == "") ||
			(pin.Preset == domain.ServicePresetMinIO && (creds["AWS_ACCESS_KEY_ID"] == "" || creds["AWS_SECRET_ACCESS_KEY"] == "")) {
			return nil, nil, nil, fmt.Errorf("%w: service %q has no sealed credentials", domain.ErrInvalid, pin.Name)
		}

		switch pin.Preset {
		case domain.ServicePresetPostgres:
			containerEnv["POSTGRES_USER"] = domain.DefaultPostgresUser
			containerEnv["POSTGRES_DB"] = domain.DefaultPostgresServiceDB
			if pw := creds["PGPASSWORD"]; pw != "" {
				containerEnv["POSTGRES_PASSWORD"] = pw
			}
		case domain.ServicePresetMinIO:
			// The console listens on a random port in the Capsule network
			// namespace. Preview discovery would publish it, so leave it off.
			containerEnv["MINIO_BROWSER"] = "off"
			if ak := creds["AWS_ACCESS_KEY_ID"]; ak != "" {
				containerEnv["MINIO_ROOT_USER"] = ak
			}
			if sk := creds["AWS_SECRET_ACCESS_KEY"]; sk != "" {
				containerEnv["MINIO_ROOT_PASSWORD"] = sk
			}
		}

		capEnv := domain.ComputeServiceCapsuleEnv(pin.Preset, pin.Name, pin.Port, creds, pin.CapsuleEnv, firstOfPreset[pin.Name])
		for k, v := range capEnv {
			mergedCapsuleEnv[k] = v
		}
		excludedPorts = append(excludedPorts, pin.Port)
		launches = append(launches, ports.CapsuleServiceLaunch{
			Name:       pin.Name,
			Preset:     pin.Preset,
			Image:      pin.ResolvedImage,
			Port:       pin.Port,
			MemoryMB:   pin.MemoryMB,
			Env:        containerEnv,
			TmpfsPaths: append([]string(nil), pin.TmpfsPaths...),
			InitSQL:    pin.InitSQL,
		})
	}
	sort.Slice(excludedPorts, func(i, j int) bool { return excludedPorts[i] < excludedPorts[j] })
	return launches, mergedCapsuleEnv, excludedPorts, nil
}

// ListCapsuleServices returns the pinned companion services and live states for capsuleID.
func (s *Service) ListCapsuleServices(ctx context.Context, capsuleID domain.CapsuleID) ([]CapsuleServiceView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return nil, err
	}
	var pins []domain.CapsuleService
	err := s.store.View(ctx, func(reader ports.Reader) error {
		if _, err := reader.GetCapsule(ctx, capsuleID); err != nil {
			return err
		}
		var err error
		pins, err = reader.ListCapsuleServices(ctx, capsuleID)
		return err
	})
	if err != nil {
		return nil, err
	}
	first := capsuleServicesFirstOfPreset(pins)
	views := make([]CapsuleServiceView, 0, len(pins))
	for _, pin := range pins {
		views = append(views, capsuleServiceView(pin, first[pin.Name]))
	}
	return views, nil
}

func capsuleServiceView(pin domain.CapsuleService, firstOfPreset bool) CapsuleServiceView {
	return CapsuleServiceView{
		Service:         pin,
		InjectedEnvVars: domain.ServiceInjectedEnvNames(pin.Preset, pin.Name, pin.CapsuleEnv, firstOfPreset),
	}
}

func capsuleServicesFirstOfPreset(pins []domain.CapsuleService) map[string]bool {
	presets := make(map[string]domain.ServicePreset, len(pins))
	for _, pin := range pins {
		presets[pin.Name] = pin.Preset
	}
	return domain.FirstOfPreset(presets)
}

// maintenanceServiceReset holds a Capsule while one companion service is
// recreated, so Pause, Delete, Seal, and other maintenance wait for it.
const maintenanceServiceReset = "service_reset"

// ResetCapsuleService recreates one companion service container fresh on a Ready Capsule.
func (s *Service) ResetCapsuleService(ctx context.Context, capsuleID domain.CapsuleID, name string) (CapsuleServiceView, error) {
	if err := requirePrincipal(ctx); err != nil {
		return CapsuleServiceView{}, err
	}
	if !domain.ValidServiceName(name) {
		return CapsuleServiceView{}, fmt.Errorf("%w: invalid service name", domain.ErrInvalid)
	}
	if s.serviceRuntime == nil {
		return CapsuleServiceView{}, fmt.Errorf("%w: companion service runtime is unavailable", domain.ErrUnsupported)
	}

	var capsule domain.Capsule
	var pins []domain.CapsuleService
	if err := s.store.Transact(ctx, func(tx ports.Transaction) error {
		var err error
		capsule, err = tx.GetCapsule(ctx, capsuleID)
		if err != nil {
			return err
		}
		if capsule.State != domain.CapsuleReady || capsule.DesiredState != domain.IntentReady ||
			capsule.ProviderResourceID == "" {
			return fmt.Errorf("%w: Capsule must be Ready to reset a companion service", domain.ErrConflict)
		}
		if capsule.Maintenance != "" {
			return fmt.Errorf("%w: Capsule maintenance is active", domain.ErrConflict)
		}
		pins, err = tx.ListCapsuleServices(ctx, capsuleID)
		if err != nil {
			return err
		}
		found := false
		for _, pin := range pins {
			if pin.Name == name {
				found = true
				break
			}
		}
		if !found {
			return domain.ErrNotFound
		}
		version := capsule.ResourceVersion
		capsule.Maintenance = maintenanceServiceReset
		capsule.UpdatedAt = s.clock.Now().UTC()
		capsule.ResourceVersion++
		return tx.UpdateCapsule(ctx, capsule, version)
	}); err != nil {
		return CapsuleServiceView{}, err
	}
	defer func() {
		_ = s.clearMaintenance(context.WithoutCancel(ctx), capsuleID, maintenanceServiceReset)
	}()

	launches, capsuleEnv, excludedPorts, err := buildCapsuleServiceLaunches(pins, s.secretKey)
	if err != nil {
		return CapsuleServiceView{}, err
	}
	var target ports.CapsuleServiceLaunch
	for _, item := range launches {
		if item.Name == name {
			target = item
			break
		}
	}

	result, resetErr := s.serviceRuntime.ResetCapsuleService(ctx, capsuleID, capsule.ProviderResourceID, target, capsuleEnv, excludedPorts)
	if resetErr != nil && errors.Is(resetErr, domain.ErrUnsupported) {
		// The provider did not touch the service (Kubernetes sidecars), so
		// its recorded state, ready or failed, stands as it was.
		return CapsuleServiceView{}, resetErr
	}
	state := result.State
	failureMsg := result.FailureMessage
	if resetErr != nil {
		if !state.Valid() || state == domain.CapsuleServiceReady {
			state = domain.CapsuleServiceFailed
		}
		if failureMsg == "" {
			failureMsg = domain.BoundServiceFailure(resetErr.Error())
		}
	} else if !state.Valid() {
		state = domain.CapsuleServiceReady
	}

	var updated domain.CapsuleService
	var all []domain.CapsuleService
	// The reset already happened. A client cancel must not drop the state
	// update or the audit record that records it.
	recordCtx := context.WithoutCancel(ctx)
	err = s.store.Transact(recordCtx, func(tx ports.Transaction) error {
		if err := tx.UpdateCapsuleServiceState(recordCtx, capsuleID, name, state, failureMsg, s.clock.Now().UTC()); err != nil {
			return err
		}
		result := domain.AuditAllowed
		if resetErr != nil {
			result = domain.AuditFailed
		}
		record, ok := auditRecordFor(recordCtx, s.clock.Now(), domain.AuditCapsuleServiceReset, "capsule_service", string(capsuleID)+"/"+name, result)
		if !ok {
			return principal.ErrMissing
		}
		if err := tx.AppendAuditRecord(recordCtx, record); err != nil {
			return err
		}
		var err error
		if updated, err = tx.GetCapsuleService(recordCtx, capsuleID, name); err != nil {
			return err
		}
		all, err = tx.ListCapsuleServices(recordCtx, capsuleID)
		return err
	})
	if err != nil {
		return CapsuleServiceView{}, err
	}
	view := capsuleServiceView(updated, capsuleServicesFirstOfPreset(all)[name])
	if resetErr != nil {
		return view, fmt.Errorf("%w: companion service %s failed to reset: %s", domain.ErrConflict, name, failureMsg)
	}
	return view, nil
}

func loadCapsuleServiceLaunches(
	ctx context.Context,
	store ports.Store,
	secretKey *secrets.InstallationKey,
	capsuleID domain.CapsuleID,
) ([]ports.CapsuleServiceLaunch, map[string]string, []uint16, error) {
	var pins []domain.CapsuleService
	if err := store.View(ctx, func(reader ports.Reader) error {
		var err error
		pins, err = reader.ListCapsuleServices(ctx, capsuleID)
		return err
	}); err != nil {
		return nil, nil, nil, err
	}
	if len(pins) == 0 {
		return nil, nil, nil, nil
	}
	return buildCapsuleServiceLaunches(pins, secretKey)
}

func (r *Reconciler) loadCapsuleServiceLaunches(
	ctx context.Context,
	capsuleID domain.CapsuleID,
) ([]ports.CapsuleServiceLaunch, map[string]string, []uint16, error) {
	return loadCapsuleServiceLaunches(ctx, r.store, r.secretKey, capsuleID)
}

// capsuleServicesNeedStart reports whether any pinned companion service of
// capsuleID is not Ready. A Resume that brought the runtime back but failed
// to start its services leaves them so, and the retry must start them again
// even though the provider no longer reports the runtime paused.
func (r *Reconciler) capsuleServicesNeedStart(ctx context.Context, capsuleID domain.CapsuleID) (bool, error) {
	if r.serviceRuntime == nil {
		return false, nil
	}
	var pins []domain.CapsuleService
	if err := r.store.View(ctx, func(reader ports.Reader) error {
		var err error
		pins, err = reader.ListCapsuleServices(ctx, capsuleID)
		return err
	}); err != nil {
		return false, err
	}
	for _, pin := range pins {
		if pin.State != domain.CapsuleServiceReady {
			return true, nil
		}
	}
	return false, nil
}

func (r *Reconciler) startCapsuleServicesOnResume(ctx context.Context, capsuleID domain.CapsuleID, resourceID string) error {
	return startCapsuleServices(ctx, r.serviceRuntime, r.store, r.clock, r.secretKey, capsuleID, resourceID)
}

// restoreCapsuleServicesAfterUpgrade hands a replaced capsuled its companion
// service environment again: the new process starts with none, and the
// services network must reach it (ADR 0064, ADR 0077). Running companion
// containers are reused. A failure marks the services failed; the upgrade
// itself stands.
func (s *Service) restoreCapsuleServicesAfterUpgrade(ctx context.Context, capsuleID domain.CapsuleID, resourceID string) {
	_ = startCapsuleServices(ctx, s.serviceRuntime, s.store, s.clock, s.secretKey, capsuleID, resourceID)
}

// startCapsuleServices starts or re-attaches a Capsule's pinned companion
// services, pushes their environment to capsuled, and records the outcome.
func startCapsuleServices(
	ctx context.Context,
	runtime ports.ServiceRuntime,
	store ports.Store,
	clock ports.Clock,
	secretKey *secrets.InstallationKey,
	capsuleID domain.CapsuleID,
	resourceID string,
) error {
	if runtime == nil {
		return nil
	}
	launches, svcEnv, _, err := loadCapsuleServiceLaunches(ctx, store, secretKey, capsuleID)
	if err != nil {
		markCapsuleServices(ctx, store, clock, capsuleID, domain.CapsuleServiceFailed, err.Error())
		return err
	}
	if len(launches) == 0 {
		return nil
	}
	markCapsuleServices(ctx, store, clock, capsuleID, domain.CapsuleServiceStarting, "")
	results, startErr := runtime.StartCapsuleServices(ctx, capsuleID, resourceID, launches, svcEnv)
	if len(results) > 0 {
		now := clock.Now().UTC()
		_ = store.Transact(ctx, func(tx ports.Transaction) error {
			for _, res := range results {
				state := res.State
				if startErr != nil && state != domain.CapsuleServiceReady {
					state = domain.CapsuleServiceFailed
				}
				if state.Valid() {
					_ = tx.UpdateCapsuleServiceState(ctx, capsuleID, res.Name, state, domain.BoundServiceFailure(res.FailureMessage), now)
				}
			}
			return nil
		})
	} else if startErr != nil {
		markCapsuleServices(ctx, store, clock, capsuleID, domain.CapsuleServiceFailed, startErr.Error())
	} else {
		markCapsuleServices(ctx, store, clock, capsuleID, domain.CapsuleServiceReady, "")
	}
	if startErr == nil {
		for _, res := range results {
			if res.State != domain.CapsuleServiceReady {
				return fmt.Errorf("companion service %s is %s", res.Name, res.State)
			}
		}
	}
	return startErr
}

// stopCapsuleServices removes a Capsule's companion services and records them
// stopped. It returns the runtime's error so the caller can retry.
func stopCapsuleServices(
	ctx context.Context,
	runtime ports.ServiceRuntime,
	store ports.Store,
	clock ports.Clock,
	capsuleID domain.CapsuleID,
	resourceID string,
) error {
	if runtime != nil && resourceID != "" {
		if err := runtime.StopCapsuleServices(ctx, capsuleID, resourceID); err != nil {
			return err
		}
	}
	markCapsuleServices(ctx, store, clock, capsuleID, domain.CapsuleServiceStopped, "")
	return nil
}

func (r *Reconciler) markAllCapsuleServices(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	state domain.CapsuleServiceState,
	failure string,
) {
	markCapsuleServices(ctx, r.store, r.clock, capsuleID, state, failure)
}

func markCapsuleServices(
	ctx context.Context,
	store ports.Store,
	clock ports.Clock,
	capsuleID domain.CapsuleID,
	state domain.CapsuleServiceState,
	failure string,
) {
	var pins []domain.CapsuleService
	if err := store.View(ctx, func(reader ports.Reader) error {
		var err error
		pins, err = reader.ListCapsuleServices(ctx, capsuleID)
		return err
	}); err != nil || len(pins) == 0 {
		return
	}
	failure = domain.BoundServiceFailure(failure)
	now := clock.Now().UTC()
	_ = store.Transact(ctx, func(tx ports.Transaction) error {
		for _, pin := range pins {
			_ = tx.UpdateCapsuleServiceState(ctx, capsuleID, pin.Name, state, failure, now)
		}
		return nil
	})
}
