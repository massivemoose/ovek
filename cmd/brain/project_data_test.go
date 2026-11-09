package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	dockercontainer "github.com/docker/docker/api/types/container"
	dockermount "github.com/docker/docker/api/types/mount"
)

func TestProjectDataRejectsUnsafeDirectoriesWithoutFollowingThem(t *testing.T) {
	for _, kind := range []string{"root-symlink", "parent-symlink", "data-symlink", "bad-ownership", "parent-writable", "traversal"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			other := t.TempDir()
			sentinel := filepath.Join(other, "sentinel")
			if err := os.WriteFile(sentinel, []byte("unchanged"), 0600); err != nil {
				t.Fatal(err)
			}
			project := "demo"
			switch kind {
			case "root-symlink":
				path := filepath.Join(t.TempDir(), "root")
				if err := os.Symlink(other, path); err != nil {
					t.Fatal(err)
				}
				root = path
			case "parent-symlink":
				if err := os.Symlink(other, filepath.Join(root, project)); err != nil {
					t.Fatal(err)
				}
			case "data-symlink":
				if err := os.Mkdir(filepath.Join(root, project), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other, filepath.Join(root, project, "data")); err != nil {
					t.Fatal(err)
				}
			case "bad-ownership":
				if err := os.MkdirAll(filepath.Join(root, project, "data"), 0700); err != nil {
					t.Fatal(err)
				}
			case "parent-writable":
				if err := os.Mkdir(filepath.Join(root, project), 0777); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Join(root, project), 0777); err != nil {
					t.Fatal(err)
				}
			case "traversal":
				project = "../escape"
			}
			if _, err := ensureProjectDataDir(root, project); err == nil {
				t.Fatal("unsafe path accepted")
			}
			data, err := os.ReadFile(sentinel)
			if err != nil || string(data) != "unchanged" {
				t.Fatal("followed or changed outside path", err)
			}
			if kind == "bad-ownership" {
				info, err := os.Stat(filepath.Join(root, project, "data"))
				if err != nil || info.Mode().Perm() != 0700 {
					t.Fatal("existing directory silently repaired", err)
				}
			}
		})
	}
}

func TestProjectDataCreatesPrivateNonRootDirectory(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("ownership acceptance requires root; run Linux acceptance executable")
	}
	root := t.TempDir()
	path, err := ensureProjectDataDir(root, "demo")
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	owner := info.Sys().(*syscall.Stat_t)
	if owner.Uid != 65532 || owner.Gid != 65532 || info.Mode().Perm() != 0750 {
		t.Fatalf("%v %v", owner, info.Mode())
	}
	if err := os.WriteFile(filepath.Join(path, "keep"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	again, err := ensureProjectDataDir(root, "demo")
	if err != nil || again != path {
		t.Fatalf("%s %v", again, err)
	}
	if value, err := os.ReadFile(filepath.Join(path, "keep")); err != nil || string(value) != "data" {
		t.Fatal("existing contents changed", err)
	}
}

func TestProjectDataRequiresRealHostMapping(t *testing.T) {
	runtime := newDockerRuntime(&fakeDockerClient{containerInspectResponse: dockercontainer.InspectResponse{}})
	runtime.projectDataDirectory = nil
	runtime.projectsHostDataDir = "/non-default/projects"
	_, err := runtime.prepareProjectData(context.Background(), "demo")
	if err == nil || !strings.Contains(err.Error(), "same absolute host/container path") {
		t.Fatalf("unmapped Brain-private directory accepted: %v", err)
	}
}

func TestProjectDataExistingContainerRequiresExactMountAndEnv(t *testing.T) {
	for _, kind := range []string{"valid", "missing-mount", "wrong-source", "read-only", "missing-env", "duplicate-env"} {
		t.Run(kind, func(t *testing.T) {
			c := dockercontainer.InspectResponse{Config: &dockercontainer.Config{Env: []string{projectDataEnv}}, Mounts: []dockercontainer.MountPoint{{Type: dockermount.TypeBind, Source: "/projects/demo/data", Destination: projectDataContainerPath, RW: true}}}
			switch kind {
			case "missing-mount":
				c.Mounts = nil
			case "wrong-source":
				c.Mounts[0].Source = "/projects/other/data"
			case "read-only":
				c.Mounts[0].RW = false
			case "missing-env":
				c.Config.Env = nil
			case "duplicate-env":
				c.Config.Env = append(c.Config.Env, projectDataEnv)
			}
			err := validateProjectDataMount(c, "/projects/demo/data")
			if (err == nil) != (kind == "valid") {
				t.Fatalf("%s: %v", kind, err)
			}
		})
	}
}

func TestWorkflowPayloadPrivateReadOnlyAndSymlinkSafe(t *testing.T) {
	root := t.TempDir()
	run := workflowRun{ID: "payload-test", Payload: []byte(`{"synthetic":true}`)}
	path, err := writeWorkflowPayloadFile(root, run)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0440 {
		t.Fatalf("payload permissions %v %v", info, err)
	}
	info, err = os.Stat(filepath.Dir(path))
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("payload directory permissions %v %v", info, err)
	}
	if _, err := writeWorkflowPayloadFile(root, run); err == nil {
		t.Fatal("overwrote existing payload")
	}
	if _, err := writeWorkflowPayloadFile(root, workflowRun{ID: "../../escape"}); err == nil {
		t.Fatal("accepted traversal")
	}
	root = t.TempDir()
	other := t.TempDir()
	if err := os.Symlink(other, filepath.Join(root, workflowPayloadsDirName)); err != nil {
		t.Fatal(err)
	}
	if _, err := writeWorkflowPayloadFile(root, run); err == nil {
		t.Fatal("followed payload directory symlink")
	}
	if _, err := os.Stat(filepath.Join(other, run.ID+".json")); !os.IsNotExist(err) {
		t.Fatal("wrote outside payload root")
	}
}

func TestDatabaseDataRemovalCannotFollowProjectSymlinks(t *testing.T) {
	for _, boundary := range []string{"root", "project", "database"} {
		t.Run(boundary, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			if err := os.MkdirAll(filepath.Join(outside, "pb_data"), 0700); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(outside, "pb_data", "keep")
			if err := os.WriteFile(sentinel, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			switch boundary {
			case "root":
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(outside, link); err != nil {
					t.Fatal(err)
				}
				root = link
			case "project":
				if err := os.Symlink(outside, filepath.Join(root, "demo")); err != nil {
					t.Fatal(err)
				}
			case "database":
				if err := os.Mkdir(filepath.Join(root, "demo"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(outside, "pb_data"), filepath.Join(root, "demo", "pb_data")); err != nil {
					t.Fatal(err)
				}
			}
			if err := removePocketBaseDataDir(root, "demo"); err == nil {
				t.Fatal("unsafe removal accepted")
			}
			if value, err := os.ReadFile(sentinel); err != nil || string(value) != "keep" {
				t.Fatal("removed outside data", err)
			}
		})
	}
}
