package gitworkbench

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// detachedWorktree adds a linked work tree and detaches it at HEAD, like the
// leftover `wt-commit` checkouts a red-green run leaves behind.
func detachedWorktree(t *testing.T, root string, r *Runner) string {
	t.Helper()
	ctx, cancel := opCtx(t)
	defer cancel()
	if err := r.AddWorktree(ctx, root, filepath.Join(t.TempDir(), "wt-commit")); err != nil {
		t.Fatal(err)
	}
	list, err := r.ListWorktrees(ctx, root)
	if err != nil || len(list) != 2 {
		t.Fatalf("want 2 work trees, got %+v (%v)", list, err)
	}
	wt := list[1].Path // Git reports the resolved path (macOS /private/var)
	mustRunGitAt(t, wt, "checkout", "-q", "--detach")
	return wt
}

func TestInspectWorktreeRemovalCleanAndDirty(t *testing.T) {
	ctx, cancel := opCtx(t)
	defer cancel()
	root, r := tempRepo(t)
	wt := detachedWorktree(t, root, r)

	got, err := r.InspectWorktreeRemoval(ctx, root, wt)
	if err != nil {
		t.Fatal(err)
	}
	if got.Dirty() || !got.Detached || got.OnlyHere {
		t.Fatalf("a clean detached checkout of HEAD: %+v", got)
	}

	// A tracked change, a staged add and an untracked file.
	writeRepoFile(t, wt, "base.txt", "edited\n")
	writeRepoFile(t, wt, "staged.txt", "s\n")
	mustRunGitAt(t, wt, "add", "staged.txt")
	writeRepoFile(t, wt, "notes.txt", "n\n")

	got, err = r.InspectWorktreeRemoval(ctx, root, wt)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Dirty() || got.Modified != 2 || got.Untracked != 1 || len(got.Files) != 3 {
		t.Fatalf("2 tracked changes + 1 untracked, got %+v", got)
	}
	for _, f := range got.Files {
		if f.Path == "notes.txt" && f.Status != "U" {
			t.Fatalf("untracked file reported as %q", f.Status)
		}
	}

	if _, err := r.InspectWorktreeRemoval(ctx, root, root); err == nil {
		t.Fatal("the main work tree is never a removal target")
	}
	if _, err := r.InspectWorktreeRemoval(ctx, root, "/tmp/not-a-worktree"); err == nil {
		t.Fatal("an unlisted path must be refused")
	}
}

func TestInspectWorktreeRemovalFlagsACommitOnNoBranch(t *testing.T) {
	ctx, cancel := opCtx(t)
	defer cancel()
	root, r := tempRepo(t)
	wt := detachedWorktree(t, root, r)

	commitAll(t, wt, "spike.txt", "spike\n", "a commit only this checkout has")
	got, err := r.InspectWorktreeRemoval(ctx, root, wt)
	if err != nil {
		t.Fatal(err)
	}
	if !got.OnlyHere || got.Head == "" {
		t.Fatalf("a detached commit on no branch must be flagged: %+v", got)
	}

	mustRunGit(t, root, "branch", "rescued", got.Head)
	got, err = r.InspectWorktreeRemoval(ctx, root, wt)
	if err != nil {
		t.Fatal(err)
	}
	if got.OnlyHere {
		t.Fatal("once a branch holds the commit it is no longer only here")
	}
}

func TestRemoveWorktreeAsStashKeepsTheChanges(t *testing.T) {
	ctx, cancel := opCtx(t)
	defer cancel()
	root, r := tempRepo(t)
	wt := detachedWorktree(t, root, r)
	writeRepoFile(t, wt, "base.txt", "edited in the checkout\n")
	writeRepoFile(t, wt, "notes.txt", "untracked\n")

	if err := r.RemoveWorktreeAs(ctx, root, wt, WorktreeRemoveStash); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt); err == nil {
		t.Fatal("folder should be gone")
	}
	stashes, err := r.StashList(ctx, root)
	if err != nil || len(stashes) != 1 {
		t.Fatalf("want exactly one stash, got %+v (%v)", stashes, err)
	}
	if !strings.Contains(stashes[0].Subject, "wt-commit") {
		t.Fatalf("the stash should name the work tree it came from: %q", stashes[0].Subject)
	}
	// Untracked files are in it, too.
	if got := gitLines(t, root, "ls-tree", "-r", "--name-only", "stash@{0}^3"); !strings.Contains(got, "notes.txt") {
		t.Fatalf("untracked file missing from the stash: %q", got)
	}
}

func TestRemoveWorktreeAsStashOnACleanTreeMakesNoStash(t *testing.T) {
	ctx, cancel := opCtx(t)
	defer cancel()
	root, r := tempRepo(t)
	wt := detachedWorktree(t, root, r)

	if err := r.RemoveWorktreeAs(ctx, root, wt, WorktreeRemoveStash); err != nil {
		t.Fatal(err)
	}
	if stashes, _ := r.StashList(ctx, root); len(stashes) != 0 {
		t.Fatalf("a clean work tree has nothing to stash, got %+v", stashes)
	}
	if _, err := os.Stat(wt); err == nil {
		t.Fatal("folder should be gone")
	}
}

func TestRemoveWorktreeAsDiscardForcesAndLeavesNoStash(t *testing.T) {
	ctx, cancel := opCtx(t)
	defer cancel()
	root, r := tempRepo(t)
	wt := detachedWorktree(t, root, r)
	writeRepoFile(t, wt, "base.txt", "edited\n")
	writeRepoFile(t, wt, "notes.txt", "untracked\n")

	if err := r.RemoveWorktreeAs(ctx, root, wt, WorktreeRemoveDiscard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt); err == nil {
		t.Fatal("folder should be gone")
	}
	if stashes, _ := r.StashList(ctx, root); len(stashes) != 0 {
		t.Fatalf("discard must not stash, got %+v", stashes)
	}
}

func TestRemoveWorktreeAsCleanModeKeepsGitsRefusal(t *testing.T) {
	ctx, cancel := opCtx(t)
	defer cancel()
	root, r := tempRepo(t)
	wt := detachedWorktree(t, root, r)
	writeRepoFile(t, wt, "notes.txt", "untracked\n")

	if err := r.RemoveWorktreeAs(ctx, root, wt, WorktreeRemoveClean); err == nil {
		t.Fatal("clean mode must not remove a work tree with changes")
	}
	if _, err := os.Stat(filepath.Join(wt, "notes.txt")); err != nil {
		t.Fatal("the refused removal must leave the files alone")
	}
	if err := r.RemoveWorktreeAs(ctx, root, root, WorktreeRemoveDiscard); err == nil {
		t.Fatal("no mode may remove the main work tree")
	}
}
