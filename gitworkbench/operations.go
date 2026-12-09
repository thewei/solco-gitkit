package gitworkbench

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Working-tree and repository operations behind the Changes surface, beyond
// snapshot reading and commit: stage/unstage, discard, stash, fetch/pull/
// push, branch deletion and soft undo. Every mutation runs only on explicit
// user intent through the single-flight Runner; nothing here runs
// automatically, and destructive operations are confirmed by the UI first.
// The package-level bans stay: no force push, no clean, no reset --hard on a
// dirty tree (ResetTo's hard mode demands a clean one, user-approved 2026-11-03),
// and no network operation except the explicitly invoked fetch/pull/push/
// delete-remote-branch/submodule-update here.

// NetworkTimeout bounds one explicit network operation (fetch/pull/push).
const NetworkTimeout = 120 * time.Second

// Stage moves worktree changes of paths into the index (`git add --`).
func (r *Runner) Stage(ctx context.Context, root string, paths []string) error {
	if len(paths) == 0 {
		return errors.New("no paths to stage")
	}
	args := append([]string{"add", "--"}, paths...)
	_, err := r.Mutate(ctx, root, args...)
	return err
}

// Unstage moves index changes of paths back out of the index. On an unborn
// branch the staged files are simply unlinked from the index (`git rm
// --cached`), since there is no HEAD to restore from.
func (r *Runner) Unstage(ctx context.Context, root string, noHead bool, paths []string) error {
	if len(paths) == 0 {
		return errors.New("no paths to unstage")
	}
	var args []string
	if noHead {
		args = append([]string{"rm", "--cached", "--"}, paths...)
	} else {
		args = append([]string{"restore", "--staged", "--"}, paths...)
	}
	_, err := r.Mutate(ctx, root, args...)
	return err
}

// Discard throws away the worktree changes of tracked paths (`git restore
// --`). The UI must confirm before calling: the content is unrecoverable.
func (r *Runner) Discard(ctx context.Context, root string, paths []string) error {
	if len(paths) == 0 {
		return errors.New("no paths to discard")
	}
	if r.Journal {
		var removed []string
		return r.journaledWork(ctx, root, Operation{Kind: OpKindDiscard, Paths: paths},
			func() (string, error) {
				snap, gone, err := r.captureTracked(ctx, root, paths)
				removed = gone
				return snap, err
			},
			func() error {
				_, err := r.runMutating(ctx, root, mutateEnv(), append([]string{"restore", "--"}, paths...)...)
				return err
			}, func(op *Operation) { op.Removed = removed }, nil)
	}
	_, err := r.Mutate(ctx, root, append([]string{"restore", "--"}, paths...)...)
	return err
}

// DeleteUntracked removes untracked paths from the worktree directly — the
// sanctioned replacement for `git clean -f`, which stays banned. The UI must
// confirm before calling: the files are deleted, not stashed.
func (r *Runner) DeleteUntracked(root string, paths []string) error {
	if len(paths) == 0 {
		return errors.New("no paths to delete")
	}
	if len(paths) > MaxUntrackedFiles {
		return &Error{Class: ErrTooLarge, OpClass: OpMutate, Op: "delete",
			err: fmt.Errorf("%d paths exceed the delete bound", len(paths))}
	}
	for _, rel := range paths {
		if strings.Contains(rel, "\x00") || filepath.IsAbs(rel) {
			return &Error{Class: ErrRefusal, OpClass: OpMutate, Op: "delete",
				err: fmt.Errorf("refusing to delete %q", rel)}
		}
		// The joined path must stay inside the repository.
		target := filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))
		if target != root && !strings.HasPrefix(target, root+string(filepath.Separator)) {
			return &Error{Class: ErrRefusal, OpClass: OpMutate, Op: "delete",
				err: fmt.Errorf("refusing to delete %q", rel)}
		}
	}
	remove := func() error {
		for _, rel := range paths {
			target := filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))
			if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				return &Error{Class: ErrOther, OpClass: OpMutate, Op: "delete", err: err}
			}
		}
		return nil
	}
	if r.Journal {
		ctx := context.Background()
		return r.journaledWork(ctx, root, Operation{Kind: OpKindDeleteUntracked, Paths: paths},
			func() (string, error) { return r.captureUntracked(ctx, root, paths) }, remove, nil, nil)
	}
	return remove()
}

