package node

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// newEngine is a Docker engine with an older API than the client's. It returns
// the requests it received, without the API version.
func newEngine(t *testing.T, answers map[string]string) (Docker, *[]string) {
	t.Helper()
	var requests []string
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_ping" {
			w.Header().Set("Api-Version", "1.44")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		path, versioned := strings.CutPrefix(r.URL.String(), "/v1.44")
		if !versioned {
			t.Errorf("asked in another API version: %s", r.URL)
		}
		request := r.Method + " " + path
		requests = append(requests, request)
		body, known := answers[request]
		if !known {
			w.WriteHeader(http.StatusNotFound)
			body = `{"message":"No such container"}`
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(engine.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+engine.Listener.Addr().String())
	t.Setenv("DOCKER_API_VERSION", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	return newDocker(), &requests
}

func TestDockerReadsAContainer(t *testing.T) {
	docker, _ := newEngine(t, map[string]string{
		"GET /containers/running/json": `{"State":{"Running":true},"Mounts":[{"Type":"bind","Source":"/one"},{"Type":"bind","Source":"/two"}]}`,
		"GET /containers/stopped/json": `{"State":{"Running":false}}`,
	})
	for container, want := range map[string]string{
		"running": "true <nil>", "stopped": "false <nil>",
		"missing": "false Error response from daemon: No such container",
	} {
		if running, err := docker.IsRunning(container); fmt.Sprint(running, " ", err) != want {
			t.Errorf("%s: %t %v, not %s", container, running, err, want)
		}
	}
	if sources, err := docker.MountSources("running"); err != nil || !slices.Equal(sources, []string{"/one", "/two"}) {
		t.Errorf("mounts %v %v", sources, err)
	}
	if _, err := docker.MountSources("missing"); err == nil {
		t.Error("found the mounts of a missing container")
	}
}

func TestDockerChangesAContainerWithTheEnginesDefaults(t *testing.T) {
	want := []string{"POST /containers/any/stop", "POST /containers/any/restart", "DELETE /containers/any"}
	docker, requests := newEngine(t, map[string]string{want[0]: "", want[1]: "", want[2]: ""})
	for _, change := range []func(string) error{docker.Stop, docker.Restart, docker.Remove} {
		if err := change("any"); err != nil {
			t.Error(err)
		}
		if err := change("missing"); err == nil {
			t.Error("changed a missing container")
		}
	}
	made := slices.DeleteFunc(*requests, func(request string) bool { return strings.Contains(request, "missing") })
	if !slices.Equal(made, want) {
		t.Errorf("made the requests %q, not %q", made, want)
	}
}

func TestDockerSaysWhetherItHasAnImage(t *testing.T) {
	docker, _ := newEngine(t, map[string]string{"GET /images/any/image:main@sha256:1/json": `{"Id":"sha256:2"}`})
	for image, want := range map[string]string{"any/image:main@sha256:1": "true <nil>", "any/missing": "false <nil>"} {
		if has, err := docker.HasImage(image); fmt.Sprint(has, " ", err) != want {
			t.Errorf("%s: %t %v, not %s", image, has, err, want)
		}
	}
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")
	if has, err := newDocker().HasImage("any/image"); has || err == nil {
		t.Errorf("an engine that does not answer: %t %v", has, err)
	}
}

func TestDockerListsTheRunningContainersByTheirOwnNames(t *testing.T) {
	// Without all=1 the engine lists only the ones that run.
	docker, _ := newEngine(t, map[string]string{"GET /containers/json": `[{"Names":["/other/link","/first"]},{"Names":["/second"]}]`})
	containers, err := docker.ListRunning()
	if err != nil || !slices.Equal(containers, []string{"first", "second"}) {
		t.Errorf("%q %v", containers, err)
	}
}

func TestDockerListsAProjectsContainersByTheirOwnNames(t *testing.T) {
	docker, _ := newEngine(t, map[string]string{
		"GET /containers/json?all=1&filters=%7B%22label%22%3A%7B%22com.docker.compose.project%3Dany-project%22%3Atrue%7D%7D": `[{"Names":["/other/link","/first"]},{"Names":["/second"]}]`,
	})
	containers, err := docker.ListProject("any-project")
	if err != nil || !slices.Equal(containers, []string{"first", "second"}) {
		t.Errorf("%q %v", containers, err)
	}
}
