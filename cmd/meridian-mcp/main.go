package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"time"

	"github.com/OrlojHQ/meridian/internal/buildinfo"
	"github.com/OrlojHQ/meridian/internal/mcplazy"
	"github.com/OrlojHQ/meridian/internal/mcpshim"
	"github.com/spf13/cobra"
)

func main() {
	if err := newRootCommand().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newRootCommand() *cobra.Command {
	command := &cobra.Command{
		Use:           "meridian-mcp",
		Short:         "Bridge a Capsule to a Station MCP server",
		Version:       buildinfo.Current().String(),
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	command.SetVersionTemplate("meridian-mcp {{.Version}}\n")
	command.AddCommand(newStdioCommand(), newListCommand(), newCallCommand(), newLazyCommand())
	return command
}

func configFromEnv(server string) mcpshim.Config {
	return mcpshim.Config{
		Server:     server,
		GatewayURL: os.Getenv("MERIDIAN_MCP_GATEWAY_URL"),
		Lease:      os.Getenv("MERIDIAN_MCP_LEASE"),
		LeaseFile:  os.Getenv("MERIDIAN_MCP_LEASE_FILE"),
	}
}

func newLazyCommand() *cobra.Command {
	var catalog string
	var idle time.Duration
	command := &cobra.Command{
		Use:   "lazy -- <command> [args...]",
		Short: "Answer catalog methods locally and spawn the command on the first call",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return mcplazy.Run(cmd.Context(), mcplazy.Options{
				CatalogPath: catalog, Idle: idle, Command: args,
			}, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	command.Flags().StringVar(&catalog, "catalog", "", "cached catalog path")
	command.Flags().DurationVar(&idle, "idle", mcplazy.DefaultIdle, "exit after the spawned server is idle for this long")
	return command
}

func newStdioCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "stdio <server>",
		Short: "Forward MCP stdio to the Station gateway",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			return mcpshim.Stdio(command.Context(), configFromEnv(args[0]), command.InOrStdin(), command.OutOrStdout())
		},
	}
}

func newListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list <server>",
		Short: "Print the tool names of a Station MCP server",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			return mcpshim.List(command.Context(), configFromEnv(args[0]), command.OutOrStdout())
		},
	}
}

func newCallCommand() *cobra.Command {
	var raw string
	command := &cobra.Command{
		Use:   "call <server> <tool>",
		Short: "Call one tool on a Station MCP server",
		Args:  cobra.ExactArgs(2),
		RunE: func(command *cobra.Command, args []string) error {
			var payload json.RawMessage
			if raw != "" {
				payload = json.RawMessage(raw)
			} else if stat, _ := os.Stdin.Stat(); stat != nil && stat.Mode()&os.ModeCharDevice == 0 {
				body, err := io.ReadAll(io.LimitReader(command.InOrStdin(), 1<<20))
				if err != nil {
					return err
				}
				if strings.TrimSpace(string(body)) != "" {
					payload = json.RawMessage(body)
				}
			}
			return mcpshim.Call(command.Context(), configFromEnv(args[0]), args[1], payload, command.OutOrStdout())
		},
	}
	command.Flags().StringVar(&raw, "json", "", "tool arguments as JSON")
	return command
}
