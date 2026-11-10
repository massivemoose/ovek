package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/massivemoose/ovek/internal/brainapi"
	"github.com/massivemoose/ovek/internal/cli/config"
)

func TestWorkflowSetExecutionFlags(t *testing.T) {
	base := []string{"demo", "task", "--image", "ghcr.io/example/probe:v1"}
	for _, test := range []struct {
		name    string
		extra   []string
		args    brainapi.WorkflowArgs
		invalid bool
	}{
		{name: "omitted"}, {name: "clear args", extra: []string{"--args-json", "[]"}, args: brainapi.WorkflowArgs{}},
		{name: "literal args", extra: []string{"--command", "/program with spaces", "--args-json", `["","a b","λ","quote\"","$(literal)"]`}, args: brainapi.WorkflowArgs{"", "a b", "λ", "quote\"", "$(literal)"}},
		{name: "invalid JSON", extra: []string{"--args-json", "["}, invalid: true}, {name: "object", extra: []string{"--args-json", "{}"}, invalid: true},
		{name: "null", extra: []string{"--args-json", "null"}, invalid: true}, {name: "null item", extra: []string{"--args-json", "[null]"}, invalid: true},
		{name: "empty executable", extra: []string{"--command", ""}, invalid: true}, {name: "NUL", extra: []string{"--args-json", `["\u0000"]`}, invalid: true},
		{name: "oversized", extra: []string{"--args-json", `["` + strings.Repeat("a", 65536) + `"]`}, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			parsed, err := parseWorkflowSetArgs(append(append([]string{}, base...), test.extra...))
			if test.invalid {
				if err == nil {
					t.Fatal("accepted invalid execution flags")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(parsed.args, test.args) {
				t.Fatalf("args collapsed: %#v", parsed.args)
			}
			if test.name == "literal args" && (parsed.command == nil || *parsed.command != "/program with spaces") {
				t.Fatal("command was split or altered")
			}
		})
	}
}

func TestWorkflowSetExecutionClientRoundTrip(t *testing.T) {
	for _, args := range []string{"[]", `["","λ","literal;arg"]`} {
		t.Run(args, func(t *testing.T) {
			var request brainapi.UpsertWorkflowRequest
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "PUT" {
					t.Error(r.Method)
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				var args brainapi.WorkflowArgs
				if request.Args != nil {
					args = *request.Args
				}
				json.NewEncoder(w).Encode(brainapi.Workflow{ProjectName: "demo", Name: "task", SourceImageRef: request.ImageRef, Command: request.Command, Args: args})
			}))
			defer server.Close()
			store := config.NewStore(t.TempDir())
			if err := store.SaveProfile("default", config.Profile{Host: server.URL, APIKey: "test-key"}, true); err != nil {
				t.Fatal(err)
			}
			var out, errOut strings.Builder
			exit := runWithStore(context.Background(), []string{"workflow", "set", "demo", "task", "--image", "ghcr.io/example/probe:v1", "--command", "/probe", "--args-json", args}, &out, &errOut, store)
			if exit != 0 {
				t.Fatalf("%d %s", exit, errOut.String())
			}
			encoded, _ := json.Marshal(request.Args)
			if string(encoded) != args || request.Command == nil || *request.Command != "/probe" {
				t.Fatalf("client lost execution metadata: %#v", request)
			}
			if !strings.Contains(out.String(), args) {
				t.Fatalf("CLI did not show exact JSON args: %s", out.String())
			}
		})
	}
}
