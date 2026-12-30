package node

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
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

func TestDockerReadsAContainersImage(t *testing.T) {
	docker, _ := newEngine(t, map[string]string{
		"GET /containers/any/json": `{"Image":"sha256:any","Config":{"Image":"any-name:18"}}`,
	})
	if image, err := docker.Image("any"); image != "sha256:any" || err != nil {
		t.Errorf("image %q %v", image, err)
	}
	if _, err := docker.Image("missing"); err == nil {
		t.Error("found the image of a missing container")
	}
}

func TestDockerFindsAServicesContainer(t *testing.T) {
	const labels = "%7B%22label%22%3A%7B%22com.docker.compose.project%3Dany-project%22%3Atrue%2C%22com.docker.compose.service%3Dany-service%22%3Atrue%7D%7D"
	docker, _ := newEngine(t, map[string]string{
		"GET /containers/json?filters=" + labels:       `[]`,
		"GET /containers/json?all=1&filters=" + labels: `[{"Id":"0123456789abcdef"},{"Id":"an-older-container"}]`,
	})
	if container, err := docker.ServiceContainer("any-project", "any-service", false); container != "" || err != nil {
		t.Errorf("running: %q %v", container, err)
	}
	if container, err := docker.ServiceContainer("any-project", "any-service", true); container != "0123456789ab" || err != nil {
		t.Errorf("running or stopped: %q %v", container, err)
	}
	if _, err := docker.ServiceContainer("any-project", "another-service", false); err == nil {
		t.Error("an engine that refuses the list gave no error")
	}
}

func TestDockerStartsAndStopsWithinATime(t *testing.T) {
	want := []string{"POST /containers/any/start", "POST /containers/any/stop?t=120"}
	docker, requests := newEngine(t, map[string]string{want[0]: "", want[1]: ""})
	for _, change := range []func(string) error{
		docker.Start,
		func(container string) error { return docker.StopWithin(container, 120) },
	} {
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

// newOneOffEngine is an engine whose containers write to both streams once they
// start and end with a status. It returns the requests and the last container
// asked for.
func newOneOffEngine(t *testing.T, status int, startFails bool) (Docker, *[]string, *map[string]any) {
	t.Helper()
	var requests []string
	var created map[string]any
	started := make(chan struct{})
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.String(), "/v1.44")
		if r.URL.Path == "/_ping" {
			w.Header().Set("Api-Version", "1.44")
			return
		}
		requests = append(requests, r.Method+" "+path)
		w.Header().Set("Content-Type", "application/json")
		switch path {
		case "/containers/create":
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"Id":"one-off"}`)
		case "/containers/one-off/attach?stderr=1&stdout=1&stream=1":
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			fmt.Fprint(conn, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			go func() {
				<-started
				for stream, text := range map[byte]string{1: "out\n", 2: "said\n"} {
					conn.Write(append([]byte{stream, 0, 0, 0, 0, 0, 0, byte(len(text))}, text...))
				}
				conn.Close()
			}()
		case "/containers/one-off/wait?condition=removed":
			w.(http.Flusher).Flush()
			select {
			case <-started:
			case <-r.Context().Done():
				return
			}
			fmt.Fprintf(w, `{"StatusCode":%d}`, status)
		case "/containers/one-off/start":
			if startFails {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"message":"no such program"}`)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			close(started)
		case "/containers/one-off?force=1":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request: %s", path)
		}
	}))
	t.Cleanup(engine.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+engine.Listener.Addr().String())
	t.Setenv("DOCKER_API_VERSION", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	return newDocker(), &requests, &created
}

var anyOneOff = OneOff{
	Image: "sha256:any", User: "999:999", Program: "any-program", Args: []string{"-D", "/any"},
	Env: []string{"ANY=1"}, Binds: []string{"/host:/any:ro"},
}

func TestDockerRunsAOneOffContainer(t *testing.T) {
	docker, requests, created := newOneOffEngine(t, 0, false)
	output, err := docker.RunOneOff(anyOneOff)
	if output != "out\n" || err != nil {
		t.Errorf("output %q %v", output, err)
	}
	// Attached and waited for before it starts, or a quick one is missed.
	if got := (*requests)[len(*requests)-1]; got != "POST /containers/one-off/start" {
		t.Errorf("made %q last", got)
	}
	host, _ := (*created)["HostConfig"].(map[string]any)
	got := []any{(*created)["Image"], (*created)["User"], (*created)["Entrypoint"], (*created)["Cmd"], (*created)["Env"], host["Binds"], host["AutoRemove"]}
	want := []any{"sha256:any", "999:999", []any{"any-program"}, []any{"-D", "/any"}, []any{"ANY=1"}, []any{"/host:/any:ro"}, true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("created %v, not %v", got, want)
	}
}

func TestDockerSaysWhyAOneOffContainerFailed(t *testing.T) {
	docker, _, _ := newOneOffEngine(t, 1, false)
	if output, err := docker.RunOneOff(anyOneOff); err == nil || err.Error() != "said" {
		t.Errorf("a container that failed: %q %v", output, err)
	}
	docker, requests, _ := newOneOffEngine(t, 0, true)
	if output, err := docker.RunOneOff(anyOneOff); err == nil || !strings.Contains(err.Error(), "no such program") {
		t.Errorf("a container that did not start: %q %v", output, err)
	}
	if got := (*requests)[len(*requests)-1]; got != "DELETE /containers/one-off?force=1" {
		t.Errorf("made %q last: the container that did not start is left behind", got)
	}
}
