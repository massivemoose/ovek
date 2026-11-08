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

func TestProjectSettingsCommand(t *testing.T) {
	for _, action := range []string{"get", "set"} {
		t.Run(action, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != "/v1/projects/demo/settings" || r.Header.Get("X-API-Key") != "test-key" {
					t.Errorf("unexpected request %s", r.URL.Path)
				}
				if action == "set" {
					var request brainapi.SetProjectSettingsRequest
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Error(err)
					}
					if r.Method != "PUT" || request.DatabaseMode != "none" || !request.Create {
						t.Errorf("%s %#v", r.Method, request)
					}
				} else if r.Method != "GET" {
					t.Error(r.Method)
				}
				json.NewEncoder(w).Encode(brainapi.ProjectSettings{DatabaseMode: "none", Version: 2})
			}))
			defer server.Close()
			store := config.NewStore(t.TempDir())
			if err := store.SaveProfile("default", config.Profile{Host: server.URL, APIKey: "test-key"}, true); err != nil {
				t.Fatal(err)
			}
			args := []string{"project", "settings", action, "demo"}
			if action == "set" {
				args = append(args, "--database-mode", "none", "--create")
			}
			var out, errOut strings.Builder
			if exit := runWithStore(context.Background(), args, &out, &errOut, store); exit != 0 {
				t.Fatalf("%d %s", exit, errOut.String())
			}
			if calls != 1 || !strings.Contains(out.String(), "none") || !strings.Contains(out.String(), "Version") {
				t.Fatalf("%d %s", calls, out.String())
			}
		})
	}
}
func TestProjectSettingsRejectsInvalidModeBeforeNetwork(t *testing.T) {
	var out, errOut strings.Builder
	if exit := runWithStore(context.Background(), []string{"project", "settings", "set", "demo", "--database-mode", "sqlite"}, &out, &errOut, config.NewStore(t.TempDir())); exit != 1 || !strings.Contains(errOut.String(), "pocketbase or none") {
		t.Fatalf("%d %s", exit, errOut.String())
	}
}
func TestDatabaseStatusWithoutDatabase(t *testing.T) {
	var out strings.Builder
	writeDatabaseStatus(&out, brainapi.ProjectPocketBaseStatus{ProjectName: "demo", DatabaseMode: "none"})
	if !strings.Contains(out.String(), "not configured") || strings.Contains(out.String(), "Provider") {
		t.Fatal(out.String())
	}
}

func TestDatabaseTunnelWithoutDatabase(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(brainapi.ProjectPocketBaseStatus{ProjectName: "demo", DatabaseMode: "none"})
	}))
	defer server.Close()
	store := config.NewStore(t.TempDir())
	if err := store.SaveProfile("default", config.Profile{Host: server.URL, APIKey: "test-key"}, true); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	if exit := runWithStore(context.Background(), []string{"db", "tunnel", "demo", "--listen", "127.0.0.1:0"}, &out, &errOut, store); exit != 1 || !strings.Contains(errOut.String(), "not configured") {
		t.Fatalf("%d %s", exit, errOut.String())
	}
}
