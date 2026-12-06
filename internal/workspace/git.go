// Git: every workspace is a LOCAL git repository, so every change to the
// constitution, the memory wiki, the handoff, and working files is traceable
// and reproducible. This matters doubly for memory: pages are RE-SYNTHESIZED
// in place (evolve, not accrete), so git history is how you see how the
// understanding of a topic changed over time.
//
// Commit policy: NOT per keystroke. Commits happen at natural boundaries:
//   - Init makes the initial scaffold commit.
//   - After each completed harness turn that modified tracked files, the
//     Session Manager auto-commits (config [workspace] git_autocommit,
//     default true) with a generated message naming the changed paths.
//   - `agentd memory add` commits the page change on its own, so a memory
//     re-synthesis lands as its own comprehensible commit.
//
// A REMOTE is optional and OFF by default: nothing is ever pushed
// automatically. [workspace] remote = "..." is recorded for a manual,
// opt-in push; local history first.
//
// Implementation: plain os/exec git (no library). Every helper degrades
// gracefully: if git is not installed or the root is not a repo, callers log
// and skip; a session never crashes over version control.
package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kjhnns/agentd/internal/harness"
	"github.com/kjhnns/agentd/internal/procgroup"
)

// gitIdentity pins a commit identity so autocommits work even where
// user.name/user.email are unset. Auto maintenance runs in the foreground:
// a detached gc would be killed with git's process group if git exited
// before the gc child called setsid. It stays under the operation deadline.
// The model can write .git/config and .git/hooks, so hooks and the fsmonitor
// command are off for every workspace git call. Other repo-config exec paths
// (filters, gpg.program, submodules) stay: they run as the same user the model
// already is, and gitEnv keeps agentd's secrets out of their environment.
var gitIdentity = []string{"-c", "user.name=agentd", "-c", "user.email=agentd@localhost",
	"-c", "gc.autoDetach=false", "-c", "maintenance.autoDetach=false",
	"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}

// gitEnv is the environment of a workspace git call: the child env allow list
// (no agentd secrets, no inherited GIT_* overrides), no credential prompt, and
// no optional index.lock for status, so a killed status leaves no lock.
func gitEnv() []string {
	return append(harness.ChildEnv(os.Environ(), nil, nil), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
}

// gitOpTimeout bounds one git OPERATION: a single helper call, or the whole
// status-add-commit sequence of an autocommit. Several of them run under the
// session lock (post-turn autocommit, reset and idle checkpoints), so a hung
// git must not wedge the session. A normal status in the main workspace takes
// tens of milliseconds. A var so tests can shorten it.
var gitOpTimeout = 2 * time.Minute

// git runs one git command with its own gitOpTimeout bound.
func (w *Workspace) git(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitOpTimeout)
	defer cancel()
	return w.gitCtx(ctx, args...)
}

// gitCtx runs git in its own process group (procgroup). When ctx ends, the
// whole group is killed (git may run hooks, pagers, ssh); when git exits,
// what is left of its group (a hook's background job holding the pipe) is
// killed too. Auto maintenance runs in the foreground (gitIdentity), under
// the same deadline.
func (w *Workspace) gitCtx(ctx context.Context, args ...string) (string, error) {
	full := append([]string{"-C", w.Root}, append(gitIdentity, args...)...)
	cmd := procgroup.CommandContext(ctx, "git", full...)
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return string(out), fmt.Errorf("git %s: timed out (operation bound %s, process group killed; a stale .git/index.lock or .git/objects/maintenance.lock may be left in %s): %w",
			strings.Join(args, " "), gitOpTimeout, w.Root, ctx.Err())
	}
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// GitAvailable reports whether a git binary is on PATH.
func GitAvailable() bool {
	_, err := exec.LookPath("git")
	return err == nil
}

// IsGitRepo reports whether the workspace root is inside a git work tree.
func (w *Workspace) IsGitRepo() bool {
	ctx, cancel := context.WithTimeout(context.Background(), gitOpTimeout)
	defer cancel()
	ok, _ := w.isGitRepo(ctx)
	return ok
}

// isGitRepo is IsGitRepo under the caller's deadline. A probe that ran out of
// time is an error, not "not a repository".
func (w *Workspace) isGitRepo(ctx context.Context) (bool, error) {
	if w.gitRepo.Load() {
		return true, nil
	}
	out, err := w.gitCtx(ctx, "rev-parse", "--is-inside-work-tree")
	if err != nil && ctx.Err() != nil {
		return false, err
	}
	ok := err == nil && strings.TrimSpace(out) == "true"
	if ok {
		w.gitRepo.Store(true)
	}
	return ok, nil
}

// gitignore keeps transient noise out of history while TRACKING everything
// that matters: instructions/, memory/, context.md, and working files.
// work/media/ holds ingested media binaries (internal/media) which are
// retention-swept, not versioned.
const starterGitignore = `.DS_Store
*.tmp
*.swp
work/media/
`

// GitInit initializes version control for the workspace: git init (if not
// already a repo), a starter .gitignore, and an initial commit of whatever is
// currently scaffolded. Idempotent; safe to call on an existing repo.
func (w *Workspace) GitInit() error {
	if !GitAvailable() {
		return fmt.Errorf("workspace %s: git not installed; workspace left unversioned", w.Name)
	}
	if !w.IsGitRepo() {
		if _, err := w.git("init"); err != nil {
			return err
		}
	}
	if err := writeIfAbsent(w.Root+"/.gitignore", starterGitignore); err != nil {
		return err
	}
	has, err := w.GitHasChanges()
	if err != nil {
		return err
	}
	if has {
		_, err = w.GitCommitAll("workspace: scaffold starter (agentd init-workspace)")
	}
	return err
}

// GitHasChanges reports whether the work tree has uncommitted changes
// (including untracked files).
func (w *Workspace) GitHasChanges() (bool, error) {
	out, err := w.git("status", "--porcelain")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

// ChangedPaths lists the paths git considers changed (staged, unstaged, or
// untracked), used to generate commit messages.
func (w *Workspace) ChangedPaths() ([]string, error) {
	out, err := w.git("status", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	paths, _ := statusPaths(out)
	return paths, nil
}

// statusPaths decodes NUL-delimited paths, including spaces and newlines.
func statusPaths(out string) (paths, untracked []string) {
	entries := strings.Split(out, "\x00")
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		if len(entry) < 4 {
			continue
		}
		path := entry[3:]
		paths = append(paths, path)
		if entry[:2] == "??" {
			untracked = append(untracked, path)
		}
		if strings.ContainsAny(entry[:2], "RC") {
			i++ // The next entry is the rename/copy source.
		}
	}
	return
}

// nestedRepos finds untracked repositories without descending into them.
func (w *Workspace) nestedRepos(ctx context.Context, untracked []string) ([]string, error) {
	var nested []string
	for _, path := range untracked {
		err := filepath.WalkDir(filepath.Join(w.Root, path), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("scan for nested repos: %w", err) // the shared deadline
			}
			if !d.IsDir() {
				return nil
			}
			if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
				rel, err := filepath.Rel(w.Root, path)
				if err != nil {
					return err
				}
				nested = append(nested, filepath.ToSlash(rel))
				return filepath.SkipDir
			} else if !os.IsNotExist(err) {
				return err
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return nested, nil
}

// GitCommitAll stages everything and commits with msg, returning the short hash.
// The whole sequence shares one gitOpTimeout deadline.
func (w *Workspace) GitCommitAll(msg string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitOpTimeout)
	defer cancel()
	out, err := w.gitCtx(ctx, "status", "--porcelain", "-z")
	if err != nil || out == "" {
		return "", err
	}
	return w.commitStatus(ctx, msg, out, false)
}

func (w *Workspace) commitStatus(ctx context.Context, msg, status string, summarize bool) (string, error) {
	_, untracked := statusPaths(status)
	nested, err := w.nestedRepos(ctx, untracked)
	if err != nil {
		return "", err
	}
	args := []string{"add", "-A", "--ignore-errors", "--", "."}
	for _, path := range nested {
		args = append(args, ":(top,exclude,literal)"+path)
	}
	_, addErr := w.gitCtx(ctx, args...)
	if addErr != nil && ctx.Err() != nil {
		return "", addErr // out of time: report the add, not the next step
	}
	if _, err := w.gitCtx(ctx, "diff", "--cached", "--quiet"); err == nil {
		return "", addErr
	} else {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return "", err
		}
	}
	if summarize {
		staged, err := w.gitCtx(ctx, "diff", "--cached", "--name-only", "-z")
		if err != nil {
			return "", err
		}
		msg += ": " + summarizeChanges(strings.Split(strings.TrimSuffix(staged, "\x00"), "\x00"))
	}
	if _, err := w.gitCtx(ctx, "commit", "-m", msg); err != nil {
		return "", err
	}
	out, err := w.gitCtx(ctx, "rev-parse", "--short", "HEAD")
	if err != nil {
		return "", err
	}
	if addErr != nil {
		log.Printf("workspace %s: committed %s with staging warning: %v", w.Name, strings.TrimSpace(out), addErr)
	}
	return strings.TrimSpace(out), nil
}

// AutoCommit commits changed workspace files and logs any partial staging
// failure. The repo probe, status, add, diff, commit and rev-parse steps share one
// gitOpTimeout deadline, so the caller's session lock is held for at most
// about that long.
func (w *Workspace) AutoCommit(prefix string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitOpTimeout)
	defer cancel()
	if ok, err := w.isGitRepo(ctx); err != nil || !ok {
		return "", err
	}
	w.noteStaleMaintenanceLock()
	out, err := w.gitCtx(ctx, "status", "--porcelain", "-z")
	if err != nil || out == "" {
		return "", err
	}
	return w.commitStatus(ctx, prefix, out, true)
}

