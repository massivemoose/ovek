package main

import (
	"strings"
	"testing"
	"time"
)

func TestLoadConfigRecoveryMode(t *testing.T) {
	t.Setenv("OVEK_AUTH_MODE", authModeProd)
	for _, value := range []string{"true", "false", "invalid"} {
		t.Setenv("OVEK_RECOVERY_MODE", value)
		cfg, err := loadConfig()
		if value == "invalid" {
			if err == nil {
				t.Fatal("invalid recovery mode was accepted")
			}
			continue
		}
		if err != nil || cfg.RecoveryMode != (value == "true") {
			t.Fatalf("recovery mode %q: cfg=%v err=%v", value, cfg.RecoveryMode, err)
		}
	}
}

func TestLoadConfigRequiresAPIKey(t *testing.T) {
	t.Setenv("OVEK_AUTH_MODE", authModeDev)
	t.Setenv("BRAIN_API_KEY", "")

	_, err := loadConfig()
	if err == nil {
		t.Fatal("expected an error when BRAIN_API_KEY is missing")
	}
}

func TestLoadConfigReadsAPIKey(t *testing.T) {
	t.Setenv("OVEK_AUTH_MODE", authModeDev)
	t.Setenv("BRAIN_API_KEY", "test-key")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("expected config to load, got error: %v", err)
	}

	if cfg.BrainAPIKey != "test-key" {
		t.Fatalf("expected API key %q, got %q", "test-key", cfg.BrainAPIKey)
	}

	if cfg.DataDir != defaultDataDir {
		t.Fatalf("expected data dir %q, got %q", defaultDataDir, cfg.DataDir)
	}
	if cfg.RuntimeEngine != defaultRuntimeEngine {
		t.Fatalf("expected runtime engine %q, got %q", defaultRuntimeEngine, cfg.RuntimeEngine)
	}
	if cfg.RuntimeHost != defaultPodmanRuntimeHost {
		t.Fatalf("expected runtime host %q, got %q", defaultPodmanRuntimeHost, cfg.RuntimeHost)
	}
	if cfg.BuildKitHost != defaultBuildKitHost {
		t.Fatalf("expected BuildKit host %q, got %q", defaultBuildKitHost, cfg.BuildKitHost)
	}
	if cfg.BuildRegistryPublishHost != defaultBuildRegistryPublishHost {
		t.Fatalf("expected build registry publish host %q, got %q", defaultBuildRegistryPublishHost, cfg.BuildRegistryPublishHost)
	}
	if cfg.RuntimeRegistryHost != defaultRuntimeRegistryHost {
		t.Fatalf("expected runtime registry host %q, got %q", defaultRuntimeRegistryHost, cfg.RuntimeRegistryHost)
	}
	if cfg.RegistryAPIBaseURL != defaultRegistryAPIBaseURL {
		t.Fatalf("expected registry API base URL %q, got %q", defaultRegistryAPIBaseURL, cfg.RegistryAPIBaseURL)
	}
	if cfg.RailpackFrontendImage != defaultRailpackFrontendImage {
		t.Fatalf("expected Railpack frontend image %q, got %q", defaultRailpackFrontendImage, cfg.RailpackFrontendImage)
	}
	if cfg.RegistryInsecure != defaultRegistryInsecure {
		t.Fatalf("expected registry insecure %t, got %t", defaultRegistryInsecure, cfg.RegistryInsecure)
	}
	if cfg.ProjectsHostDataDir != defaultProjectsHostDataDir {
		t.Fatalf("expected projects host data dir %q, got %q", defaultProjectsHostDataDir, cfg.ProjectsHostDataDir)
	}
	if cfg.PocketBaseImage != defaultPocketBaseImage {
		t.Fatalf("expected PocketBase image %q, got %q", defaultPocketBaseImage, cfg.PocketBaseImage)
	}
	if cfg.PocketBaseImage != "ghcr.io/massivemoose/ovek-pocketbase:v0.42.3" {
		t.Fatalf("expected pinned Ovek PocketBase image, got %q", cfg.PocketBaseImage)
	}
	if cfg.TraefikDynamicConfigDir != defaultTraefikDynamicConfigDir {
		t.Fatalf("expected Traefik config dir %q, got %q", defaultTraefikDynamicConfigDir, cfg.TraefikDynamicConfigDir)
	}
	if cfg.AppBrainURL != defaultAppBrainURL {
		t.Fatalf("expected app Brain URL %q, got %q", defaultAppBrainURL, cfg.AppBrainURL)
	}
	if cfg.WorkflowRunTimeout != 10*time.Minute {
		t.Fatalf("expected workflow run timeout %s, got %s", 10*time.Minute, cfg.WorkflowRunTimeout)
	}
	if cfg.AuthMode != authModeDev {
		t.Fatalf("expected auth mode %q, got %q", authModeDev, cfg.AuthMode)
	}
}

