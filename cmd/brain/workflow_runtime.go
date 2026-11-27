package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/massivemoose/ovek/internal/brainapi"
	"io"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	dockercontainer "github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	dockernetwork "github.com/docker/docker/api/types/network"
	"github.com/docker/docker/pkg/stdcopy"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	workflowStopTimeoutSeconds   = 45
	workflowPayloadContainerPath = "/var/run/ovek/workflow-payload.json"
)

type workflowContainerSpec struct {
	Name             string
	Config           *dockercontainer.Config
	HostConfig       *dockercontainer.HostConfig
	NetworkingConfig *dockernetwork.NetworkingConfig
}

func workflowContainerName(projectName string, workflowName string, runID string) string {
	return "ovek-" + projectName + "-wf-" + runID
}

func workflowContainerEnv(run workflowRun, env []string) []string {
	builtins := append(appEnvironment(nil, run.DatabaseMode), []string{
		"OVEK_PROJECT=" + run.ProjectName,
		"OVEK_WORKFLOW=" + run.WorkflowName,
		"OVEK_WORKFLOW_RUN_ID=" + run.ID,
		"OVEK_WORKFLOW_RUN_CREATED_AT=" + run.CreatedAt,
		"OVEK_WORKFLOW_PAYLOAD_FILE=" + workflowPayloadContainerPath,
	}...)
	for _, entry := range env {
		// The persisted queue timestamp must not be replaced by project configuration.
		if key, _, _ := strings.Cut(entry, "="); key != "OVEK_WORKFLOW_RUN_CREATED_AT" {
			builtins = append(builtins, entry)
		}
	}
	return builtins
}

func newWorkflowContainerSpec(run workflowRun, imageRef string, network projectNetwork, env []string, payloadHostPath string, dataHostPath string) workflowContainerSpec {
	networkName := network.Name
	labels := managedLabels(managedResourceMetadata{
		ProjectName:   run.ProjectName,
		Role:          resourceRoleWorkflow,
		WorkflowName:  run.WorkflowName,
		WorkflowRunID: run.ID,
	})

	hostConfig := &dockercontainer.HostConfig{
		NetworkMode: dockercontainer.NetworkMode(networkName),
		Binds:       []string{dataHostPath + ":" + projectDataContainerPath + ":rw,z"},
		RestartPolicy: dockercontainer.RestartPolicy{
			Name: dockercontainer.RestartPolicyDisabled,
		},
	}
	payloadHostPath = strings.TrimSpace(payloadHostPath)
	if payloadHostPath != "" {
		hostConfig.Binds = append(hostConfig.Binds, payloadHostPath+":"+workflowPayloadContainerPath+":ro,Z")
	}

	var entrypoint []string
	if run.Command != nil {
		entrypoint = []string{*run.Command}
	}
	return workflowContainerSpec{
		Name: workflowContainerName(run.ProjectName, run.WorkflowName, run.ID),
		Config: &dockercontainer.Config{
			Image:      imageRef,
			Entrypoint: entrypoint,
			Cmd:        []string(run.Args),
			Env:        workflowContainerEnv(run, env),
			Labels:     labels,
		},
		HostConfig: hostConfig,
		NetworkingConfig: &dockernetwork.NetworkingConfig{
			EndpointsConfig: map[string]*dockernetwork.EndpointSettings{
				networkName: {},
			},
		},
	}
}

func (runtime *dockerRuntime) CreateWorkflowContainer(ctx context.Context, run workflowRun, imageRef string, env []string, payloadHostPath string) (string, error) {
	if err := brainapi.ValidateWorkflowExecution(run.Command, run.Args); err != nil {
		return "", err
	}
	network, err := runtime.EnsureProjectNetwork(ctx, run.ProjectName)
	if err != nil {
		return "", fmt.Errorf("ensure project network: %w", err)
	}

	imageRef = strings.TrimSpace(imageRef)
	if imageRef == "" {
		imageRef = run.RuntimeImageID
	}
	if imageRef == "" {
		imageRef = run.SourceImageRef
	}
	dataPath, err := runtime.prepareProjectData(ctx, run.ProjectName)
	if err != nil {
		return "", fmt.Errorf("prepare workflow project data: %w", err)
	}
	spec := newWorkflowContainerSpec(run, imageRef, network, env, payloadHostPath, dataPath)

	if err := runtime.resolveWorkflowExecution(ctx, run, spec.Config); err != nil {
		return "", err
	}
	createResponse, err := runtime.client.ContainerCreate(
		ctx,
		spec.Config,
		spec.HostConfig,
		spec.NetworkingConfig,
		(*ocispec.Platform)(nil),
		spec.Name,
	)
	if err != nil {
		return "", fmt.Errorf("create workflow container %q: %w", spec.Name, err)
	}

	return createResponse.ID, nil
}

func (runtime *dockerRuntime) StartWorkflowContainer(ctx context.Context, containerID string) error {
	if err := runtime.client.ContainerStart(ctx, containerID, dockercontainer.StartOptions{}); err != nil {
		return fmt.Errorf("start workflow container %q: %w", containerID, err)
	}
	return nil
}

