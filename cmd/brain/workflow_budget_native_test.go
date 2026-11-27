package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// Explicit fixture only; never load production configuration or stop arbitrary containers.
func TestWorkflowBudgetNativeStopHelper(t *testing.T) {
	socket := os.Getenv("OVEK_TEST_BUDGET_SOCKET")
	if socket == "" {
		t.Skip("requires isolated native Podman socket and fake-only signal fixture")
	}
	if !strings.HasPrefix(socket, "/root/ovek-budget-acceptance-") {
		t.Fatal("unexpected fixture socket")
	}
	runtime, err := newPodmanRuntime("unix://"+socket, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	name := "am-a03-budget-signal"
	ctx, cancel := context.WithTimeout(context.Background(), workflowCleanupTimeout)
	defer cancel()
	inspect, err := runtime.client.ContainerInspect(ctx, name)
	if err != nil || strings.TrimPrefix(inspect.Name, "/") != name || inspect.Config == nil || inspect.Config.Labels["ovek.acceptance"] != "budget" {
		t.Fatal("fixture ownership not verified")
	}
	start := time.Now()
	if err := runtime.StopWorkflowContainer(ctx, name); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 33*time.Second || elapsed >= 50*time.Second {
		t.Fatalf("cleanup truncated or unbounded: %s", elapsed)
	}
	inspect, err = runtime.client.ContainerInspect(ctx, name)
	if err != nil || inspect.State == nil || inspect.State.ExitCode != 0 {
		t.Fatal("fixture did not complete protected cleanup")
	}
}
