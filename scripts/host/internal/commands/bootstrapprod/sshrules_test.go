package bootstrapprod

import "testing"

// The SSH rules it accepts.
func TestSSHRules(t *testing.T) {
	cases(t, []testCase{
		{"denials for other ports, protocols and addresses before the SSH rule", func(f *fixture) {
			f.writeUFWStatus("80,443/tcp                 DENY        "+jumpAddr, "53/udp                     DENY        Anywhere",
				"22/tcp                     DENY        "+otherAddr, "Anywhere                   DENY OUT    "+jumpAddr,
				"22/tcp                     ALLOW       "+jumpAddr)
			f.expectSuccess()
		}},
		{"a denial after the SSH rule", func(f *fixture) {
			f.writeUFWStatus("22/tcp                     ALLOW       "+jumpAddr, "Anywhere                   DENY        Anywhere")
			f.expectSuccess()
		}},
		{"SSH rule with LIMIT", func(f *fixture) {
			f.writeUFWStatus("22/tcp                     LIMIT IN    " + jumpAddr)
			f.expectSuccess()
		}},
		{"SSH rule for a network holding the jump host", func(f *fixture) {
			f.writeUFWStatus("22                         ALLOW IN    192.0.2.0/24")
			f.expectSuccess()
		}},
		{"SSH rule by profile", func(f *fixture) {
			f.writeUFWStatus("OpenSSH                    ALLOW       " + jumpAddr + "/32")
			f.expectSuccess()
		}},
		{"SSH rule with a comment", func(f *fixture) {
			f.writeUFWStatus("22/tcp                     ALLOW       " + jumpAddr + "                       # jump host DENY nothing")
			f.expectSuccess()
		}},
	})
}
