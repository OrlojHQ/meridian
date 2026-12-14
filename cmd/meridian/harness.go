package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/OrlojHQ/meridian/internal/harnesssetup"
	"github.com/OrlojHQ/meridian/pkg/client"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func newHarnessCommand(config *cliConfig) *cobra.Command {
	root := &cobra.Command{Use: "harness", Short: "Manage provider connections and personal harness setups"}
	root.AddCommand(newHarnessConnectionsCommand(config), newHarnessRevokeCommand(config))
	var yes, acceptExclusions, previewOnly bool
	command := &cobra.Command{Use: "import [" + strings.Join(harnesssetup.Harnesses(), "|") + "]", Short: "Preview and save local harness settings for future Capsules", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		names := harnesssetup.Harnesses()
		if len(args) > 0 {
			names = args
		}
		var previews []harnesssetup.Preview
		for _, name := range names {
			preview, err := harnesssetup.Discover(home, name, os.Getenv)
			if errors.Is(err, os.ErrNotExist) && len(args) == 0 {
				continue
			}
			if err != nil {
				return err
			}
			if config.json {
				if err := writeJSON(config.stdout, &preview); err != nil {
					return err
				}
			} else {
				_, _ = fmt.Fprintf(config.stdout, "\n%s: %d portable files\n", name, len(preview.Files))
				for _, pkg := range preview.Dependencies {
					_, _ = fmt.Fprintf(config.stdout, "  Install %q inside the Capsule\n", pkg)
				}
				for _, p := range preview.Files {
					_, _ = fmt.Fprintf(config.stdout, "  Include %q\n", p)
				}
				for _, warning := range preview.Warnings {
					_, _ = fmt.Fprintf(config.stdout, "  Keep %q (warning): %s\n", warning.Path, warning.Reason)
				}
				for _, issue := range preview.Issues {
					_, _ = fmt.Fprintf(config.stdout, "  Exclude %q: %s\n", issue.Path, issue.Reason)
				}
			}
			if len(preview.Files) > 0 {
				previews = append(previews, preview)
			}
		}
		if previewOnly {
			return nil
		}
		if len(previews) == 0 {
			return errors.New("no portable harness configuration found")
		}
		endpoint, err := url.Parse(config.server)
		if err != nil {
			return err
		}
		if endpoint.Scheme != "https" && !(endpoint.Scheme == "http" && (endpoint.Hostname() == "127.0.0.1" || endpoint.Hostname() == "localhost" || endpoint.Hostname() == "::1")) {
			return errors.New("remote setup imports require HTTPS")
		}
		if config.json && !yes {
			return errors.New("--json requires --preview or --yes")
		}
		reader := bufio.NewReader(config.stdin)
		for _, preview := range previews {
			if yes && len(preview.Issues) > 0 && !acceptExclusions {
				return errors.New("review exclusions with --preview, then pass --accept-exclusions to omit them")
			}
			if !yes {
				_, _ = fmt.Fprintf(config.stdout, "Save %s setup to %s and use it for new Capsules? Excluded items will not transfer. [y/N] ", preview.Harness, endpoint.Host)
				answer, err := reader.ReadString('\n')
				if err != nil {
					return err
				}
				if strings.ToLower(strings.TrimSpace(answer)) != "y" {
					continue
				}
			}
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			items, err := api.ListHarnessSetups(cmd.Context())
			if err != nil {
				return apiCallError(err)
			}
			input := &client.ImportHarnessSetupRequest{Name: "My " + preview.Harness + " setup", Default: true, Bundle: client.HarnessSetupBundle{Harness: client.HarnessSetupBundleHarness(preview.Harness), Dependencies: preview.Bundle.Dependencies}}
			for _, item := range items.Items {
				if item.Harness == preview.Harness && item.Default && !item.Deleted {
					input.ID = client.NewOptString(item.ID)
					input.Name = item.Name
					input.ExpectedResourceVersion = item.ResourceVersion
					revisions, err := api.ListHarnessSetupRevisions(cmd.Context(), client.ListHarnessSetupRevisionsParams{SetupId: item.ID})
					if err != nil {
						return apiCallError(err)
					}
					for _, revision := range revisions.Items {
						if revision.ID == item.Revision && revision.Digest == preview.Digest {
							input = nil
							break
						}
					}
					break
				}
			}
			if input == nil {
				_, _ = fmt.Fprintln(config.stdout, preview.Harness+": saved setup is already current")
				continue
			}
			for _, f := range preview.Bundle.Files {
				input.Bundle.Files = append(input.Bundle.Files, client.HarnessSetupFile{Path: f.Path, Content: f.Content, Executable: client.NewOptBool(f.Executable)})
			}
			key, err := idempotencyKey("")
			if err != nil {
				return err
			}
			saved, err := api.ImportHarnessSetup(cmd.Context(), input, client.ImportHarnessSetupParams{IdempotencyKey: key})
			if err != nil {
				return apiCallError(err)
			}
			if config.json {
				if err := writeJSON(config.stdout, saved); err != nil {
					return err
				}
			} else {
				_, _ = fmt.Fprintf(config.stdout, "Saved %q. New Capsules will use this setup. Native account login is not imported.\n", saved.Name)
			}
		}
		return nil
	}}
	command.Flags().BoolVar(&yes, "yes", false, "save the preview without an interactive prompt")
	command.Flags().BoolVar(&acceptExclusions, "accept-exclusions", false, "explicitly omit reported unsupported or sensitive items")
	command.Flags().BoolVar(&previewOnly, "preview", false, "inspect local configuration without contacting Meridian")
	root.AddCommand(newHarnessConnectCommand(config), newHarnessDisconnectCommand(config), command, &cobra.Command{Use: "list", Short: "List saved personal setups (for providers, use harness connections)", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		api, err := newAPI(config)
		if err != nil {
			return err
		}
		items, err := api.ListHarnessSetups(cmd.Context())
		if err != nil {
			return apiCallError(err)
		}
		return writeJSON(config.stdout, items)
	}})
	return root
}

