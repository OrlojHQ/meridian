package main

import (
	"fmt"
	"io"
	"os"

	"github.com/OrlojHQ/meridian/pkg/client"
	"github.com/spf13/cobra"
)

func newScreenCommand(config *cliConfig) *cobra.Command {
	screen := &cobra.Command{
		Use:   "screen",
		Short: "Control a Capsule's ephemeral browser screen and proof-of-work media",
	}

	var initialURL string
	startCmd := &cobra.Command{
		Use:   "start CAPSULE_ID",
		Short: "Wake a Capsule's ephemeral browser screen",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			var req client.OptStartScreenRequest
			if initialURL != "" {
				req = client.NewOptStartScreenRequest(client.StartScreenRequest{
					InitialUrl: client.NewOptString(initialURL),
				})
			}
			raw, err := api.StartCapsuleScreen(command.Context(), req, client.StartCapsuleScreenParams{
				CapsuleId: args[0],
			})
			if err != nil {
				return apiCallError(err)
			}
			status, ok := raw.(*client.ScreenStatus)
			if !ok {
				return fmt.Errorf("unexpected response starting screen")
			}
			return writeScreenStatus(config, status)
		},
	}
	startCmd.Flags().StringVar(&initialURL, "url", "", "optional initial URL to open after starting")

	stopCmd := &cobra.Command{
		Use:   "stop CAPSULE_ID",
		Short: "Put a Capsule's ephemeral browser screen to sleep",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			raw, err := api.StopCapsuleScreen(command.Context(), client.StopCapsuleScreenParams{
				CapsuleId: args[0],
			})
			if err != nil {
				return apiCallError(err)
			}
			status, ok := raw.(*client.ScreenStatus)
			if !ok {
				return fmt.Errorf("unexpected response stopping screen")
			}
			return writeScreenStatus(config, status)
		},
	}

	statusCmd := &cobra.Command{
		Use:   "status CAPSULE_ID",
		Short: "Show a Capsule's live browser screen status",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			raw, err := api.GetCapsuleScreen(command.Context(), client.GetCapsuleScreenParams{
				CapsuleId: args[0],
			})
			if err != nil {
				return apiCallError(err)
			}
			status, ok := raw.(*client.ScreenStatus)
			if !ok {
				return fmt.Errorf("unexpected response reading screen status")
			}
			return writeScreenStatus(config, status)
		},
	}

	var (
		caption  string
		fullPage bool
	)
	screenshotCmd := &cobra.Command{
		Use:   "screenshot CAPSULE_ID",
		Short: "Capture a proof-of-work PNG screenshot from a Capsule's browser screen",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			body := client.CaptureScreenshotRequest{}
			if caption != "" {
				body.Caption = client.NewOptString(caption)
			}
			if fullPage {
				body.FullPage = client.NewOptBool(true)
			}
			raw, err := api.CaptureCapsuleScreenshot(command.Context(), client.NewOptCaptureScreenshotRequest(body), client.CaptureCapsuleScreenshotParams{
				CapsuleId: args[0],
			})
			if err != nil {
				return apiCallError(err)
			}
			art, ok := raw.(*client.CapsuleMediaArtifact)
			if !ok {
				return fmt.Errorf("unexpected response capturing screenshot")
			}
			if config.json {
				return writeJSON(config.stdout, art)
			}
			_, err = fmt.Fprintf(config.stdout, "%s\t%s\t%d bytes\t%s\n", art.ID, art.MediaType, art.SizeBytes, art.Caption.Or(""))
			return err
		},
	}
	screenshotCmd.Flags().StringVar(&caption, "caption", "", "short proof-of-work caption")
	screenshotCmd.Flags().BoolVar(&fullPage, "full-page", false, "capture the full scrollable page")

	mediaCmd := &cobra.Command{
		Use:   "media",
		Short: "Inspect and download proof-of-work screenshots and WebM clips",
	}

	mediaListCmd := &cobra.Command{
		Use:   "list CAPSULE_ID",
		Short: "List proof-of-work media artifacts for a Capsule",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			raw, err := api.ListCapsuleMedia(command.Context(), client.ListCapsuleMediaParams{
				CapsuleId: args[0],
			})
			if err != nil {
				return apiCallError(err)
			}
			list, ok := raw.(*client.CapsuleMediaList)
			if !ok {
				return fmt.Errorf("unexpected response listing media")
			}
			if config.json {
				return writeJSON(config.stdout, list)
			}
			for _, item := range list.Items {
				_, _ = fmt.Fprintf(config.stdout, "%s\t%s\t%s\t%dB\t%s\t%s\n",
					item.ID, item.Kind, item.CreatedBy, item.SizeBytes, item.UrlPath.Or("-"), item.Caption.Or(""))
			}
			return nil
		},
	}

	var outFile string
	mediaDownloadCmd := &cobra.Command{
		Use:   "download CAPSULE_ID MEDIA_ID",
		Short: "Download one proof-of-work screenshot or WebM clip",
		Args:  cobra.ExactArgs(2),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			raw, err := api.GetCapsuleMedia(command.Context(), client.GetCapsuleMediaParams{
				CapsuleId: args[0],
				MediaId:   args[1],
			})
			if err != nil {
				return apiCallError(err)
			}
			var reader io.Reader
			switch v := raw.(type) {
			case *client.GetCapsuleMediaOKImagePNG:
				reader = v.Data
			case *client.GetCapsuleMediaOKImageWEBP:
				reader = v.Data
			case *client.GetCapsuleMediaOKVideoWebm:
				reader = v.Data
			default:
				return fmt.Errorf("unexpected response downloading media")
			}
			if outFile == "" || outFile == "-" {
				_, err = io.Copy(config.stdout, reader)
				return err
			}
			f, err := os.OpenFile(outFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err := io.Copy(f, reader); err != nil {
				return err
			}
			_, err = fmt.Fprintf(config.stdout, "saved %s\n", outFile)
			return err
		},
	}
	mediaDownloadCmd.Flags().StringVarP(&outFile, "output", "o", "", "output file path (default: stdout)")

	mediaCmd.AddCommand(mediaListCmd, mediaDownloadCmd)
	screen.AddCommand(startCmd, stopCmd, statusCmd, screenshotCmd, mediaCmd)
	return screen
}

func writeScreenStatus(config *cliConfig, status *client.ScreenStatus) error {
	if config.json {
		return writeJSON(config.stdout, status)
	}
	_, err := fmt.Fprintf(config.stdout, "state=%s viewers=%d controller=%t agentDriving=%t recording=%t url=%s\n",
		status.State, status.ActiveViewers, status.HasController, status.AgentDriving, status.Recording, status.CurrentUrl.Or("-"))
	return err
}
