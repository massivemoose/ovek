package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestTraefikEntrypointLoadsOnlySelectedCertificateStore(t *testing.T) {
	for _, mode := range []string{"", "false", "true", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			directory := t.TempDir()
			arguments := filepath.Join(directory, "arguments")
			fake := filepath.Join(directory, "traefik")
			if err := os.WriteFile(fake, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$OVEK_ENTRYPOINT_TEST_ARGS\"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			command := exec.Command("/bin/sh", "../../scripts/traefik-vps-entrypoint.sh")
			command.Env = append(os.Environ(), "PATH="+directory+":"+os.Getenv("PATH"), "OVEK_ACME_STAGING="+mode, "OVEK_ACME_EMAIL=", "OVEK_ENTRYPOINT_TEST_ARGS="+arguments)
			output, err := command.CombinedOutput()
			if mode == "invalid" {
				if err == nil {
					t.Fatal("invalid mode launched Traefik")
				}
				if _, err := os.Stat(arguments); !os.IsNotExist(err) {
					t.Fatal("invalid mode reached executable")
				}
				return
			}
			if err != nil {
				t.Fatalf("entrypoint failed: %v %s", err, output)
			}
			data, err := os.ReadFile(arguments)
			if err != nil {
				t.Fatal(err)
			}
			text := string(data)
			wantStorage := "/acme/acme.json"
			wantCA := "https://acme-v02.api.letsencrypt.org/directory"
			if mode == "true" {
				wantStorage = "/acme/acme-staging.json"
				wantCA = "https://acme-staging-v02.api.letsencrypt.org/directory"
			}
			if !strings.Contains(text, wantStorage) || !strings.Contains(text, wantCA) {
				t.Fatalf("wrong selected store/CA: %s", text)
			}
			if strings.Count(text, ".acme.storage=") != 1 || strings.Count(text, ".acme.caserver=") != 1 {
				t.Fatalf("multiple certificate providers loaded: %s", text)
			}
			if strings.Contains(text, "resolvers.ovek-staging") {
				t.Fatal("staging resolver separately loaded")
			}
			if !strings.Contains(text, "--certificatesresolvers.ovek.acme.email=\n") {
				t.Fatal("empty contact changed")
			}
		})
	}
}
