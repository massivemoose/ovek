package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/massivemoose/chomp"
	"github.com/massivemoose/ovek/internal/brainapi"
	"github.com/massivemoose/ovek/internal/cli/client"
	"github.com/massivemoose/ovek/internal/cli/command"
	"github.com/massivemoose/ovek/internal/cli/config"
	"github.com/massivemoose/ovek/internal/cli/output"
)

const workflowStatusLimit = 20

type workflowCommand struct {
	stdout  io.Writer
	config  *config.Store
	prompts prompter
}

func newWorkflowCommand(stdout io.Writer, store *config.Store, prompts prompter) command.Command {
	return &workflowCommand{stdout: stdout, config: store, prompts: prompts}
}

func (cmd *workflowCommand) Name() string { return "workflow" }

func (cmd *workflowCommand) Summary() string { return "Manage async workflows" }

func (cmd *workflowCommand) Run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return command.ErrUsage
	}
	brainClient, _, err := loadConfiguredClient(cmd.config, "")
	if err != nil {
		return err
	}

	switch args[0] {
	case "set":
		return cmd.runSet(ctx, brainClient, args[1:])
	case "run":
		return cmd.runRun(ctx, brainClient, args[1:])
	case "list":
		return cmd.runList(ctx, brainClient, args[1:])
	case "status":
		return cmd.runStatus(ctx, brainClient, args[1:])
	case "logs":
		return cmd.runLogs(ctx, brainClient, args[1:])
	case "rm":
		return cmd.runRemove(ctx, brainClient, args[1:])
	case "token":
		return cmd.runToken(ctx, brainClient, args[1:])
	default:
		return fmt.Errorf("unknown workflow subcommand %q", args[0])
	}
}

func (cmd *workflowCommand) Usage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "Usage:\n  ovek workflow set <project> <name> --image <capsule-ref> [--schedule '<cron>'] [--timezone <IANA-name>] [--timeout <duration>] [--command <executable>] [--args-json '<JSON array>']\n  ovek workflow run <project> <name>\n  ovek workflow list <project>\n  ovek workflow status <project> [<name>]\n  ovek workflow logs <project> <run-id> [--follow|--no-follow]\n  ovek workflow token create <project> <workflow> --label <label>\n  ovek workflow token list <project> <workflow>\n  ovek workflow token rm <project> <workflow> <token-id>\n  ovek workflow rm <project> <name>\n")
}

func (cmd *workflowCommand) runSet(ctx context.Context, brainClient *client.Client, args []string) error {
	setArgs, err := parseWorkflowSetArgs(args)
	if err != nil {
		return err
	}

	request := brainapi.UpsertWorkflowRequest{ImageRef: setArgs.imageRef, Schedule: setArgs.schedule, Command: setArgs.command, ScheduleTimezone: setArgs.timezone, Timeout: setArgs.timeout}
	if setArgs.args != nil {
		request.Args = &setArgs.args
	}
	workflow, err := runReauthMutation(ctx, brainClient, cmd.prompts, func() (brainapi.Workflow, error) {
		return brainClient.UpsertWorkflow(ctx, setArgs.projectName, setArgs.workflowName, request)
	})
	if err != nil {
		return err
	}

	output.WriteSection(cmd.stdout, "Workflow")
	output.WriteKeyValues(cmd.stdout, workflowDefinitionPairs(workflow))
	output.WriteKeyValues(cmd.stdout, workflowExecutionPairs(workflow.Command, workflow.Args))
	return nil
}

type workflowSetArgs struct {
	projectName  string
	workflowName string
	imageRef     string
	schedule     string
	command      *string
	args         brainapi.WorkflowArgs
	timezone     string
	timeout      *string
}

func parseWorkflowSetArgs(args []string) (workflowSetArgs, error) {
	parsed, err := ovekCommand("workflow", "set").
		String("image", chomp.Required()).
		String("schedule").
		String("timezone").
		String("timeout").
		String("command").
		String("args-json").
		Positionals(2, 2, "project", "name").
		Parse(args)
	if err != nil {
		return workflowSetArgs{}, normalizeChompError(err)
	}
	zone := parsed.String("timezone")
	if zone != "" {
		if zone == "Local" {
			return workflowSetArgs{}, fmt.Errorf("--timezone must be an explicit IANA location")
		}
		if _, err := time.LoadLocation(zone); err != nil {
			return workflowSetArgs{}, fmt.Errorf("invalid --timezone: %w", err)
		}
	}
	var timeout *string
	if parsed.IsSet("timeout") {
		value := parsed.String("timeout")
		duration, err := time.ParseDuration(value)
		if err != nil || duration <= 0 {
			return workflowSetArgs{}, fmt.Errorf("--timeout must be a positive Go duration")
		}
		value = duration.String()
		timeout = &value
	}
	var commandOverride *string
	if parsed.IsSet("command") {
		value := parsed.String("command")
		commandOverride = &value
	}
	var executionArgs brainapi.WorkflowArgs
	if parsed.IsSet("args-json") {
		raw := strings.TrimSpace(parsed.String("args-json"))
		if raw == "null" {
			return workflowSetArgs{}, fmt.Errorf("--args-json must be an array of strings")
		}
		if err := json.Unmarshal([]byte(raw), &executionArgs); err != nil {
			return workflowSetArgs{}, fmt.Errorf("invalid --args-json: %w", err)
		}
	}
	if err := brainapi.ValidateWorkflowExecution(commandOverride, executionArgs); err != nil {
		return workflowSetArgs{}, err
	}
	return workflowSetArgs{
		command: commandOverride, args: executionArgs, timezone: zone, timeout: timeout,
		projectName:  parsed.Positional(0),
		workflowName: parsed.Positional(1),
		imageRef:     parsed.String("image"),
		schedule:     parsed.String("schedule"),
	}, nil
}

