package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"

	"github.com/OrlojHQ/meridian/internal/domain"
	"github.com/OrlojHQ/meridian/internal/ports"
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

		// Re-seal custom secret env vars under the Capsule's own AAD.
		if len(svc.EnvCiphertext) > 0 && s.secretKey != nil {
			opened, err := s.secretKey.OpenProjectServiceEnv(svc)
			if err != nil {
				return fmt.Errorf("open project service secrets: %w", err)
			}
			nonce, cipher, ver, err := s.secretKey.SealCapsuleServiceEnv(capsule.ID, svc.Name, "custom-env", opened)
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
			if s.secretKey != nil {
				nonce, cipher, ver, err := s.secretKey.SealCapsuleServiceEnv(capsule.ID, svc.Name, "ephemeral-creds", creds)
				if err != nil {
					return err
				}
				pin.CredEnvelopeVersion = ver
				pin.CredKEKID = s.secretKey.ID
				pin.CredKEKVersion = s.secretKey.Version
				pin.CredNonce = nonce
				pin.CredCiphertext = cipher
			} else {
				// Tests without a credential key keep ephemeral creds in memory only.
				s.cacheMemoryServiceCreds(capsule.ID, svc.Name, creds)
			}
		}

		pins = append(pins, pin)
	}
	return tx.InsertCapsuleServices(ctx, pins)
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

func (s *Service) cacheMemoryServiceCreds(capsuleID domain.CapsuleID, name string, creds map[string]string) {
	s.serviceCredsMu.Lock()
	defer s.serviceCredsMu.Unlock()
	if s.serviceCreds == nil {
		s.serviceCreds = make(map[domain.CapsuleID]map[string]map[string]string)
	}
	if s.serviceCreds[capsuleID] == nil {
		s.serviceCreds[capsuleID] = make(map[string]map[string]string)
	}
	s.serviceCreds[capsuleID][name] = copyStringMap(creds)
}

func (s *Service) memoryServiceCreds(capsuleID domain.CapsuleID, name string) map[string]string {
	s.serviceCredsMu.Lock()
	defer s.serviceCredsMu.Unlock()
	if s.serviceCreds == nil || s.serviceCreds[capsuleID] == nil {
		return nil
	}
	return copyStringMap(s.serviceCreds[capsuleID][name])
}

