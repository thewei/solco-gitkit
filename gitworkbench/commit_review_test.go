package gitworkbench

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

/**
 * [INPUT]: commit_review.go、真实临时仓库（根提交、多行说明、合并提交、带标签）
 * [OUTPUT]: ReadCommitReview 的合同：与分开读（CommitSnapshot / CommitMessage / CommitByHash）逐项相同（文件、说明、元数据）；根提交以空树为底；合并提交取第一个父提交；多行说明原样（只去尾部空白）；非提交与以 - 开头的名字在读之前被拒；一次点击最多起 5 个读进程（旧路径 8～10 个）
 * [POS]: 2026-12-09 提交审阅"秒开"的内核防线
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

func reviewRig(t *testing.T) (string, *Runner) {
	t.Helper()
	root, r := tempRepo(t)
	commitAll(t, root, "a.txt", "1\n", "first")
	commitAll(t, root, "b.txt", "b\nbb\n", "second\n\nthe body\nof two lines")
	runGit(t, root, "checkout", "-q", "-b", "side")
	commitAll(t, root, "s.txt", "s\n", "side work")
	runGit(t, root, "checkout", "-q", "-")
	runGit(t, root, "merge", "--no-ff", "-q", "-m", "merge side", "side")
	runGit(t, root, "tag", "v1")
	return root, r
}

func TestReadCommitReviewEqualsTheSeparateReads(t *testing.T) {
	ctx := context.Background()
	root, r := reviewRig(t)
	for _, rev := range []string{"HEAD", "HEAD~1", "HEAD^2", "v1"} {
		hash := gitLines(t, root, "rev-parse", rev+"^{commit}")
		rv, err := r.ReadCommitReview(ctx, root, hash)
		if err != nil {
			t.Fatalf("%s: %v", rev, err)
		}
		snap, err := r.CommitSnapshot(ctx, root, hash)
		if err != nil {
			t.Fatal(err)
		}
		msg, _ := r.CommitMessage(ctx, root, hash)
		info, _ := r.CommitByHash(ctx, root, hash)
		if !reflect.DeepEqual(rv.Snapshot.Files, snap.Files) || rv.Snapshot.DiffBase != snap.DiffBase ||
			rv.Snapshot.TotalAdditions != snap.TotalAdditions || rv.Snapshot.TotalDeletions != snap.TotalDeletions {
			t.Errorf("%s: snapshot differs: %+v vs %+v", rev, rv.Snapshot.Files, snap.Files)
		}
		if rv.Message != msg {
			t.Errorf("%s: message %q, want %q", rev, rv.Message, msg)
		}
		if rv.Info == nil || info == nil || rv.Info.Hash != info.Hash || rv.Info.Subject != info.Subject || rv.Info.Author != info.Author ||
			!rv.Info.Time.Equal(info.Time) || !reflect.DeepEqual(rv.Info.Parents, info.Parents) || !reflect.DeepEqual(rv.Info.Refs, info.Refs) {
			t.Errorf("%s: info %+v, want %+v", rev, rv.Info, info)
		}
	}
}

func TestReadCommitReviewShapes(t *testing.T) {
	ctx := context.Background()
	root, r := reviewRig(t)

	root0 := gitLines(t, root, "rev-list", "--max-parents=0", "HEAD")
	rv, err := r.ReadCommitReview(ctx, root, root0)
	if err != nil || len(rv.Snapshot.Files) == 0 {
		t.Fatalf("a root commit reads against the empty tree: %v %+v", err, rv)
	}
	two := gitLines(t, root, "rev-parse", "HEAD~1")
	if rv, err = r.ReadCommitReview(ctx, root, two); err != nil || rv.Message != "second\n\nthe body\nof two lines" {
		t.Errorf("a multi-line message is whole: %q %v", rv.Message, err)
	}
	merge, err := r.ReadCommitReview(ctx, root, "HEAD")
	if err != nil || len(merge.Info.Parents) != 2 || len(merge.Snapshot.Files) != 1 || merge.Snapshot.Files[0].Path != "s.txt" {
		t.Errorf("a merge is shown against its first parent: %v %+v", err, merge)
	}
	for name, hash := range map[string]string{
		"a blob":        "HEAD:a.txt",
		"an option":     "--all",
		"empty":         "",
		"nothing there": "deadbeefdeadbeef",
	} {
		if rv, err := r.ReadCommitReview(ctx, root, hash); err == nil || rv != nil {
			t.Errorf("%s accepted: %+v", name, rv)
		}
	}
}

// One click is at most five Git processes, three deep.
func TestReadCommitReviewStartsFewProcesses(t *testing.T) {
	ctx := context.Background()
	root, r := reviewRig(t)
	log := NewCommandLog()
	r.Commands = log
	hash := gitLines(t, root, "rev-parse", "HEAD~1")
	before := len(log.reads)
	if _, err := r.ReadCommitReview(ctx, root, hash); err != nil {
		t.Fatal(err)
	}
	var ran []string
	for _, e := range log.reads[before:] {
		ran = append(ran, strings.Join(e.Args[:min(len(e.Args), 2)], " "))
	}
	if len(ran) < 4 {
		t.Fatalf("only %d reads were logged (%q): the command log is not seeing them", len(ran), ran)
	}
	if len(ran) > 5 {
		t.Errorf("%d processes (%q); want at most 5", len(ran), ran)
	}
}
