package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	dockercontainer "github.com/docker/docker/api/types/container"
)

const projectDataContainerPath = "/var/lib/ovek/project"
const projectDataEnv = "OVEK_PROJECT_DATA_DIR=" + projectDataContainerPath
const projectDataUID = 65532
const projectDataGID = 65532

var projectDataMu sync.Mutex

func validateStorageRoot(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == string(filepath.Separator) || strings.ContainsAny(path, ":\x00\n\r") {
		return fmt.Errorf("storage root must be a clean absolute directory path without bind separators: %q", path)
	}
	return nil
}

func trustedProjectDirectory(info os.FileInfo) bool {
	owner, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.IsDir() && info.Mode()&os.ModeSymlink == 0 && owner.Uid == uint32(os.Geteuid()) && info.Mode().Perm()&0002 == 0 && (info.Mode().Perm()&0020 == 0 || owner.Gid == uint32(os.Getegid()))
}

func ensureProjectDataDir(rootPath, project string) (string, error) {
	if !isValidProjectName(project) {
		return "", errors.New("invalid project name for project data")
	}
	if err := validateStorageRoot(rootPath); err != nil {
		return "", err
	}
	projectDataMu.Lock()
	defer projectDataMu.Unlock()
	info, err := os.Lstat(rootPath)
	if err != nil {
		return "", fmt.Errorf("projects root must already exist and be mounted at its host path: %w", err)
	}
	if !trustedProjectDirectory(info) {
		return "", fmt.Errorf("projects root %q must be a trusted non-symlink directory owned by Brain", rootPath)
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := root.Mkdir(project, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	parentInfo, err := root.Lstat(project)
	if err != nil {
		return "", err
	}
	if !trustedProjectDirectory(parentInfo) {
		return "", fmt.Errorf("project parent %q must be a trusted non-symlink directory owned by Brain", project)
	}
	parent, err := root.OpenRoot(project)
	if err != nil {
		return "", err
	}
	defer parent.Close()
	created := false
	if err := parent.Mkdir("data", 0750); err == nil {
		created = true
	} else if !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err = parent.Lstat("data")
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("project data must be a directory, never a symlink")
	}
	data, err := parent.Open("data")
	if err != nil {
		return "", err
	}
	defer data.Close()
	if created {
		if err := data.Chown(projectDataUID, projectDataGID); err != nil {
			return "", fmt.Errorf("new project data requires rootful Brain ownership setup: %w", err)
		}
		if err := data.Chmod(0750); err != nil {
			return "", err
		}
	}
	info, err = data.Stat()
	if err != nil {
		return "", err
	}
	owner := info.Sys().(*syscall.Stat_t)
	path := filepath.Join(rootPath, project, "data")
	if owner.Uid != projectDataUID || owner.Gid != projectDataGID || info.Mode().Perm() != 0750 {
		return "", fmt.Errorf("project data %q requires owner 65532:65532 and mode 0750; inspect and back up existing contents, then repair only this directory (see docs/project-data.md)", path)
	}
	return path, nil
}

func (runtime *dockerRuntime) prepareProjectData(ctx context.Context, project string) (string, error) {
	if runtime.projectDataDirectory != nil {
		return runtime.projectDataDirectory(project)
	}
	root := runtime.projectsHostDataDir
	if err := validateStorageRoot(root); err != nil {
		return "", err
	}
	identity, err := runtime.hostname()
	if err != nil {
		return "", err
	}
	brain, err := runtime.client.ContainerInspect(ctx, identity)
	if err != nil {
		return "", fmt.Errorf("verify Brain host project mount: %w", err)
	}
	mapped := false
	for _, mount := range brain.Mounts {
		rel, err := filepath.Rel(mount.Destination, root)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && string(mount.Type) == "bind" && mount.RW && filepath.Join(mount.Source, rel) == root {
			mapped = true
			break
		}
	}
	if !mapped {
		return "", fmt.Errorf("PROJECTS_HOST_DATA_DIR %q must be bind-mounted read-write into Brain at the same absolute host/container path", root)
	}
	return ensureProjectDataDir(root, project)
}

func validateProjectDataMount(container dockercontainer.InspectResponse, source string) error {
	count := 0
	for _, env := range container.Config.Env {
		if strings.HasPrefix(env, "OVEK_PROJECT_DATA_DIR=") {
			count++
			if env != projectDataEnv {
				return errors.New("stale project data environment; redeploy the app")
			}
		}
	}
	if count != 1 {
		return errors.New("missing or duplicate project data environment; redeploy the app")
	}
	count = 0
	for _, mount := range container.Mounts {
		if mount.Destination != projectDataContainerPath {
			continue
		}
		count++
		same := filepath.Clean(mount.Source) == source
		if !same {
			a, e1 := os.Stat(mount.Source)
			b, e2 := os.Stat(source)
			same = e1 == nil && e2 == nil && os.SameFile(a, b)
		}
		if !same || !mount.RW || string(mount.Type) != "bind" {
			return errors.New("stale project data mount; redeploy the app")
		}
	}
	if count != 1 {
		return errors.New("missing or duplicate project data mount; redeploy the app")
	}
	return nil
}

func removePocketBaseDataDir(rootPath, project string) error {
	if !isValidProjectName(project) {
		return errors.New("invalid project name for database data removal")
	}
	if err := validateStorageRoot(rootPath); err != nil {
		return err
	}
	info, err := os.Lstat(rootPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !trustedProjectDirectory(info) {
		return errors.New("database data root must be a trusted non-symlink directory")
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err = root.Lstat(project)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !trustedProjectDirectory(info) {
		return errors.New("database project parent must be a trusted non-symlink directory")
	}
	parent, err := root.OpenRoot(project)
	if err != nil {
		return err
	}
	defer parent.Close()
	info, err = parent.Lstat(pocketBaseDataDirName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("database data must be a directory, never a symlink")
	}
	return parent.RemoveAll(pocketBaseDataDirName)
}