// Offer changes only in an interactive local client, never in automation or on
// the remote daemon. Import performs the same preview and explicit selection.
func offerHarnessSetupUpdate(ctx context.Context, config *cliConfig, harness string) error {
	if config.json || !harnesssetup.Supported(harness) {
		return nil
	}
	input, ok := config.stdin.(*os.File)
	if !ok {
		return nil
	}
	info, err := input.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return nil
	}
	api, err := newAPI(config)
	if err != nil {
		return err
	}
	items, err := api.ListHarnessSetups(ctx)
	if err != nil {
		return apiCallError(err)
	}
	for _, item := range items.Items {
		if !item.Default || item.Deleted || item.Harness != harness {
			continue
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		preview, err := harnesssetup.Discover(home, harness, os.Getenv)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		revisions, err := api.ListHarnessSetupRevisions(ctx, client.ListHarnessSetupRevisionsParams{SetupId: item.ID})
		if err != nil {
			return apiCallError(err)
		}
		for _, revision := range revisions.Items {
			if revision.ID == item.Revision && revision.Digest == preview.Digest {
				return nil
			}
		}
		_, _ = fmt.Fprintln(config.stdout, "Your local harness setup has changed. Review an update below, or answer N to keep the saved version.")
		command := newHarnessCommand(config)
		command.SetArgs([]string{"import", harness})
		return command.ExecuteContext(ctx)
	}
	return nil
}
func newHarnessConnectCommand(config *cliConfig) *cobra.Command {
	var stdin, noKey, allowPrivateHTTP, oauth bool
	var name, id, baseURL, model string
	var efforts []string
	var expected int64
	cmd := &cobra.Command{Use: "connect chatgpt|grok|cursor|openai|anthropic|xai|openai-compatible|anthropic-compatible", Short: "Sign in with ChatGPT, Grok, or Cursor, or save a reusable API or self-hosted endpoint connection", Long: `Save a reusable provider connection for Capsule harnesses.

chatgpt signs in with your ChatGPT account once so Codex uses your plan in
every Capsule without signing in again. Open the printed page in a browser on
this computer. Meridian's daemon keeps the login encrypted; Capsules and this
command never receive the token. Pass --id to sign an existing ChatGPT
connection in again.

grok signs in with your Grok / X account once via device-code OAuth2 so
Grok Build uses your plan in every Capsule without signing in again. Open the
printed verification link in any browser and confirm the printed code.
Meridian's daemon keeps the rotating refresh token encrypted and gives Capsules
only a short-lived gateway lease. Pass --id to sign an existing Grok connection
in again.

cursor connects a standalone Cursor account (without unifying with xAI/Grok) so
Grok Build uses your Cursor plan and model catalog in every Capsule. Run
without --stdin to sign in with your browser, or pass --stdin to save a Cursor
User API key. Meridian's daemon keeps the credentials encrypted and gives
Capsules only a short-lived gateway lease. Pass --id to reauthorize or replace
an existing Cursor connection.

openai, anthropic, and xai use the official APIs. openai-compatible (vLLM,
Ollama, LM Studio, SGLang, LiteLLM) and anthropic-compatible (LiteLLM and
similar proxies for Claude Code) send requests through Meridian's gateway to
--base-url. Capsules never see the base URL or the key.

Sign in to Claude from Harness settings. Meridian runs that login. For
anthropic, --oauth is the fallback: the stdin value is a Claude Code setup
token. The gateway attaches it as Authorization: Bearer. Without --oauth
the value is an API key. The login is not returned and is not placed in a
Capsule.

Pipe keys or redirect a private file into --stdin. Pass --no-api-key for a
custom endpoint that needs no authentication. To replace a key or endpoint,
pass --id and --expected-version from meridian harness connections.
Choose the connection when launching a Thread to grant access to the Project.
Manage or revoke it under Harness settings → Provider connections.`, Example: `  meridian harness connect chatgpt
  meridian harness connect grok
  meridian harness connect cursor
  meridian harness connect cursor --stdin < cursor-key.txt
  meridian harness connect openai --stdin < key.txt
  meridian harness connect anthropic --stdin < key.txt
  meridian harness connect xai --stdin < key.txt
  printf %s "$CLAUDE_SETUP_TOKEN" | meridian harness connect anthropic --oauth --stdin
  meridian harness connect openai-compatible --base-url https://vllm.example.com --model Qwen/Qwen3-Coder-30B-A3B-Instruct --stdin < key.txt
  meridian harness connect openai-compatible --base-url https://models.example.com --model glm-5.3-flash --effort low,high,max --stdin < key.txt
  meridian harness connect openai-compatible --base-url http://192.168.1.20:11434 --allow-private-http --model qwen2.5-coder:32b --no-api-key`, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		endpoint, err := url.Parse(config.server)
		if err != nil || endpoint.User != nil || endpoint.Scheme != "https" && !(endpoint.Scheme == "http" && (endpoint.Hostname() == "localhost" || endpoint.Hostname() == "127.0.0.1" || endpoint.Hostname() == "::1")) {
			return errors.New("remote provider connections require HTTPS")
		}
		provider := args[0]
		if provider == "chatgpt" {
			if stdin || noKey || oauth || baseURL != "" || model != "" || allowPrivateHTTP || len(efforts) != 0 || name != "" || expected != 0 {
				return errors.New("chatgpt takes no key, endpoint, name, or version flags; only --id to sign in again")
			}
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			return connectChatGPT(cmd.Context(), config, api, id)
		}
		if provider == "grok" {
			if stdin || noKey || oauth || baseURL != "" || model != "" || allowPrivateHTTP || len(efforts) != 0 || name != "" || expected != 0 {
				return errors.New("grok takes no key, endpoint, name, or version flags; only --id to sign in again")
			}
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			return connectGrok(cmd.Context(), config, api, id)
		}
		if provider == "cursor" && !stdin {
			if noKey || oauth || baseURL != "" || model != "" || allowPrivateHTTP || len(efforts) != 0 || name != "" || expected != 0 {
				return errors.New("cursor sign-in takes no endpoint, name, or version flags; pass --id to sign in again, or --stdin to save a Cursor API key")
			}
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			return connectCursor(cmd.Context(), config, api, id)
		}
		custom := provider == "openai-compatible" || provider == "anthropic-compatible"
		if !custom && provider != "openai" && provider != "anthropic" && provider != "xai" && provider != "cursor" {
			return errors.New("supported providers: chatgpt, grok, cursor, openai, anthropic, xai, openai-compatible, anthropic-compatible")
		}
		if oauth && provider != "anthropic" {
			return errors.New("--oauth applies only to anthropic")
		}
		if custom && baseURL == "" {
			return errors.New("--base-url is required for " + provider)
		}
		if !custom && (baseURL != "" || model != "" || allowPrivateHTTP || noKey || len(efforts) != 0) {
			return errors.New("--base-url, --model, --effort, --allow-private-http and --no-api-key apply only to custom endpoints")
		}
		if stdin == noKey {
			return errors.New("pass --stdin, or --no-api-key for an endpoint without authentication; API keys must not appear in flags or command history")
		}
		if id != "" && expected <= 0 || id == "" && cmd.Flags().Changed("expected-version") {
			return errors.New("to replace a connection, pass --id and a positive --expected-version from meridian harness connections")
		}
		var raw []byte
		if stdin {
			if file, ok := config.stdin.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
				return errors.New("refusing visible key entry in a terminal; pipe from a secret manager or redirect a private file with --stdin < key.txt")
			}
			raw, err = io.ReadAll(io.LimitReader(config.stdin, 4097))
			if err != nil {
				return err
			}
		}
		defer func() {
			for i := range raw {
				raw[i] = 0
			}
		}()
		if len(raw) > 4096 {
			return errors.New("API key exceeds limit")
		}
		if name == "" {
			name = provider + " API"
			if custom {
				name = provider + " endpoint"
			}
		}
		api, err := newAPI(config)
		if err != nil {
			return err
		}
		input := &client.ProviderConnectionRequest{Name: name, Provider: client.ProviderConnectionType(provider), ApiKey: strings.TrimSpace(string(raw)), ExpectedResourceVersion: expected}
		if oauth {
			input.CredentialKind = client.NewOptAnthropicCredentialKind(client.AnthropicCredentialKindOAuth)
		}
		if custom {
			input.BaseUrl = client.NewOptString(baseURL)
			input.AllowPrivateHttp = client.NewOptBool(allowPrivateHTTP)
			if model != "" {
				input.DefaultModel = client.NewOptString(model)
			}
			for _, level := range efforts {
				input.ReasoningEfforts = append(input.ReasoningEfforts, client.ReasoningEffortLevel(level))
			}
		}
		var saved *client.ProviderConnection
		if id == "" {
			saved, err = api.CreateProviderConnection(cmd.Context(), input)
		} else {
			saved, err = api.UpdateProviderConnection(cmd.Context(), input, client.UpdateProviderConnectionParams{ConnectionId: id})
		}
		if err != nil {
			return apiCallError(err)
		}
		return writeJSON(config.stdout, saved)
	}}
	cmd.Flags().BoolVar(&stdin, "stdin", false, "read the API key or Claude setup token from stdin")
	cmd.Flags().BoolVar(&oauth, "oauth", false, "anthropic only: stdin is a Claude Code setup token, attached by the gateway as a bearer token")
	cmd.Flags().BoolVar(&noKey, "no-api-key", false, "custom endpoint without authentication")
	cmd.Flags().StringVar(&baseURL, "base-url", "", "custom endpoint base URL, for example https://vllm.example.com (a trailing /v1 is accepted)")
	cmd.Flags().StringVar(&model, "model", "", "default model name served by the custom endpoint (required for OpenCode and Pi)")
	cmd.Flags().StringSliceVar(&efforts, "effort", nil, "reasoning effort levels the --model accepts, comma-separated or repeated (minimal, low, medium, high, xhigh, max)")
	cmd.Flags().BoolVar(&allowPrivateHTTP, "allow-private-http", false, "allow a plaintext http:// base URL on a loopback or private-network address (the daemon must also allow it)")
	cmd.Flags().StringVar(&name, "name", "", "connection display name")
	cmd.Flags().StringVar(&id, "id", "", "existing connection to replace")
	cmd.Flags().Int64Var(&expected, "expected-version", 0, "existing connection version")
	return cmd
}

