package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

const deployLockWait = time.Hour

// TakeDeployLock waits for a deploy or a reconcile pass in flight, and keeps
// others out until this process ends. A script this process starts sees that
// the lock is held.
func (h *Host) TakeDeployLock() error {
	if h.lock != nil || os.Getenv("FILONE_DEPLOY_LOCK_HELD") != "" {
		return nil
	}
	path := h.path("/run/fil-one/deploy.lock")
	if err := h.ensureRootDir(filepath.Dir(path)); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	const retry = time.Second
	for waited := time.Duration(0); ; waited += retry {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			file.Close()
			return fmt.Errorf("could not lock %s: %w", path, err)
		}
		if waited >= deployLockWait {
			file.Close()
			return fmt.Errorf(`another deploy has held %[1]s for %[2]ds.
       'fuser -v %[1]s' names the process holding it.`, path, int(deployLockWait.Seconds()))
		}
		h.Sleep(retry)
	}
	h.lock = file
	h.env = append(h.env, "FILONE_DEPLOY_LOCK_HELD=1")
	return nil
}

func (h *Host) ContainerRunning(name string) bool {
	running, err := h.Docker.IsRunning(name)
	return err == nil && running
}

func (h *Host) StopContainer(name string) error {
	if err := h.Docker.Stop(name); err != nil {
		return fmt.Errorf("could not stop %s: %w", name, err)
	}
	return nil
}

// --- The gates -------------------------------------------------------------

// Each container of the active role bind-mounts its gate file, so Docker cannot
// start it, not even after a reboot, while the file is missing.

func (h *Host) AppsGate() string            { return h.path("/run/fil-one/gate/apps") }
func (h *Host) OpenBaoGate() string         { return h.path("/run/fil-one/gate/openbao") }
func (h *Host) openBaoGateOverride() string { return h.path("/run/fil-one/openbao-gate.yml") }

func (h *Host) OpenGate(gate string) error {
	if err := h.ensureRootDir(filepath.Dir(gate)); err != nil {
		return err
	}
	return os.WriteFile(gate, nil, 0o644)
}

