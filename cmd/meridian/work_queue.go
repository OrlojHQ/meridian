package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/OrlojHQ/meridian/pkg/client"
	"github.com/spf13/cobra"
)

// Standing lead work queues (ADR 0070).

func newQueueCommand(config *cliConfig) *cobra.Command {
	queue := &cobra.Command{
		Use:   "queue",
		Short: "Manage a standing lead's merge-driven work queue",
		Long: "Add, reorder, pause, resume, and inspect coding tasks in a standing lead's\n" +
			"merge-driven work queue (ADR 0070).",
	}
	queue.AddCommand(
		newQueueListCommand(config),
		newQueueAddCommand(config),
		newQueuePauseCommand(config, true),
		newQueuePauseCommand(config, false),
		newQueueConfigureCommand(config),
		newQueueCancelCommand(config),
		newQueueRetryCommand(config),
		newQueueReorderCommand(config),
	)
	return queue
}

func newQueueListCommand(config *cliConfig) *cobra.Command {
	return &cobra.Command{
		Use:   "list THREAD_ID",
		Short: "Show a lead Thread's work queue and ordered tasks",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			result, err := api.GetThreadWorkQueue(command.Context(), client.GetThreadWorkQueueParams{ThreadId: args[0]})
			if err != nil {
				return apiCallError(err)
			}
			q, ok := result.(*client.WorkQueue)
			if !ok {
				return responseError(result)
			}
			if config.json {
				return writeJSON(config.stdout, q)
			}
			return writeWorkQueue(config.stdout, q)
		},
	}
}

func newQueueAddCommand(config *cliConfig) *cobra.Command {
	var title, prompt, promptFile, issueRef, afterID, harness, model string
	command := &cobra.Command{
		Use:   "add THREAD_ID --title TITLE [--prompt TEXT | --prompt-file PATH] [--issue REF] [--after ITEM_ID]",
		Short: "Add a coding task to a standing lead's work queue",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			text := prompt
			if promptFile != "" {
				if prompt != "" {
					return fmt.Errorf("use --prompt or --prompt-file, not both")
				}
				var raw []byte
				var err error
				if promptFile == "-" {
					raw, err = io.ReadAll(io.LimitReader(config.stdin, 64<<10+1))
				} else {
					raw, err = os.ReadFile(promptFile)
				}
				if err != nil {
					return err
				}
				text = string(raw)
			}
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			body := client.AddWorkQueueItemRequest{Title: title}
			if text != "" {
				body.Prompt = client.NewOptString(text)
			}
			if issueRef != "" {
				body.IssueRef = client.NewOptString(issueRef)
			}
			if afterID != "" {
				body.AfterItemId = client.NewOptString(afterID)
			}
			if harness != "" {
				body.Harness = client.NewOptString(harness)
			}
			if model != "" {
				body.Model = client.NewOptString(model)
			}
			key, err := idempotencyKey("")
			if err != nil {
				return err
			}
			result, err := api.AddWorkQueueItem(command.Context(), &body, client.AddWorkQueueItemParams{
				ThreadId:       args[0],
				IdempotencyKey: key,
			})
			if err != nil {
				return apiCallError(err)
			}
			item, ok := result.(*client.WorkQueueItem)
			if !ok {
				return responseError(result)
			}
			if config.json {
				return writeJSON(config.stdout, item)
			}
			_, err = fmt.Fprintf(config.stdout, "%s\t%s\t%s\n", item.ID, item.State, item.Title)
			return err
		},
	}
	flags := command.Flags()
	flags.StringVar(&title, "title", "", "short single-line task title")
	flags.StringVar(&prompt, "prompt", "", "task prompt for the lead/subagent")
	flags.StringVar(&promptFile, "prompt-file", "", "read the prompt from a file, or - for stdin")
	flags.StringVar(&issueRef, "issue", "", "optional GitHub issue reference (e.g. #316 or URL)")
	flags.StringVar(&afterID, "after", "", "optional queue item ID that must merge first")
	flags.StringVar(&harness, "harness", "", "optional structured harness override")
	flags.StringVar(&model, "model", "", "optional model override")
	_ = command.MarkFlagRequired("title")
	return command
}

