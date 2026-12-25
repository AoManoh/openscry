package search

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/AoManoh/openscry/internal/sources"
	"github.com/AoManoh/openscry/internal/xposts"
)

// XPost 是回答中的一条 X 帖子和核对结果。模型会把一条帖子的内容配上另一条的编号，也会列出时间范围
// 以外的帖子；只看回答无法发现。
type XPost struct {
	URL string `json:"url"` // 回答给出的链接
	// PostedAt 由编号换算，读不到帖子时也准确。
	PostedAt time.Time `json:"posted_at"`
	// Problem 非空表示这条链接不能直接使用。
	Problem string `json:"problem,omitempty"`
	// Post 是帖子的实际内容，读取失败时为空。
	Post *xposts.Post `json:"post,omitempty"`
}

const (
	maxXPosts     = 20 // 单次最多核对的帖子数
	xCheckTimeout = 8 * time.Second
)

// checkXPosts 读取回答里提到的 X 帖子，核对是否存在、作者是否一致、是否在时间范围内。since 为零值
// 时不检查时间。核对只补充信息，失败时用警告说明，不影响回答。
func (s *Service) checkXPosts(ctx context.Context, answer string, cited []sources.Source, since time.Time) ([]XPost, string) {
	if !s.x.Available() {
		return nil, ""
	}
	text := answer
	for _, src := range cited {
		text += "\n" + src.URL
	}
	claimed := make(map[string]xposts.Ref) // 同一编号只保留一条；带作者的优先于 x.com/i/status
	var ids []string
	for _, r := range xposts.Refs(text) {
		if _, valid := xposts.PostedAt(r.ID); !valid {
			continue
		}
		if prev, seen := claimed[r.ID]; !seen {
			ids = append(ids, r.ID)
			claimed[r.ID] = r
		} else if prev.Handle == "i" {
			claimed[r.ID] = r
		}
	}
	if len(ids) == 0 {
		return nil, ""
	}
	var notes []string
	if len(ids) > maxXPosts {
		notes = append(notes, fmt.Sprintf("only the first %d of %d X posts were checked", maxXPosts, len(ids)))
		ids = ids[:maxXPosts]
	}

	checkCtx, cancel := context.WithTimeout(ctx, xCheckTimeout)
	defer cancel()
	found := s.x.Lookup(checkCtx, ids)
	posts, problems, unread := make([]XPost, 0, len(ids)), 0, 0
	for _, id := range ids {
		ref, l := claimed[id], found[id]
		at, _ := xposts.PostedAt(id)
		if ref.Handle == "i" && l.Post != nil {
			ref.Handle = l.Post.Author // x.com/i/status/ 形式的链接没有写作者
		}
		p := XPost{URL: "https://x.com/" + ref.Handle + "/status/" + id, PostedAt: at, Post: l.Post}
		var wrong []string
		switch {
		case errors.Is(l.Err, xposts.ErrNotFound):
			wrong = append(wrong, l.Err.Error())
		case l.Err != nil:
			unread++
		case !strings.EqualFold(ref.Handle, l.Post.Author):
			wrong = append(wrong, fmt.Sprintf("this post is by @%s, not @%s", l.Post.Author, ref.Handle))
		}
		if at.Before(since) {
			wrong = append(wrong, "older than the requested time range")
		}
		if p.Problem = strings.Join(wrong, "; "); p.Problem != "" {
			problems++
		}
		posts = append(posts, p)
	}
	slices.SortStableFunc(posts, func(a, b XPost) int { return b.PostedAt.Compare(a.PostedAt) })
	if problems > 0 {
		notes = append(notes, fmt.Sprintf("%d of %d X links in this answer have problems, see the X posts list", problems, len(ids)))
	}
	if unread > 0 {
		notes = append(notes, fmt.Sprintf("%d X posts could not be read to check author and content; their times are still exact", unread))
	}
	return posts, strings.Join(notes, "; ")
}

// FormatXPosts lists the checked posts for a reader: time, author, address and
// engagement, then the links and media files each post carries.
func FormatXPosts(posts []XPost) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**X posts in this answer (%d), newest first, checked against public post data:**\n", len(posts))
	for _, p := range posts {
		fmt.Fprintf(&b, "- %s %s", p.PostedAt.Format("2006-01-02 15:04 UTC"), p.URL)
		if p.Post != nil {
			fmt.Fprintf(&b, " (%s)", p.Post.Engagement())
		}
		if p.Problem != "" {
			b.WriteString(" PROBLEM: " + p.Problem)
		}
		b.WriteString("\n")
		if p.Post == nil || strings.HasPrefix(p.Problem, "this post is by") {
			continue // 链接指向别人的帖子时，其中的资源与回答无关
		}
		for _, l := range p.Post.Links {
			b.WriteString("  - link: " + l + "\n")
		}
		for _, m := range p.Post.Media {
			b.WriteString("  - " + m.String() + "\n")
		}
	}
	return b.String()
}