func newHarnessConnectionsCommand(config *cliConfig) *cobra.Command {
	return &cobra.Command{
		Use: "connections", Aliases: []string{"status"}, Short: "List provider connection IDs, versions and sign-in status",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			page, err := api.ListProviderConnections(cmd.Context())
			if err != nil {
				return apiCallError(err)
			}
			if config.json {
				return writeJSON(config.stdout, page)
			}
			if len(page.Items) == 0 {
				_, err := fmt.Fprintln(config.stdout, "No provider connections. Run meridian harness connect --help.")
				return err
			}
			for _, item := range page.Items {
				if _, err := fmt.Fprintf(config.stdout, "%s\t%s\t%q\tversion=%d\trevoked=%t\tneeds-sign-in=%t\tmodel=%q\n",
					item.ID, item.Provider, item.Name, item.ResourceVersion, item.Revoked, item.NeedsSignIn.Or(false), item.DefaultModel.Or("")); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func newHarnessRevokeCommand(config *cliConfig) *cobra.Command {
	var expected int64
	var yes bool
	cmd := &cobra.Command{
		Use: "revoke CONNECTION_ID", Short: "Revoke a provider connection, stopping active gateway streams",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes || expected <= 0 {
				return errors.New("review meridian harness connections, then pass --expected-version N and --yes to revoke access")
			}
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			page, err := api.ListProviderConnections(cmd.Context())
			if err != nil {
				return apiCallError(err)
			}
			for _, item := range page.Items {
				if item.ID != args[0] {
					continue
				}
				if item.ResourceVersion != expected {
					return errors.New("connection changed; review meridian harness connections before retrying")
				}
				if item.Revoked {
					return errors.New("connection already revoked; use meridian harness disconnect to remove it")
				}
				result, err := api.UpdateProviderConnection(cmd.Context(), &client.ProviderConnectionRequest{
					Name: item.Name, Provider: item.Provider, ExpectedResourceVersion: expected, Revoked: client.NewOptBool(true),
				}, client.UpdateProviderConnectionParams{ConnectionId: item.ID})
				if err != nil {
					return apiCallError(err)
				}
				return writeJSON(config.stdout, result)
			}
			return errors.New("connection not found; check meridian harness connections")
		},
	}
	cmd.Flags().Int64Var(&expected, "expected-version", 0, "current version from meridian harness connections")
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm revocation and interruption of active streams")
	return cmd
}

func newHarnessDisconnectCommand(config *cliConfig) *cobra.Command {
	return &cobra.Command{
		Use:   "disconnect CONNECTION_ID",
		Short: "Remove a revoked provider connection",
		Long: `Remove a provider connection that has already been revoked.

A connection that is still signed in stays; revoke it first with meridian
harness revoke or in Harness settings → Provider connections. A connection a
starting, ready, or paused Capsule still uses stays until that Capsule stops.
Project grants and a workstation-profile default that names it are removed
with it.`,
		Example: "  meridian harness disconnect conn_123",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			if err := api.DeleteProviderConnection(cmd.Context(), client.DeleteProviderConnectionParams{ConnectionId: args[0]}); err != nil {
				return fmt.Errorf("%w; check meridian harness connections and revoke active connections with meridian harness revoke --help", apiCallError(err))
			}
			_, _ = fmt.Fprintln(config.stdout, "Removed the connection.")
			return nil
		},
	}
}