func (cmd *workflowCommand) runRun(ctx context.Context, brainClient *client.Client, args []string) error {
	flagSet := flag.NewFlagSet("ovek workflow run", flag.ContinueOnError)
	flagSet.SetOutput(io.Discard)
	if err := flagSet.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return command.ErrUsage
		}
		return err
	}
	if flagSet.NArg() != 2 {
		return fmt.Errorf("ovek workflow run requires <project> and <name>")
	}
	projectName := flagSet.Arg(0)
	run, err := brainClient.CreateWorkflowRun(ctx, projectName, flagSet.Arg(1), brainapi.CreateWorkflowRunRequest{TriggerType: brainapi.WorkflowRunTriggerManual})
	if err != nil {
		return err
	}

	output.WriteSection(cmd.stdout, "Workflow Run")
	output.WriteKeyValues(cmd.stdout, workflowRunPairs(run))
	_, _ = fmt.Fprintln(cmd.stdout)
	output.WriteSection(cmd.stdout, "Logs")
	if err := streamWorkflowLogs(ctx, cmd.stdout, brainClient, projectName, run.ID); err != nil {
		return err
	}

	finalRun, err := brainClient.GetWorkflowRun(ctx, projectName, run.ID)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(cmd.stdout)
	output.WriteSection(cmd.stdout, "Result")
	output.WriteKeyValues(cmd.stdout, workflowRunPairs(finalRun))
	if finalRun.ErrorMessage != "" {
		_, _ = fmt.Fprintf(cmd.stdout, "Error   %s\n", finalRun.ErrorMessage)
	}
	if finalRun.Status != brainapi.WorkflowRunStatusSucceeded {
		if finalRun.ErrorMessage != "" {
			return fmt.Errorf("workflow run failed: %s", finalRun.ErrorMessage)
		}
		return fmt.Errorf("workflow run finished with status %s", finalRun.Status)
	}
	return nil
}

func (cmd *workflowCommand) runList(ctx context.Context, brainClient *client.Client, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("ovek workflow list requires <project>")
	}
	workflows, err := brainClient.ListWorkflows(ctx, args[0])
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(workflows))
	for _, workflow := range workflows {
		rows = append(rows, []string{workflow.Name, workflow.SourceImageRef, valueOrDash(workflow.Schedule), workflowTimezone(workflow.ScheduleTimezone), valueOrDash(workflow.NextScheduledAt), fmt.Sprintf("%t", workflow.Enabled)})
	}
	output.WriteTable(cmd.stdout, []string{"Name", "Image", "Schedule", "Timezone", "Next (UTC)", "Enabled"}, rows)
	return nil
}

func (cmd *workflowCommand) runStatus(ctx context.Context, brainClient *client.Client, args []string) error {
	if len(args) != 1 && len(args) != 2 {
		return fmt.Errorf("ovek workflow status requires <project> [<name>]")
	}
	projectName := args[0]
	if len(args) == 2 {
		workflows, err := brainClient.ListWorkflows(ctx, projectName)
		if err != nil {
			return err
		}
		for _, workflow := range workflows {
			if workflow.Name == args[1] {
				output.WriteSection(cmd.stdout, "Workflow")
				output.WriteKeyValues(cmd.stdout, workflowDefinitionPairs(workflow))
				output.WriteKeyValues(cmd.stdout, workflowExecutionPairs(workflow.Command, workflow.Args))
				break
			}
		}
	}
	runs, err := brainClient.ListWorkflowRuns(ctx, projectName, workflowStatusLimit)
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(runs))
	for _, run := range runs {
		if len(args) == 2 && run.WorkflowName != args[1] {
			continue
		}
		rows = append(rows, []string{run.ID, run.WorkflowName, run.TriggerType, run.Status, valueOrDash(run.CreatedAt), valueOrDash(run.FinishedAt)})
	}
	if len(args) == 2 {
		_, _ = fmt.Fprintln(cmd.stdout)
	}
	output.WriteSection(cmd.stdout, "Runs")
	output.WriteTable(cmd.stdout, []string{"Run", "Workflow", "Trigger", "Status", "Created", "Finished"}, rows)
	return nil
}

