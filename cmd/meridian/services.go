package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/OrlojHQ/meridian/pkg/client"
	"github.com/spf13/cobra"
)

func newProjectServicesCommand(config *cliConfig) *cobra.Command {
	services := &cobra.Command{
		Use:   "services",
		Short: "Manage ephemeral companion services for a Project",
	}

	var (
		preset      string
		name        string
		image       string
		port        int
		memoryMB    int
		initSQLFile string
		envPairs    []string
		secretPairs []string
		capEnvPairs []string
		tmpfsPaths  []string
		disabled    bool
	)
	add := &cobra.Command{
		Use:   "add PROJECT_ID",
		Short: "Add a companion service (postgres, redis, minio, or custom) to a Project",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			req := &client.CreateProjectServiceRequest{}
			if preset != "" {
				req.Preset = client.NewOptServicePreset(client.ServicePreset(preset))
			} else if image != "" {
				req.Preset = client.NewOptServicePreset(client.ServicePresetCustom)
			}
			if name != "" {
				req.Name = client.NewOptString(name)
			}
			if image != "" {
				req.Image = client.NewOptString(image)
			}
			if port > 0 {
				req.Port = client.NewOptInt(port)
			}
			if memoryMB > 0 {
				req.MemoryMb = client.NewOptInt(memoryMB)
			}
			if disabled {
				req.Enabled = client.NewOptBool(false)
			}
			if initSQLFile != "" {
				raw, err := os.ReadFile(initSQLFile)
				if err != nil {
					return fmt.Errorf("read init SQL file: %w", err)
				}
				req.InitSql = client.NewOptString(string(raw))
			}
			if len(envPairs) > 0 {
				parsed, err := parseServiceKeyValues(envPairs)
				if err != nil {
					return err
				}
				req.Env = client.NewOptCreateProjectServiceRequestEnv(client.CreateProjectServiceRequestEnv(parsed))
			}
			if len(secretPairs) > 0 {
				parsed, err := parseServiceKeyValues(secretPairs)
				if err != nil {
					return err
				}
				req.SecretEnv = client.NewOptCreateProjectServiceRequestSecretEnv(client.CreateProjectServiceRequestSecretEnv(parsed))
			}
			if len(capEnvPairs) > 0 {
				parsed, err := parseServiceKeyValues(capEnvPairs)
				if err != nil {
					return err
				}
				req.CapsuleEnv = client.NewOptCreateProjectServiceRequestCapsuleEnv(client.CreateProjectServiceRequestCapsuleEnv(parsed))
			}
			if len(tmpfsPaths) > 0 {
				req.TmpfsPaths = tmpfsPaths
			}
			raw, err := api.CreateProjectService(command.Context(), req, client.CreateProjectServiceParams{
				ProjectId: args[0],
			})
			if err != nil {
				return apiCallError(err)
			}
			res, ok := raw.(*client.ProjectService)
			if !ok {
				return fmt.Errorf("unexpected project service response")
			}
			if config.json {
				return writeJSON(config.stdout, res)
			}
			fmt.Fprintf(config.stdout, "Added service %s (%s, port %d, %s) -> %s\n",
				res.Name, res.Preset, res.Port, res.ResolvedImage, strings.Join(res.InjectedEnvVars, ", "))
			return nil
		},
	}
	add.Flags().StringVar(&preset, "preset", "", "service preset: postgres, redis, minio, or custom")
	add.Flags().StringVar(&name, "name", "", "service hostname inside Capsules (default: preset name)")
	add.Flags().StringVar(&image, "image", "", "OCI image reference (auto-pinned to digest)")
	add.Flags().IntVar(&port, "port", 0, "TCP port (1024-65535, excluding 7777 and 7778)")
	add.Flags().IntVar(&memoryMB, "memory-mb", 0, "memory limit in MiB (64-2048)")
	add.Flags().StringVar(&initSQLFile, "init-sql-file", "", "path to optional Postgres init SQL file")
	add.Flags().StringArrayVar(&envPairs, "env", nil, "non-secret container env var KEY=VALUE (repeatable)")
	add.Flags().StringArrayVar(&secretPairs, "secret-env", nil, "sealed container secret env var KEY=VALUE (repeatable)")
	add.Flags().StringArrayVar(&capEnvPairs, "capsule-env", nil, "Capsule env template KEY=VALUE supporting <host> and <port> (repeatable)")
	add.Flags().StringArrayVar(&tmpfsPaths, "tmpfs", nil, "writable tmpfs mount path for custom services (max 2, repeatable)")
	add.Flags().BoolVar(&disabled, "disabled", false, "create the service disabled by default")

	list := &cobra.Command{
		Use:   "list PROJECT_ID",
		Short: "List companion services configured on a Project",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			raw, err := api.ListProjectServices(command.Context(), client.ListProjectServicesParams{
				ProjectId: args[0],
			})
			if err != nil {
				return apiCallError(err)
			}
			page, ok := raw.(*client.ProjectServicePage)
			if !ok {
				return fmt.Errorf("unexpected project service list response")
			}
			if config.json {
				return writeJSON(config.stdout, page)
			}
			if len(page.Items) == 0 {
				fmt.Fprintln(config.stdout, "No companion services configured.")
				return nil
			}
			for _, item := range page.Items {
				status := "enabled"
				if !item.Enabled {
					status = "disabled"
				}
				fmt.Fprintf(config.stdout, "%s\t%s\t%s\t:%d\t%dMi\t%s\t%s\n",
					item.ID, item.Name, item.Preset, item.Port, item.MemoryMb, status, item.ResolvedImage)
			}
			return nil
		},
	}

	rm := &cobra.Command{
		Use:   "rm PROJECT_ID SERVICE_ID",
		Short: "Remove a companion service from a Project",
		Args:  cobra.ExactArgs(2),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			if _, err := api.DeleteProjectService(command.Context(), client.OptDeleteProjectServiceRequest{}, client.DeleteProjectServiceParams{
				ProjectId: args[0],
				ServiceId: args[1],
			}); err != nil {
				return apiCallError(err)
			}
			if config.json {
				out := struct {
					Deleted string `json:"deleted"`
				}{Deleted: args[1]}
				return writeJSON(config.stdout, &out)
			}
			fmt.Fprintf(config.stdout, "Removed service %s\n", args[1])
			return nil
		},
	}

	services.AddCommand(add, list, rm)
	return services
}

