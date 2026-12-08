package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/OrlojHQ/meridian/pkg/client"
	"github.com/spf13/cobra"
)

func newMCPCommand(config *cliConfig) *cobra.Command {
	root := &cobra.Command{
		Use:   "mcp",
		Short: "Manage ephemeral Station MCP servers",
	}
	root.AddCommand(
		newMCPAdd(config), newMCPList(config), newMCPShow(config),
		newMCPProbe(config), newMCPStop(config), newMCPRemove(config),
		newMCPOAuth(config),
	)
	return root
}

func newMCPAdd(config *cliConfig) *cobra.Command {
	var image, idle string
	var envKeys, filePaths, fileLocals []string
	command := &cobra.Command{
		Use:   "add <name> --image <ref>",
		Short: "Register an MCP server and probe its tools",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			body := &client.MCPServerWrite{
				Name: client.NewOptString(args[0]), Image: client.NewOptString(image),
			}
			if idle != "" {
				parsed, err := time.ParseDuration(idle)
				if err != nil {
					return err
				}
				body.IdleTimeoutSeconds = client.NewOptInt(int(parsed / time.Second))
			}
			env, files, err := readMCPSecrets(config.stdin, envKeys, filePaths, fileLocals)
			if err != nil {
				return err
			}
			if len(env) > 0 {
				body.Env = client.NewOptMCPServerWriteEnv(env)
			}
			if len(files) > 0 {
				body.Files = client.NewOptMCPServerWriteFiles(files)
			}
			result, err := api.CreateMCPServer(cmd.Context(), body)
			if err != nil {
				return apiCallError(err)
			}
			server, ok := result.(*client.MCPServer)
			if !ok {
				return fmt.Errorf("unexpected MCP response")
			}
			fmt.Fprintf(config.stdout, "%s %s %s\n", server.Name, server.ResolvedImage, server.Status)
			return nil
		},
	}
	command.Flags().StringVar(&image, "image", "", "image reference or digest")
	command.Flags().StringVar(&idle, "idle-timeout", "5m", "idle time before the container stops; 0s ties it to the Capsule")
	command.Flags().StringArrayVar(&envKeys, "env-stdin", nil, "read one env secret line from stdin")
	command.Flags().StringArrayVar(&filePaths, "file-stdin", nil, "read one mount-path secret from the rest of stdin")
	command.Flags().StringArrayVar(&fileLocals, "file", nil, "mount a local file at /container/path=./local")
	_ = command.MarkFlagRequired("image")
	return command
}

func newMCPList(config *cliConfig) *cobra.Command {
	return &cobra.Command{
		Use: "list", Short: "List Station MCP servers", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			result, err := api.ListMCPServers(cmd.Context())
			if err != nil {
				return apiCallError(err)
			}
			page, ok := result.(*client.MCPServerPage)
			if !ok {
				return fmt.Errorf("unexpected MCP response")
			}
			if config.json {
				return writeJSON(config.stdout, page)
			}
			for _, server := range page.Items {
				fmt.Fprintf(config.stdout, "%s\t%s\t%s\t%d tools\n", server.Name, server.Status, server.ResolvedImage, len(server.Tools))
			}
			return nil
		},
	}
}

func newMCPShow(config *cliConfig) *cobra.Command {
	return &cobra.Command{
		Use: "show <name>", Short: "Show one MCP server", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			server, err := mcpByName(cmd, config, args[0])
			if err != nil {
				return err
			}
			if config.json {
				return writeJSON(config.stdout, server)
			}
			fmt.Fprintf(config.stdout, "%s\nimage %s\npinned %s\nidle %ds\nstatus %s\noauth %s\n", server.Name, server.Image, server.ResolvedImage, server.IdleTimeoutSeconds, server.Status, server.OauthStatus)
			fmt.Fprintf(config.stdout, "env %s\nfiles %s\nprojects %s\n", strings.Join(server.EnvKeys, ","), strings.Join(server.FilePaths, ","), strings.Join(server.Projects, ","))
			for _, tool := range server.Tools {
				policy := server.ToolPolicies[tool.Name]
				fmt.Fprintf(config.stdout, "tool %s %s\n", tool.Name, policy)
			}
			return nil
		},
	}
}

