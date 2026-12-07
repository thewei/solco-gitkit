package gitworkbench

/**
 * [INPUT]: runner.go 的 Read / Mutate；ListWorktrees（operations.go）；parsePorcelainZ（changes_parsing.go）；Git 的 status / for-each-ref --contains / stash push -u / worktree remove [--force] 语义。
 * [OUTPUT]: InspectWorktreeRemoval（删除一个 worktree 前先读：改了几个文件、几个未跟踪、detached 的提交是否只在这里）；RemoveWorktreeAs（三种方式：Clean = Git 自己的规则、Stash = 含未跟踪先存入 stash 再删、Discard = --force 丢弃）；WorktreeRemoval / WorktreeRemoveMode。
 * [POS]: 与 RemoveWorktree（fork_more2.go）同域；UI 先 Inspect 再让用户选，不再把 Git 的 "use --force" 原话甩给用户；Discard 是唯一会丢数据的路径，由 UI 单独确认。
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

// WorktreeRemoveMode is what happens to uncommitted work when a work tree goes.
type WorktreeRemoveMode int

const (
	// WorktreeRemoveClean removes only a work tree Git itself calls clean.
	WorktreeRemoveClean WorktreeRemoveMode = iota
	// WorktreeRemoveStash saves every change, untracked files included, as a
	// stash of the repository and then removes the work tree.
	WorktreeRemoveStash
	// WorktreeRemoveDiscard removes it with --force: the changes are gone.
	WorktreeRemoveDiscard
)

// worktreeFileCap bounds the file list of an inspection; the counts stay exact.
const worktreeFileCap = 50

// WorktreeFileChange is one changed file of a work tree: Status is "M", "A",
// "D", "R", "C", "!" (conflicted) or "U" (untracked).
type WorktreeFileChange struct {
	Status string
	Path   string
}

// WorktreeRemoval is what removing one linked work tree would lose, read
// before the user is asked.
type WorktreeRemoval struct {
	Path     string
	Head     string // full hash of the checked-out commit
	Branch   string // "" when detached
	Detached bool
	// Modified counts tracked changes (staged or not, conflicts included);
	// Untracked counts files Git does not know yet.
	Modified  int
	Untracked int
	// Files is the first worktreeFileCap changes in Git's order.
	Files []WorktreeFileChange
	// OnlyHere is a detached HEAD that no branch, remote branch or tag reaches:
	// removing the folder leaves the commit reachable only through the reflog.
	OnlyHere bool
}

// Dirty reports uncommitted work Git would refuse to delete.
func (w WorktreeRemoval) Dirty() bool { return w.Modified+w.Untracked > 0 }

// linkedWorktree finds path among the repository's work trees. The main one
// (listed first) is never a target.
func (r *Runner) linkedWorktree(ctx context.Context, root, path string) (Worktree, error) {
	list, err := r.ListWorktrees(ctx, root)
	if err != nil {
		return Worktree{}, err
	}
	for i, wt := range list {
		if wt.Path != path {
			continue
		}
		if i == 0 {
			return Worktree{}, refusal("worktree", "the main work tree cannot be removed")
		}
		return wt, nil
	}
	return Worktree{}, refusal("worktree", "%q is not a work tree of this repository", path)
}

// InspectWorktreeRemoval reads the linked work tree at path (no mutation).
func (r *Runner) InspectWorktreeRemoval(ctx context.Context, root, path string) (WorktreeRemoval, error) {
	wt, err := r.linkedWorktree(ctx, root, path)
	if err != nil {
		return WorktreeRemoval{}, err
	}
	out := WorktreeRemoval{Path: wt.Path, Head: wt.Head, Branch: wt.Branch, Detached: wt.Detached}

	status, err := r.Read(ctx, wt.Path, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return WorktreeRemoval{}, err
	}
	for _, e := range parsePorcelainZ(status) {
		letter := worktreeStatusLetter(e.XY)
		if letter == "U" {
			out.Untracked++
		} else {
			out.Modified++
		}
		if len(out.Files) < worktreeFileCap {
			out.Files = append(out.Files, WorktreeFileChange{Status: letter, Path: e.Path})
		}
	}

	if wt.Detached && wt.Head != "" {
		refs, err := r.Read(ctx, root, "for-each-ref", "--contains", wt.Head, "--count=1", "--format=%(refname)", "refs/heads", "refs/remotes", "refs/tags")
		if err != nil {
			return WorktreeRemoval{}, err
		}
		out.OnlyHere = strings.TrimSpace(string(refs)) == ""
	}
	return out, nil
}

// worktreeStatusLetter is the one letter the UI shows for a porcelain XY pair.
func worktreeStatusLetter(xy string) string {
	switch {
	case xy == "??":
		return "U"
	case strings.ContainsRune(xy, 'U') || xy == "AA" || xy == "DD":
		return "!"
	case xy[0] != ' ':
		return string(xy[0])
	default:
		return string(xy[1])
	}
}

// RemoveWorktreeAs deletes one linked work tree. The main work tree is never a
// target; mode decides what happens to uncommitted work (see the constants).
func (r *Runner) RemoveWorktreeAs(ctx context.Context, root, path string, mode WorktreeRemoveMode) error {
	wt, err := r.linkedWorktree(ctx, root, path)
	if err != nil {
		return err
	}
	switch mode {
	case WorktreeRemoveClean:
		_, err = r.Mutate(ctx, root, "worktree", "remove", "--", path)
		return err
	case WorktreeRemoveDiscard:
		_, err = r.Mutate(ctx, root, "worktree", "remove", "--force", "--", path)
		return err
	case WorktreeRemoveStash:
		return r.stashThenRemoveWorktree(ctx, root, wt)
	}
	return refusal("worktree", "unknown removal mode %d", mode)
}

// stashThenRemoveWorktree stashes the work tree's changes (when it has any) and
// removes it. When the removal then fails the stash is kept and the error says
// so: the user's changes are never the casualty of a failed removal.
func (r *Runner) stashThenRemoveWorktree(ctx context.Context, root string, wt Worktree) error {
	status, err := r.Read(ctx, wt.Path, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return err
	}
	stashed := ""
	if len(parsePorcelainZ(status)) > 0 {
		stashed = "work tree " + filepath.Base(wt.Path)
		if _, err := r.Mutate(ctx, wt.Path, "stash", "push", "--include-untracked", "-m", stashed); err != nil {
			return err
		}
	}
	if _, err := r.Mutate(ctx, root, "worktree", "remove", "--", wt.Path); err != nil {
		if stashed != "" {
			return fmt.Errorf("the changes are saved in the stash %q, but the work tree could not be removed: %w", stashed, err)
		}
		return err
	}
	return nil
}
