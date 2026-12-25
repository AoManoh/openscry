package xposts

import (
	"fmt"
	"strings"
)

// TimeFormat 用于展示发布时间，统一为 UTC。
const TimeFormat = "2006-01-02 15:04:05 UTC"

const previewChars = 600

// Markdown renders posts for a reader, one section per post, in the given order.
// Long articles are cut to a preview unless full is set.
func Markdown(posts []Post, full bool) string {
	var b strings.Builder
	for i, p := range posts {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "## @%s · %s\n%s", p.Author, p.PostedAt.Format(TimeFormat), p.URL)
		switch {
		case p.Repost && !p.RepostedAt.IsZero():
			fmt.Fprintf(&b, " (reposted %s)", p.RepostedAt.Format(TimeFormat))
		case p.Repost:
			b.WriteString(" (repost)")
		case p.ReplyTo != "":
			fmt.Fprintf(&b, " (reply to @%s)", p.ReplyTo)
		}
		b.WriteString("\n\n")
		if text := strings.TrimSpace(p.Text); text != "" {
			b.WriteString(text + "\n\n")
		}
		if a := p.Article; a != nil {
			fmt.Fprintf(&b, "Article: %s\n\n", a.Title)
			if n := len([]rune(a.Text)); full || n <= previewChars {
				b.WriteString(a.Text + "\n\n")
			} else {
				fmt.Fprintf(&b, "%s\n\n(%d characters; fetch the post address above for the whole article)\n\n", Excerpt(a.Text, previewChars), n)
			}
		}
		for _, l := range p.Links {
			b.WriteString("- link: " + l + "\n")
		}
		for _, m := range p.Media {
			b.WriteString("- " + m.String() + "\n")
		}
		if q := p.Quoted; q != nil {
			text := q.Text
			if q.Article != nil {
				text = "article “" + q.Article.Title + "”"
			}
			fmt.Fprintf(&b, "- quotes @%s (%s, %s): %s\n", q.Author, q.PostedAt.Format(TimeFormat), q.URL, Excerpt(text, previewChars))
			for _, m := range q.Media {
				b.WriteString("  - " + m.String() + "\n")
			}
		}
		if p.Partial {
			b.WriteString("- note: links in this post may be missing\n")
		}
		b.WriteString("- " + p.Engagement() + "\n")
	}
	return b.String()
}

// String describes the file: its kind, direct address, size and length.
func (m Media) String() string {
	s := m.Type + ": " + m.URL
	var info []string
	if m.Width > 0 && m.Height > 0 {
		info = append(info, fmt.Sprintf("%dx%d", m.Width, m.Height))
	}
	if m.Seconds > 0 {
		info = append(info, fmt.Sprintf("%ds", m.Seconds))
	}
	if len(info) > 0 {
		s += " (" + strings.Join(info, ", ") + ")"
	}
	return s
}

// Engagement lists the counters. vxTwitter does not report views.
func (p Post) Engagement() string {
	s := fmt.Sprintf("%d likes, %d reposts, %d replies", p.Likes, p.Reposts, p.Replies)
	if p.Views > 0 {
		s += fmt.Sprintf(", %d views", p.Views)
	}
	return s
}

// Excerpt puts text on one line and cuts it to limit characters.
func Excerpt(text string, limit int) string {
	r := []rune(strings.Join(strings.Fields(text), " "))
	if len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return string(r)
}
