package main

import (
	"context"
	"encoding/json"
	"github.com/massivemoose/ovek/internal/brainapi"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPublicBaseDomainCanonicalization(t *testing.T) {
	for input, want := range map[string]string{"": "", "Apps.Example.COM.": "apps.example.com", "xn--bcher-kva.example.com": "xn--bcher-kva.example.com", "staging.example.com": "staging.example.com"} {
		got, err := canonicalPublicBaseDomain(input)
		if err != nil || got != want {
			t.Fatalf("%q: %q %v", input, got, err)
		}
	}
}

func TestIngressSwitchesPublicHTTPSAndPrivateLocalRoutes(t *testing.T) {
	db := newTestDB(t)
	seedCurrentDeployment(t, db, deploymentRecord{ID: "deployment", ProjectName: "demo-app", ImageRef: "synthetic:v1", AppContainerName: "app", NetworkName: "net", PocketBaseContainerName: "pb", Status: deploymentStatusSucceeded, CreatedAt: "2026-11-03T00:00:00Z"})
	dir := t.TempDir()
	resolver := fakeAppTargetResolver{targets: map[string]appReadinessTarget{"demo-app/deployment": {URL: "http://172.20.0.5:8080"}}}
	ingress := newTraefikFileIngress(db, resolver, dir, config{PublicAppsEnabled: true, PublicBaseDomain: "staging.example.com", ACMEStaging: true})
	if err := ingress.SyncAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, projectIngressFileName("demo-app"))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{"entryPoints: [websecure]", "Host(`demo-app.staging.example.com`)", "certResolver: ovek", "scheme: https", "permanent: true"} {
		if !strings.Contains(string(data), fragment) {
			t.Fatalf("missing %q in %s", fragment, data)
		}
	}
	ingress.hosting.ACMEStaging = false
	if err := ingress.SyncAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	if !strings.Contains(string(data), "certResolver: ovek\n") {
		t.Fatal("production resolver not selected")
	}
	ingress.hosting.PublicAppsEnabled = false
	if err := ingress.SyncAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	if !strings.Contains(string(data), "- localweb") || strings.Contains(string(data), "websecure") || strings.Contains(string(data), "staging.example.com") {
		t.Fatalf("stale public route retained: %s", data)
	}
	if _, err := os.Stat(filepath.Join(dir, brainIngressFileName)); !os.IsNotExist(err) {
		t.Fatal("Brain route generated")
	}
}

func TestPublicAppURLsAndReservedAdmission(t *testing.T) {
	db := newTestDB(t)
	cfg := config{BrainAPIKey: "synthetic", PublicAppsEnabled: true, PublicBaseDomain: "staging.example.com"}
	handler := newHandler(cfg, db, noopEnqueuer{}, noopProjectCleaner{}, fakeProjectRuntimeService{}, managedProjectPocketBaseService{})
	request := httptest.NewRequest(http.MethodPost, "/v1/projects/demo-app/runs", strings.NewReader(`{"capsuleRef":"example/app:v1"}`))
	request.Header.Set(headerAPIKey, "synthetic")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("admission failed: %d %s", response.Code, response.Body.String())
	}
	var created brainapi.Job
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.AppURL != "https://demo-app.staging.example.com" {
		t.Fatalf("wrong URL: %s", created.AppURL)
	}
	for _, path := range []string{"/v1/projects/demo-app", "/v1/projects", "/v1/jobs/" + created.ID, "/v1/projects/demo-app/jobs"} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set(headerAPIKey, "synthetic")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"appUrl":"https://demo-app.staging.example.com"`) {
			t.Fatalf("URL missing at %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	for _, name := range []string{"brain", "traefik"} {
		r := httptest.NewRequest(http.MethodPost, "/v1/projects/"+name+"/runs", strings.NewReader(`{"capsuleRef":"example/app:v1"}`))
		r.Header.Set(headerAPIKey, "synthetic")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != 400 {
			t.Fatalf("reserved name admitted: %s %d", name, w.Code)
		}
	}
	if queryCount(t, db, `SELECT COUNT(*) FROM jobs`) != 1 {
		t.Fatal("reserved admission mutated state")
	}
}

func TestHostingAcceptanceFixtures(t *testing.T) {
	directory := os.Getenv("OVEK_HOSTING_FIXTURE_DIR")
	if directory == "" {
		t.Skip("explicit Linux acceptance helper")
	}
	target := os.Getenv("OVEK_HOSTING_FIXTURE_TARGET")
	if target == "" {
		t.Fatal("fixture target required")
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	fixtures := map[string]string{
		"public.yaml": renderPublicAppRoute("fixture-public", "demo.staging.example.com", target, "ovek-staging"),
		"local.yaml":  renderTraefikRouteConfig("fixture-local", "demo.localhost", target),
	}
	for name, data := range fixtures {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPublicBaseDomainRejectsRuleInjectionAndInvalidHosts(t *testing.T) {
	for _, input := range []string{"https://example.com", "example.com:443", "*.example.com", "example.com/path", "example.com\n", " example.com", "example.com`)", "example.com || PathPrefix(`/`)", "a..example.com", "-bad.example.com", "bad-.example.com", strings.Repeat("x", 64) + ".com", "localhost", "brain.localhost", "staging.internal", "example.invalid", "127.0.0.1", "[::1]", "1.2.3.999", "bücher.example.com", strings.Repeat("a.", 95) + "com"} {
		if _, err := canonicalPublicBaseDomain(input); err == nil {
			t.Errorf("accepted unsafe domain %q", input)
		}
	}
}

func TestLoadConfigRejectsUnsafeDomainEvenWhilePublicAppsDisabled(t *testing.T) {
	t.Setenv("OVEK_AUTH_MODE", authModeDev)
	t.Setenv("BRAIN_API_KEY", "synthetic")
	t.Setenv("OVEK_PUBLIC_APPS_ENABLED", "false")
	t.Setenv("OVEK_PUBLIC_BASE_DOMAIN", "example.com`)")
	if _, err := loadConfig(); err == nil {
		t.Fatal("unsafe dormant configuration accepted")
	}
}

func TestPublicHostingCertificateConfig(t *testing.T) {
	for _, test := range []struct {
		name, email, staging string
		valid                bool
	}{
		{"staging", "ops@example.com", "true", true},
		{"production", "ops@example.com", "false", true},
		{"no contact production", "", "false", true},
		{"no contact staging", "", "true", true},
		{"display name", "Operator <ops@example.com>", "false", false},
		{"invalid contact", "not-an-email", "false", false},
		{"invalid mode", "ops@example.com", "sometimes", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("OVEK_AUTH_MODE", authModeDev)
			t.Setenv("BRAIN_API_KEY", "synthetic")
			t.Setenv("OVEK_PUBLIC_APPS_ENABLED", "true")
			t.Setenv("OVEK_PUBLIC_BASE_DOMAIN", "Staging.Example.COM.")
			t.Setenv("OVEK_ACME_EMAIL", test.email)
			t.Setenv("OVEK_ACME_STAGING", test.staging)
			cfg, err := loadConfig()
			if (err == nil) != test.valid {
				t.Fatalf("unexpected certificate config result: %v", err)
			}
			if test.valid && (cfg.PublicBaseDomain != "staging.example.com" || cfg.ACMEStaging != (test.staging == "true")) {
				t.Fatal("config canonicalization/mode mismatch")
			}
		})
	}
}