func newQueuePauseCommand(config *cliConfig, pause bool) *cobra.Command {
	use, short := "resume THREAD_ID", "Resume a paused work queue"
	if pause {
		use, short = "pause THREAD_ID", "Pause a lead Thread's work queue"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			currentRes, err := api.GetThreadWorkQueue(command.Context(), client.GetThreadWorkQueueParams{ThreadId: args[0]})
			if err != nil {
				return apiCallError(err)
			}
			current, ok := currentRes.(*client.WorkQueue)
			if !ok {
				return responseError(currentRes)
			}
			body := client.UpdateWorkQueueRequest{
				Paused:                  client.NewOptBool(pause),
				ExpectedResourceVersion: client.NewOptInt64(current.ResourceVersion),
			}
			key, err := idempotencyKey("")
			if err != nil {
				return err
			}
			res, err := api.UpdateThreadWorkQueue(command.Context(), &body, client.UpdateThreadWorkQueueParams{
				ThreadId:       args[0],
				IdempotencyKey: key,
			})
			if err != nil {
				return apiCallError(err)
			}
			q, ok := res.(*client.WorkQueue)
			if !ok {
				return responseError(res)
			}
			if config.json {
				return writeJSON(config.stdout, q)
			}
			return writeWorkQueue(config.stdout, q)
		},
	}
}

func newQueueConfigureCommand(config *cliConfig) *cobra.Command {
	var maxConcurrent, failureThreshold int
	command := &cobra.Command{
		Use:   "configure THREAD_ID [--max-concurrent N] [--failure-threshold N]",
		Short: "Configure concurrency and failure pause limits on a lead's work queue",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			if !command.Flags().Changed("max-concurrent") && !command.Flags().Changed("failure-threshold") {
				return fmt.Errorf("pass --max-concurrent and/or --failure-threshold")
			}
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			currentRes, err := api.GetThreadWorkQueue(command.Context(), client.GetThreadWorkQueueParams{ThreadId: args[0]})
			if err != nil {
				return apiCallError(err)
			}
			current, ok := currentRes.(*client.WorkQueue)
			if !ok {
				return responseError(currentRes)
			}
			body := client.UpdateWorkQueueRequest{
				ExpectedResourceVersion: client.NewOptInt64(current.ResourceVersion),
			}
			if command.Flags().Changed("max-concurrent") {
				body.MaxConcurrent = client.NewOptInt(maxConcurrent)
			}
			if command.Flags().Changed("failure-threshold") {
				body.FailurePauseThreshold = client.NewOptInt(failureThreshold)
			}
			key, err := idempotencyKey("")
			if err != nil {
				return err
			}
			res, err := api.UpdateThreadWorkQueue(command.Context(), &body, client.UpdateThreadWorkQueueParams{
				ThreadId:       args[0],
				IdempotencyKey: key,
			})
			if err != nil {
				return apiCallError(err)
			}
			q, ok := res.(*client.WorkQueue)
			if !ok {
				return responseError(res)
			}
			if config.json {
				return writeJSON(config.stdout, q)
			}
			return writeWorkQueue(config.stdout, q)
		},
	}
	command.Flags().IntVar(&maxConcurrent, "max-concurrent", 1, "active subagents/open PRs allowed at once (1 to 8)")
	command.Flags().IntVar(&failureThreshold, "failure-threshold", 2, "consecutive failures before auto-pausing (1 to 10)")
	return command
}

func newQueueCancelCommand(config *cliConfig) *cobra.Command {
	return newQueueItemStateCommand(config, "cancel", "Skip/cancel a queued or active task", client.UpdateWorkQueueItemRequestStateSkipped)
}

func newQueueRetryCommand(config *cliConfig) *cobra.Command {
	return newQueueItemStateCommand(config, "retry", "Re-queue a failed or skipped task", client.UpdateWorkQueueItemRequestStateQueued)
}

