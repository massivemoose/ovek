package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/massivemoose/ovek/internal/brainapi"
	"github.com/massivemoose/ovek/internal/cli/client"
	"github.com/massivemoose/ovek/internal/cli/command"
	"github.com/massivemoose/ovek/internal/cli/config"
	"github.com/massivemoose/ovek/internal/cli/output"
)

type projectCommand struct {
	stdout  io.Writer
	config  *config.Store
	prompts prompter
}

func newProjectCommand(stdout io.Writer, store *config.Store, prompts prompter) command.Command {
	return &projectCommand{stdout, store, prompts}
}
func (*projectCommand) Name() string    { return "project" }
func (*projectCommand) Summary() string { return "Manage project settings and application tokens" }
func (*projectCommand) Usage(w io.Writer) {
	fmt.Fprintln(w, "Usage:\n  ovek project settings get <project>\n  ovek project settings set <project> --database-mode pocketbase|none [--create]\n  ovek project token create <project> --label <label> --scopes workflow:read,workflow:run:<name>\n  ovek project token list <project>\n  ovek project token rm <project> <token-id>")
}
func (cmd *projectCommand) Run(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "token" {
		return cmd.runToken(ctx, args[1:])
	}
	if len(args) < 2 || args[0] != "settings" {
		return command.ErrUsage
	}
	var request brainapi.SetProjectSettingsRequest
	var project string
	switch args[1] {
	case "get":
		parsed, err := ovekCommand("project", "settings", "get").Positionals(1, 1, "project").Parse(args[2:])
		if err != nil {
			return normalizeChompError(err)
		}
		project = parsed.Positional(0)
	case "set":
		parsed, err := ovekCommand("project", "settings", "set").String("database-mode").Bool("create").Positionals(1, 1, "project").Parse(args[2:])
		if err != nil {
			return normalizeChompError(err)
		}
		project = parsed.Positional(0)
		request = brainapi.SetProjectSettingsRequest{DatabaseMode: parsed.String("database-mode"), Create: parsed.Bool("create")}
		if request.DatabaseMode != brainapi.DatabaseModeNone && request.DatabaseMode != brainapi.DatabaseModePocketBase {
			return fmt.Errorf("--database-mode must be pocketbase or none")
		}
	default:
		return command.ErrUsage
	}
	brainClient, _, err := loadConfiguredClient(cmd.config, "")
	if err != nil {
		return err
	}
	var settings brainapi.ProjectSettings
	if args[1] == "get" {
		settings, err = brainClient.GetProjectSettings(ctx, project)
	} else {
		settings, err = brainClient.SetProjectSettings(ctx, project, request)
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.Code == "reauth_required" {
			password, promptErr := cmd.prompts.PromptPassword("Password: ")
			if promptErr != nil {
				return promptErr
			}
			reauth, reauthErr := brainClient.Reauth(ctx, password)
			if reauthErr != nil {
				return reauthErr
			}
			brainClient.SetReauthToken(reauth.ReauthToken)
			settings, err = brainClient.SetProjectSettings(ctx, project, request)
		}
	}
	if err != nil {
		return err
	}
	output.WriteKeyValues(cmd.stdout, [][2]string{{"Project", project}, {"Database Mode", settings.DatabaseMode}, {"Version", fmt.Sprint(settings.Version)}})
	return nil
}