// Stash is one entry of the stash list.
type Stash struct {
	Ref     string // e.g. stash@{0}
	Hash    string // the stash commit itself (what a review of the stash reads)
	Base    string // the commit the stash was made on (its first parent); "" if unknown
	Subject string
}

// StashPush stashes the worktree and index; untracked files join with -u so
// "stash" puts the whole change set away, as the Changes list shows it.
func (r *Runner) StashPush(ctx context.Context, root, message string) error {
	// The engine's stash always carries a message; without one, Git's own
	// "WIP on <branch>" text is what the argv path keeps.
	if message != "" {
		if handled, err := r.viaWriter(root, "stash", func(w WriteBackend) error { return w.StashPush(ctx, root, message) }); handled {
			return err
		}
	}
	args := []string{"stash", "push", "-u"}
	if message != "" {
		args = append(args, "-m", message)
	}
	_, err := r.Mutate(ctx, root, args...)
	return err
}

// StashList enumerates the stash entries, newest first.
func (r *Runner) StashList(ctx context.Context, root string) ([]Stash, error) {
	if b, ok := r.Backend.(StashBackend); ok {
		return b.StashList(ctx, root)
	}
	out, err := r.Read(ctx, root, "stash", "list", "--format=%gd\t%H\t%P\t%gs")
	if err != nil {
		return nil, err
	}
	var stashes []Stash
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 4)
		s := Stash{Ref: parts[0]}
		if len(parts) > 3 {
			s.Hash = parts[1]
			s.Base, _, _ = strings.Cut(parts[2], " ")
			s.Subject = parts[3]
		}
		stashes = append(stashes, s)
	}
	return stashes, nil
}

// StashPop applies a stash entry and drops it on success.
func (r *Runner) StashPop(ctx context.Context, root, ref string) error {
	if !validStashRef(ref) {
		return &Error{Class: ErrRefusal, OpClass: OpMutate, Op: "stash",
			err: fmt.Errorf("invalid stash ref %q", ref)}
	}
	if handled, err := r.viaWriter(root, "stash", func(w WriteBackend) error { return w.StashPop(ctx, root, stashIndex(ref)) }); handled {
		return err
	}
	_, err := r.Mutate(ctx, root, "stash", "pop", ref)
	return err
}

// StashApply re-applies one stash entry and keeps it (Pop applies and drops).
func (r *Runner) StashApply(ctx context.Context, root, ref string) error {
	if !validStashRef(ref) {
		return &Error{Class: ErrRefusal, OpClass: OpMutate, Op: "stash",
			err: fmt.Errorf("invalid stash ref %q", ref)}
	}
	if handled, err := r.viaWriter(root, "stash", func(w WriteBackend) error { return w.StashApply(ctx, root, stashIndex(ref)) }); handled {
		return err
	}
	_, err := r.Mutate(ctx, root, "stash", "apply", ref)
	return err
}