func newMCPProbe(config *cliConfig) *cobra.Command {
	var refresh bool
	command := &cobra.Command{
		Use: "probe <name>", Short: "Refresh the tool catalog", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			server, err := mcpByName(cmd, config, args[0])
			if err != nil {
				return err
			}
			result, err := api.ProbeMCPServer(cmd.Context(), &client.ProbeMCPServerRequest{
				ExpectedResourceVersion: server.ResourceVersion, RefreshDigest: client.NewOptBool(refresh),
			}, client.ProbeMCPServerParams{ServerId: server.ID})
			if err != nil {
				return apiCallError(err)
			}
			updated, ok := result.(*client.MCPServer)
			if !ok {
				return fmt.Errorf("unexpected MCP response")
			}
			fmt.Fprintf(config.stdout, "%s %d tools\n", updated.Name, len(updated.Tools))
			return nil
		},
	}
	command.Flags().BoolVar(&refresh, "refresh-digest", false, "re-resolve the image tag")
	return command
}

func newMCPStop(config *cliConfig) *cobra.Command {
	var all bool
	command := &cobra.Command{
		Use: "stop [<name>]", Short: "Stop a warm MCP container", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			if all {
				err = api.StopAllMCPServers(cmd.Context())
			} else if len(args) != 1 {
				return fmt.Errorf("name or --all is required")
			} else {
				server, lookupErr := mcpByName(cmd, config, args[0])
				if lookupErr != nil {
					return lookupErr
				}
				_, err = api.StopMCPServer(cmd.Context(), client.StopMCPServerParams{ServerId: server.ID})
			}
			if err != nil {
				return apiCallError(err)
			}
			return nil
		},
	}
	command.Flags().BoolVar(&all, "all", false, "stop every warm server")
	return command
}

func newMCPRemove(config *cliConfig) *cobra.Command {
	return &cobra.Command{
		Use: "rm <name>", Short: "Delete an MCP server", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			server, err := mcpByName(cmd, config, args[0])
			if err != nil {
				return err
			}
			_, err = api.DeleteMCPServer(cmd.Context(), &client.DeleteMCPServerReq{ExpectedResourceVersion: server.ResourceVersion}, client.DeleteMCPServerParams{ServerId: server.ID})
			if err != nil {
				return apiCallError(err)
			}
			return nil
		},
	}
}

