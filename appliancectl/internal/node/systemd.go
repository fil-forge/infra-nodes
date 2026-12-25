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
	// ActiveState is the word `systemctl is-active` prints, or "" when systemd
	// does not answer.
	ActiveState(unit string) string
}

// systemdLimits is how long systemd may take to answer a call. They are
// systemctl's: 25 seconds, and twice the generators' 90 for a reload.
type systemdLimits struct{ call, reload time.Duration }

// connectSystemd opens a connection that lasts as long as its context.
type connectSystemd func(context.Context) (*dbus.Conn, error)

// systemdBus is this machine's systemd, over D-Bus. Each call connects anew.
type systemdBus struct {
	limits systemdLimits
	// connections are tried in order until one is accepted.
	connections []connectSystemd
}

// newSystemd connects as root's systemctl does: to systemd's own socket, which
// needs no D-Bus daemon, and to the system bus when that is refused. systemd
// sends the result of every job to each connection on its own socket.
func newSystemd() systemdBus {
	return systemdBus{
		limits:      systemdLimits{call: 25 * time.Second, reload: 180 * time.Second},
		connections: []connectSystemd{dbus.NewSystemdConnectionContext, dbus.NewSystemConnectionContext},
	}
}

func (s systemdBus) with(call func(*dbus.Conn) error) error {
	// Without a deadline: the connection closes when its context ends.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := s.connect(ctx)
	if err != nil {
		return fmt.Errorf("could not connect to systemd: %w", err)
	}
	defer conn.Close()
	return call(conn)
}

func (s systemdBus) connect(ctx context.Context) (*dbus.Conn, error) {
	type result struct {
		conn *dbus.Conn
		err  error
	}
	limit := time.After(s.limits.call)
	var failures []error
	for _, open := range s.connections {
		opened := make(chan result, 1)
		// Opening the socket does not watch the context.
		go func() {
			conn, err := open(ctx)
			opened <- result{conn, err}
		}()
		select {
		case r := <-opened:
			if r.err == nil {
				return r.conn, nil
			}
			failures = append(failures, r.err)
		case <-limit:
			return nil, fmt.Errorf("no answer within %s", s.limits.call)
		}
	}
	return nil, errors.Join(failures...)
}

func (s systemdBus) callContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), s.limits.call)
}

// queueJob is StartUnitContext or StopUnitContext.
type queueJob func(ctx context.Context, unit, mode string, results chan<- string) (int, error)

// runJobs queues a job for every unit, each within the limit, then waits for all
// of them without one: each unit has its own.
func runJobs(limit time.Duration, verb string, queue queueJob, connected func() bool, units ...string) error {
	results := make([]chan string, len(units))
	var failures []error
	for i, unit := range units {
		// Buffered, so that a result nobody waits for blocks nothing.
		results[i] = make(chan string, 1)
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		_, err := queue(ctx, unit, "replace", results[i])
		cancel()
		if err != nil {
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

func (s systemdBus) Start(unit string) error {
	return s.with(func(conn *dbus.Conn) error {
		return runJobs(s.limits.call, "start", conn.StartUnitContext, conn.Connected, unit)
	})
}

func (s systemdBus) StartWithoutWaiting(unit string) error {
	return s.with(func(conn *dbus.Conn) error {
		ctx, cancel := s.callContext()
		defer cancel()
		if _, err := conn.StartUnitContext(ctx, unit, "replace", nil); err != nil {
			return fmt.Errorf("could not start %s: %w", unit, err)
		}
		return nil
	})
}

func (s systemdBus) Stop(units ...string) error {
	return s.with(func(conn *dbus.Conn) error {
		return runJobs(s.limits.call, "stop", conn.StopUnitContext, conn.Connected, units...)
	})
}

func (s systemdBus) reload(conn *dbus.Conn) error {
	ctx, cancel := context.WithTimeout(context.Background(), s.limits.reload)
	defer cancel()
	if err := conn.ReloadContext(ctx); err != nil {
		return fmt.Errorf("could not reload systemd: %w", err)
	}
	return nil
}

func (s systemdBus) EnableNow(unit string) error {
	return s.with(func(conn *dbus.Conn) error {
		ctx, cancel := s.callContext()
		defer cancel()
		if _, _, err := conn.EnableUnitFilesContext(ctx, []string{unit}, false, false); err != nil {
			return err
		}
		if err := s.reload(conn); err != nil {
			return err
		}
		return runJobs(s.limits.call, "start", conn.StartUnitContext, conn.Connected, unit)
	})
}

func (s systemdBus) DisableNow(unit string) error {
	return s.with(func(conn *dbus.Conn) error {
		ctx, cancel := s.callContext()
		defer cancel()
		if _, err := conn.DisableUnitFilesContext(ctx, []string{unit}, false); err != nil {
			return err
		}
		if err := s.reload(conn); err != nil {
			return err
		}
		return runJobs(s.limits.call, "stop", conn.StopUnitContext, conn.Connected, unit)
	})
}

func (s systemdBus) IsActive(unit string) bool {
	// The states `systemctl is-active` succeeds for.
	return slices.Contains([]string{"active", "reloading", "refreshing"}, s.ActiveState(unit))
}

func (s systemdBus) ActiveState(unit string) string {
	active := ""
	_ = s.with(func(conn *dbus.Conn) error {
		ctx, cancel := s.callContext()
		defer cancel()
		state, err := conn.GetUnitPropertyContext(ctx, unit, "ActiveState")
		if err != nil {
			return err
		}
		active, _ = state.Value.Value().(string)
		return nil
	})
	return active
}

func (s systemdBus) IsEnabled(unit string) bool {
	enabled := false
	_ = s.with(func(conn *dbus.Conn) error {
		ctx, cancel := s.callContext()
		defer cancel()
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