// CloseGate removes a gate file. One that is missing is closed already.
func CloseGate(gate string) error {
	if err := os.Remove(gate); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func IsOpen(gate string) bool { return exists(gate) }

// BindsGate reports whether a container bind-mounts a gate file. One that does
// not was created before the switch was set, and Docker starts it regardless.
func (h *Host) BindsGate(container, gate string) (bool, error) {
	sources, err := h.Docker.MountSources(container)
	if err != nil {
		return false, fmt.Errorf("could not inspect %s: %w", container, err)
	}
	return slices.Contains(sources, gate), nil
}

// ReleaseApps closes the apps gate, then stops every app, Ingot first, since it
// writes through to the Piris. A container without the gate bind is removed as
// well: Docker would start it again. Needs no configuration, because it runs at
// a shutdown too, when the control volume may be gone.
func (h *Host) ReleaseApps() error {
	if err := CloseGate(h.AppsGate()); err != nil {
		return err
	}
	containers, err := h.Docker.ListProject("filone-apps")
	if err != nil {
		return fmt.Errorf("could not list the filone-apps containers: %w", err)
	}
	slices.SortStableFunc(containers, func(a, b string) int {
		rank := func(name string) int {
			if name == "filone-ingot" {
				return 0
			}
			return 1
		}
		return rank(a) - rank(b)
	})
	for _, container := range containers {
		running, err := h.Docker.IsRunning(container)
		if err != nil {
			return fmt.Errorf("could not inspect %s: %w", container, err)
		}
		if running {
			h.Printf("  stopping %s", container)
			if err := h.StopContainer(container); err != nil {
				return err
			}
		}
		gated, err := h.BindsGate(container, h.AppsGate())
		if err != nil {
			return err
		}
		if !gated {
			h.Printf("  removing %s, which has no apps gate", container)
			if err := h.Docker.Remove(container); err != nil {
				return fmt.Errorf("could not remove %s: %w", container, err)
			}
		}
	}
	return nil
}

// --- The platform project --------------------------------------------------

// platformProject is the platform's compose project as this machine runs it:
// the arguments that select its files, profiles and committed env files, without
// the secrets, and the profiles alone.
func (h *Host) platformProject() (args, profiles []string, err error) {
	platform := filepath.Join(h.NodeDir, "platform")
	args = []string{"--project-directory", platform, "-p", "filone-platform",
		"-f", filepath.Join(platform, "compose.yml")}
	postgres, err := h.RunsPostgres()
	if err != nil {
		return nil, nil, err
	}
	if !postgres {
		args = append(args, "-f", filepath.Join(platform, "without-postgres.yml"))
	}
	enforced, err := h.EnforcesActiveRole()
	if err != nil {
		return nil, nil, err
	}
	if enforced {
		if err := h.writeOpenBaoGateOverride(); err != nil {
			return nil, nil, err
		}
		args = append(args, "-f", h.openBaoGateOverride())
	}
	telemetry, err := h.shipsTelemetry()
	if err != nil {
		return nil, nil, err
	}
	if telemetry {
		profiles = append(profiles, "alloy")
	}
	if h.Var("FILONE_HOST_CADDY") != "true" {
		profiles = append(profiles, "caddy")
	}
	for _, profile := range profiles {
		args = append(args, "--profile", profile)
	}
	args = append(args, "--env-file", filepath.Join(h.NodeDir, "node.env"))
	if h.MachineDir != "" {
		args = append(args, "--env-file", filepath.Join(h.MachineDir, "machine.env"))
	}
	args = append(args, "--env-file", filepath.Join(platform, "versions.env"))
	if pins := filepath.Join(h.MachineDir, "platform-versions.env"); h.MachineDir != "" && exists(pins) {
		args = append(args, "--env-file", pins)
	}
	return args, profiles, nil
}

// platformCompose runs docker compose on the platform's project, with the
// secrets writeOpenBaoEnv puts in place, on the terminal.
func (h *Host) platformCompose(command ...string) error {
	args, _, err := h.platformProject()
	if err != nil {
		return err
	}
	args = append(append([]string{"compose"}, args...),
		"--env-file", filepath.Join(h.secretsDir(), "openbao.env"),
		"--env-file", filepath.Join(h.secretsDir(), "platform.env"))
	if r := h.run(Command{Name: "docker", Args: append(args, command...), Stream: true}); !r.OK() {
		return errors.New("docker compose says why above")
	}
	return nil
}

// writeOpenBaoGateOverride writes the compose file that gives OpenBao its gate.
// JSON, which is YAML too, and byte for byte what lib.sh writes.
func (h *Host) writeOpenBaoGateOverride() error {
	path := h.openBaoGateOverride()
	if err := h.ensureRootDir(filepath.Dir(path)); err != nil {
		return err
	}
	content := fmt.Sprintf(`{"services": {"openbao": {"volumes": [{"type": "bind", "source": "%s", "target": "/run/filone-gate", "read_only": true, "bind": {"create_host_path": false}}]}}}`+"\n", h.OpenBaoGate())
	return WriteDurably(path, content, 0o644, nil)
}

// PostgresClusterDir is the data directory of this machine's Postgres cluster:
// the host path the platform binds at /var/lib/postgresql, where the image keeps
// its cluster under <major>/docker.
func (h *Host) PostgresClusterDir() (string, error) {
	args, profiles, err := h.platformProject()
	if err != nil {
		return "", err
	}
	r := h.exec("docker", append(append([]string{"compose"}, args...),
		"config", "--no-interpolate", "--format", "json")...)
	if !r.OK() {
		return "", fmt.Errorf("could not read nodes/%s/platform/compose.yml%s", h.Node, detail(r))
	}
	var project struct {
		Services map[string]struct {
			Profiles []string
			Volumes  []struct{ Source, Target string }
		}
	}
	if err := json.Unmarshal([]byte(r.Stdout), &project); err != nil {
		return "", fmt.Errorf("could not read nodes/%s/platform/compose.yml: %w", h.Node, err)
	}
	var source string
	postgres := project.Services["postgres"]
	// config --no-interpolate lists every service whatever its profiles.
	enabled := len(postgres.Profiles) == 0 || slices.ContainsFunc(postgres.Profiles,
		func(profile string) bool { return slices.Contains(profiles, profile) })
	if enabled {
		for _, volume := range postgres.Volumes {
			if volume.Target == "/var/lib/postgresql" {
				source = volume.Source
			}
		}
	}
	if source == "" {
		return "", fmt.Errorf("Postgres binds no host directory at /var/lib/postgresql")
	}
	versions, err := filepath.Glob(filepath.Join(source, "*", "docker", "PG_VERSION"))
	if err != nil {
		return "", err
	}
	if len(versions) != 1 {
		return "", fmt.Errorf("expected one Postgres cluster under %s, found %d", source, len(versions))
	}
	return filepath.Dir(versions[0]), nil
}
