package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/OrlojHQ/meridian/internal/buildinfo"
	"github.com/OrlojHQ/meridian/internal/capsuleproto"
	"github.com/OrlojHQ/meridian/internal/screend"
	"github.com/OrlojHQ/meridian/internal/screentunnel"
	"github.com/spf13/cobra"
)

func main() {
	if err := newRootCommand().Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "meridian-screend: %v\n", err)
		os.Exit(1)
	}
}

// scrubEnvironment removes every Meridian setting from this process's
// environment once read, so no child process (Chromium included) inherits one.
func scrubEnvironment() {
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "MERIDIAN_") {
			_ = os.Unsetenv(name)
		}
	}
}

type serveOptions struct {
	tunnel        string
	tlsListen     string
	tlsCertFile   string
	tlsKeyFile    string
	tlsClientCert string
	egressMode    string
	width         int
	height        int
}

func newRootCommand() *cobra.Command {
	var opts serveOptions
	root := &cobra.Command{
		Use:           "meridian-screend",
		Short:         "Ephemeral VM screen supervisor for Meridian Capsules (ADR 0078)",
		Version:       buildinfo.Current().String(),
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetVersionTemplate("meridian-screend {{.Version}}\n")

	serve := &cobra.Command{
		Use:   "serve",
		Short: "Supervise Xvnc, openbox, Chromium, ffmpeg, and serve the screen API over the meridiand tunnel",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !cmd.Flags().Changed("egress") {
				opts.egressMode = os.Getenv("MERIDIAN_SCREEN_EGRESS")
			}
			scrubEnvironment()
			egress, err := screend.NormalizeEgressMode(opts.egressMode)
			if err != nil {
				return err
			}
			return runServe(cmd.Context(), opts, egress)
		},
	}
	serve.Flags().StringVar(&opts.tunnel, "tunnel", "stdio", "tunnel transport: stdio (Docker attach) or tls (pod network)")
	serve.Flags().StringVar(&opts.tlsListen, "tls-listen", "", "pod-network mutual TLS listen address for --tunnel=tls")
	serve.Flags().StringVar(&opts.tlsCertFile, "tls-cert-file", "", "server certificate for --tunnel=tls")
	serve.Flags().StringVar(&opts.tlsKeyFile, "tls-key-file", "", "server key for --tunnel=tls")
	serve.Flags().StringVar(&opts.tlsClientCert, "tls-client-cert-file", "", "the only client certificate accepted for --tunnel=tls")
	serve.Flags().StringVar(&opts.egressMode, "egress", "", "egress mode: public or capsule_only (default: $MERIDIAN_SCREEN_EGRESS, else public)")
	serve.Flags().IntVar(&opts.width, "width", 1280, "virtual framebuffer width")
	serve.Flags().IntVar(&opts.height, "height", 800, "virtual framebuffer height")

	root.AddCommand(serve)
	return root
}

func runServe(parent context.Context, opts serveOptions, egress string) error {
	var tlsConfig *tls.Config
	switch opts.tunnel {
	case "stdio":
		if opts.tlsListen != "" || opts.tlsCertFile != "" || opts.tlsKeyFile != "" || opts.tlsClientCert != "" {
			return errors.New("TLS flags require --tunnel=tls")
		}
	case "tls":
		if opts.tlsListen == "" || opts.tlsCertFile == "" || opts.tlsKeyFile == "" || opts.tlsClientCert == "" {
			return errors.New("--tunnel=tls requires --tls-listen, --tls-cert-file, --tls-key-file, and --tls-client-cert-file")
		}
		var files [3][]byte
		for index, path := range []string{opts.tlsCertFile, opts.tlsKeyFile, opts.tlsClientCert} {
			value, err := readBoundedFile(path, 16<<10)
			if err != nil {
				return err
			}
			files[index] = value
		}
		config, err := capsuleproto.ServerTLSConfig(files[0], files[1], files[2])
		if err != nil {
			return fmt.Errorf("load tunnel TLS material: %w", err)
		}
		tlsConfig = config
	default:
		return fmt.Errorf("unknown --tunnel %q", opts.tunnel)
	}

	// In stdio mode stdout is the tunnel: nothing else may write to it.
	tunnelOut := os.Stdout
	os.Stdout = os.Stderr
	log.SetOutput(os.Stderr)

	srv, err := screend.NewServer(screend.ServerConfig{
		EgressMode: egress,
		Width:      opts.width,
		Height:     opts.height,
	})
	if err != nil {
		return err
	}
	defer srv.Close()

	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := srv.StartProcesses(ctx); err != nil {
		return err
	}

	if tlsConfig == nil {
		conn := &screentunnel.StreamConn{
			Reader: os.Stdin,
			Writer: tunnelOut,
			Closer: func() error {
				return errors.Join(os.Stdin.Close(), tunnelOut.Close())
			},
		}
		log.Printf("meridian-screend serving its tunnel on stdio")
		// meridiand closing the attach ends the screen.
		return srv.ServeTunnel(ctx, conn)
	}

	ln, err := tls.Listen("tcp", opts.tlsListen, tlsConfig)
	if err != nil {
		return fmt.Errorf("listen tunnel: %w", err)
	}
	defer ln.Close()
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	log.Printf("meridian-screend serving its tunnel on %s (mutual TLS)", opts.tlsListen)
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		// A new tunnel from meridiand replaces the previous one.
		go func(conn net.Conn) {
			if err := srv.ServeTunnel(ctx, conn); err != nil {
				log.Printf("tunnel ended: %v", err)
			}
		}(conn)
	}
}

func readBoundedFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer file.Close()
	value, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if int64(len(value)) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, limit)
	}
	return value, nil
}
