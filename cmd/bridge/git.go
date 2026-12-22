package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// repo is one git working tree — the outer repo, or a submodule checkout. All
// git commands run with -C dir so nothing depends on the process cwd.
type repo struct {
	dir string
}

// out runs git quietly: stdout captured (trailing newline trimmed), stderr
// discarded. For queries whose failure just means "no".
func (r *repo) out(args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", r.dir}, args...)...)
	cmd.Stdin = nil
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	return strings.TrimRight(stdout.String(), "\n"), err
}

// outWhy is out for commands that talk to a remote, where the failure itself is
// worth reporting: on error, why says what went wrong (see failureCause).
func (r *repo) outWhy(args ...string) (stdout, why string, err error) {
	cmd := exec.Command("git", append([]string{"-C", r.dir}, args...)...)
	cmd.Stdin = nil
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err = cmd.Run(); err != nil {
		why = failureCause(errBuf.String(), err)
	}
	return strings.TrimRight(outBuf.String(), "\n"), why, err
}

// run runs git with its output passed through to ours, like the script's
// un-redirected commands (rebase, push, ...), so their diagnostics land in
// `docker logs` next to the bridge's own lines.
func (r *repo) run(args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", r.dir}, args...)...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// quiet runs git with all output discarded; only the exit status matters.
func (r *repo) quiet(args ...string) error {
	_, err := r.out(args...)
	return err
}

func (r *repo) revParse(ref string) (string, bool) {
	sha, err := r.out("rev-parse", "--verify", "--quiet", ref)
	return sha, err == nil && sha != ""
}

func (r *repo) refPresent(ref string) bool { _, ok := r.revParse(ref); return ok }
func (r *repo) headPresent() bool          { return r.refPresent("HEAD") }

func (r *repo) gitDir() (string, bool) {
	d, err := r.out("rev-parse", "--git-dir")
	if err != nil || d == "" {
		return "", false
	}
	if !filepath.IsAbs(d) {
		d = filepath.Join(r.dir, d)
	}
	return d, true
}

func (r *repo) rebaseInProgress() bool {
	d, ok := r.gitDir()
	if !ok {
		return false
	}
	return isDir(filepath.Join(d, "rebase-merge")) || isDir(filepath.Join(d, "rebase-apply"))
}

func (r *repo) isAncestor(a, b string) bool {
	return r.quiet("merge-base", "--is-ancestor", a, b) == nil
}

func (r *repo) hasCommit(sha string) bool {
	return r.quiet("cat-file", "-e", sha+"^{commit}") == nil
}

func (r *repo) dirty() bool {
	s, _ := r.out("status", "--porcelain")
	return s != ""
}

// indexIsGitlink: the index records path as a submodule pointer (mode 160000).
func (r *repo) indexIsGitlink(path string) bool {
	s, err := r.out("ls-files", "-s", "--", path)
	if err != nil || s == "" {
		return false
	}
	return strings.HasPrefix(s, "160000 ")
}

// abortRebaseClean: vault-wins — abort any in-progress rebase, restoring the
// working tree to our own (vault) commit, clean. We never `reset --hard` —
// that would discard the vault commit we are trying to protect. Returns false
// if rebase state survives the abort, so callers never claim a clean repo
// that isn't.
func (r *repo) abortRebaseClean() bool {
	if r.rebaseInProgress() {
		_ = r.quiet("rebase", "--abort")
	}
	if r.rebaseInProgress() {
		logErr("git rebase --abort FAILED — the repo may be left mid-rebase; manual cleanup needed in %s", r.dir)
		return false
	}
	return true
}

// recoverInterrupted cleans up after a cycle killed mid-operation. ctx labels
// messages ("" for the outer repo, "in submodule X" for a submodule).
func (r *repo) recoverInterrupted(ctx string) bool {
	d, ok := r.gitDir()
	if !ok {
		return true
	}
	if r.rebaseInProgress() {
		logInfo("recovering%s: aborting a rebase left by an interrupted cycle", ctxSp(ctx))
		if !r.abortRebaseClean() {
			return false
		}
	}
	lock := filepath.Join(d, "index.lock")
	if isFile(lock) {
		logInfo("recovering%s: removing a stale index.lock left by an interrupted cycle", ctxSp(ctx))
		_ = os.Remove(lock)
	}
	return true
}

// fetchBranch fetches origin/<branch>. Failure -> false (retry next tick),
// logged with the cause git or ssh gave. Fetching only that branch skips every other remote branch (PR
// branches), which the bridge never reads — but that refspec also fails when
// the remote simply has no such branch yet (pre-first-push), so disambiguate
// before failing.
func (r *repo) fetchBranch(branch, ctx string) bool {
	_, why, err := r.outWhy("fetch", "--prune", "origin", branch)
	if err == nil {
		return true
	}
	heads, err := r.out("ls-remote", "--heads", "origin", branch)
	if err == nil {
		if heads == "" {
			return true // empty remote: nothing to fetch; push creates the branch
		}
		logErr("git fetch failed%s although origin has a %s branch: %s — deferring to next tick", ctxOn(ctx), branch, why)
	} else {
		logErr("git fetch failed%s: %s — deferring to next tick", ctxOn(ctx), why)
	}
	return false
}

// remoteHead asks origin for the SHA at refs/heads/<branch> without
// transferring a single object — one ssh handshake. It carries its own
// deadline because it runs on the adaptive-polling tick: an unbounded probe
// that stalled would hold the cycle lock for as long as the connection did.
//
// Returns "" (and no error) when origin has no such branch — an empty repo
// waiting for its first push is not a failure. An error means we could not
// ask, which is different from "nothing has changed" and must not be
// flattened into it.
func (r *repo) remoteHead(branch string, timeout time.Duration) (string, error) {
	return r.remoteHeadAt("origin", branch, timeout)
}

// remoteHeadAt is remoteHead against any remote: a name, or a URL. A URL is
// how a submodule is probed — its routed (per-key) URL is passed outright
// rather than read back from its origin, which the cycle only (re)writes when
// it runs, so the probe asks the right place even before the first cycle has.
func (r *repo) remoteHeadAt(remote, branch string, timeout time.Duration) (string, error) {
	ref := "refs/heads/" + branch
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", r.dir, "ls-remote", remote, ref)
	cmd.Stdin = nil
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("git ls-remote timed out after %s", timeout)
		}
		return "", fmt.Errorf("git ls-remote failed: %s", failureCause(stderr.String(), err))
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		sha, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && name == ref {
			return sha, nil
		}
	}
	return "", nil
}

