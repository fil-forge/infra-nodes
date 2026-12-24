package node

import (
	"cmp"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	piriServicePattern = regexp.MustCompile(`^piri(-[0-9]+)?$`)
	variablePattern    = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)
)

// PiriDataDirs are the host directories the node's Piris mount at /data/piri
// on this machine, in the order of their services. piri_data_dir in
// scripts/host/lib.sh reads the same mount.
//
// Read without interpolation, which needs no secrets, so the two variables a
// source may name are expanded here.
func (h *Host) PiriDataDirs() ([]string, error) {
	project := filepath.Join(h.NodeDir, "apps")
	file := fmt.Sprintf("nodes/%s/apps/compose.yml", h.Node)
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
	var services []string
	for service := range definition.Services {
		if piriServicePattern.MatchString(service) {
			services = append(services, service)
		}
	}
	if len(services) == 0 {
		return nil, fmt.Errorf("%s defines no Piri service", file)
	}
	// piri-2 before piri-10.
	slices.SortFunc(services, func(a, b string) int {
		return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b))
	})

	known := map[string]string{"FILONE_CONTROL_DIR": h.ControlDir, "FILONE_DATA_DIR": h.DataDir()}
	var dirs []string
	for _, service := range services {
		var source string
		for _, volume := range definition.Services[service].Volumes {
			if volume.Target == "/data/piri" {
				source = volume.Source
			}
		}
		if source == "" {
			return nil, fmt.Errorf("%s in %s mounts nothing at /data/piri", service, file)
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
				service, file, source, unknown)
		}
		dirs = append(dirs, dir)
	}
	return dirs, nil
}
