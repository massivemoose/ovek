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

func TestProjectTokenCommands(t *testing.T) {
	for _, action := range []string{"create", "list", "rm"} {
		t.Run(action, func(t *testing.T) {
			calls := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Header.Get("X-API-Key") != "test-key" {
					t.Error("owner key missing")
				}
				path := "/v1/projects/demo/tokens"
				if action == "rm" {
					path += "/id"
				}
				if r.URL.Path != path {
					t.Error(r.URL.Path)
				}
				meta := brainapi.ProjectTokenSummary{ID: "id", ProjectName: "demo", Label: "dashboard", Scopes: []string{"workflow:read", "workflow:run:execute"}}
				switch action {
				case "create":
					if r.Method != "POST" {
						t.Error(r.Method)
					}
					var req brainapi.CreateProjectTokenRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Fatal(err)
					}
					if req.Label != "dashboard" || strings.Join(req.Scopes, ",") != "workflow:read,workflow:run:execute" {
						t.Error(req)
					}
					json.NewEncoder(w).Encode(brainapi.CreateProjectTokenResponse{ProjectTokenSummary: meta, Token: "pat_one_time"})
				case "list":
					if r.Method != "GET" {
						t.Error(r.Method)
					}
					json.NewEncoder(w).Encode([]brainapi.ProjectTokenSummary{meta})
				case "rm":
					if r.Method != "DELETE" {
						t.Error(r.Method)
					}
					w.WriteHeader(204)
				}
			}))
			defer s.Close()
			store := config.NewStore(t.TempDir())
			if err := store.SaveProfile("default", config.Profile{Host: s.URL, APIKey: "test-key"}, true); err != nil {
				t.Fatal(err)
			}
			args := []string{"project", "token", action, "demo"}
			if action == "create" {
				args = append(args, "--label", "dashboard", "--scopes", "workflow:run:execute,workflow:read")
			}
			if action == "rm" {
				args = append(args, "id")
			}
			var out, errOut strings.Builder
			if code := runWithStore(context.Background(), args, &out, &errOut, store); code != 0 {
				t.Fatalf("%d %s", code, errOut.String())
			}
			if calls != 1 {
				t.Fatal(calls)
			}
			if action == "create" && !strings.Contains(out.String(), "shown only once") {
				t.Fatal(out.String())
			}
			if action == "list" && (!strings.Contains(out.String(), "workflow:run:execute") || strings.Contains(out.String(), "pat_")) {
				t.Fatal(out.String())
			}
		})
	}
}

func TestProjectTokenInvalidScopesBeforeNetwork(t *testing.T) {
	for _, scopes := range []string{"workflow:run:*", "admin", "workflow:run:bad-", ""} {
		var out, errOut strings.Builder
		args := []string{"project", "token", "create", "demo", "--label", "dashboard", "--scopes", scopes}
		if code := runWithStore(context.Background(), args, &out, &errOut, config.NewStore(t.TempDir())); code == 0 || !strings.Contains(errOut.String(), "scope") {
			t.Fatalf("%d %s", code, errOut.String())
		}
	}
}