func TestLoadConfigReadsBuildKitHostOverride(t *testing.T) {
	t.Setenv("OVEK_AUTH_MODE", authModeDev)
	t.Setenv("BRAIN_API_KEY", "test-key")
	t.Setenv("BUILDKIT_HOST", "docker-container://custom-buildkit")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("expected config to load, got error: %v", err)
	}

	if cfg.BuildKitHost != "docker-container://custom-buildkit" {
		t.Fatalf("expected BuildKit host %q, got %q", "docker-container://custom-buildkit", cfg.BuildKitHost)
	}
}

func TestLoadConfigReadsRegistryAndProjectRuntimeOverrides(t *testing.T) {
	t.Setenv("OVEK_AUTH_MODE", authModeDev)
	t.Setenv("BRAIN_API_KEY", "test-key")
	t.Setenv("BUILD_REGISTRY_PUBLISH_HOST", "build-registry.internal:5000")
	t.Setenv("RUNTIME_REGISTRY_HOST", "runtime-registry.internal:5000")
	t.Setenv("REGISTRY_API_BASE_URL", "http://registry.internal:5000")
	t.Setenv("RAILPACK_FRONTEND_IMAGE", "ghcr.io/example/railpack-frontend:1.2.3")
	t.Setenv("REGISTRY_INSECURE", "false")
	t.Setenv("PROJECTS_HOST_DATA_DIR", "/srv/ovek/projects")
	t.Setenv("POCKETBASE_IMAGE", "custom/pocketbase:1.0")
	t.Setenv("TRAEFIK_DYNAMIC_CONFIG_DIR", "/srv/ovek/traefik")
	t.Setenv("OVEK_APP_BRAIN_URL", "http://brain.internal:9090")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("expected config to load, got error: %v", err)
	}

	if cfg.BuildRegistryPublishHost != "build-registry.internal:5000" {
		t.Fatalf("expected build registry publish host %q, got %q", "build-registry.internal:5000", cfg.BuildRegistryPublishHost)
	}
	if cfg.RuntimeRegistryHost != "runtime-registry.internal:5000" {
		t.Fatalf("expected runtime registry host %q, got %q", "runtime-registry.internal:5000", cfg.RuntimeRegistryHost)
	}
	if cfg.RegistryAPIBaseURL != "http://registry.internal:5000" {
		t.Fatalf("expected registry API base URL %q, got %q", "http://registry.internal:5000", cfg.RegistryAPIBaseURL)
	}
	if cfg.RailpackFrontendImage != "ghcr.io/example/railpack-frontend:1.2.3" {
		t.Fatalf("expected Railpack frontend image %q, got %q", "ghcr.io/example/railpack-frontend:1.2.3", cfg.RailpackFrontendImage)
	}
	if cfg.RegistryInsecure {
		t.Fatalf("expected registry insecure false, got %t", cfg.RegistryInsecure)
	}
	if cfg.ProjectsHostDataDir != "/srv/ovek/projects" {
		t.Fatalf("expected projects host data dir %q, got %q", "/srv/ovek/projects", cfg.ProjectsHostDataDir)
	}
	if cfg.PocketBaseImage != "custom/pocketbase:1.0" {
		t.Fatalf("expected PocketBase image %q, got %q", "custom/pocketbase:1.0", cfg.PocketBaseImage)
	}
	if cfg.TraefikDynamicConfigDir != "/srv/ovek/traefik" {
		t.Fatalf("expected Traefik config dir %q, got %q", "/srv/ovek/traefik", cfg.TraefikDynamicConfigDir)
	}
	if cfg.AppBrainURL != "http://brain.internal:9090" {
		t.Fatalf("expected app Brain URL %q, got %q", "http://brain.internal:9090", cfg.AppBrainURL)
	}
}

