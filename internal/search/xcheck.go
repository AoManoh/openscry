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
	// PostedAt 由编号换算，读不到帖子时也准确。编号是编造的短数字时为零值。
	PostedAt time.Time `json:"posted_at"`
	// Problem 非空表示这条链接不能直接使用。
	Problem string `json:"problem,omitempty"`
	// Post 是帖子的实际内容，读取失败时为空。
	Post *xposts.Post `json:"post,omitempty"`

	otherPost bool // 链接很可能指向另一条帖子，其中的资源与回答无关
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
	// 同一编号写成两个作者时，两条都要核对；x.com/i/status/ 形式的链接没有写作者，并入其他链接。
	var refs []xposts.Ref
	for _, r := range xposts.Refs(text) {
		i := slices.IndexFunc(refs, func(o xposts.Ref) bool {
			return o.ID == r.ID && (o.Handle == "i" || r.Handle == "i" || strings.EqualFold(o.Handle, r.Handle))
		})
		if i < 0 {
			refs = append(refs, r)
		} else if refs[i].Handle == "i" {
			refs[i] = r
		}
	}
	if len(refs) == 0 {
		return nil, ""
	}
	var notes []string
	if len(refs) > maxXPosts {
		notes = append(notes, fmt.Sprintf("only the first %d of %d X links were checked", maxXPosts, len(refs)))
		refs = refs[:maxXPosts]
	}
	var ids []string
	for _, r := range refs {
		if !slices.Contains(ids, r.ID) {
			ids = append(ids, r.ID)
		}
	}

	checkCtx, cancel := context.WithTimeout(ctx, xCheckTimeout)
	defer cancel()
	found := s.x.Lookup(checkCtx, ids)
	posts, problems, unread := make([]XPost, 0, len(refs)), 0, 0
	for _, ref := range refs {
		l := found[ref.ID]
		at, _ := xposts.PostedAt(ref.ID)
		if l.Post != nil {
			at = l.Post.PostedAt // 2010 年以前的编号换算不出时间
			if ref.Handle == "i" {
				ref.Handle = l.Post.Author
			}
		}
		p := XPost{URL: "https://x.com/" + ref.Handle + "/status/" + ref.ID, PostedAt: at, Post: l.Post}
		var wrong []string
		switch {
		case errors.Is(l.Err, xposts.ErrNotFound):
			wrong = append(wrong, l.Err.Error())
		case l.Err != nil:
			unread++
		case strings.EqualFold(ref.Handle, l.Post.Author):
		case quotes(answer, l.Post.Text):
			wrong = append(wrong, fmt.Sprintf("the text matches, but the author is @%s, not @%s: a renamed account, or the answer names the wrong author", l.Post.Author, ref.Handle))
		default:
			p.otherPost = true
			wrong = append(wrong, fmt.Sprintf("this post is by @%s, not @%s, and may be the wrong one; it says %q", l.Post.Author, ref.Handle, xposts.Excerpt(l.Post.Text, 100)))
		}
		if !at.IsZero() && at.Before(since) {
			wrong = append(wrong, "older than the requested time range")
		}
		if p.Problem = strings.Join(wrong, "; "); p.Problem != "" {
			problems++
		}
		posts = append(posts, p)
	}
	slices.SortStableFunc(posts, func(a, b XPost) int { return b.PostedAt.Compare(a.PostedAt) })
	if problems > 0 {
		notes = append(notes, fmt.Sprintf("%d of %d X links in this answer have problems, see the X posts list", problems, len(refs)))
	}
	if unread > 0 {
		notes = append(notes, fmt.Sprintf("%d X posts could not be read to check author and content; their times are still exact", unread))
	}
	return posts, strings.Join(notes, "; ")
}

// quotes 判断回答是否引用了帖子的开头。太短的开头可能碰巧出现，不作数。
func quotes(answer, post string) bool {
	head := []rune(strings.Join(strings.Fields(post), " "))
	head = head[:min(len(head), 40)]
	return len(head) >= 12 && strings.Contains(strings.Join(strings.Fields(answer), " "), string(head))
}

// FormatXPosts lists the checked posts for a reader: time, author, address and
// engagement, then the links and media files each post carries.
func FormatXPosts(posts []XPost) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**X posts in this answer (%d), newest first, checked against public post data:**\n", len(posts))
	for _, p := range posts {
		at := "unknown time"
		if !p.PostedAt.IsZero() {
			at = p.PostedAt.Format("2006-01-02 15:04 UTC")
		}
		fmt.Fprintf(&b, "- %s %s", at, p.URL)
		if p.Post != nil {
			fmt.Fprintf(&b, " (%s)", p.Post.Engagement())
		}
		if p.Problem != "" {
			b.WriteString(" PROBLEM: " + p.Problem)
		}
		b.WriteString("\n")
		if p.Post == nil || p.otherPost {
			continue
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
