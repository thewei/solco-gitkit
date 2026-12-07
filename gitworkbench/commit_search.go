package gitworkbench

import (
	"context"
	"sort"
	"strconv"
	"strings"
)

/**
 * [INPUT]: Runner.Read、commitFormat / parseCommits / graphRevs（commit_graph.go）、isHex
 * [OUTPUT]: SearchCommits：在整个图谱（所有分支、远程、标签，隐藏的仍隐藏）里按文字找提交——提交说明（逐词都要出现）、作者、哈希前缀；"#xxxx" 只按哈希、"@name" 只按作者；返回与图谱同形的 CommitInfo，哈希精确命中排最前，其余新的在前
 * [POS]: 搜索中心的 Commits 页的内核；与 FilterCommits 不同，它由 Git 自己（--grep / --author）查整个历史，不受已读入窗口大小限制，只受 limit 限制；字符一律按字面（-F）、不分大小写（-i），查询文字永远以 --grep= / --author= 形式交给 Git，不可能被当成选项
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

// SearchCommits finds commits whose message holds every word of query, whose
// author contains it, or whose hash starts with it. "#abc" asks for hashes
// only and "@ann" for authors only. An empty query finds nothing.
func (r *Runner) SearchCommits(ctx context.Context, root, query string, hidden []string, limit int) ([]CommitInfo, error) {
	q := strings.TrimSpace(query)
	byHash, byAuthor, byMessage := true, true, true
	switch {
	case strings.HasPrefix(q, "#"):
		q, byAuthor, byMessage = strings.TrimSpace(q[1:]), false, false
	case strings.HasPrefix(q, "@"):
		q, byHash, byMessage = strings.TrimSpace(q[1:]), false, false
	}
	if q == "" {
		return nil, nil
	}
	if limit <= 0 || limit > MaxGraphLimit {
		limit = 100
	}
	head := []string{"--literal-pathspecs", "log", "-n", strconv.Itoa(limit), "--decorate=full", commitFormat, "-i", "-F"}
	revs := graphRevs(GraphQuery{Hidden: hidden})

	var exact, found []CommitInfo
	if byHash && len(q) >= 4 && len(q) <= 40 && isHex(strings.ToLower(q)) {
		args := append(append([]string{}, head[:3]...), "1", "--decorate=full", commitFormat, strings.ToLower(q), "--")
		if out, err := r.Read(ctx, root, args...); err == nil {
			exact = parseCommits(out)
		}
	}
	if byMessage {
		args := append([]string{}, head...)
		words := strings.Fields(q)
		for _, w := range words {
			args = append(args, "--grep="+w)
		}
		if len(words) > 1 {
			args = append(args, "--all-match")
		}
		out, err := r.Read(ctx, root, append(args, revs...)...)
		if err != nil {
			return nil, err
		}
		found = append(found, parseCommits(out)...)
	}
	if byAuthor {
		args := append(append([]string{}, head...), "--author="+q)
		out, err := r.Read(ctx, root, append(args, revs...)...)
		if err != nil {
			return nil, err
		}
		found = append(found, parseCommits(out)...)
	}
	seen := map[string]bool{}
	var rest []CommitInfo
	for _, c := range exact {
		seen[c.Hash] = true
	}
	for _, c := range found {
		if !seen[c.Hash] {
			seen[c.Hash] = true
			rest = append(rest, c)
		}
	}
	sort.SliceStable(rest, func(i, j int) bool { return rest[i].Time.After(rest[j].Time) })
	out := append(exact, rest...)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
