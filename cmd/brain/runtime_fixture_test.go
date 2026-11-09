package main

import (
	"net"
	"os"
	"path/filepath"
)

func newDockerRuntime(client dockerClient) *dockerRuntime {
	return &dockerRuntime{
		client:               client,
		projectsHostDataDir:  "/test/projects",
		projectDataDirectory: func(project string) (string, error) { return filepath.Join("/test/projects", project, "data"), nil },
		dialContext:          (&net.Dialer{Timeout: appReadinessDialTime}).DialContext,
		sleep:                sleepWithContext,
		hostname:             os.Hostname,
	}
}