// remoteMoved reports whether origin's <branch> points somewhere our
// remote-tracking ref does not — i.e. whether a cycle would have anything new
// to pull.
//
// The bridge's OWN push can never make this true: a successful push updates
// refs/remotes/origin/<branch> to what it pushed, so the next probe compares
// equal. That is what makes this safe to run on a fast tick with no memory of
// what we last published — no stored SHA, no filtering pushes by author.
func (r *repo) remoteMoved(branch string, timeout time.Duration) (bool, error) {
	return r.remoteMovedAt("origin", branch, timeout)
}

// remoteMovedAt is remoteMoved asking <remote> (a name or a URL — see
// remoteHeadAt). The comparison is still against refs/remotes/origin/<branch>:
// that is the ref fetchBranch and pushBranch keep current, whatever address
// the question was put to.
func (r *repo) remoteMovedAt(remote, branch string, timeout time.Duration) (bool, error) {
	remoteSHA, err := r.remoteHeadAt(remote, branch, timeout)
	if err != nil {
		return false, err
	}
	local, ok := r.revParse("refs/remotes/origin/" + branch)
	if !ok {
		// Never fetched (a fresh container): anything on origin is new to us,
		// an empty origin is not.
		return remoteSHA != "", nil
	}
	// remoteSHA == "" with a local ref means the branch was deleted upstream.
	// A cycle would not fix that, so it is not a reason to start one.
	return remoteSHA != "" && remoteSHA != local, nil
}

// remoteBoilerplate is what git and ssh print around a failed connection
// whatever went wrong. Git's advice comes last, so quoting only the final line
// of stderr would report "and the repository exists." for every failure.
var remoteBoilerplate = []string{
	"fatal: Could not read from remote repository.",
	"Please make sure you have the correct access rights",
	"and the repository exists.",
	"Warning: Permanently added ",
}

// failureCause reduces a failed git command's stderr to one line saying what
// went wrong. Every line that isn't boilerplate is kept, because the ones ssh
// prints tell apart failures that otherwise look the same:
//
//	ssh: connect to host ... Connection timed out  (nothing answered)
//	Connection timed out during banner exchange    (accepted, then silence)
//	ssh: connect to host ... Connection refused    (actively turned away)
//
// If only boilerplate was printed its first line is used, and if nothing was,
// err itself.
func failureCause(stderr string, err error) string {
	var causes []string
	first := ""
	for _, l := range strings.Split(stderr, "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if first == "" {
			first = l
		}
		if !isRemoteBoilerplate(l) {
			causes = append(causes, l)
		}
	}
	if len(causes) > 0 {
		return strings.Join(causes, "; ")
	}
	if first != "" {
		return first
	}
	return err.Error()
}

func isRemoteBoilerplate(line string) bool {
	for _, b := range remoteBoilerplate {
		if strings.HasPrefix(line, b) {
			return true
		}
	}
	return false
}

