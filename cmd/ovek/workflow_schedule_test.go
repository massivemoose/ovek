package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/massivemoose/ovek/internal/brainapi"
	"github.com/massivemoose/ovek/internal/cli/config"
)

func TestWorkflowScheduleFlagsAndClient(t *testing.T) {
	var request brainapi.UpsertWorkflowRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		json.NewEncoder(w).Encode(brainapi.Workflow{ProjectName: "demo", Name: "task", Schedule: request.Schedule, ScheduleTimezone: request.ScheduleTimezone, Timeout: request.Timeout, NextScheduledAt: "2027-01-01T14:00:00Z"})
	}))
	defer server.Close()
	store := config.NewStore(t.TempDir())
	if err := store.SaveProfile("default", config.Profile{Host: server.URL, APIKey: "test-key"}, true); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	exit := runWithStore(context.Background(), []string{"workflow", "set", "demo", "task", "--image", "ghcr.io/example/test:v1", "--schedule", "0 9 * * 1-5", "--timezone", "America/New_York", "--timeout", "20m"}, &out, &errOut, store)
	if exit != 0 || request.ScheduleTimezone != "America/New_York" || request.Timeout == nil || *request.Timeout != "20m0s" {
		t.Fatalf("%d %#v %s", exit, request, errOut.String())
	}
	for _, want := range []string{"America/New_York", "2027-01-01T14:00:00Z", "20m0s"} {
		if !strings.Contains(out.String(), want) {
			t.Fatal(out.String())
		}
	}
	for _, flags := range [][]string{{"--timezone", "Local"}, {"--timezone", "Mars/Nope"}, {"--timeout", "0"}, {"--timeout", "-1s"}, {"--timeout", "bad"}} {
		args := append([]string{"demo", "task", "--image", "ghcr.io/example/test:v1"}, flags...)
		if _, err := parseWorkflowSetArgs(args); err == nil {
			t.Fatal("accepted invalid flags", flags)
		}
	}
}
