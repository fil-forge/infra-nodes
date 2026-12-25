package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/coreos/go-systemd/v22/dbus"
)

// Systemd is what the commands ask of systemd.
type Systemd interface {
	// Start waits until the unit has started, and Stop until every unit has
	// stopped.
	Start(unit string) error
	StartWithoutWaiting(unit string) error
	Stop(units ...string) error
	// EnableNow and DisableNow also start or stop the unit, and wait for it.
	EnableNow(unit string) error
	DisableNow(unit string) error
	// IsActive and IsEnabled are false too when systemd does not answer.
	IsActive(unit string) bool
	IsEnabled(unit string) bool
}

// systemdBus is this machine's systemd, over D-Bus. Each call connects anew.
type systemdBus struct{}

func withSystemd(call func(context.Context, *dbus.Conn) error) error {
	ctx := context.Background()
	conn, err := dbus.NewWithContext(ctx)
	if err != nil {
		return fmt.Errorf("could not connect to systemd: %w", err)
	}
	defer conn.Close()
	return call(ctx, conn)
}

// queueJob is StartUnitContext or StopUnitContext.
type queueJob func(ctx context.Context, unit, mode string, results chan<- string) (int, error)

// runJobs queues a job for every unit, then waits for all of them, without a
// time limit: each unit has its own.
func runJobs(ctx context.Context, verb string, queue queueJob, connected func() bool, units ...string) error {
	results := make([]chan string, len(units))
	var failures []error
	for i, unit := range units {
		// Buffered, so that a result nobody waits for blocks nothing.
		results[i] = make(chan string, 1)
		if _, err := queue(ctx, unit, "replace", results[i]); err != nil {
			failures = append(failures, fmt.Errorf("could not %s %s: %w", verb, unit, err))
			results[i] = nil
		}
	}
	for i, unit := range units {
		if results[i] == nil {
			continue
		}
		if err := waitForJob(results[i], connected); err != nil {
			failures = append(failures, fmt.Errorf("could not %s %s: %w", verb, unit, err))
		}
	}
	return errors.Join(failures...)
}

func waitForJob(results <-chan string, connected func() bool) error {
	// A connection that is lost reports no result.
	check := time.NewTicker(time.Second)
	defer check.Stop()
	for {
		select {
		case result := <-results:
			// skipped is a job the unit's state left nothing to do for, a success
			// to systemctl too.
			if result == "done" || result == "skipped" {
				return nil
			}
			return fmt.Errorf("the systemd job ended as '%s'", result)
		case <-check.C:
			if !connected() {
				return errors.New("lost the connection to systemd")
			}
		}
	}
}

func (systemdBus) Start(unit string) error {
	return withSystemd(func(ctx context.Context, conn *dbus.Conn) error {
		return runJobs(ctx, "start", conn.StartUnitContext, conn.Connected, unit)
	})
}

func (systemdBus) StartWithoutWaiting(unit string) error {
	return withSystemd(func(ctx context.Context, conn *dbus.Conn) error {
		if _, err := conn.StartUnitContext(ctx, unit, "replace", nil); err != nil {
			return fmt.Errorf("could not start %s: %w", unit, err)
		}
		return nil
	})
}

func (systemdBus) Stop(units ...string) error {
	return withSystemd(func(ctx context.Context, conn *dbus.Conn) error {
		return runJobs(ctx, "stop", conn.StopUnitContext, conn.Connected, units...)
	})
}

func (systemdBus) EnableNow(unit string) error {
	return withSystemd(func(ctx context.Context, conn *dbus.Conn) error {
		if _, _, err := conn.EnableUnitFilesContext(ctx, []string{unit}, false, false); err != nil {
			return fmt.Errorf("could not enable %s: %w", unit, err)
		}
		if err := conn.ReloadContext(ctx); err != nil {
			return fmt.Errorf("could not reload systemd: %w", err)
		}
		return runJobs(ctx, "start", conn.StartUnitContext, conn.Connected, unit)
	})
}

func (systemdBus) DisableNow(unit string) error {
	return withSystemd(func(ctx context.Context, conn *dbus.Conn) error {
		if _, err := conn.DisableUnitFilesContext(ctx, []string{unit}, false); err != nil {
			return fmt.Errorf("could not disable %s: %w", unit, err)
		}
		if err := conn.ReloadContext(ctx); err != nil {
			return fmt.Errorf("could not reload systemd: %w", err)
		}
		return runJobs(ctx, "stop", conn.StopUnitContext, conn.Connected, unit)
	})
}

func (systemdBus) IsActive(unit string) bool {
	active := false
	_ = withSystemd(func(ctx context.Context, conn *dbus.Conn) error {
		state, err := conn.GetUnitPropertyContext(ctx, unit, "ActiveState")
		if err != nil {
			return err
		}
		// The states `systemctl is-active` succeeds for.
		value, _ := state.Value.Value().(string)
		active = slices.Contains([]string{"active", "reloading", "refreshing"}, value)
		return nil
	})
	return active
}

func (systemdBus) IsEnabled(unit string) bool {
	enabled := false
	_ = withSystemd(func(ctx context.Context, conn *dbus.Conn) error {
		files, err := conn.ListUnitFilesByPatternsContext(ctx, nil, []string{unit})
		if err != nil {
			return err
		}
		// The states `systemctl is-enabled` succeeds for.
		enabled = slices.ContainsFunc(files, func(file dbus.UnitFile) bool {
			return slices.Contains([]string{"enabled", "enabled-runtime", "static", "alias", "indirect", "generated"}, file.Type)
		})
		return nil
	})
	return enabled
}
