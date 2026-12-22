package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// git runs a git command in dir and fails the test if it does not succeed.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return string(out)
}

func commitFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "add "+name)
}

// The adaptive-polling probe, against a real remote. The property that matters
// most is the last one: the bridge's own push must not look like a change, or
// every push would trigger another cycle a minute later.
func TestRemoteMoved(t *testing.T) {
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	git(t, root, "init", "-q", "--bare", "-b", "main", bare)

	work := filepath.Join(root, "work")
	git(t, root, "clone", "-q", bare, work)
	w := &repo{dir: work}

	// An empty remote is not "moved": there is nothing to pull, and a cycle
	// would have no work to do.
	if moved, err := w.remoteMoved("main", probeTimeout); err != nil || moved {
		t.Fatalf("empty remote: moved = %v, err = %v; want false, nil", moved, err)
	}

	// Seed origin from a second clone — this stands in for a merged pull
	// request: a commit that appears on origin without the bridge doing it.
	other := filepath.Join(root, "other")
	git(t, root, "clone", "-q", bare, other)
	commitFile(t, other, "note.md", "hello\n")
	git(t, other, "push", "-q", "origin", "HEAD:main")

	// Our clone has never fetched it, so there is something new to pull.
	if moved, err := w.remoteMoved("main", probeTimeout); err != nil || !moved {
		t.Fatalf("after an upstream push: moved = %v, err = %v; want true, nil", moved, err)
	}

	// Fetching is what settles it: the tracking ref now matches origin.
	if !w.fetchBranch("main", "") {
		t.Fatal("fetchBranch failed")
	}
	if moved, err := w.remoteMoved("main", probeTimeout); err != nil || moved {
		t.Fatalf("after fetching: moved = %v, err = %v; want false, nil", moved, err)
	}

	// Our OWN push must not read as a change. A successful push advances
	// refs/remotes/origin/main, so the next probe compares equal without the
	// bridge having to remember what it published.
	git(t, work, "reset", "--hard", "-q", "origin/main")
	commitFile(t, work, "vault.md", "from the vault\n")
	if r := w.pushBranch("main", "", nil); r != rcOK {
		t.Fatalf("pushBranch = %v, want rcOK", r)
	}
	if moved, err := w.remoteMoved("main", probeTimeout); err != nil || moved {
		t.Fatalf("after our own push: moved = %v, err = %v; want false, nil", moved, err)
	}
}

// A probe that cannot reach its remote must report an error, never a quiet
// "nothing changed" — the two lead to different decisions on the tick.
func TestRemoteHeadUnreachable(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main", dir)
	git(t, dir, "remote", "add", "origin", filepath.Join(dir, "does-not-exist.git"))

	r := &repo{dir: dir}
	if _, err := r.remoteHead("main", 30*time.Second); err == nil {
		t.Error("remoteHead on a missing remote returned no error")
	}
	if _, err := r.remoteMoved("main", 30*time.Second); err == nil {
		t.Error("remoteMoved on a missing remote returned no error")
	}
}

// The stderr samples are what git 2.39 and OpenSSH 9.2 (the image's versions)
// really print for each failure.
func TestFailureCause(t *testing.T) {
	const advice = "fatal: Could not read from remote repository.\n\n" +
		"Please make sure you have the correct access rights\nand the repository exists.\n"
	cases := []struct{ name, stderr, want string }{
		{"silent", "", "exit status 128"},
		{"blank", "  \n \n", "exit status 128"},
		{"one line", "fatal: nope\n\n", "fatal: nope"},
		{"only boilerplate", advice, "fatal: Could not read from remote repository."},
		{"nothing answered",
			"ssh: connect to host github.com port 22: Connection timed out\r\n" + advice,
			"ssh: connect to host github.com port 22: Connection timed out"},
		{"accepted, then silence",
			"Connection timed out during banner exchange\r\nConnection to 127.0.0.1 port 2299 timed out\r\n" + advice,
			"Connection timed out during banner exchange; Connection to 127.0.0.1 port 2299 timed out"},
		{"no access",
			"Warning: Permanently added 'github.com' (ED25519) to the list of known hosts.\r\ngit@github.com: Permission denied (publickey).\r\n" + advice,
			"git@github.com: Permission denied (publickey)."},
	}
	for _, c := range cases {
		if got := failureCause(c.stderr, errors.New("exit status 128")); got != c.want {
			t.Errorf("%s: failureCause = %q, want %q", c.name, got, c.want)
		}
	}
}

// Both places that ask origin something must pass ssh's own words on: the
// cycle's fetch (whose log line becomes the heartbeat message) and the probe.
func TestRemoteFailuresNameTheCause(t *testing.T) {
	const cause = "ssh: connect to host example.invalid port 22: Connection timed out"
	root := t.TempDir()
	ssh := filepath.Join(root, "ssh")
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\necho '"+cause+"' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSH_COMMAND", ssh)
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	work := filepath.Join(root, "work")
	git(t, root, "init", "-q", "-b", "main", work)
	git(t, work, "remote", "add", "origin", "git@example.invalid:x/y.git")
	r := &repo{dir: work}

	prev := lastProblem
	t.Cleanup(func() { lastProblem = prev })
	if r.fetchBranch("main", "") {
		t.Fatal("fetchBranch succeeded against a dead remote")
	}
	if want := "git fetch failed: " + cause + " — deferring to next tick"; lastProblem != want {
		t.Errorf("fetch logged %q, want %q", lastProblem, want)
	}
	if _, err := r.remoteHead("main", probeTimeout); err == nil || err.Error() != "git ls-remote failed: "+cause {
		t.Errorf("probe error = %v, want it to end in %q", err, cause)
	}
}
