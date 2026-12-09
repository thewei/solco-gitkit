package gitworkbench

import (
	"context"
	"strings"
	"sync"
)

/**
 * [INPUT]: operations.go 的 commitParents / commitSnapshotFrom、commit_graph.go 的 commitFormat / parseCommits、Runner.Read（只读，可并发）
 * [OUTPUT]: CommitReview 与 ReadCommitReview：一次读出一个提交审阅所需的全部——变更快照、列表元数据、完整说明——只起必要的 Git 进程：一次 rev-list --parents 同时证明是提交并给出父提交，随后说明 + 元数据（一次 log）与快照（名称状态 / 行数并行，补丁最后）同时进行
 * [POS]: 2026-12-09 "点一个提交有加载窗口，Fork 是秒开"：原先 CommitSnapshot 3 次 rev-parse 式的串行校验 + CommitMessage 与 CommitByHash 各自再校验、各自再读，一次点击要起 8～10 个进程。这里是 5 个，关键路径 3 步（rev-list → 名称状态‖行数 → 补丁）
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

// CommitReview is what the Commits view shows of one commit.
type CommitReview struct {
	// Snapshot is the commit against its first parent (the empty tree for a
	// root commit). On a failed read it is the partial snapshot, as
	// CommitSnapshot returns it.
	Snapshot *ChangesSnapshot
	// Info is the list metadata (decorations included); nil when Git gave none.
	Info *CommitInfo
	// Message is the full message, trailing whitespace trimmed.
	Message string
}

// reviewFormat is the list format plus the full message after a record
// separator (%x1e; Git never writes it into a message it accepted).
const reviewFormat = commitFormat + "%x1e%B"

// ReadCommitReview reads one commit for review. The error is the snapshot's:
// a missing message or metadata only leaves that part empty.
func (r *Runner) ReadCommitReview(ctx context.Context, root, hash string) (*CommitReview, error) {
	_, parents, err := r.commitParents(ctx, root, hash, "show")
	if err != nil {
		return nil, err
	}
	rv := &CommitReview{}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		out, lerr := r.Read(ctx, root, "log", "-1", "--decorate=full", reviewFormat, hash, "--")
		if lerr != nil {
			return
		}
		head, msg, _ := strings.Cut(string(out), "\x1e")
		if cs := parseCommits([]byte(head)); len(cs) > 0 {
			rv.Info = &cs[0]
		}
		rv.Message = strings.TrimRight(msg, " \t\r\n")
	}()
	rv.Snapshot, err = r.commitSnapshotFrom(ctx, root, hash, parents)
	wg.Wait()
	return rv, err
}