// StashDrop deletes one stash entry.
func (r *Runner) StashDrop(ctx context.Context, root, ref string) error {
	if !validStashRef(ref) {
		return &Error{Class: ErrRefusal, OpClass: OpMutate, Op: "stash",
			err: fmt.Errorf("invalid stash ref %q", ref)}
	}
	if r.Journal {
		var message string
		return r.journaledWork(ctx, root, Operation{Kind: OpKindStashDrop},
			func() (string, error) {
				hash, err := r.Read(ctx, root, "rev-parse", "--verify", ref+"^{commit}")
				if err != nil {
					return "", err
				}
				subject, err := r.Read(ctx, root, "log", "-1", "--format=%s", strings.TrimSpace(string(hash)))
				message = strings.TrimSpace(string(subject))
				return strings.TrimSpace(string(hash)), err
			},
			func() error {
				if w, ok := r.Backend.(WriteBackend); ok {
					return w.StashDrop(ctx, root, stashIndex(ref))
				}
				_, err := r.runMutating(ctx, root, mutateEnv(), "stash", "drop", ref)
				return err
			}, func(op *Operation) { op.Name = message }, nil)
	}
	if handled, err := r.viaWriter(root, "stash", func(w WriteBackend) error { return w.StashDrop(ctx, root, stashIndex(ref)) }); handled {
		return err
	}
	_, err := r.Mutate(ctx, root, "stash", "drop", ref)
	return err
}