// buildCapsuleServiceLaunches converts pinned CapsuleService rows into provider
// launch specs, the merged Capsule environment map, and excluded preview ports.
func buildCapsuleServiceLaunches(
	pins []domain.CapsuleService,
	secretKey *secrets.InstallationKey,
	fallbackCreds func(domain.CapsuleID, string) map[string]string,
) ([]ports.CapsuleServiceLaunch, map[string]string, []uint16, error) {
	if len(pins) == 0 {
		return nil, nil, nil, nil
	}
	sorted := append([]domain.CapsuleService(nil), pins...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	launches := make([]ports.CapsuleServiceLaunch, 0, len(sorted))
	mergedCapsuleEnv := make(map[string]string)
	excludedPorts := make([]uint16, 0, len(sorted))
	seenPreset := make(map[domain.ServicePreset]bool)

	for _, pin := range sorted {
		containerEnv := copyStringMap(pin.Env)
		if len(pin.EnvCiphertext) > 0 && secretKey != nil {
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
		if len(pin.CredCiphertext) > 0 && secretKey != nil {
			var err error
			creds, err = secretKey.OpenCapsuleServiceEnv(
				pin.CapsuleID, pin.Name, "ephemeral-creds",
				pin.CredEnvelopeVersion, pin.CredKEKID, pin.CredKEKVersion,
				pin.CredNonce, pin.CredCiphertext,
			)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("open capsule service credentials: %w", err)
			}
		} else if fallbackCreds != nil {
			creds = fallbackCreds(pin.CapsuleID, pin.Name)
		}

		switch pin.Preset {
		case domain.ServicePresetPostgres:
			containerEnv["POSTGRES_USER"] = domain.DefaultPostgresUser
			containerEnv["POSTGRES_DB"] = domain.DefaultPostgresServiceDB
			if pw := creds["PGPASSWORD"]; pw != "" {
				containerEnv["POSTGRES_PASSWORD"] = pw
			}
		case domain.ServicePresetMinIO:
			if ak := creds["AWS_ACCESS_KEY_ID"]; ak != "" {
				containerEnv["MINIO_ROOT_USER"] = ak
			}
			if sk := creds["AWS_SECRET_ACCESS_KEY"]; sk != "" {
				containerEnv["MINIO_ROOT_PASSWORD"] = sk
			}
		}

		isFirst := !seenPreset[pin.Preset]
		seenPreset[pin.Preset] = true
		capEnv := domain.ComputeServiceCapsuleEnv(pin.Preset, pin.Name, pin.Port, creds, pin.CapsuleEnv, isFirst)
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
			CapsuleEnv: capEnv,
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
	views := make([]CapsuleServiceView, 0, len(pins))
	for _, pin := range pins {
		views = append(views, CapsuleServiceView{
			Service:         pin,
			InjectedEnvVars: domain.ServiceInjectedEnvNames(pin.Preset, pin.Name, pin.CapsuleEnv),
		})
	}
	return views, nil
}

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
	if err := s.store.View(ctx, func(reader ports.Reader) error {
		var err error
		capsule, err = reader.GetCapsule(ctx, capsuleID)
		if err != nil {
			return err
		}
		pins, err = reader.ListCapsuleServices(ctx, capsuleID)
		return err
	}); err != nil {
		return CapsuleServiceView{}, err
	}
	if capsule.State != domain.CapsuleReady || capsule.ProviderResourceID == "" {
		return CapsuleServiceView{}, fmt.Errorf("%w: Capsule must be Ready to reset a companion service", domain.ErrConflict)
	}

	launches, capsuleEnv, excludedPorts, err := buildCapsuleServiceLaunches(pins, s.secretKey, s.memoryServiceCreds)
	if err != nil {
		return CapsuleServiceView{}, err
	}
	var target ports.CapsuleServiceLaunch
	found := false
	for _, item := range launches {
		if item.Name == name {
			target = item
			found = true
			break
		}
	}
	if !found {
		return CapsuleServiceView{}, domain.ErrNotFound
	}

	_ = s.store.Transact(ctx, func(tx ports.Transaction) error {
		return tx.UpdateCapsuleServiceState(ctx, capsuleID, name, domain.CapsuleServiceStarting, "", s.clock.Now().UTC())
	})

	result, resetErr := s.serviceRuntime.ResetCapsuleService(ctx, capsuleID, capsule.ProviderResourceID, target, capsuleEnv, excludedPorts)
	state := result.State
	failureMsg := result.FailureMessage
	if resetErr != nil {
		if !state.Valid() {
			state = domain.CapsuleServiceFailed
		}
		if failureMsg == "" {
			failureMsg = domain.BoundServiceFailure(resetErr.Error())
		}
		// Keep previous Ready state if provider cleanly reports unsupported (e.g. Kubernetes guidance).
		if state == domain.CapsuleServiceFailed && isUnsupportedErr(resetErr) {
			_ = s.store.Transact(ctx, func(tx ports.Transaction) error {
				return tx.UpdateCapsuleServiceState(ctx, capsuleID, name, domain.CapsuleServiceReady, "", s.clock.Now().UTC())
			})
			return CapsuleServiceView{}, resetErr
		}
	} else if !state.Valid() {
		state = domain.CapsuleServiceReady
	}

	var updated domain.CapsuleService
	err = s.store.Transact(ctx, func(tx ports.Transaction) error {
		if err := tx.UpdateCapsuleServiceState(ctx, capsuleID, name, state, failureMsg, s.clock.Now().UTC()); err != nil {
			return err
		}
		if err := s.audit(ctx, tx, domain.AuditCapsuleServiceReset, "capsule_service", string(capsuleID)+"/"+name); err != nil {
			return err
		}
		var err error
		updated, err = tx.GetCapsuleService(ctx, capsuleID, name)
		return err
	})
	if err != nil {
		return CapsuleServiceView{}, err
	}
	if resetErr != nil {
		return CapsuleServiceView{
			Service:         updated,
			InjectedEnvVars: domain.ServiceInjectedEnvNames(updated.Preset, updated.Name, updated.CapsuleEnv),
		}, resetErr
	}
	return CapsuleServiceView{
		Service:         updated,
		InjectedEnvVars: domain.ServiceInjectedEnvNames(updated.Preset, updated.Name, updated.CapsuleEnv),
	}, nil
}

func isUnsupportedErr(err error) bool {
	return err != nil && fmt.Sprintf("%v", err) != "" && (err == domain.ErrUnsupported || containsErr(err, domain.ErrUnsupported))
}

func containsErr(err, target error) bool {
	for err != nil {
		if err == target {
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func (r *Reconciler) loadCapsuleServiceLaunches(
	ctx context.Context,
	capsuleID domain.CapsuleID,
) ([]ports.CapsuleServiceLaunch, map[string]string, []uint16, error) {
	var pins []domain.CapsuleService
	if err := r.store.View(ctx, func(reader ports.Reader) error {
		var err error
		pins, err = reader.ListCapsuleServices(ctx, capsuleID)
		return err
	}); err != nil {
		return nil, nil, nil, err
	}
	if len(pins) == 0 {
		return nil, nil, nil, nil
	}
	return buildCapsuleServiceLaunches(pins, r.secretKey, nil)
}

func (r *Reconciler) startCapsuleServicesOnResume(ctx context.Context, capsuleID domain.CapsuleID, resourceID string) error {
	if r.serviceRuntime == nil {
		return nil
	}
	launches, svcEnv, _, err := r.loadCapsuleServiceLaunches(ctx, capsuleID)
	if err != nil || len(launches) == 0 {
		return err
	}
	r.markAllCapsuleServices(ctx, capsuleID, domain.CapsuleServiceStarting, "")
	results, startErr := r.serviceRuntime.StartCapsuleServices(ctx, capsuleID, resourceID, launches, svcEnv)
	if len(results) > 0 {
		now := r.clock.Now().UTC()
		_ = r.store.Transact(ctx, func(tx ports.Transaction) error {
			for _, res := range results {
				if res.State.Valid() {
					_ = tx.UpdateCapsuleServiceState(ctx, capsuleID, res.Name, res.State, res.FailureMessage, now)
				}
			}
			return nil
		})
	} else if startErr != nil {
		r.markAllCapsuleServices(ctx, capsuleID, domain.CapsuleServiceFailed, startErr.Error())
	} else {
		r.markAllCapsuleServices(ctx, capsuleID, domain.CapsuleServiceReady, "")
	}
	return startErr
}

func (r *Reconciler) markAllCapsuleServices(
	ctx context.Context,
	capsuleID domain.CapsuleID,
	state domain.CapsuleServiceState,
	failure string,
) {
	var pins []domain.CapsuleService
	if err := r.store.View(ctx, func(reader ports.Reader) error {
		var err error
		pins, err = reader.ListCapsuleServices(ctx, capsuleID)
		return err
	}); err != nil || len(pins) == 0 {
		return
	}
	now := r.clock.Now().UTC()
	_ = r.store.Transact(ctx, func(tx ports.Transaction) error {
		for _, pin := range pins {
			_ = tx.UpdateCapsuleServiceState(ctx, capsuleID, pin.Name, state, failure, now)
		}
		return nil
	})
}