func (runtime *dockerRuntime) WaitWorkflowContainer(ctx context.Context, containerID string) (int, error) {
	waitCh, errCh := runtime.client.ContainerWait(ctx, containerID, dockercontainer.WaitConditionNotRunning)
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case err := <-errCh:
		if err != nil {
			return 0, fmt.Errorf("wait for workflow container %q: %w", containerID, err)
		}
		return 0, errors.New("workflow container wait ended without status")
	case response := <-waitCh:
		if response.Error != nil && strings.TrimSpace(response.Error.Message) != "" {
			return int(response.StatusCode), fmt.Errorf("workflow container %q wait error: %s", containerID, response.Error.Message)
		}
		return int(response.StatusCode), nil
	}
}

func (runtime *dockerRuntime) StreamWorkflowContainerLogs(ctx context.Context, containerID string) (io.ReadCloser, error) {
	logs, err := runtime.client.ContainerLogs(ctx, containerID, dockercontainer.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     true,
		Tail:       "all",
	})
	if err != nil {
		return nil, fmt.Errorf("stream workflow container %q logs: %w", containerID, err)
	}

	reader, writer := io.Pipe()
	go func() {
		defer logs.Close()

		_, copyErr := stdcopy.StdCopy(writer, writer, logs)
		_ = writer.CloseWithError(copyErr)
	}()

	return reader, nil
}

func (runtime *dockerRuntime) StopWorkflowContainer(ctx context.Context, containerID string) error {
	timeout := workflowStopTimeoutSeconds
	if err := runtime.client.ContainerStop(ctx, containerID, dockercontainer.StopOptions{Timeout: &timeout}); err != nil && !cerrdefs.IsNotFound(err) && !cerrdefs.IsNotModified(err) {
		return fmt.Errorf("stop workflow container %q: %w", containerID, err)
	}
	return nil
}

func (runtime *dockerRuntime) RemoveWorkflowContainer(ctx context.Context, containerID string) error {
	if err := runtime.client.ContainerRemove(ctx, containerID, dockercontainer.RemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove workflow container %q: %w", containerID, err)
	}
	return nil
}

func (runtime *dockerRuntime) RemoveProjectWorkflowContainers(ctx context.Context, projectName string) error {
	containers, err := runtime.client.ContainerList(ctx, dockercontainer.ListOptions{
		All: true,
		Filters: filters.NewArgs(
			filters.Arg("label", managedLabelKey+"="+managedLabelValue),
			filters.Arg("label", projectLabelKey+"="+projectName),
			filters.Arg("label", roleLabelKey+"="+resourceRoleWorkflow),
		),
	})
	if err != nil {
		return fmt.Errorf("list workflow containers for project %q: %w", projectName, err)
	}

	for _, container := range containers {
		if err := runtime.client.ContainerRemove(ctx, container.ID, dockercontainer.RemoveOptions{Force: true}); err != nil {
			if cerrdefs.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("remove workflow container %q: %w", container.ID, err)
		}
	}
	return nil
}

func (runtime *dockerRuntime) ListWorkflowContainers(ctx context.Context) ([]workflowContainerRuntime, error) {
	containers, err := runtime.client.ContainerList(ctx, dockercontainer.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("label", managedLabelKey+"="+managedLabelValue), filters.Arg("label", roleLabelKey+"="+resourceRoleWorkflow)),
	})
	if err != nil {
		return nil, fmt.Errorf("list managed workflow containers: %w", err)
	}
	var result []workflowContainerRuntime
	for _, candidate := range containers {
		container, err := runtime.client.ContainerInspect(ctx, candidate.ID)
		if cerrdefs.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect workflow container: %w", err)
		}
		if container.ContainerJSONBase == nil || container.Config == nil || container.State == nil || container.ID != candidate.ID {
			return nil, errors.New("cannot inspect workflow container identity/state")
		}
		result = append(result, workflowContainerRuntime{ID: container.ID, Labels: container.Config.Labels, Running: container.State.Running})
	}
	return result, nil
}

func (runtime *dockerRuntime) resolveWorkflowExecution(ctx context.Context, run workflowRun, config *dockercontainer.Config) error {
	if run.Command == nil && run.Args == nil {
		return nil
	}
	image, err := runtime.client.ImageInspect(ctx, config.Image)
	if err != nil {
		return fmt.Errorf("inspect workflow execution defaults: %w", err)
	}
	if image.Config == nil {
		return errors.New("workflow image has no execution config")
	}
	config.Entrypoint = append([]string(nil), image.Config.Entrypoint...)
	config.Cmd = append([]string(nil), image.Config.Cmd...)
	if run.Command != nil {
		config.Entrypoint = []string{*run.Command}
	}
	if run.Args != nil {
		config.Cmd = append([]string{}, run.Args...)
	}
	if len(config.Entrypoint) == 0 && len(config.Cmd) == 0 {
		return errors.New("workflow execution override leaves no executable; set command before clearing args")
	}
	return nil
}