func newQueueItemStateCommand(
	config *cliConfig, verb, short string, state client.UpdateWorkQueueItemRequestState,
) *cobra.Command {
	return &cobra.Command{
		Use:   verb + " THREAD_ID ITEM_ID",
		Short: short,
		Args:  cobra.ExactArgs(2),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			currentRes, err := api.GetThreadWorkQueue(command.Context(), client.GetThreadWorkQueueParams{ThreadId: args[0]})
			if err != nil {
				return apiCallError(err)
			}
			current, ok := currentRes.(*client.WorkQueue)
			if !ok {
				return responseError(currentRes)
			}
			var version int64
			for _, item := range current.Items {
				if item.ID == args[1] {
					version = item.ResourceVersion
					break
				}
			}
			if version == 0 {
				return fmt.Errorf("queue item %q not found", args[1])
			}
			body := client.UpdateWorkQueueItemRequest{
				State:                   client.NewOptUpdateWorkQueueItemRequestState(state),
				ExpectedResourceVersion: version,
			}
			key, err := idempotencyKey("")
			if err != nil {
				return err
			}
			res, err := api.UpdateWorkQueueItem(command.Context(), &body, client.UpdateWorkQueueItemParams{
				ThreadId:       args[0],
				ItemId:         args[1],
				IdempotencyKey: key,
			})
			if err != nil {
				return apiCallError(err)
			}
			item, ok := res.(*client.WorkQueueItem)
			if !ok {
				return responseError(res)
			}
			if config.json {
				return writeJSON(config.stdout, item)
			}
			_, err = fmt.Fprintf(config.stdout, "%s\t%s\t%s\n", item.ID, item.State, item.Title)
			return err
		},
	}
}

func newQueueReorderCommand(config *cliConfig) *cobra.Command {
	return &cobra.Command{
		Use:   "reorder THREAD_ID ITEM_ID...",
		Short: "Set the item order for a standing lead's work queue",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(command *cobra.Command, args []string) error {
			api, err := newAPI(config)
			if err != nil {
				return err
			}
			currentRes, err := api.GetThreadWorkQueue(command.Context(), client.GetThreadWorkQueueParams{ThreadId: args[0]})
			if err != nil {
				return apiCallError(err)
			}
			current, ok := currentRes.(*client.WorkQueue)
			if !ok {
				return responseError(currentRes)
			}
			body := client.ReorderWorkQueueRequest{
				ItemIds:                 args[1:],
				ExpectedResourceVersion: current.ResourceVersion,
			}
			key, err := idempotencyKey("")
			if err != nil {
				return err
			}
			res, err := api.ReorderWorkQueue(command.Context(), &body, client.ReorderWorkQueueParams{
				ThreadId:       args[0],
				IdempotencyKey: key,
			})
			if err != nil {
				return apiCallError(err)
			}
			q, ok := res.(*client.WorkQueue)
			if !ok {
				return responseError(res)
			}
			if config.json {
				return writeJSON(config.stdout, q)
			}
			return writeWorkQueue(config.stdout, q)
		},
	}
}

func writeWorkQueue(out io.Writer, q *client.WorkQueue) error {
	status := "active"
	if q.Paused {
		status = "paused"
		if q.PauseReason.Set {
			status += " (" + string(q.PauseReason.Value) + ")"
		}
	}
	if _, err := fmt.Fprintf(out, "Queue: %s · maxConcurrent %d (effective %d) · failureThreshold %d · %d done · %d PR open · %d in progress · %d queued\n",
		status, q.MaxConcurrent, q.EffectiveMaxConcurrent, q.FailurePauseThreshold,
		q.Summary.Done, q.Summary.PrOpen, q.Summary.InProgress, q.Summary.Queued); err != nil {
		return err
	}
	for _, item := range q.Items {
		var meta []string
		if item.AfterItemId.Set && item.AfterItemId.Value != "" {
			meta = append(meta, "after:"+item.AfterItemId.Value)
		}
		if item.PullNumber.Set && item.PullNumber.Value > 0 {
			meta = append(meta, fmt.Sprintf("PR#%d", item.PullNumber.Value))
		}
		if item.IssueRef.Set && item.IssueRef.Value != "" {
			meta = append(meta, item.IssueRef.Value)
		}
		suffix := ""
		if len(meta) > 0 {
			suffix = "\t" + strings.Join(meta, " ")
		}
		if _, err := fmt.Fprintf(out, "%d\t%s\t%s\t%s%s\n", item.Position+1, item.ID, item.State, item.Title, suffix); err != nil {
			return err
		}
	}
	return nil
}