// noteStaleMaintenanceLock logs an objects/maintenance.lock older than two
// operation bounds (a killed foreground maintenance can leave one; git then
// skips maintenance). It never removes the lock: age does not prove that no
// git process holds it, so removal is left to a human.
func (w *Workspace) noteStaleMaintenanceLock() {
	lock := filepath.Join(w.Root, ".git", "objects", "maintenance.lock")
	if fi, err := os.Stat(lock); err == nil && time.Since(fi.ModTime()) > 2*gitOpTimeout {
		log.Printf("workspace %s: %s is %s old; git skips auto maintenance until it is removed (left in place)",
			w.Name, lock, time.Since(fi.ModTime()).Round(time.Second))
	}
}

// summarizeChanges builds a compact, informative commit subject from changed
// paths: memory pages by slug first (history of an evolving page should be
// findable), then other notable files, then a count of the rest.
func summarizeChanges(paths []string) string {
	var memory, other []string
	for _, p := range paths {
		if strings.HasPrefix(p, "memory/pages/") && strings.HasSuffix(p, ".md") {
			slug := strings.TrimSuffix(strings.TrimPrefix(p, "memory/pages/"), ".md")
			memory = append(memory, slug)
		} else if p == "memory/INDEX.md" {
			// index churn accompanies page edits; only worth naming alone
			if len(paths) == 1 {
				other = append(other, p)
			}
		} else {
			other = append(other, p)
		}
	}
	sort.Strings(memory)
	sort.Strings(other)
	var parts []string
	if len(memory) > 0 {
		parts = append(parts, "memory: "+strings.Join(memory, ", "))
	}
	const maxNamed = 4
	if len(other) > maxNamed {
		parts = append(parts, strings.Join(other[:maxNamed], ", ")+fmt.Sprintf(" +%d more", len(other)-maxNamed))
	} else if len(other) > 0 {
		parts = append(parts, strings.Join(other, ", "))
	}
	if len(parts) == 0 {
		return "update"
	}
	return strings.Join(parts, "; ")
}
