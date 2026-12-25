package node

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// runTestJobs stops units whose jobs end with these results. A unit without one
// is not loaded.
func runTestJobs(results map[string]string, connected bool, units ...string) (queued []string, err error) {
	queue := func(_ context.Context, unit, mode string, ended chan<- string) (int, error) {
		queued = append(queued, unit+" "+mode)
		result, loaded := results[unit]
		if !loaded {
			return 0, errors.New("not loaded")
		}
		if result != "" {
			ended <- result
		}
		return 1, nil
	}
	err = runJobs(context.Background(), "stop", queue, func() bool { return connected }, units...)
	return queued, err
}

func TestJobsAreAllQueuedAndSucceedWhenEachIsDone(t *testing.T) {
	queued, err := runTestJobs(map[string]string{"one": "done", "two": "skipped"}, true, "one", "two")
	if err != nil || !slices.Equal(queued, []string{"one replace", "two replace"}) {
		t.Errorf("queued %q: %v", queued, err)
	}
}

func TestJobsFailWhenOneDoes(t *testing.T) {
	for name, test := range map[string]struct {
		results   map[string]string
		connected bool
		want      string
	}{
		"a job that failed":     {map[string]string{"one": "done", "two": "failed"}, true, "could not stop two: the systemd job ended as 'failed'"},
		"a unit not loaded":     {map[string]string{"two": "done"}, true, "could not stop one: not loaded"},
		"a dependency's result": {map[string]string{"one": "dependency", "two": "done"}, true, "could not stop one: the systemd job ended as 'dependency'"},
		"a lost connection":     {map[string]string{"one": "done", "two": ""}, false, "could not stop two: lost the connection to systemd"},
	} {
		t.Run(name, func(t *testing.T) {
			queued, err := runTestJobs(test.results, test.connected, "one", "two")
			if err == nil || strings.TrimSpace(err.Error()) != test.want || len(queued) != 2 {
				t.Errorf("queued %q: %v, not %s", queued, err, test.want)
			}
		})
	}
}