func newMCPOAuth(config *cliConfig) *cobra.Command {
	root := &cobra.Command{Use: "oauth", Short: "Connect an OAuth provider for a Station MCP server"}
	var authorize, tokenURL, clientID, scopes, inject string
	var fromStdin bool
	connect := &cobra.Command{
		Use: "connect <name>", Short: "Start an OAuth connect and optionally exchange a pasted code", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			mode, target, err := splitOAuthInjection(inject)
			if err != nil {
				return err
			}
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			server, err := mcpByName(cmd, config, args[0])
			if err != nil {
				return err
			}
			body := &client.MCPOAuthConnect{
				AuthorizeUrl: authorize, TokenUrl: tokenURL, ClientId: clientID,
				Mode: mode, Target: target, ExpectedResourceVersion: server.ResourceVersion,
			}
			if scopes != "" {
				body.Scopes = client.NewOptString(scopes)
			}
			started, err := api.BeginMCPOAuth(cmd.Context(), body, client.BeginMCPOAuthParams{ServerId: server.ID})
			if err != nil {
				return apiCallError(err)
			}
			pending, ok := started.(*client.MCPOAuthStart)
			if !ok {
				return fmt.Errorf("unexpected MCP response")
			}
			fmt.Fprintf(config.stdout, "authorize %s\n", pending.AuthorizeUrl)
			if !fromStdin {
				return nil
			}
			raw, err := io.ReadAll(config.stdin)
			if err != nil {
				return err
			}
			code := strings.TrimSpace(string(raw))
			if code == "" {
				return fmt.Errorf("oauth code was empty")
			}
			result, err := api.CompleteMCPOAuth(cmd.Context(), &client.CompleteMCPOAuthReq{
				LoginId: pending.LoginId, Code: code,
			}, client.CompleteMCPOAuthParams{ServerId: server.ID})
			if err != nil {
				return apiCallError(err)
			}
			updated, ok := result.(*client.MCPServer)
			if !ok {
				return fmt.Errorf("unexpected MCP response")
			}
			fmt.Fprintf(config.stdout, "oauth %s\n", updated.OauthStatus)
			return nil
		},
	}
	connect.Flags().StringVar(&authorize, "authorize-url", "", "authorization endpoint")
	connect.Flags().StringVar(&tokenURL, "token-url", "", "token endpoint")
	connect.Flags().StringVar(&clientID, "client-id", "", "public client id")
	connect.Flags().StringVar(&scopes, "scope", "", "space-separated scopes")
	connect.Flags().StringVar(&inject, "inject", "", "env:NAME or file:/path for the access token")
	connect.Flags().BoolVar(&fromStdin, "stdin", false, "read the authorization code from stdin")
	_ = connect.MarkFlagRequired("authorize-url")
	_ = connect.MarkFlagRequired("token-url")
	_ = connect.MarkFlagRequired("client-id")
	_ = connect.MarkFlagRequired("inject")
	disconnect := &cobra.Command{
		Use: "disconnect <name>", Short: "Remove the stored OAuth grant", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			server, err := mcpByName(cmd, config, args[0])
			if err != nil {
				return err
			}
			result, err := api.DisconnectMCPOAuth(cmd.Context(), &client.DisconnectMCPOAuthReq{
				ExpectedResourceVersion: server.ResourceVersion,
			}, client.DisconnectMCPOAuthParams{ServerId: server.ID})
			if err != nil {
				return apiCallError(err)
			}
			updated, ok := result.(*client.MCPServer)
			if !ok {
				return fmt.Errorf("unexpected MCP response")
			}
			fmt.Fprintf(config.stdout, "oauth %s\n", updated.OauthStatus)
			return nil
		},
	}
	status := &cobra.Command{
		Use: "status <name>", Short: "Show OAuth status without tokens", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			server, err := mcpByName(cmd, config, args[0])
			if err != nil {
				return err
			}
			fmt.Fprintf(config.stdout, "oauth %s\n", server.OauthStatus)
			if server.OauthInjection.Set {
				fmt.Fprintf(config.stdout, "inject %s\n", server.OauthInjection.Value)
			}
			return nil
		},
	}
	root.AddCommand(connect, disconnect, status)
	return root
}

func splitOAuthInjection(value string) (client.MCPOAuthConnectMode, string, error) {
	mode, target, ok := strings.Cut(value, ":")
	if !ok || target == "" {
		return "", "", fmt.Errorf("--inject must be env:NAME or file:/path")
	}
	switch mode {
	case "env":
		return client.MCPOAuthConnectModeEnv, target, nil
	case "file":
		return client.MCPOAuthConnectModeFile, target, nil
	default:
		return "", "", fmt.Errorf("--inject must be env:NAME or file:/path")
	}
}

