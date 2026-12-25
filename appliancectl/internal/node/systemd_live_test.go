//go:build linux && systemdlive

package node

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests run the D-Bus client against the systemd of the machine they run
// on, as root, and compare it with systemctl. They create and remove units
// named appliancectl-live-*. docs/appliancectl.md says how to run them.

const liveUnitDir = "/etc/systemd/system"

func systemctl(t *testing.T, args ...string) (string, bool) {
	t.Helper()
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err == nil
}

// writeLiveUnits installs the units and removes them when the test ends.
func writeLiveUnits(t *testing.T, units map[string]string) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Fatal("the live systemd tests must run as root")
	}
	for name, content := range units {
		if err := os.WriteFile(filepath.Join(liveUnitDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reload := func() {
		if out, ok := systemctl(t, "daemon-reload"); !ok {
			t.Fatalf("daemon-reload failed: %s", out)
		}
	}
	reload()
	t.Cleanup(func() {
		for name := range units {
			systemctl(t, "disable", "--now", name)
			systemctl(t, "reset-failed", name)
			os.Remove(filepath.Join(liveUnitDir, name))
		}
		reload()
	})
}

const liveOneshot = "[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=/bin/true\n"

func TestLiveStartWaitsForTheUnitAndStopStopsEveryUnit(t *testing.T) {
	writeLiveUnits(t, map[string]string{
		// As filone-active.target and filone-claim.service: the service is part of
		// the target, takes a moment to start, and a moment to stop.
		"appliancectl-live-role.target": "[Unit]\nRequires=appliancectl-live-claim.service\nAfter=appliancectl-live-claim.service\n",
		"appliancectl-live-claim.service": "[Unit]\nPartOf=appliancectl-live-role.target\n" +
			"[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=/bin/sleep 2\nExecStop=/bin/sleep 2\n",
	})
	s := newSystemd()

	started := time.Now()
	if err := s.Start("appliancectl-live-role.target"); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(started); waited < 2*time.Second {
		t.Errorf("Start returned after %s, before the service the target requires had started", waited)
	}
	for _, unit := range []string{"appliancectl-live-role.target", "appliancectl-live-claim.service"} {
		if state, _ := systemctl(t, "is-active", unit); state != "active" || !s.IsActive(unit) {
			t.Errorf("after Start, systemctl says %s is %q and IsActive says %v", unit, state, s.IsActive(unit))
		}
	}

	stopped := time.Now()
	if err := s.Stop("appliancectl-live-role.target", "appliancectl-live-claim.service"); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(stopped); waited < 2*time.Second {
		t.Errorf("Stop returned after %s, before the service had stopped", waited)
	}
	for _, unit := range []string{"appliancectl-live-role.target", "appliancectl-live-claim.service"} {
		if state, _ := systemctl(t, "is-active", unit); state != "inactive" || s.IsActive(unit) {
			t.Errorf("after Stop, systemctl says %s is %q and IsActive says %v", unit, state, s.IsActive(unit))
		}
	}
}

func TestLiveStartFailsWhenTheUnitDoes(t *testing.T) {
	writeLiveUnits(t, map[string]string{
		"appliancectl-live-fails.service": "[Service]\nType=oneshot\nExecStart=/bin/false\n",
	})
	s := newSystemd()
	err := s.Start("appliancectl-live-fails.service")
	if err == nil || !strings.Contains(err.Error(), "could not start appliancectl-live-fails.service") {
		t.Errorf("Start of a unit that fails returned %v", err)
	}
	if err := s.Start("appliancectl-live-missing.service"); err == nil {
		t.Error("Start of a unit that does not exist returned no error")
	}
}

func TestLiveStartWithoutWaitingReturnsBeforeTheUnitHasStarted(t *testing.T) {
	writeLiveUnits(t, map[string]string{
		"appliancectl-live-slow.service": "[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=/bin/sleep 3\n",
	})
	s := newSystemd()
	started := time.Now()
	if err := s.StartWithoutWaiting("appliancectl-live-slow.service"); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(started); waited > 2*time.Second {
		t.Errorf("StartWithoutWaiting took %s", waited)
	}
	if state, _ := systemctl(t, "is-active", "appliancectl-live-slow.service"); state != "activating" {
		t.Errorf("right after StartWithoutWaiting the unit is %q, not activating", state)
	}
	if state := s.ActiveState("appliancectl-live-slow.service"); state != "activating" {
		t.Errorf("right after StartWithoutWaiting ActiveState says %q, not activating", state)
	}
	// The job goes on after this process has closed its connection.
	time.Sleep(4 * time.Second)
	if state, _ := systemctl(t, "is-active", "appliancectl-live-slow.service"); state != "active" {
		t.Errorf("the unit ended %q, not active", state)
	}
}

func TestLiveActiveStateSaysWhatSystemctlPrints(t *testing.T) {
	writeLiveUnits(t, map[string]string{
		"appliancectl-live-stopping.service": "[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=/bin/true\nExecStop=/bin/sleep 3\n",
		"appliancectl-live-failed.service":   "[Service]\nType=oneshot\nExecStart=/bin/false\n",
	})
	s := newSystemd()
	is := func(unit, want string) {
		t.Helper()
		printed, _ := systemctl(t, "is-active", unit)
		if got := s.ActiveState(unit); printed != want || got != want {
			t.Errorf("systemctl is-active %s says %q and ActiveState %q, not %q", unit, printed, got, want)
		}
	}
	is("appliancectl-live-missing.service", "inactive")
	is("appliancectl-live-stopping.service", "inactive")
	systemctl(t, "start", "appliancectl-live-stopping.service")
	is("appliancectl-live-stopping.service", "active")
	systemctl(t, "stop", "--no-block", "appliancectl-live-stopping.service")
	is("appliancectl-live-stopping.service", "deactivating")
	systemctl(t, "start", "appliancectl-live-failed.service")
	is("appliancectl-live-failed.service", "failed")
}

func TestLiveEnableNowEnablesAndStartsATimer(t *testing.T) {
	writeLiveUnits(t, map[string]string{
		"appliancectl-live-enabling.service": liveOneshot,
		"appliancectl-live-enabling.timer":   "[Timer]\nOnBootSec=1h\nOnUnitActiveSec=1h\n[Install]\nWantedBy=timers.target\n",
	})
	s := newSystemd()
	// The second time finds nothing to change, as systemctl does.
	for range 2 {
		if err := s.EnableNow("appliancectl-live-enabling.timer"); err != nil {
			t.Fatal(err)
		}
		enabled, _ := systemctl(t, "is-enabled", "appliancectl-live-enabling.timer")
		active, _ := systemctl(t, "is-active", "appliancectl-live-enabling.timer")
		if enabled != "enabled" || active != "active" {
			t.Errorf("after EnableNow, systemctl says the timer is %s and %s", enabled, active)
		}
	}
	if err := s.EnableNow("appliancectl-live-missing.timer"); err == nil {
		t.Error("EnableNow of a unit that does not exist returned no error")
	}
}

func TestLiveDisableNowDisablesAndStopsATimer(t *testing.T) {
	writeLiveUnits(t, map[string]string{
		"appliancectl-live-timed.service": liveOneshot,
		"appliancectl-live-timed.timer":   "[Timer]\nOnBootSec=1h\nOnUnitActiveSec=1h\n[Install]\nWantedBy=timers.target\n",
	})
	if out, ok := systemctl(t, "enable", "--now", "appliancectl-live-timed.timer"); !ok {
		t.Fatalf("could not enable the timer: %s", out)
	}
	s := newSystemd()
	if !s.IsEnabled("appliancectl-live-timed.timer") || !s.IsActive("appliancectl-live-timed.timer") {
		t.Fatal("an enabled, running timer does not read as enabled and active")
	}
	if err := s.DisableNow("appliancectl-live-timed.timer"); err != nil {
		t.Fatal(err)
	}
	enabled, _ := systemctl(t, "is-enabled", "appliancectl-live-timed.timer")
	active, _ := systemctl(t, "is-active", "appliancectl-live-timed.timer")
	if enabled != "disabled" || active != "inactive" {
		t.Errorf("after DisableNow, systemctl says the timer is %s and %s", enabled, active)
	}
	if s.IsEnabled("appliancectl-live-timed.timer") || s.IsActive("appliancectl-live-timed.timer") {
		t.Error("after DisableNow the timer still reads as enabled or active")
	}
}

func TestLiveIsEnabledAgreesWithSystemctl(t *testing.T) {
	writeLiveUnits(t, map[string]string{
		"appliancectl-live-static.service":   liveOneshot,
		"appliancectl-live-disabled.service": liveOneshot + "[Install]\nWantedBy=multi-user.target\n",
		"appliancectl-live-enabled.service":  liveOneshot + "[Install]\nWantedBy=multi-user.target\n",
	})
	if out, ok := systemctl(t, "enable", "appliancectl-live-enabled.service"); !ok {
		t.Fatalf("could not enable the unit: %s", out)
	}
	s := newSystemd()
	for _, unit := range []string{
		"appliancectl-live-static.service", "appliancectl-live-disabled.service",
		"appliancectl-live-enabled.service", "appliancectl-live-missing.service",
	} {
		state, succeeds := systemctl(t, "is-enabled", unit)
		if got := s.IsEnabled(unit); got != succeeds {
			t.Errorf("systemctl is-enabled %s says %q (success %v), IsEnabled says %v", unit, state, succeeds, got)
		}
	}
}

func TestLiveSystemdAnswersWithItsBusDaemonStopped(t *testing.T) {
	writeLiveUnits(t, map[string]string{"appliancectl-live-nobus.service": liveOneshot})
	if out, ok := systemctl(t, "stop", "dbus.socket", "dbus.service"); !ok {
		t.Skipf("could not stop the bus daemon: %s", out)
	}
	t.Cleanup(func() { systemctl(t, "start", "dbus.socket") })
	s := newSystemd()
	if err := s.Start("appliancectl-live-nobus.service"); err != nil {
		t.Fatalf("Start without the bus daemon: %v", err)
	}
	if !s.IsActive("appliancectl-live-nobus.service") {
		t.Error("the unit does not read as active without the bus daemon")
	}
	if err := s.Stop("appliancectl-live-nobus.service"); err != nil {
		t.Fatalf("Stop without the bus daemon: %v", err)
	}
}