func TestLoadConfigDefaultsPublicHostingDisabled(t *testing.T) {
	t.Setenv("BRAIN_API_KEY", "dev-key")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}

	if cfg.PublicBaseDomain != "" {
		t.Fatalf("PublicBaseDomain = %q, want empty", cfg.PublicBaseDomain)
	}
	if cfg.PublicAppsEnabled {
		t.Fatal("PublicAppsEnabled = true, want false")
	}
	if cfg.PublicBrainEnabled {
		t.Fatal("PublicBrainEnabled = true, want false")
	}
	if cfg.ACMEEmail != "" {
		t.Fatalf("ACMEEmail = %q, want empty", cfg.ACMEEmail)
	}
}

func TestLoadConfigReadsPublicHostingOverrides(t *testing.T) {
	t.Setenv("BRAIN_API_KEY", "dev-key")
	t.Setenv("OVEK_PUBLIC_BASE_DOMAIN", "apps.example.com")
	t.Setenv("OVEK_PUBLIC_APPS_ENABLED", "true")
	t.Setenv("OVEK_PUBLIC_BRAIN_ENABLED", "false")
	t.Setenv("OVEK_ACME_EMAIL", "ops@example.com")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}

	if cfg.PublicBaseDomain != "apps.example.com" {
		t.Fatalf("PublicBaseDomain = %q", cfg.PublicBaseDomain)
	}
	if !cfg.PublicAppsEnabled {
		t.Fatal("PublicAppsEnabled = false, want true")
	}
	if cfg.PublicBrainEnabled {
		t.Fatal("PublicBrainEnabled = true, want false")
	}
	if cfg.ACMEEmail != "ops@example.com" {
		t.Fatalf("ACMEEmail = %q", cfg.ACMEEmail)
	}
}

func TestLoadConfigRejectsPublicAppsWithoutBaseDomain(t *testing.T) {
	t.Setenv("BRAIN_API_KEY", "dev-key")
	t.Setenv("OVEK_PUBLIC_APPS_ENABLED", "true")

	_, err := loadConfig()
	if err == nil || !strings.Contains(err.Error(), "OVEK_PUBLIC_BASE_DOMAIN is required") {
		t.Fatalf("expected missing domain error, got %v", err)
	}
}

func TestLoadConfigRejectsInvalidPublicAppsEnabled(t *testing.T) {
	t.Setenv("BRAIN_API_KEY", "dev-key")
	t.Setenv("OVEK_PUBLIC_APPS_ENABLED", "sometimes")

	_, err := loadConfig()
	if err == nil || !strings.Contains(err.Error(), "OVEK_PUBLIC_APPS_ENABLED must be a boolean") {
		t.Fatalf("expected invalid public apps enabled error, got %v", err)
	}
}

func TestLoadConfigRejectsPublicBrain(t *testing.T) {
	for _, apps := range []string{"true", "false"} {
		t.Run(apps, func(t *testing.T) {
			t.Setenv("OVEK_AUTH_MODE", authModeDev)
			t.Setenv("BRAIN_API_KEY", "test-key")
			t.Setenv("OVEK_PUBLIC_BASE_DOMAIN", "apps.example.com")
			t.Setenv("OVEK_PUBLIC_APPS_ENABLED", apps)
			t.Setenv("OVEK_PUBLIC_BRAIN_ENABLED", "true")
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "OVEK_PUBLIC_BRAIN_ENABLED is unsupported") {
				t.Fatalf("public Brain accepted: %v", err)
			}
		})
	}
}