func newProjectMCPCommand(config *cliConfig) *cobra.Command {
	root := &cobra.Command{Use: "mcp", Short: "Authorize Station MCP servers for a Project"}
	root.AddCommand(
		&cobra.Command{
			Use: "list <project>", Short: "List authorized servers", Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				api, err := newAPI(config)
				if err != nil {
					return err
				}
				result, err := api.ListProjectMCPServers(cmd.Context(), client.ListProjectMCPServersParams{ProjectId: args[0]})
				if err != nil {
					return apiCallError(err)
				}
				page, ok := result.(*client.ProjectMCPServerPage)
				if !ok {
					return fmt.Errorf("unexpected MCP response")
				}
				if config.json {
					return writeJSON(config.stdout, page)
				}
				for _, item := range page.Items {
					fmt.Fprintln(config.stdout, item.ServerId)
				}
				return nil
			},
		},
		&cobra.Command{
			Use: "enable <project> <name>", Short: "Authorize a server for future Capsules", Args: cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				return projectMCPMutate(cmd, config, args[0], args[1], true)
			},
		},
		&cobra.Command{
			Use: "disable <project> <name>", Short: "Remove a server from a Project", Args: cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				return projectMCPMutate(cmd, config, args[0], args[1], false)
			},
		},
	)
	return root
}

func projectMCPMutate(cmd *cobra.Command, config *cliConfig, project, name string, enable bool) error {
	api, err := newAPI(config)
	if err != nil {
		return err
	}
	server, err := mcpByName(cmd, config, name)
	if err != nil {
		return err
	}
	current, err := api.ListProjectMCPServers(cmd.Context(), client.ListProjectMCPServersParams{ProjectId: project})
	if err != nil {
		return apiCallError(err)
	}
	page, ok := current.(*client.ProjectMCPServerPage)
	if !ok {
		return fmt.Errorf("unexpected MCP response")
	}
	items := make([]client.ProjectMCPServer, 0, len(page.Items)+1)
	found := false
	for _, item := range page.Items {
		if item.ServerId == server.ID {
			found = true
			if !enable {
				continue
			}
		}
		items = append(items, item)
	}
	if enable && !found {
		items = append(items, client.ProjectMCPServer{ServerId: server.ID})
	}
	_, err = api.PutProjectMCPServers(cmd.Context(), &client.PutProjectMCPServers{Items: items}, client.PutProjectMCPServersParams{ProjectId: project})
	if err != nil {
		return apiCallError(err)
	}
	return nil
}

func mcpByName(cmd *cobra.Command, config *cliConfig, name string) (*client.MCPServer, error) {
	api, err := newAPI(config)
	if err != nil {
		return nil, err
	}
	result, err := api.ListMCPServers(cmd.Context())
	if err != nil {
		return nil, apiCallError(err)
	}
	page, ok := result.(*client.MCPServerPage)
	if !ok {
		return nil, fmt.Errorf("unexpected MCP response")
	}
	for i := range page.Items {
		if page.Items[i].Name == name {
			return &page.Items[i], nil
		}
	}
	return nil, fmt.Errorf("MCP server %q not found", name)
}

func readMCPSecrets(stdin io.Reader, envKeys, fileStdin, fileLocals []string) (map[string]string, map[string]string, error) {
	if len(fileStdin) > 1 {
		return nil, nil, fmt.Errorf("only one --file-stdin is supported; use --file /container/path=./local for more")
	}
	var reader *bufio.Reader
	if len(envKeys) > 0 || len(fileStdin) > 0 {
		reader = bufio.NewReader(stdin)
	}
	env := map[string]string{}
	for _, key := range envKeys {
		line, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return nil, nil, err
		}
		env[key] = strings.TrimRight(line, "\r\n")
		if env[key] == "" {
			return nil, nil, fmt.Errorf("env secret %s was empty", key)
		}
	}
	files := map[string]string{}
	for _, pair := range fileLocals {
		mountPath, local, ok := strings.Cut(pair, "=")
		if !ok || mountPath == "" || local == "" {
			return nil, nil, fmt.Errorf("--file must be /container/path=./local")
		}
		raw, err := os.ReadFile(local)
		if err != nil {
			return nil, nil, err
		}
		files[mountPath] = string(raw)
	}
	if len(fileStdin) == 1 {
		raw, err := io.ReadAll(reader)
		if err != nil {
			return nil, nil, err
		}
		files[fileStdin[0]] = string(raw)
	}
	return env, files, nil
}
