package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestJobDir(t *testing.T) {
	top, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	execute := filepath.Join(top, "execute")
	dir := filepath.Join(execute, "dir_7", "scratch")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	uid := os.Getuid()
	for _, ok := range []string{dir, filepath.Dir(dir)} {
		if got, err := JobDir(execute, ok, uid); err != nil || got != ok {
			t.Errorf("%s: %s %v", ok, got, err)
		}
	}
	if err := os.Symlink("/private/tmp", filepath.Join(execute, "dir_8")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(execute, "other"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "/", execute, filepath.Join(execute, "dir_8"), filepath.Join(execute, "other"), filepath.Join(dir, "deeper")} {
		if _, err := JobDir(execute, bad, uid); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if _, err := JobDir(execute, dir, uid+1); err == nil {
		t.Error("a directory of another account was accepted")
	}
}

func TestJobEnv(t *testing.T) {
	env := JobEnv([]string{"HOME=/Users/x", "TMPDIR=/var/folders/x", "A=1", "PATH="}, HomeEnv("/e/dir_1", "/e/dir_1/.tmp", "slot1", 0))
	for _, want := range []string{"HOME=/e/dir_1", "TMPDIR=/e/dir_1/.tmp", "A=1", "PATH=" + SystemPath, "USER=slot1", "CFFIXED_USER_HOME=/e/dir_1"} {
		if !slices.Contains(env, want) {
			t.Errorf("%s is missing from %v", want, env)
		}
	}
	if slices.Contains(env, "HOME=/Users/x") || slices.Contains(env, "PATH=") || slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "http_") }) {
		t.Errorf("%v", env)
	}
	env = JobEnv([]string{"PATH=/opt/bin"}, HomeEnv("/e/dir_1", "/e/dir_1/.tmp", "job", 3128))
	if !slices.Contains(env, "PATH=/opt/bin") || !slices.Contains(env, "https_proxy=http://localhost:3128") || slices.Contains(env, "PATH="+SystemPath) {
		t.Errorf("%v", env)
	}
}
