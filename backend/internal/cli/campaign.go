package cli

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

func newCampaignCommand(ctx *commandContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "campaign",
		Short: "Inspect and nudge a project's campaign",
	}
	cmd.AddCommand(newCampaignNudgeGoalsCommand(ctx))
	cmd.AddCommand(newCampaignStatusCommand(ctx))
	cmd.AddCommand(newCampaignReceiptCommand(ctx))
	return cmd
}

func newCampaignReceiptCommand(ctx *commandContext) *cobra.Command {
	var reviewed, preview bool
	cmd := &cobra.Command{
		Use:   "receipt <project-id> <issue-id> <bundle>",
		Short: "Verify or import a locally reviewed campaign receipt",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !reviewed {
				return usageError{errors.New("--reviewed requires inspecting the assigned reviewer's evidence first")}
			}
			id := url.PathEscape(strings.TrimSpace(args[0]))
			body := map[string]any{"issue_id": args[1], "bundle": args[2], "reviewed": true, "preview": preview}
			var result json.RawMessage
			if err := ctx.postJSON(cmd.Context(), "projects/"+id+"/campaign/receipts", body, &result); err != nil {
				return err
			}
			return writeJSON(cmd.OutOrStdout(), result)
		},
	}
	cmd.Flags().BoolVar(&reviewed, "reviewed", false, "Attest that you inspected the assigned reviewer's evidence")
	cmd.Flags().BoolVar(&preview, "preview", false, "Verify the bundle without importing it")
	return cmd
}

func newCampaignNudgeGoalsCommand(ctx *commandContext) *cobra.Command {
	return &cobra.Command{
		Use:   "nudge-goals <project-id>",
		Short: "Set missing native Codex goals for a project's workers",
		Args:  campaignProjectIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			id := url.PathEscape(strings.TrimSpace(args[0]))
			var result json.RawMessage
			if err := ctx.postJSON(cmd.Context(), "projects/"+id+"/campaign/nudge", map[string]any{}, &result); err != nil {
				return err
			}
			return writeJSON(cmd.OutOrStdout(), result)
		},
	}
}

func newCampaignStatusCommand(ctx *commandContext) *cobra.Command {
	return &cobra.Command{
		Use:   "status <project-id>",
		Short: "Read a project's campaign status",
		Args:  campaignProjectIDArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			id := url.PathEscape(strings.TrimSpace(args[0]))
			var result json.RawMessage
			if err := ctx.getJSON(cmd.Context(), "projects/"+id+"/campaign", &result); err != nil {
				return err
			}
			return writeJSON(cmd.OutOrStdout(), result)
		},
	}
}

func campaignProjectIDArg(cmd *cobra.Command, args []string) error {
	if err := cobra.ExactArgs(1)(cmd, args); err != nil {
		return usageError{err}
	}
	if strings.TrimSpace(args[0]) == "" {
		return usageError{errors.New("usage: campaign project id is required")}
	}
	return nil
}
