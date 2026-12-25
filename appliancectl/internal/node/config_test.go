package node

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAppsImagesAreThePinsThatAreSet(t *testing.T) {
	h := &Host{NodeDir: t.TempDir()}
	if _, err := h.ListAppsImages(); err == nil {
		t.Error("read the pins of a node without a versions.env")
	}
	// The last line for a name wins, as in apps_pin.
	writeFile(t, filepath.Join(h.NodeDir, "apps/versions.env"), `# OLD_IMAGE=any/commented
PIRI_IMAGE=any/piri:main@sha256:1
INGOT_IMAGE=any/ingot:main@sha256:1

INGOT_IMAGE=any/ingot:main@sha256:2
ANOTHER_INGOT_IMAGE=any/ingot:main@sha256:2
UNSET_IMAGE=
IMPORT_SERVICE_IMAGE=PLACEHOLDER
ANY_SETTING=on
`)
	want := []string{"any/ingot:main@sha256:2", "any/piri:main@sha256:1"}
	if images, err := h.ListAppsImages(); err != nil || !slices.Equal(images, want) {
		t.Errorf("%q %v, not %q", images, err, want)
	}
}

func TestFilesystemIsTheOneMountedClosestToTheDirectory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &Host{Root: root}
	for _, dir := range []string{"tank/data", "tank/data-elsewhere", "with space/data"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "tank/data"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	// The optional fields before the separator vary in number, and the order of
	// the lines is not the depth of the mounts.
	writeFile(t, h.path("/proc/self/mountinfo"), fmt.Sprintf(`30 22 0:40 / %[1]s/tank rw - ext4 /dev/covered rw
31 22 0:41 / %[1]s/tank rw - zfs tank rw,xattr
32 31 0:42 / %[1]s/tank/data rw,noatime shared:7 master:2 - zfs tank/filone/data rw,xattr
33 22 8:17 / %[1]s/with\040space rw shared:9 - xfs /dev/sdb1 rw
22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
`, root))
	for dir, want := range map[string]string{
		"tank/data":           "zfs tank/filone/data <nil>",
		"link":                "zfs tank/filone/data <nil>",
		"tank/data-elsewhere": "zfs tank <nil>",
		"with space/data":     "xfs /dev/sdb1 <nil>",
		"proc":                "ext4 /dev/sda1 <nil>",
	} {
		kind, source, err := h.FindFilesystem(filepath.Join(root, dir))
		if got := fmt.Sprint(kind, " ", source, " ", err); got != want {
			t.Errorf("%s: %s, not %s", dir, got, want)
		}
	}
	if _, _, err := h.FindFilesystem(filepath.Join(root, "missing")); err == nil {
		t.Error("found the filesystem of a missing directory")
	}
	writeFile(t, h.path("/proc/self/mountinfo"), "")
	if _, _, err := h.FindFilesystem(root); err == nil {
		t.Error("found a filesystem in an empty mount table")
	}
}