// commitWorkingTree commits whatever is in the working tree ("vault wins"
// starts here). afterAdd, if set, runs between `git add -A` and the staged
// check — the outer repo uses it to un-stage unpushed submodule pointers.
// Returns false only on a git failure.
func (r *repo) commitWorkingTree(ctx string, afterAdd func() bool) bool {
	if !r.dirty() {
		logInfo("no local %s changes to commit", ctxOr(ctx))
		return true
	}
	if err := r.quiet("add", "-A"); err != nil {
		logErr("git add failed%s", ctxIn(ctx))
		return false
	}
	if afterAdd != nil && !afterAdd() {
		logErr("could not un-stage an unpushed submodule pointer")
		return false
	}
	// A dirty submodule (untracked files inside it, or one without a commit
	// yet) shows in status but stages nothing — that's not a commit.
	if r.quiet("diff", "--cached", "--quiet") == nil {
		logInfo("no local %s changes to commit", ctxOr(ctx))
		return true
	}
	msg := commitMessage(r.dir)
	if err := r.quiet("commit", "-q", "-m", msg); err != nil {
		logErr("git commit failed%s", ctxIn(ctx))
		return false
	}
	subject, _, _ := strings.Cut(msg, "\n")
	if ctx == "" {
		// The vault's own commit subject; the heartbeat reports it so a
		// successful cycle says what it actually synced.
		lastCommit = subject
	}
	logInfo("committed %s changes: %s", ctxOr(ctx), subject)
	return true
}

// commitMessage asks the commit-message helper (an LLM summary of the staged
// diff, run in the repo) and falls back to a plain label if it prints nothing.
func commitMessage(dir string) string {
	cmd := exec.Command("commit-message")
	cmd.Dir = dir
	out, err := cmd.Output()
	msg := strings.TrimSpace(string(out))
	if err != nil || msg == "" {
		return "vault auto-commit (" + timestamp() + ")"
	}
	return msg
}

// resolveGitlinkConflicts: merge strategies leave a submodule-pointer
// (gitlink) conflict unresolved even under -X theirs. Resolve every such entry
// in favour of the commit being replayed (stage 3 — the vault's pointer) and
// let the caller continue the rebase; the pointer is re-derived from the
// submodule's HEAD afterwards anyway. Returns false if nothing was resolved
// or any non-gitlink conflict remains (a real, unresolvable conflict).
func (r *repo) resolveGitlinkConflicts() bool {
	list, err := r.out("ls-files", "-u", "-z")
	if err != nil {
		return false
	}
	resolved := false
	for _, entry := range strings.Split(list, "\x00") {
		if entry == "" {
			continue
		}
		meta, path, ok := strings.Cut(entry, "\t")
		if !ok {
			return false
		}
		f := strings.Fields(meta) // mode sha stage
		if len(f) != 3 || f[0] != "160000" {
			return false
		}
		if f[2] != "3" {
			continue
		}
		if err := r.quiet("update-index", "--cacheinfo", "160000,"+f[1]+","+path); err != nil {
			return false
		}
		resolved = true
	}
	return resolved
}