func (cmd *workflowCommand) runLogs(ctx context.Context, brainClient *client.Client, args []string) error {
	follow, positionals, err := parseWorkflowLogsArgs(args)
	if err != nil {
		return err
	}
	if len(positionals) != 2 {
		return fmt.Errorf("ovek workflow logs requires <project> and <run-id>")
	}
	if !follow {
		logs, err := brainClient.GetWorkflowRunLogs(ctx, positionals[0], positionals[1])
		if err != nil {
			return err
		}
		_, _ = cmd.stdout.Write(logs)
		return nil
	}
	return streamWorkflowLogs(ctx, cmd.stdout, brainClient, positionals[0], positionals[1])
}

func (cmd *workflowCommand) runRemove(ctx context.Context, brainClient *client.Client, args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("ovek workflow rm requires <project> and <name>")
	}
	_, err := runReauthMutation(ctx, brainClient, cmd.prompts, func() (struct{}, error) {
		return struct{}{}, brainClient.DeleteWorkflow(ctx, args[0], args[1])
	})
	if err != nil {
		return err
	}
	output.WriteSuccess(cmd.stdout, fmt.Sprintf("Workflow %s removed from %s.", args[1], args[0]))
	return nil
}

func (cmd *workflowCommand) runToken(ctx context.Context, brainClient *client.Client, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("ovek workflow token requires create, list, or rm")
	}
	switch args[0] {
	case "create":
		return cmd.runTokenCreate(ctx, brainClient, args[1:])
	case "list":
		return cmd.runTokenList(ctx, brainClient, args[1:])
	case "rm":
		return cmd.runTokenRemove(ctx, brainClient, args[1:])
	default:
		return fmt.Errorf("unknown workflow token subcommand %q", args[0])
	}
}

func (cmd *workflowCommand) runTokenCreate(ctx context.Context, brainClient *client.Client, args []string) error {
	tokenArgs, err := parseWorkflowTokenCreateArgs(args)
	if err != nil {
		return err
	}
	token, err := runReauthMutation(ctx, brainClient, cmd.prompts, func() (brainapi.CreateWorkflowTriggerTokenResponse, error) {
		return brainClient.CreateWorkflowTriggerToken(ctx, tokenArgs.projectName, tokenArgs.workflowName, brainapi.CreateWorkflowTriggerTokenRequest{Label: tokenArgs.label})
	})
	if err != nil {
		return err
	}

	output.WriteSection(cmd.stdout, "Workflow Token")
	output.WriteKeyValues(cmd.stdout, [][2]string{
		{"Project", token.ProjectName},
		{"Workflow", token.WorkflowName},
		{"Token ID", token.ID},
		{"Label", token.Label},
		{"Token", token.Token},
		{"Created", token.CreatedAt},
	})
	output.WriteWarning(cmd.stdout, "This token is shown once. Store it as a project secret before closing this terminal.")
	return nil
}

type workflowTokenCreateArgs struct {
	projectName  string
	workflowName string
	label        string
}

func parseWorkflowTokenCreateArgs(args []string) (workflowTokenCreateArgs, error) {
	parsed, err := ovekCommand("workflow", "token", "create").
		String("label", chomp.Required()).
		Positionals(2, 2, "project", "workflow").
		Parse(args)
	if err != nil {
		return workflowTokenCreateArgs{}, normalizeChompError(err)
	}
	return workflowTokenCreateArgs{
		projectName:  parsed.Positional(0),
		workflowName: parsed.Positional(1),
		label:        parsed.String("label"),
	}, nil
}

func (cmd *workflowCommand) runTokenList(ctx context.Context, brainClient *client.Client, args []string) error {
	projectName, workflowName, err := parseWorkflowTokenProjectArgs("list", args)
	if err != nil {
		return err
	}
	tokens, err := brainClient.ListWorkflowTriggerTokens(ctx, projectName, workflowName)
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(tokens))
	for _, token := range tokens {
		rows = append(rows, []string{token.ID, token.Label, valueOrDash(token.CreatedAt), valueOrDash(token.LastUsedAt), valueOrDash(token.RevokedAt)})
	}
	output.WriteTable(cmd.stdout, []string{"Token ID", "Label", "Created", "Last Used", "Revoked"}, rows)
	return nil
}

func parseWorkflowTokenProjectArgs(subcommand string, args []string) (string, string, error) {
	parsed, err := ovekCommand("workflow", "token", subcommand).
		Positionals(2, 2, "project", "workflow").
		Parse(args)
	if err != nil {
		return "", "", normalizeChompError(err)
	}
	return parsed.Positional(0), parsed.Positional(1), nil
}

