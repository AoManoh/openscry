package fetch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/AoManoh/openscry/internal/grok"
	"github.com/AoManoh/openscry/internal/prompt"
	"github.com/AoManoh/openscry/internal/xposts"
)

const (
	// 免费接口每 30 分钟更新一次帖子列表，超过这个时间说明它暂时读不到 X。
	xListMaxAge = 35 * time.Minute
	// X 检索按返回的帖子计费，每条约 0.005 美元。
	xSearchLimit = 10
)

// readX renders one post with the rest of its thread, or an account's latest
// posts. The free list of an account can be days old without saying so; then
// the newest posts are looked up with Grok's X search, which is billed.
func (s *Service) readX(ctx context.Context, t xposts.Target) (*Result, error) {
	if t.ID != "" {
		posts, err := s.x.Thread(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		return &Result{Tier: "x", Content: xposts.Markdown(posts, true)}, nil
	}

	line, err := s.x.Timeline(ctx, t)
	if errors.Is(err, xposts.ErrNotFound) {
		return nil, fmt.Errorf("%w; if the account was renamed, web_search can find its current handle", err)
	}
	var warning string
	stale := err == nil && time.Since(line.UpdatedAt) > xListMaxAge
	if err != nil || stale || (t.MediaOnly && len(line.Posts) == 0 && !line.Protected) {
		found, searchErr := s.searchX(ctx, t)
		switch {
		case searchErr == nil && err != nil:
			line = &xposts.Timeline{Posts: found, UpdatedAt: time.Now().UTC()}
			warning = "the free post services failed; these posts were looked up with a Grok X search"
		case searchErr == nil:
			warning = "none of the recent posts in the free list has photos or videos; these were looked up with a Grok X search"
			if stale {
				warning = fmt.Sprintf("the free post list was last updated %s, so the newest posts were looked up with a Grok X search", line.UpdatedAt.Format(xposts.TimeFormat))
			}
			line.Posts, line.UpdatedAt = xposts.Join(found, line.Posts, xSearchLimit), time.Now().UTC()
		case err != nil:
			return nil, fmt.Errorf("%w; x search: %w", err, searchErr)
		case stale:
			warning = fmt.Sprintf("this list was last updated %s and could not be refreshed; newer posts may be missing", line.UpdatedAt.Format(xposts.TimeFormat))
		default:
			warning = "only the recent posts in the free list were checked; older ones could not be looked up with a Grok X search"
		}
	}

	what := "posts"
	if t.MediaOnly {
		what = "posts with photos or videos"
	}
	var b strings.Builder
	if len(line.Posts) == 0 {
		fmt.Fprintf(&b, "# @%s: no recent %s\n", t.Handle, what)
		if line.Protected {
			b.WriteString("\nThe account is protected: only its followers can see its posts.\n")
		}
		if line.Bio != "" {
			fmt.Fprintf(&b, "\nProfile: %s\n", line.Bio)
		}
	} else {
		fmt.Fprintf(&b, "# @%s: latest %d %s, newest first\n\nNewest: %s. List updated: %s.\n", t.Handle, len(line.Posts), what,
			line.Posts[0].At().Format(xposts.TimeFormat), line.UpdatedAt.Format(xposts.TimeFormat))
	}
	if line.Replies > 0 {
		// 有的账号近期只回复别人，不说明会被误当成停止更新。
		fmt.Fprintf(&b, "\n%d recent replies to other people are left out; add /with_replies to the address to see them\n", line.Replies)
	}
	b.WriteString("\n" + xposts.Markdown(line.Posts, false))
	return &Result{Tier: "x", Content: b.String(), Warning: warning}, nil
}

// searchX 用 Grok 的 X 检索查找账号的最新帖子。模型只给出编号，内容、作者和媒体地址都从帖子本身
// 读取；编号编错时读不到帖子或作者不符，直接舍去。
func (s *Service) searchX(ctx context.Context, t xposts.Target) ([]xposts.Post, error) {
	if s.client == nil || !s.xSearch {
		return nil, errors.New("not available: it needs x_search in GROK_SEARCH_TOOLS and a model with web access")
	}
	query := "from:" + t.Handle
	switch {
	case t.MediaOnly:
		query += " filter:media"
	case !t.Replies:
		query += " -filter:replies"
	}
	searchCtx, cancel := reserveFor(ctx, true) // 留出时间读取帖子
	defer cancel()
	out, err := s.client.CompleteDetailed(searchCtx, s.model, prompt.XLookupPrompt, prompt.XLookupUserContent(query, true, xSearchLimit), []string{"x_search"}, grok.NoReasoning())
	if err != nil {
		return nil, err
	}
	if out.State != grok.StateComplete || (out.ServerToolCallsKnown && out.ServerToolCalls == 0) {
		return nil, errors.New("the model did not finish the search")
	}
	var ids []string
	for _, r := range xposts.Refs(out.Content) {
		if !slices.Contains(ids, r.ID) {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("it found no posts")
	}
	ids = ids[:min(len(ids), xSearchLimit)]
	var posts []xposts.Post
	for _, l := range s.x.Lookup(ctx, ids) {
		if p := l.Post; p != nil && strings.EqualFold(p.Author, t.Handle) && (!t.MediaOnly || len(p.Media) > 0) {
			posts = append(posts, *p)
		}
	}
	if len(posts) == 0 {
		return nil, errors.New("the posts it found could not be read")
	}
	slices.SortFunc(posts, func(a, b xposts.Post) int { return b.PostedAt.Compare(a.PostedAt) })
	return posts, nil
}
