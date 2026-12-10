package testbox

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shavakan/runs-fleet/internal/testboxguest"
)

func gitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	b, err := c.CombinedOutput()
	if err != nil {
		t.Fatal(err, string(b))
	}
	return strings.TrimSpace(string(b))
}

func TestSyncHelper(t *testing.T) {
	dir := t.TempDir()
	gitFixture(t, dir, "init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "old"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, dir, "add", ".")
	gitFixture(t, dir, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-qm", "base")
	if err := os.Remove(filepath.Join(dir, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new"), []byte{0, 1, 2}, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "latin1"), []byte{0xfe, 10}, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored-fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ignored-fixture"), []byte("force-added"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, dir, "add", "-f", "ignored-fixture")
	in := syncArgs(t, dir, "box", "op")
	patch, err := base64.StdEncoding.DecodeString(in.PatchBase64)
	if err != nil || !bytes.Contains(patch, []byte{0xfe}) {
		t.Fatal("patch bytes lost", err)
	}
	if !bytes.Contains(patch, []byte("force-added")) {
		t.Fatal("staged ignored file missing")
	}
	if in.Base != gitFixture(t, dir, "rev-parse", "HEAD") || !strings.Contains(string(patch), "deleted file mode") || !strings.Contains(string(patch), "GIT binary patch") {
		t.Fatal(in)
	}
	if index := gitFixture(t, dir, "diff", "--cached", "--name-only"); index != "ignored-fixture" {
		t.Fatal("actual index modified", index)
	}
}

func syncArgs(t *testing.T, dir, box, id string) testboxguest.Request {
	t.Helper()
	script, err := filepath.Abs("../../scripts/testbox-sync.py")
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command("python3", script, box, id)
	c.Dir = dir
	data, err := c.CombinedOutput()
	if err != nil {
		t.Fatal(err, string(data))
	}
	var in testboxguest.Request
	if err = json.Unmarshal(data, &in); err != nil {
		t.Fatal(err)
	}
	return in
}