// validStashRef accepts only git's own stash references, so a name can never
// travel as an option value.
func validStashRef(ref string) bool {
	if !strings.HasPrefix(ref, "stash@{") || !strings.HasSuffix(ref, "}") {
		return false
	}
	for _, c := range ref[len("stash@{") : len(ref)-1] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// DefaultRemote returns the repository's remote to act against: the first
// configured remote, or "origin" when none is configured yet.
func (r *Runner) DefaultRemote(ctx context.Context, root string) string {
	out, err := r.Read(ctx, root, "remote")
	if err != nil {
		return "origin"
	}
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return "origin"
}

// CurrentBranch returns the checked-out branch, "" on a detached HEAD.
func (r *Runner) CurrentBranch(ctx context.Context, root string) string {
	out, err := r.Read(ctx, root, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return ""
	}
	name := strings.TrimSpace(string(out))
	if name == "HEAD" {
		return ""
	}
	return name
}

// UpstreamStatus is the tracking state of the current branch.
type UpstreamStatus struct {
	Remote string // the remote the branch tracks, "" when none
	Branch string // the upstream branch name
	Ahead  int
	Behind int
	OK     bool
}

// Diverged reports history on both sides of the upstream: Git refuses a
// plain push and a fast-forward pull for it.
func (u UpstreamStatus) Diverged() bool { return u.OK && u.Ahead > 0 && u.Behind > 0 }

// Upstream reads the tracking status of the current branch: no network.
func (r *Runner) Upstream(ctx context.Context, root string) (UpstreamStatus, error) {
	var st UpstreamStatus
	name, err := r.Read(ctx, root, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	if err != nil {
		// No upstream configured: a normal state, not a failure.
		return st, nil
	}
	full := strings.TrimSpace(string(name))
	st.OK = true
	if i := strings.Index(full, "/"); i > 0 {
		st.Remote, st.Branch = full[:i], full[i+1:]
	} else {
		st.Branch = full
	}
	count, err := r.Read(ctx, root, "rev-list", "--left-right", "--count", full+"...HEAD")
	if err != nil {
		return st, nil
	}
	fields := strings.Fields(string(count))
	if len(fields) == 2 {
		st.Behind, _ = atoi(fields[0])
		st.Ahead, _ = atoi(fields[1])
	}
	return st, nil
}

// Fetch refreshes one remote (explicit user intent; never automatic).
func (r *Runner) Fetch(ctx context.Context, root, remote string) error {
	_, err := r.network(ctx, root, "fetch", remote)
	return err
}

// PullFFOnly pulls with --ff-only: Git refuses a diverged history instead of
// creating surprise merges, and the UI surfaces the refusal.
func (r *Runner) PullFFOnly(ctx context.Context, root, remote, branch string) error {
	_, err := r.network(ctx, root, "pull", "--ff-only", remote, branch)
	return err
}

// Push publishes the branch to the remote; setUpstream sets tracking the
// first time a branch is published.
func (r *Runner) Push(ctx context.Context, root, remote, branch string, setUpstream bool) error {
	return r.PushTo(ctx, root, remote, branch, branch, setUpstream)
}

// PushTo publishes local branch src as dst on the remote: a branch whose
// upstream has another name (or lives on a second remote) must land on that
// upstream, not on a same-named branch of the first remote.
func (r *Runner) PushTo(ctx context.Context, root, remote, src, dst string, setUpstream bool) error {
	args := []string{"push"}
	if setUpstream {
		args = append(args, "-u")
	}
	spec := src
	if dst != "" && dst != src {
		spec = src + ":" + dst
	}
	args = append(args, remote, spec)
	_, err := r.network(ctx, root, args...)
	return err
}

// network runs one explicit network mutation under the single-flight lock
// with the longer network deadline.
func (r *Runner) network(ctx context.Context, root string, args ...string) ([]byte, error) {
	unlock, err := r.LockRepo(root, first(args))
	if err != nil {
		return nil, err
	}
	defer unlock()

	out, err := r.run(ctx, OpMutate, NetworkTimeout, MaxReadOutput, mutateEnv(), root, args)
	if err != nil {
		if ge, ok := GitError(err); ok && ge.Class == ErrOther {
			ge.Class = classifyErr(ge.Stderr)
		}
	}
	return out, err
}

// DeleteBranch deletes a local branch with Git's safe -d: unmerged branches
// are refused, never forced away.
func (r *Runner) DeleteBranch(ctx context.Context, root, name string) error {
	if err := r.validateLocalBranch(ctx, root, name); err != nil {
		return err
	}
	if r.Journal {
		return r.journaledWork(ctx, root, Operation{Kind: OpKindBranchDelete, Name: name},
			func() (string, error) {
				tip, err := r.Read(ctx, root, "rev-parse", "--verify", "refs/heads/"+name)
				return strings.TrimSpace(string(tip)), err
			},
			func() error {
				if w, ok := r.Backend.(WriteBackend); ok {
					return w.DeleteBranch(ctx, root, name)
				}
				_, err := r.runMutating(ctx, root, mutateEnv(), "branch", "-d", name)
				return err
			}, nil, nil)
	}
	if handled, err := r.viaWriter(root, "branch", func(w WriteBackend) error { return w.DeleteBranch(ctx, root, name) }); handled {
		return err
	}
	_, err := r.Mutate(ctx, root, "branch", "-d", name)
	return err
}

// UndoLastCommit soft-resets a LOCAL unpushed non-root HEAD commit:
// changes remain staged. Never silently rewrite a commit referenced by a
// known remote-tracking ref; published history should use Revert instead.
func (r *Runner) UndoLastCommit(ctx context.Context, root string) error {
	if err := r.RequireCleanWorktree(ctx, root); err != nil {
		return err
	}
	parent, err := r.Read(ctx, root, "rev-parse", "--verify", "--quiet", "HEAD^")
	if err != nil || strings.TrimSpace(string(parent)) == "" {
		return &Error{Class: ErrStaleState, OpClass: OpMutate, Op: "reset",
			err: errors.New("no parent commit to restore; the initial commit cannot be undone here")}
	}
	refs, err := r.Read(ctx, root, "for-each-ref", "--format=%(refname)", "--contains", "HEAD", "refs/remotes")
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(refs))) != 0 {
		return &Error{Class: ErrRefusal, OpClass: OpMutate, Op: "reset",
			err: errors.New("HEAD is included in a remote-tracking branch; use Revert instead of rewriting published history")}
	}
	_, err = r.Mutate(ctx, root, "reset", "--soft", "HEAD~1")
	return err
}

// Tag is one lightweight tag of the repository.
type Tag struct{ Name string }

// ListTags enumerates tags, newest creation first, bounded.
func (r *Runner) ListTags(ctx context.Context, root string) ([]Tag, error) {
	if b, ok := r.Backend.(TagBackend); ok {
		return b.ListTags(ctx, root)
	}
	out, err := r.Read(ctx, root, "tag", "--sort=-creatordate")
	if err != nil {
		return nil, err
	}
	var tags []Tag
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			tags = append(tags, Tag{Name: line})
		}
		if len(tags) >= 500 {
			break
		}
	}
	return tags, nil
}