func (cmd *workflowCommand) runTokenRemove(ctx context.Context, brainClient *client.Client, args []string) error {
	tokenArgs, err := parseWorkflowTokenRemoveArgs(args)
	if err != nil {
		return err
	}
	_, err = runReauthMutation(ctx, brainClient, cmd.prompts, func() (struct{}, error) {
		return struct{}{}, brainClient.DeleteWorkflowTriggerToken(ctx, tokenArgs.projectName, tokenArgs.workflowName, tokenArgs.tokenID)
	})
	if err != nil {
		return err
	}
	output.WriteSuccess(cmd.stdout, fmt.Sprintf("Workflow token %s removed from %s/%s.", tokenArgs.tokenID, tokenArgs.projectName, tokenArgs.workflowName))
	return nil
}

type workflowTokenRemoveArgs struct {
	projectName  string
	workflowName string
	tokenID      string
}

func parseWorkflowTokenRemoveArgs(args []string) (workflowTokenRemoveArgs, error) {
	parsed, err := ovekCommand("workflow", "token", "rm").
		Positionals(3, 3, "project", "workflow", "token-id").
		Parse(args)
	if err != nil {
		return workflowTokenRemoveArgs{}, normalizeChompError(err)
	}
	return workflowTokenRemoveArgs{
		projectName:  parsed.Positional(0),
		workflowName: parsed.Positional(1),
		tokenID:      parsed.Positional(2),
	}, nil
}

func streamWorkflowLogs(ctx context.Context, stdout io.Writer, brainClient *client.Client, projectName string, runID string) error {
	stream, err := brainClient.StreamWorkflowRunLogs(ctx, projectName, runID)
	if err != nil {
		return err
	}
	defer stream.Close()

	if err := client.ReadSSEData(stream, func(line string) error {
		_, writeErr := fmt.Fprintln(stdout, line)
		return writeErr
	}); err != nil {
		return fmt.Errorf("stream workflow logs: %w", err)
	}
	return nil
}

func parseWorkflowLogsArgs(args []string) (bool, []string, error) {
	follow := true
	parsed, err := ovekCommand("workflow", "logs").
		Bool("follow").
		Bool("no-follow").
		Positionals(2, 2, "project", "run-id").
		Parse(args)
	if err != nil {
		return false, nil, normalizeChompError(err)
	}
	switch parsed.LastFlag("follow", "no-follow") {
	case "follow":
		follow = true
	case "no-follow":
		follow = false
	}
	return follow, parsed.Positionals(), nil
}

func workflowExecutionPairs(command *string, args brainapi.WorkflowArgs) [][2]string {
	executable := "image default"
	if command != nil {
		executable = *command
	}
	arguments := "image default"
	if args != nil {
		encoded, _ := json.Marshal(args)
		arguments = string(encoded)
	}
	return [][2]string{{"Command", executable}, {"Args", arguments}}
}

func workflowTimezone(zone string) string {
	if zone == "" {
		return "UTC"
	}
	return zone
}

func workflowDefinitionPairs(workflow brainapi.Workflow) [][2]string {
	return [][2]string{
		{"Project", workflow.ProjectName},
		{"Name", workflow.Name},
		{"Image", workflow.SourceImageRef},
		{"Digest", valueOrDash(workflow.ResolvedRepoDigest)},
		{"Runtime Image", valueOrDash(workflow.RuntimeImageID)},
		{"Schedule", valueOrDash(workflow.Schedule)},
		{"Timezone", workflowTimezone(workflow.ScheduleTimezone)}, {"Next (UTC)", valueOrDash(workflow.NextScheduledAt)}, {"Timeout", timeoutSummary(workflow.Timeout)},
		{"Enabled", fmt.Sprintf("%t", workflow.Enabled)},
	}
}

func timeoutSummary(value *string) string {
	if value == nil {
		return "install default"
	}
	return *value
}

func workflowRunPairs(run brainapi.WorkflowRun) [][2]string {
	exitCode := "-"
	if run.ExitCode != nil {
		exitCode = fmt.Sprintf("%d", *run.ExitCode)
	}
	return append([][2]string{
		{"Project", run.ProjectName},
		{"Workflow", run.WorkflowName},
		{"Run", run.ID},
		{"Trigger", run.TriggerType},
		{"Status", run.Status},
		{"Exit Code", exitCode},
		{"Created", valueOrDash(run.CreatedAt)},
		{"Started", valueOrDash(run.StartedAt)}, {"Timeout", valueOrDash(run.Timeout)},
		{"Finished", valueOrDash(run.FinishedAt)},
	}, workflowExecutionPairs(run.Command, run.Args)...)
}
