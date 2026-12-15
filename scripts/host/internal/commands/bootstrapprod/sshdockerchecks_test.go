package bootstrapprod

import "testing"

// Refusing the SSH rules and Docker state it finds.
func TestSSHAndDockerChecks(t *testing.T) {
	const rotation = "{\n  \"log-driver\": \"json-file\",\n  \"log-opts\": {\n    \"max-size\": \"50m\",\n    \"max-file\": \"5\"\n  }\n}\n"
	cases(t, []testCase{
		{"jump host address unset", func(f *fixture) {
			f.jumpUnset = true
			f.expectCheckFailure("jump host address")
		}},
		{"jump host address out of range", func(f *fixture) {
			f.jump = "192.0.2.300"
			f.expectCheckFailure("jump host address")
		}},
		{"no SSH rule for the jump host", func(f *fixture) {
			f.writeUFWStatus("22/tcp                     ALLOW       " + otherAddr)
			f.expectCheckFailure("ssh rule")
		}},
		{"SSH rule for a network without the jump host", func(f *fixture) {
			f.writeUFWStatus("22/tcp                     ALLOW       198.51.100.0/24")
			f.expectCheckFailure("ssh rule")
		}},
		{"SSH denied from the jump host", func(f *fixture) {
			f.writeUFWStatus("22/tcp                     DENY        " + jumpAddr)
			f.expectCheckFailure("ssh rule")
		}},
		{"SSH denied from the jump host before the rule admitting it", func(f *fixture) {
			f.writeUFWStatus("Anywhere                   DENY IN     "+jumpAddr, "22/tcp                     ALLOW       "+jumpAddr)
			f.expectCheckFailure("ssh rule")
			f.Check(f.said("Anywhere                   DENY IN     "+jumpAddr), "names the rule that comes first")
		}},
		{"SSH rejected from everywhere before the rule admitting it", func(f *fixture) {
			f.writeUFWStatus("22/tcp                     REJECT      Anywhere", "22/tcp                     ALLOW       "+jumpAddr)
			f.expectCheckFailure("ssh rule")
		}},
		{"SSH denied on a port range before the rule admitting it", func(f *fixture) {
			f.writeUFWStatus("20:30/tcp                  DENY        192.0.2.0/24", "22/tcp                     ALLOW       "+jumpAddr)
			f.expectCheckFailure("ssh rule")
		}},
		{"SSH denied by a rule whose comment holds an action word", func(f *fixture) {
			f.writeUFWStatus("22/tcp                     DENY        "+jumpAddr+"                       # was ALLOW 22",
				"22/tcp                     ALLOW       "+jumpAddr)
			f.expectCheckFailure("ssh rule")
		}},
		{"rule for another port", func(f *fixture) {
			f.writeUFWStatus("2222/tcp                   ALLOW       " + jumpAddr)
			f.expectCheckFailure("ssh rule")
		}},
		{"SSH rule admitting the jump host on one interface only", func(f *fixture) {
			f.writeUFWStatus("OpenSSH on eth0            ALLOW       " + jumpAddr + "/32")
			f.expectCheckFailure("ssh rule")
		}},
		{"SSH rule admitting the jump host to one address only", func(f *fixture) {
			f.writeUFWStatus("203.0.113.5 22/tcp         ALLOW       " + jumpAddr)
			f.expectCheckFailure("ssh rule")
		}},
		{"UFW inactive", func(f *fixture) {
			f.ufwStatus = "Status: inactive\n"
			f.expectCheckFailure("ufw active")
		}},
		{"filone network on another subnet", func(f *fixture) {
			f.subnet = "10.99.0.0/16"
			f.expectCheckFailure("filone network")
		}},
		{"container list unreadable", func(f *fixture) {
			f.psFails = true
			f.expectCheckFailure("docker idle")
		}},
		{"no daemon.json while containers run", func(f *fixture) {
			f.containers = "0123456789ab\n"
			f.expectCheckFailure("docker idle")
		}},
		{"no daemon.json while stopped containers exist", func(f *fixture) {
			f.stopped = "0123456789ab\n"
			f.expectCheckFailure("docker idle")
		}},
		{"Docker daemon down", func(f *fixture) {
			f.daemonDown = true
			f.expectCheckFailure("docker daemon")
		}},
		{"Docker daemon down while daemon.json matches", func(f *fixture) {
			f.Write("/etc/docker/daemon.json", rotation)
			f.resnapshot()
			f.daemonDown = true
			f.expectCheckFailure("docker daemon")
		}},
	})
}