// rebaseOnto integrates upstream (e.g. origin/main) by rebasing our vault
// commits onto it.
//
// vault-wins & self-healing: a conflict-free rebase keeps every side's
// changes. On a CONFLICT we replay resolving in favour of the vault — `-X
// theirs` keeps the commits being replayed (in a rebase "ours" is upstream and
// "theirs" is our vault commit), so a conflicting skill edit is overridden by
// your note instead of halting the bridge; non-conflicting skill hunks still
// merge in and the skill's overridden version remains in upstream's history.
// We alert so it's visible. Only a conflict that even a vault-wins replay
// can't apply (e.g. modify-vs-delete) aborts and alerts for upstream action.
//
// Returns rcOK integrated (silently, or a conflict auto-resolved for the vault
// — alerted); rcRetry a non-conflict rebase failure; rcConflict a conflict
// that can't be auto-resolved even for the vault (abort + alert).
func (r *repo) rebaseOnto(upstream, ctx string) rc {
	if !r.refPresent(upstream) {
		return rcOK
	}

	// Fast path: a conflict-free rebase integrates both sides untouched.
	if r.run("rebase", upstream) == nil {
		return rcOK
	}

	// The rebase failed. With the (default) merge backend a genuine conflict
	// always leaves unmerged index entries; anything else (a rebase that never
	// started, a transient error) is not a conflict — leave the repo clean and
	// retry.
	conflicted, _ := r.out("diff", "--name-only", "--diff-filter=U")
	conflicted = strings.ReplaceAll(strings.TrimSpace(conflicted), "\n", " ")
	if conflicted == "" && !r.rebaseInProgress() {
		logErr("git rebase %s failed%s for a non-conflict reason — deferring to next tick", upstream, ctxOn(ctx))
		return rcRetry
	}

	// A real conflict. Abort the failed attempt, then replay resolving in
	// favour of the vault so sync self-heals instead of stopping.
	if !r.abortRebaseClean() {
		logConflictAlert("rebase conflict%s AND the abort failed — repo may be left mid-rebase; run 'git rebase --abort' in %s.", ctxOn(ctx), r.dir)
		return rcConflict
	}
	if err := r.run("rebase", "-X", "theirs", upstream); err != nil && !r.rebaseInProgress() {
		// Never started (index.lock, hook, disk full): nothing was integrated,
		// so this is not a resolved conflict — retry next tick.
		logErr("git rebase -X theirs %s failed%s without starting — deferring to next tick", upstream, ctxOn(ctx))
		return rcRetry
	}
	// -X theirs cannot resolve submodule-pointer conflicts; do those by hand
	// and continue. Each iteration resolves at least one entry or stops, so
	// the loop is bounded by the number of replayed commits.
	for r.rebaseInProgress() && r.resolveGitlinkConflicts() {
		cmd := exec.Command("git", "-C", r.dir, "rebase", "--continue")
		cmd.Env = append(os.Environ(), "GIT_EDITOR=true")
		_ = cmd.Run()
	}
	if !r.rebaseInProgress() {
		if conflicted == "" {
			conflicted = "<unknown>"
		}
		logAlert("rebase conflict%s pulling %s — auto-resolved in favour of the vault (vault wins), so sync continues. A merged upstream change was overridden by your note in: %s . The upstream version is still in %s's history; re-apply it via a fresh PR if you wanted it. On a FIRST cycle a conflict here instead means upstream's existing history doesn't match the vault — see 'The first sync' in the README.", ctxOn(ctx), upstream, conflicted, upstream)
		return rcOK
	}

	// Even a vault-wins replay couldn't apply (e.g. a note edited here but
	// deleted upstream): don't leave a half-done rebase — abort clean and alert.
	if r.abortRebaseClean() {
		logConflictAlert("rebase conflict%s that could NOT be auto-resolved even in favour of the vault (e.g. a file modified on one side and deleted on the other). Repo left clean, nothing pushed; resolve it upstream. On a FIRST cycle see 'The first sync' in the README.", ctxOn(ctx))
	} else {
		logConflictAlert("rebase conflict%s AND the abort failed — repo may be left mid-rebase; run 'git rebase --abort' in %s.", ctxOn(ctx), r.dir)
	}
	return rcConflict
}

// pushBranch publishes HEAD to origin/<branch> — skipped when the remote
// branch already points at HEAD (the common idle cycle; saves an SSH round
// trip). If the push is rejected (a merge landed between our fetch and our
// push), fetch + rebase once and retry; otherwise defer. afterRetryRebase, if
// set, runs after that rebase — the outer repo re-records submodule pointers
// that may have moved with it. Returns like rebaseOnto.
func (r *repo) pushBranch(branch, ctx string, afterRetryRebase func() rc) rc {
	head, _ := r.revParse("HEAD")
	if remote, ok := r.revParse("origin/" + branch); ok && remote == head {
		logInfo("nothing to push%s (origin/%s is up to date)", ctxFor(ctx), branch)
		return rcOK
	}
	if r.run("push", "origin", "HEAD:"+branch) != nil {
		logInfo("push rejected%s (a merge may have raced us) — fetching and retrying once", ctxFor(ctx))
		retryCtx := "push-retry"
		if ctx != "" {
			retryCtx = ctx + " push-retry"
		}
		if !r.fetchBranch(branch, retryCtx) {
			return rcRetry
		}
		if res := r.rebaseOnto("origin/"+branch, retryCtx); res != rcOK {
			return res
		}
		if afterRetryRebase != nil {
			if res := afterRetryRebase(); res != rcOK {
				return res
			}
		}
		if r.run("push", "origin", "HEAD:"+branch) != nil {
			logErr("push still failing after retry%s — deferring to next tick. If this repeats every cycle, check that the deploy key has WRITE access and that no branch-protection rule blocks direct pushes to %s.", ctxFor(ctx), branch)
			return rcRetry
		}
	}
	logInfo("pushed%s to origin/%s", ctxSp(ctx), branch)
	return rcOK
}

func isDir(p string) bool  { st, err := os.Stat(p); return err == nil && st.IsDir() }
func isFile(p string) bool { st, err := os.Stat(p); return err == nil && st.Mode().IsRegular() }
func exists(p string) bool { _, err := os.Lstat(p); return err == nil }