func TestLoadConfigReadsWorkflowRunTimeoutOverride(t *testing.T) {
	t.Setenv("OVEK_AUTH_MODE", authModeDev)
	t.Setenv("BRAIN_API_KEY", "test-key")
	t.Setenv("OVEK_WORKFLOW_RUN_TIMEOUT", "25m")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("expected config to load, got error: %v", err)
	}

	if cfg.WorkflowRunTimeout != 25*time.Minute {
		t.Fatalf("expected workflow run timeout %s, got %s", 25*time.Minute, cfg.WorkflowRunTimeout)
	}
}

func TestLoadConfigRejectsInvalidWorkflowRunTimeout(t *testing.T) {
	t.Setenv("OVEK_AUTH_MODE", authModeDev)
	t.Setenv("BRAIN_API_KEY", "test-key")
	t.Setenv("OVEK_WORKFLOW_RUN_TIMEOUT", "forever")

	_, err := loadConfig()
	if err == nil {
		t.Fatal("expected invalid workflow run timeout to fail")
	}
}

func TestLoadConfigRejectsNonPositiveWorkflowRunTimeout(t *testing.T) {
	t.Setenv("OVEK_AUTH_MODE", authModeDev)
	t.Setenv("BRAIN_API_KEY", "test-key")
	t.Setenv("OVEK_WORKFLOW_RUN_TIMEOUT", "0s")

	_, err := loadConfig()
	if err == nil {
		t.Fatal("expected non-positive workflow run timeout to fail")
	}
}

func TestLoadConfigRejectsInvalidRegistryInsecureValue(t *testing.T) {
	t.Setenv("OVEK_AUTH_MODE", authModeDev)
	t.Setenv("BRAIN_API_KEY", "test-key")
	t.Setenv("REGISTRY_INSECURE", "definitely-not-a-bool")

	_, err := loadConfig()
	if err == nil {
		t.Fatal("expected invalid REGISTRY_INSECURE to fail")
	}
}

func TestLoadConfigAllowsProdModeWithoutStaticAPIKey(t *testing.T) {
	t.Setenv("OVEK_AUTH_MODE", authModeProd)
	t.Setenv("BRAIN_API_KEY", "")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("expected prod config to load, got error: %v", err)
	}
	if cfg.AuthMode != authModeProd {
		t.Fatalf("expected auth mode %q, got %q", authModeProd, cfg.AuthMode)
	}
	if cfg.BrainAPIKey != "" {
		t.Fatalf("expected static api key to be empty in prod mode, got %q", cfg.BrainAPIKey)
	}
}

func TestLoadConfigRejectsDockerRuntime(t *testing.T) {
	t.Setenv("OVEK_AUTH_MODE", authModeDev)
	t.Setenv("BRAIN_API_KEY", "test-key")
	t.Setenv("RUNTIME_ENGINE", "docker")

	_, err := loadConfig()
	if err == nil {
		t.Fatal("expected docker runtime to fail")
	}
}

func TestLoadConfigRejectsInvalidRuntimeEngine(t *testing.T) {
	t.Setenv("OVEK_AUTH_MODE", authModeDev)
	t.Setenv("BRAIN_API_KEY", "test-key")
	t.Setenv("RUNTIME_ENGINE", "containerd")

	_, err := loadConfig()
	if err == nil {
		t.Fatal("expected invalid RUNTIME_ENGINE to fail")
	}
}

func TestLoadConfigStorageHostPaths(t *testing.T) {
	t.Setenv("OVEK_AUTH_MODE", "dev")
	t.Setenv("BRAIN_API_KEY", "test")
	t.Setenv("OVEK_HOST_DATA_DIR", "/non-default/state")
	t.Setenv("PROJECTS_HOST_DATA_DIR", "/non-default/projects")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HostDataDir != "/non-default/state" || cfg.ProjectsHostDataDir != "/non-default/projects" {
		t.Fatalf("%#v", cfg)
	}
	for _, bad := range []string{"relative", "/", "/a/../b", "/a:b", "/a\n"} {
		t.Setenv("OVEK_HOST_DATA_DIR", bad)
		if _, err := loadConfig(); err == nil {
			t.Fatalf("accepted unsafe host root %q", bad)
		}
	}
}