func newCapsuleServicesCommand(config *cliConfig) *cobra.Command {
	services := &cobra.Command{
		Use:   "services",
		Short: "Inspect and reset companion services for a Capsule",
	}

	list := &cobra.Command{
		Use:   "list CAPSULE_ID",
		Short: "List companion services pinned to a Capsule",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			raw, err := api.ListCapsuleServices(command.Context(), client.ListCapsuleServicesParams{
				CapsuleId: args[0],
			})
			if err != nil {
				return apiCallError(err)
			}
			page, ok := raw.(*client.CapsuleServicePage)
			if !ok {
				return fmt.Errorf("unexpected capsule service list response")
			}
			if config.json {
				return writeJSON(config.stdout, page)
			}
			if len(page.Items) == 0 {
				fmt.Fprintln(config.stdout, "No companion services attached to this Capsule.")
				return nil
			}
			for _, item := range page.Items {
				fmt.Fprintf(config.stdout, "%s\t%s\t:%d\t%s\t%s\n",
					item.Name, item.Preset, item.Port, item.State, strings.Join(item.InjectedEnvVars, ","))
			}
			return nil
		},
	}

	reset := &cobra.Command{
		Use:   "reset CAPSULE_ID SERVICE_NAME",
		Short: "Reset one companion service container fresh on a Ready Capsule",
		Args:  cobra.ExactArgs(2),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			raw, err := api.ResetCapsuleService(command.Context(), client.ResetCapsuleServiceParams{
				CapsuleId: args[0],
				Name:      args[1],
			})
			if err != nil {
				return apiCallError(err)
			}
			res, ok := raw.(*client.CapsuleService)
			if !ok {
				return fmt.Errorf("unexpected capsule service reset response")
			}
			if config.json {
				return writeJSON(config.stdout, res)
			}
			fmt.Fprintf(config.stdout, "Reset service %s: %s\n", res.Name, res.State)
			return nil
		},
	}

	services.AddCommand(list, reset)
	return services
}

func parseServiceKeyValues(items []string) (map[string]string, error) {
	out := make(map[string]string, len(items))
	for _, item := range items {
		k, v, ok := strings.Cut(item, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("expected KEY=VALUE, got %q", item)
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, nil
}