// CreateTag creates a lightweight tag at HEAD.
func (r *Runner) CreateTag(ctx context.Context, root, name string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("tag name is required")
	}
	if _, err := r.Read(ctx, root, "check-ref-format", "--allow-onelevel", name); err != nil {
		return fmt.Errorf("invalid tag name %q", name)
	}
	if handled, err := r.viaWriter(root, "tag", func(w WriteBackend) error { return w.CreateTag(ctx, root, name, "") }); handled {
		return err
	}
	_, err := r.Mutate(ctx, root, "tag", name)
	return err
}

// CreateTagAt tags one exact commit.
func (r *Runner) CreateTagAt(ctx context.Context, root, name, hash string) error {
	if !validFullCommitID(hash) {
		return &Error{Class: ErrRefusal, OpClass: OpMutate, Op: "tag", err: errors.New("a full Git commit hash is required")}
	}
	if _, err := r.Read(ctx, root, "check-ref-format", "--allow-onelevel", name); err != nil || strings.TrimSpace(name) == "" {
		return fmt.Errorf("invalid tag name %q", name)
	}
	if handled, err := r.viaWriter(root, "tag", func(w WriteBackend) error { return w.CreateTag(ctx, root, name, hash) }); handled {
		return err
	}
	_, err := r.Mutate(ctx, root, "tag", name, hash)
	return err
}

// PushTag publishes one existing tag (explicit; plain Push never sends tags).
func (r *Runner) PushTag(ctx context.Context, root, remote, name string) error {
	if _, err := r.Read(ctx, root, "rev-parse", "--verify", "--quiet", "refs/tags/"+name); err != nil {
		return &Error{Class: ErrStaleState, OpClass: OpMutate, Op: "push", err: fmt.Errorf("%q is not a tag", name)}
	}
	_, err := r.network(ctx, root, "push", remote, "refs/tags/"+name)
	return err
}

// DeleteTag removes one tag.
func (r *Runner) DeleteTag(ctx context.Context, root, name string) error {
	if handled, err := r.viaWriter(root, "tag", func(w WriteBackend) error { return w.DeleteTag(ctx, root, name) }); handled {
		return err
	}
	_, err := r.Mutate(ctx, root, "tag", "-d", name)
	return err
}

// Worktree is one checked-out work tree of the repository.
type Worktree struct {
	Path     string
	Head     string
	Branch   string // "main" for refs/heads/main; "" when bare or detached
	Bare     bool
	Detached bool
}

// ListWorktrees enumerates the repository's work trees (no network).
func (r *Runner) ListWorktrees(ctx context.Context, root string) ([]Worktree, error) {
	if b, ok := r.Backend.(WorktreeBackend); ok {
		return b.ListWorktrees(ctx, root)
	}
	out, err := r.Read(ctx, root, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var worktrees []Worktree
	var cur *Worktree
	flush := func() {
		if cur != nil {
			worktrees = append(worktrees, *cur)
			cur = nil
		}
	}
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			cur = &Worktree{Path: strings.TrimPrefix(line, "worktree ")}
		case cur == nil:
			continue
		case strings.HasPrefix(line, "HEAD "):
			cur.Head = strings.TrimPrefix(line, "HEAD ")
		case strings.HasPrefix(line, "branch "):
			ref := strings.TrimPrefix(line, "branch ")
			cur.Branch = strings.TrimPrefix(ref, "refs/heads/")
		case line == "bare":
			cur.Bare = true
		case line == "detached":
			cur.Detached = true
		case line == "":
			flush()
		}
	}
	flush()
	return worktrees, nil
}

