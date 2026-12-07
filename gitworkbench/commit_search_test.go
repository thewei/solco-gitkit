package gitworkbench

import (
	"context"
	"strings"
	"testing"
)

/**
 * [INPUT]: commit_search.go、filterRig（commit_filter_test.go：main 上 c1 c2 c2b c3 c4，未合并的 side 上 s1）
 * [OUTPUT]: 提交搜索的合同：说明里逐词都要出现（不分大小写、字面匹配）、作者、哈希前缀（精确命中排最前）、#只按哈希、@只按作者、不在当前分支上的提交也找得到、隐藏的分支仍隐藏、Limit、空查询不查、以 - 开头的查询不会被 Git 当成选项
 * [POS]: 搜索中心 Commits 页的内核防线
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

func TestSearchCommits(t *testing.T) {
	ctx := context.Background()
	root, r := filterRig(t)
	all, err := r.FilterCommits(ctx, root, CommitFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var c3 CommitInfo
	for _, c := range all {
		if c.Subject == "c3" {
			c3 = c
		}
	}
	for _, c := range []struct {
		name, query string
		hidden      []string
		limit       int
		want        string
	}{
		{"a word of the message, any case", "C2B", nil, 0, "c2b"},
		{"a word that several share, newest first", "c2", nil, 0, "c2b,c2"},
		{"a commit on a branch HEAD does not reach", "s1", nil, 0, "s1"},
		{"the author", "@test", nil, 0, "initial,c4,c3,c2b,s1,c2,c1"},
		{"the author by plain word", "test", nil, 0, "initial,c4,c3,c2b,s1,c2,c1"},
		{"a hash prefix goes first", c3.Hash[:8], nil, 0, "c3"},
		{"#: hashes only", "#" + c3.Hash[:8], nil, 0, "c3"},
		{"#: a word is not a hash", "#c2", nil, 0, ""},
		{"@: a message word is not an author", "@c2", nil, 0, ""},
		{"a hidden branch stays hidden", "s1", []string{"refs/heads/side"}, 0, ""},
		{"limit (Git cuts each read in graph order)", "@test", nil, 2, "c4,c3"},
		{"nothing asked", "  ", nil, 0, ""},
		{"a query that looks like an option is only text", "--all", nil, 0, ""},
		{"no match", "zzz-none", nil, 0, ""},
	} {
		got, err := r.SearchCommits(ctx, root, c.query, c.hidden, c.limit)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if g := subjectsOf(got); g != c.want {
			t.Errorf("%s: got %q, want %q", c.name, g, c.want)
		}
	}
	// A hash match comes before the words that merely contain it.
	got, err := r.SearchCommits(ctx, root, strings.ToUpper(c3.Hash[:6]), nil, 0)
	if err != nil || len(got) == 0 || got[0].Hash != c3.Hash {
		t.Errorf("an upper-case hash prefix: %v, %v", subjectsOf(got), err)
	}
}

func TestSearchCommitsAllWordsMustAppear(t *testing.T) {
	ctx := context.Background()
	root, r := tempRepo(t)
	commitAll(t, root, "a.txt", "1\n", "queue drains in order")
	commitAll(t, root, "b.txt", "2\n", "queue only")
	got, err := r.SearchCommits(ctx, root, "queue order", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if s := subjectsOf(got); s != "queue drains in order" {
		t.Errorf("two words: %q", s)
	}
}
