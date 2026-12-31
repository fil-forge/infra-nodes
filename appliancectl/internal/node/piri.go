package node

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	piriServicePattern = regexp.MustCompile(`^piri(-[0-9]+)?$`)
	variablePattern    = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)
)

// piriService is one of the node's Piris, and the source it mounts at
// /data/piri as docker compose prints it.
type piriService struct{ name, source string }

func (h *Host) appsProject() (dir, file string) {
	return filepath.Join(h.NodeDir, "apps"), fmt.Sprintf("nodes/%s/apps/compose.yml", h.Node)
}

// FindMissingAppsBinds finds the host paths the apps bind that are not there
// and that nothing but the machine's bootstrap creates: those compose.yml
// writes out in full, outside /run, and keeps Docker from creating. A deploy
// makes only what is under the control and data directories (create_volume_dirs
// in scripts/host/lib.sh). By path, with the service that binds it.
func (h *Host) FindMissingAppsBinds() (map[string]string, error) {
	project, file := h.appsProject()
	r := h.exec("docker", "compose", "--project-directory", project, "-p", "filone-apps",
		"config", "--no-interpolate", "--format", "json")
	if !r.OK() {
		return nil, fmt.Errorf("could not read %s%s", file, detail(r))
	}
	var definition struct {
		Services map[string]struct {
			Volumes []struct {
				Type, Source string
				Bind         struct {
					CreateHostPath *bool `json:"create_host_path"`
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(r.Stdout), &definition); err != nil {
		return nil, fmt.Errorf("could not read %s: %w", file, err)
	}
	missing := map[string]string{}
	for name, service := range definition.Services {
		for _, volume := range service.Volumes {
			created := volume.Bind.CreateHostPath == nil || *volume.Bind.CreateHostPath
			if volume.Type != "bind" || created || !strings.HasPrefix(volume.Source, "/") ||
				strings.HasPrefix(volume.Source, "/run/") || strings.Contains(volume.Source, "$") {
				continue
			}
			if _, err := os.Stat(h.path(volume.Source)); err != nil {
				missing[volume.Source] = name
			}
		}
	}
	return missing, nil
}

// readPiriServices reads the node's Piris in order, at least one. Without
// interpolation, which needs no secrets.
func (h *Host) readPiriServices() ([]piriService, error) {
	project, file := h.appsProject()
	r := h.exec("docker", "compose", "--project-directory", project, "-p", "filone-apps",
		"config", "--no-interpolate", "--format", "json")
	if !r.OK() {
		return nil, fmt.Errorf("could not read %s%s", file, detail(r))
	}
	var definition struct {
		Services map[string]struct {
			Volumes []struct{ Source, Target string }
		}
	}
	if err := json.Unmarshal([]byte(r.Stdout), &definition); err != nil {
		return nil, fmt.Errorf("could not read %s: %w", file, err)
	}
	var services []piriService
	for name, service := range definition.Services {
		if !piriServicePattern.MatchString(name) {
			continue
		}
		piri := piriService{name: name}
		for _, volume := range service.Volumes {
			if volume.Target == "/data/piri" {
				piri.source = volume.Source
			}
		}
		services = append(services, piri)
	}
	if len(services) == 0 {
		return nil, fmt.Errorf("%s defines no Piri service", file)
	}
	// piri-2 before piri-10.
	slices.SortFunc(services, func(a, b piriService) int {
		return cmp.Or(cmp.Compare(len(a.name), len(b.name)), cmp.Compare(a.name, b.name))
	})
	return services, nil
}

// FindPiriHostname finds the public hostname of the node's first Piri. Every
// Piri's hostname serves the status document of the machine that answers.
func (h *Host) FindPiriHostname() (string, error) {
	services, err := h.readPiriServices()
	if err != nil {
		return "", err
	}
	suffix := h.Var("PIRI_HOSTNAME_SUFFIX")
	if suffix == "" {
		return "", fmt.Errorf("nodes/%s/node.env has no PIRI_HOSTNAME_SUFFIX", h.Node)
	}
	return services[0].name + "." + suffix, nil
}

// PiriDataDirs are the host directories the node's Piris mount at /data/piri
// on this machine, in the order of their services. piri_data_dir in
// scripts/host/lib.sh reads the same mount. The two variables a source may name
// are expanded here.
func (h *Host) PiriDataDirs() ([]string, error) {
	services, err := h.readPiriServices()
	if err != nil {
		return nil, err
	}
	project, file := h.appsProject()
	known := map[string]string{"FILONE_CONTROL_DIR": h.ControlDir, "FILONE_DATA_DIR": h.DataDir()}
	var dirs []string
	for _, service := range services {
		source := service.source
		if source == "" {
			return nil, fmt.Errorf("%s in %s mounts nothing at /data/piri", service.name, file)
		}
		// Compose takes a source that starts with an unexpanded variable for a
		// relative path and puts the project directory in front of it.
		if rest, ok := strings.CutPrefix(source, project+"/"); ok && strings.HasPrefix(rest, "$") {
			source = rest
		}
		var unknown string
		dir := variablePattern.ReplaceAllStringFunc(source, func(variable string) string {
			name := strings.Trim(variable, "${}")
			value, ok := known[name]
			if !ok {
				unknown = name
			}
			return value
		})
		if unknown != "" {
			return nil, fmt.Errorf("%s in %s mounts %s, which names %s; only FILONE_CONTROL_DIR and FILONE_DATA_DIR may be named",
				service.name, file, source, unknown)
		}
		dirs = append(dirs, dir)
	}
	return dirs, nil
}