// AddWorktree checks out a new work tree at path on a branch named after
// the path's folder, created from HEAD.
func (r *Runner) AddWorktree(ctx context.Context, root, path string) error {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return &Error{Class: ErrRefusal, OpClass: OpMutate, Op: "worktree",
			err: fmt.Errorf("worktree path must be absolute, got %q", path)}
	}
	folder := filepath.Base(path)
	if _, err := r.Read(ctx, root, "check-ref-format", "--allow-onelevel", folder); err != nil {
		return &Error{Class: ErrRefusal, OpClass: OpMutate, Op: "worktree",
			err: fmt.Errorf("cannot derive a branch name from %q", folder)}
	}
	_, err := r.Mutate(ctx, root, "worktree", "add", "-b", folder, path, "HEAD")
	return err
}

// CommitInfo is one entry of the commit history.
type CommitInfo struct {
	Hash    string // full hash
	Short   string
	Subject string
	Author  string
	Time    time.Time
	Parents []string // real Git ancestry for native graph projection
	// Refs are the refs that point at this commit (graph reads only).
	Refs []CommitRef
}

// ListCommits reads the history of HEAD, newest first, bounded.
func (r *Runner) ListCommits(ctx context.Context, root string, limit int) ([]CommitInfo, error) {
	return r.readCommits(ctx, root, limit)
}

// CommitMessage reads the full message (subject, blank line, body) of one
// commit, trailing whitespace trimmed. The hash must name a commit; a
// non-commit is refused before the log runs.
func (r *Runner) CommitMessage(ctx context.Context, root, hash string) (string, error) {
	if _, err := r.Read(ctx, root, "rev-parse", "--verify", "--quiet", hash+"^{commit}"); err != nil {
		return "", &Error{Class: ErrStaleState, OpClass: OpRead, Op: "log",
			err: fmt.Errorf("%q is not a commit", hash)}
	}
	out, err := r.Read(ctx, root, "log", "-1", "--format=%B", hash, "--")
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(out), " \t\r\n"), nil
}

// CommitSnapshot builds the change set of one commit: its diff against the
// first parent (or the empty tree for a root commit). Review-only: the
// staged/unstaged sides and the worktree do not apply.
func (r *Runner) CommitSnapshot(ctx context.Context, root, hash string) (*ChangesSnapshot, error) {
	// One process proves the hash is a commit and names its first parent.
	_, parents, err := r.commitParents(ctx, root, hash, "show")
	if err != nil {
		return nil, err
	}
	return r.commitSnapshotFrom(ctx, root, hash, parents)
}

// commitParents asks Git for a commit's full name and parents in one process
// (`rev-list --parents -n 1`), which also refuses anything that is not a
// commit. A name that could be read as an option is refused first.
func (r *Runner) commitParents(ctx context.Context, root, hash, op string) (full string, parents []string, err error) {
	notCommit := &Error{Class: ErrStaleState, OpClass: OpRead, Op: op, err: fmt.Errorf("%q is not a commit", hash)}
	if hash == "" || strings.HasPrefix(hash, "-") {
		return "", nil, notCommit
	}
	out, rerr := r.Read(ctx, root, "rev-list", "--parents", "-n", "1", hash, "--")
	fields := strings.Fields(string(out))
	if rerr != nil || len(fields) == 0 {
		return "", nil, notCommit
	}
	return fields[0], fields[1:], nil
}

// commitSnapshotFrom is CommitSnapshot after the parents are known.
func (r *Runner) commitSnapshotFrom(ctx context.Context, root, hash string, parents []string) (*ChangesSnapshot, error) {
	snap := &ChangesSnapshot{Root: root, Head: hash, Signature: hash, GeneratedAt: r.now()}

	// The first parent, or the empty tree for a root commit.
	from := ""
	if len(parents) > 0 {
		from = parents[0]
	} else {
		from = emptyTreeID(ctx, r, root)
	}
	rangeArg := from + ".." + hash
	snap.DiffBase = rangeArg

	budget := &snapshotBudget{limit: MaxSnapshotBytes}
	files, adds, dels, truncated, err := r.rangeFiles(ctx, root, rangeArg, budget)
	if err != nil {
		snap.Err = err.Error()
		return snap, err
	}
	snap.Files, snap.TotalAdditions, snap.TotalDeletions, snap.Truncated = files, adds, dels, truncated
	sortFilesByPath(snap.Files)
	return snap, nil
}

