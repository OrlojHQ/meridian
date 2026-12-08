package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/OrlojHQ/meridian/internal/buildinfo"
	"github.com/OrlojHQ/meridian/internal/screend"
	"github.com/spf13/cobra"
)

func main() {
	if err := newRootCommand().Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "meridian-screend: %v\n", err)
		os.Exit(1)
	}
}

func newRootCommand() *cobra.Command {
	var (
		listen           string
		tokenFile        string
		previewBridgeURL string
		previewTokenFile string
		egressMode       string
		egressProxyURL   string
		width            int
		height           int
	)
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
		Short: "Supervise Xvnc, openbox, Chromium, ffmpeg, and serve the internal screen API",
		RunE: func(cmd *cobra.Command, _ []string) error {
			token := strings.TrimSpace(os.Getenv("MERIDIAN_SCREEN_TOKEN"))
			if token == "" && tokenFile != "" {
				raw, err := os.ReadFile(tokenFile)
				if err != nil {
					return fmt.Errorf("read screen token file: %w", err)
				}
				token = strings.TrimSpace(string(raw))
			}
			previewToken := strings.TrimSpace(os.Getenv("MERIDIAN_PREVIEW_BRIDGE_TOKEN"))
			if previewToken == "" && previewTokenFile != "" {
				if raw, err := os.ReadFile(previewTokenFile); err == nil {
					previewToken = strings.TrimSpace(string(raw))
				}
			}
			if previewBridgeURL == "" {
				previewBridgeURL = strings.TrimSpace(os.Getenv("MERIDIAN_PREVIEW_BRIDGE_URL"))
			}
			if egressMode == "" {
				egressMode = strings.TrimSpace(os.Getenv("MERIDIAN_SCREEN_EGRESS"))
			}
			if egressProxyURL == "" {
				egressProxyURL = strings.TrimSpace(os.Getenv("MERIDIAN_SCREEN_EGRESS_PROXY"))
			}

			srv, err := screend.NewServer(screend.ServerConfig{
				Token:            token,
				PreviewBridgeURL: previewBridgeURL,
				PreviewToken:     previewToken,
				EgressMode:       egressMode,
				EgressProxyURL:   egressProxyURL,
				Width:            width,
				Height:           height,
			})
			if err != nil {
				return err
			}
			defer srv.Close()

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			if err := srv.StartProcesses(ctx); err != nil {
				return err
			}

			httpSrv := &http.Server{
				Addr:              listen,
				Handler:           srv.Handler(),
				ReadHeaderTimeout: 10 * time.Second,
			}
			go func() {
				<-ctx.Done()
				shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = httpSrv.Shutdown(shutCtx)
			}()
			log.Printf("meridian-screend listening on %s", listen)
			if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		},
	}
	serve.Flags().StringVar(&listen, "listen", screend.DefaultListenAddr, "HTTP listen address")
	serve.Flags().StringVar(&tokenFile, "token-file", "", "path to bearer token file")
	serve.Flags().StringVar(&previewBridgeURL, "preview-bridge-url", "", "meridiand preview bridge base URL")
	serve.Flags().StringVar(&previewTokenFile, "preview-token-file", "", "path to preview bridge bearer token file")
	serve.Flags().StringVar(&egressMode, "egress", "public", "egress mode: public or capsule_only")
	serve.Flags().StringVar(&egressProxyURL, "egress-proxy", "", "Station SSRF-guarded HTTP proxy URL")
	serve.Flags().IntVar(&width, "width", 1280, "virtual framebuffer width")
	serve.Flags().IntVar(&height, "height", 800, "virtual framebuffer height")

	health := &cobra.Command{
		Use:   "healthcheck",
		Short: "Check local meridian-screend health",
		RunE: func(_ *cobra.Command, _ []string) error {
			resp, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://127.0.0.1:7790/healthz")
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("healthcheck returned HTTP %d", resp.StatusCode)
			}
			return nil
		},
	}

	root.AddCommand(serve, health)
	return root
}
