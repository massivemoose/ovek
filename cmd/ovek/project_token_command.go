package main

import (
	"context"
	"strings"

	"github.com/massivemoose/chomp"
	"github.com/massivemoose/ovek/internal/brainapi"
	"github.com/massivemoose/ovek/internal/cli/command"
	"github.com/massivemoose/ovek/internal/cli/output"
)

func (cmd *projectCommand) runToken(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return command.ErrUsage
	}
	var project, id string
	var request brainapi.CreateProjectTokenRequest
	switch args[0] {
	case "create":
		parsed, err := ovekCommand("project", "token", "create").String("label", chomp.Required()).String("scopes", chomp.Required()).Positionals(1, 1, "project").Parse(args[1:])
		if err != nil {
			return normalizeChompError(err)
		}
		scopes, err := brainapi.NormalizeProjectTokenScopes(strings.Split(parsed.String("scopes"), ","))
		if err != nil {
			return err
		}
		project = parsed.Positional(0)
		request = brainapi.CreateProjectTokenRequest{Label: parsed.String("label"), Scopes: scopes}
	case "list":
		parsed, err := ovekCommand("project", "token", "list").Positionals(1, 1, "project").Parse(args[1:])
		if err != nil {
			return normalizeChompError(err)
		}
		project = parsed.Positional(0)
	case "rm":
		parsed, err := ovekCommand("project", "token", "rm").Positionals(2, 2, "project", "token-id").Parse(args[1:])
		if err != nil {
			return normalizeChompError(err)
		}
		project = parsed.Positional(0)
		id = parsed.Positional(1)
	default:
		return command.ErrUsage
	}
	c, _, err := loadConfiguredClient(cmd.config, "")
	if err != nil {
		return err
	}
	switch args[0] {
	case "create":
		t, err := runReauthMutation(ctx, c, cmd.prompts, func() (brainapi.CreateProjectTokenResponse, error) {
			return c.CreateProjectToken(ctx, project, request)
		})
		if err != nil {
			return err
		}
		output.WriteKeyValues(cmd.stdout, [][2]string{{"Project", t.ProjectName}, {"Token ID", t.ID}, {"Label", t.Label}, {"Scopes", strings.Join(t.Scopes, ", ")}, {"Token", t.Token}})
		output.WriteNote(cmd.stdout, "Save this token securely; it is shown only once.")
	case "list":
		tokens, err := c.ListProjectTokens(ctx, project)
		if err != nil {
			return err
		}
		if len(tokens) == 0 {
			output.WriteNote(cmd.stdout, "No project tokens.")
			return nil
		}
		rows := make([][]string, 0, len(tokens))
		for _, t := range tokens {
			rows = append(rows, []string{t.ID, t.Label, strings.Join(t.Scopes, ", "), valueOrDash(t.CreatedAt), valueOrDash(t.LastUsedAt), valueOrDash(t.RevokedAt)})
		}
		output.WriteTable(cmd.stdout, []string{"ID", "Label", "Scopes", "Created", "Last Used", "Revoked"}, rows)
	case "rm":
		_, err := runReauthMutation(ctx, c, cmd.prompts, func() (struct{}, error) { return struct{}{}, c.DeleteProjectToken(ctx, project, id) })
		if err != nil {
			return err
		}
		output.WriteNote(cmd.stdout, "Project token revoked.")
	}
	return nil
}