// StashSnapshot is a stash as one review: the tracked changes it holds
// (against the commit it was made on) plus, when it was made with -u, the
// untracked files Git keeps on the stash commit's third parent.
func (r *Runner) StashSnapshot(ctx context.Context, root, hash string) (*ChangesSnapshot, error) {
	snap, err := r.CommitSnapshot(ctx, root, hash)
	if err != nil {
		return snap, err
	}
	third, terr := r.Read(ctx, root, "rev-parse", "--verify", "--quiet", hash+"^3")
	untracked := strings.TrimSpace(string(third))
	if terr != nil || untracked == "" {
		return snap, nil
	}
	budget := &snapshotBudget{limit: MaxSnapshotBytes}
	files, adds, dels, truncated, err := r.rangeFiles(ctx, root, emptyTreeID(ctx, r, root)+".."+untracked, budget)
	if err != nil {
		snap.Err = err.Error()
		return snap, err
	}
	snap.Files = append(snap.Files, files...)
	snap.TotalAdditions += adds
	snap.TotalDeletions += dels
	snap.Truncated = snap.Truncated || truncated
	sortFilesByPath(snap.Files)
	return snap, nil
}

// rangeFiles reads the changed files of one from..to range for a review.
func (r *Runner) rangeFiles(ctx context.Context, root, rangeArg string, budget *snapshotBudget) (files []ChangeFile, adds, dels int, truncated bool, err error) {
	// The two listings are independent reads: run them together. The line
	// counts say which files are too big to read with the rest, so the patch
	// waits for both.
	var ns, nsStats []byte
	var nsErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		nsStats, _ = r.Read(ctx, root, "diff", "--numstat", "-z", "-M", rangeArg)
	}()
	ns, nsErr = r.Read(ctx, root, "diff", "--name-status", "-z", "-M", rangeArg)
	wg.Wait()
	if nsErr != nil {
		return nil, 0, 0, false, nsErr
	}
	entries := parseNameStatusZ(ns)
	numstat := parseNumstatZ(nsStats)
	patch, whole, err := r.readDiff(ctx, root, largeDiffExcludes(entries, numstat),
		"diff", "--no-color", "--no-ext-diff", "--no-textconv", "-M", "-U3",
		"--submodule=short", rangeArg)
	if err != nil {
		return nil, 0, 0, false, err
	}
	truncated = !budget.take(int64(len(patch)))
	patches := parsePatchSet(patch)

	files, adds, dels = emitChangeFiles(entries, patches, numstat, nil, nil, emitOptions{DeferAll: !whole})
	for i := range files {
		// Name-status entries always set the first column; a commit review
		// has no index sides.
		files[i].Staged, files[i].Unstaged = false, false
	}
	return files, adds, dels, truncated, nil
}

// parseNameStatusZ parses `git diff --name-status -z`: a status token
// ("M", "R100", …) followed by one path, or a source and a destination for
// renames and copies.
func parseNameStatusZ(data []byte) []porcelainEntry {
	var entries []porcelainEntry
	tokens := strings.Split(string(data), "\x00")
	for i := 0; i < len(tokens); i++ {
		status := tokens[i]
		if status == "" {
			continue
		}
		letter := status[0]
		if i+1 >= len(tokens) {
			break
		}
		e := porcelainEntry{XY: string(letter) + " ", Path: tokens[i+1]}
		i++
		if letter == 'R' || letter == 'C' {
			if i+1 >= len(tokens) {
				break
			}
			e.OldPath = e.Path
			e.Path = tokens[i+1]
			i++
		}
		entries = append(entries, e)
	}
	return entries
}

// atoi parses a small non-negative count, 0 on anything else.
func atoi(s string) (int, bool) {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
		if n > 1<<30 {
			return 0, false
		}
	}
	return n, true
}
