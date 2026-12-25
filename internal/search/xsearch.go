package search

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AoManoh/openscry/internal/grok"
	"github.com/AoManoh/openscry/internal/prompt"
	"github.com/AoManoh/openscry/internal/resilience"
	"github.com/AoManoh/openscry/internal/xposts"
)

const (
	// MaxXQueries 是一次最多查询的检索式数。每条检索式是一次生成请求。
	MaxXQueries = 8
	// MaxXPerQuery 是上游每次 X 检索最多返回的帖子数。
	MaxXPerQuery = 10

	// 正常的检索几秒内完成。模型偶尔会反复执行同一检索，每条帖子都计费，因此不等满搜索的总时限。
	xFindTimeout = 45 * time.Second
	xReadTimeout = 20 * time.Second

	// 列表供调用方挑选，不是全文：排在前面的给出一条普通帖子的长度，其余从简。有的客户端只显示工具结果的
	// 前一万个字符左右。
	xDetailed  = 20
	xLongText  = 280
	xShortText = 120
)

// XRequest asks for the posts that match any of several X search queries.
type XRequest struct {
	Queries []string
	Recency time.Duration // 大于 0 时只要这段时间内发布的帖子，精确到秒
	// MinLikes 是点赞下限。检索式自己写了 min_faves 时，以检索式为准。
	MinLikes int
	Latest   bool // 按发布时间排序，默认按点赞数
	Replies  bool // 包括回复，默认不含
	Limit    int  // 每条检索式取回的帖子数，0 表示 MaxXPerQuery
	Timeout  time.Duration
}

// XQuery reports what one query returned. Upstream fills a query up to its
// limit with posts that do not meet the conditions, so Found alone would make
// a poor query look productive.
type XQuery struct {
	Query     string // 发给上游的检索式
	Found     int    // 上游返回的帖子数
	Kept      int    // 符合条件的帖子数
	Old       int    // 早于时间范围
	Unliked   int    // 点赞不够
	OtherKind int    // 回复别人的，或者没有图片和视频
	Unread    int    // 帖子已删除或读取失败
	Limit     int
	Err       error
	ids       []string
	minLikes  int
	noReplies bool
	media     string // 要哪种媒体：media、images、videos 或 native_video，空串表示不限
	cost      float64
}

// XResult lists the matching posts without duplicates.
type XResult struct {
	Posts   []xposts.Post
	Unread  []string // 查到了、但接口故障读不出内容的帖子编号，条件无从核对
	Queries []XQuery
	Latest  bool // 按时间排序
	Media   bool // 有检索式专门找图片或视频
	Model   string
	CostUSD float64 // 上游报告的费用，0 表示没有报告
	Elapsed time.Duration
}

// XSearchAvailable reports whether SearchX can work with this configuration.
func (s *Service) XSearchAvailable() bool {
	return slices.Contains(s.tools, "x_search") && !s.needsPrefetch(s.defaultModel) && s.x.Available()
}

// SearchX runs several X searches at once and returns the posts themselves.
// The model only finds post IDs. Text, author, time and engagement are read
// from public post data, and the conditions are checked against that data.
func (s *Service) SearchX(ctx context.Context, req XRequest) (*XResult, error) {
	if !s.XSearchAvailable() {
		return nil, errors.New("x search is not available: it needs x_search in GROK_SEARCH_TOOLS, a model with web access, and the X post services")
	}
	var queries []XQuery
	var since time.Time
	if req.Recency > 0 {
		since = time.Now().UTC().Add(-req.Recency)
	}
	for _, raw := range req.Queries {
		if raw = strings.Join(strings.Fields(raw), " "); raw == "" {
			continue
		}
		q, err := xQuery(raw, req, since)
		if err != nil {
			return nil, fmt.Errorf("x search: %w", err)
		}
		queries = append(queries, q)
	}
	if len(queries) == 0 || len(queries) > MaxXQueries {
		return nil, fmt.Errorf("x search: give 1 to %d queries, got %d", MaxXQueries, len(queries))
	}
	if s.breaker.State() == resilience.StateOpen {
		return nil, resilience.ErrCircuitOpen
	}

	started := time.Now()
	budget := req.Timeout
	if budget <= 0 {
		budget = s.profiles.For(resilience.OpSearch)
	}
	ctx, cancel := context.WithTimeout(grok.WithBatch(ctx), budget)
	defer cancel()

	var wg sync.WaitGroup
	for i := range queries {
		wg.Add(1)
		go func(q *XQuery) {
			defer wg.Done()
			q.ids, q.cost, q.Err = s.findXPosts(ctx, q.Query, req.Latest, q.Limit, since)
			q.Found = len(q.ids)
		}(&queries[i])
	}
	wg.Wait()

	var ids []string
	failed := 0
	for _, q := range queries {
		if q.Err != nil {
			failed++
		}
		for _, id := range q.ids {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	if failed == len(queries) {
		return nil, fmt.Errorf("x search: %w", queries[0].Err)
	}

	readCtx, cancelRead := context.WithTimeout(ctx, xReadTimeout)
	defer cancelRead()
	found := s.x.Lookup(readCtx, ids)
	if errors.Is(ctx.Err(), context.Canceled) { // 调用方已经放弃，不再返回结果
		return nil, ctx.Err()
	}
	res := &XResult{Latest: req.Latest, Model: s.defaultModel}
	kept := map[string]bool{}
	for i := range queries {
		res.CostUSD += queries[i].cost
		res.Media = res.Media || queries[i].media != ""
		for _, id := range queries[i].ids {
			if queries[i].keep(found[id], since) && !kept[id] {
				kept[id] = true
				res.Posts = append(res.Posts, *found[id].Post)
			}
		}
	}
	slices.SortStableFunc(res.Posts, func(a, b xposts.Post) int {
		if c := cmp.Compare(b.Likes, a.Likes); c != 0 && !req.Latest {
			return c
		}
		return b.PostedAt.Compare(a.PostedAt)
	})
	for _, id := range ids {
		if l := found[id]; l.Post == nil && !errors.Is(l.Err, xposts.ErrNotFound) {
			res.Unread = append(res.Unread, id)
		}
	}
	res.Queries, res.Elapsed = queries, time.Since(started)
	return res, nil
}

var (
	quoted      = regexp.MustCompile(`"[^"]*"`)
	minFaves    = regexp.MustCompile(`(?:^|[\s(])min_faves:(\d{1,9})\b`)
	mediaFilter = regexp.MustCompile(`^filter:(media|images|videos|native_video)$`)
)

// xQuery adds the conditions of the request to one query, and notes those that
// can be checked against the posts: X fills a short result with posts that do
// not meet them.
func xQuery(raw string, req XRequest, since time.Time) (XQuery, error) {
	q := XQuery{minLikes: req.MinLikes, Limit: MaxXPerQuery}
	if req.Limit > 0 {
		q.Limit = min(req.Limit, MaxXPerQuery)
	}
	raw = normalizeXQuery(raw)
	items, ok := splitXQuery(raw)
	if !ok {
		return q, fmt.Errorf("unbalanced quotes or parentheses in the query %s", raw)
	}
	own := false
	for _, m := range minFaves.FindAllStringSubmatch(quoted.ReplaceAllString(raw, `""`), -1) {
		if n, _ := strconv.Atoi(m[1]); !own || n < q.minLikes { // 各选项的下限不同时，按最低的核对
			q.minLikes = n
		}
		own = true
	}
	for _, it := range items { // 只核对限定整条检索式的条件；写在某个选项里的由上游执行
		if m := mediaFilter.FindStringSubmatch(it); m != nil {
			q.media = m[1]
		}
		q.noReplies = q.noReplies || it == "-filter:replies"
	}
	if !own && q.minLikes > 0 {
		raw += fmt.Sprintf(" min_faves:%d", q.minLikes)
	}
	if !since.IsZero() {
		raw += fmt.Sprintf(" since_time:%d", since.Unix())
	}
	if !req.Replies && !strings.Contains(raw, "filter:replies") {
		raw += " -filter:replies"
		q.noReplies = true
	}
	q.Query = raw
	return q, nil
}

// keep checks a post against the conditions of the query and counts why it was
// left out.
func (q *XQuery) keep(l xposts.Lookup, since time.Time) bool {
	p := l.Post
	switch {
	case p == nil:
		q.Unread++
	case p.PostedAt.Before(since):
		q.Old++
	case p.Likes < int64(q.minLikes):
		q.Unliked++
	case q.noReplies && p.ReplyTo != "" && !strings.EqualFold(p.ReplyTo, p.Author), !q.hasMedia(p): // 作者自己的串帖不算回复
		q.OtherKind++
	default:
		q.Kept++
		return true
	}
	return false
}

// hasMedia reports whether the post carries what the query asks for.
// filter:videos also matches links to other video sites.
func (q *XQuery) hasMedia(p *xposts.Post) bool {
	for _, m := range p.Media {
		if q.media == "media" || (m.Type == "photo") == (q.media == "images") {
			return true
		}
	}
	return q.media == "" || q.media == "videos" && len(p.Links) > 0
}

// findXPosts runs one X search and returns the IDs of the posts it found and
// what the search cost.
func (s *Service) findXPosts(ctx context.Context, query string, latest bool, limit int, since time.Time) ([]string, float64, error) {
	ctx, cancel := context.WithTimeout(ctx, xFindTimeout)
	defer cancel()
	options := []grok.Option{grok.NoReasoning()}
	if !since.IsZero() {
		options = append(options, grok.XSearchFrom(since))
	}
	cost := 0.0 // 没有正常结束的生成也计费
	out, err := resilience.Retry(ctx, s.retryOpts, func(c context.Context) (out *grok.Completion, err error) {
		err = s.breaker.Guard(func() (e error) {
			if out, e = s.client.CompleteDetailed(c, s.defaultModel, prompt.XLookupPrompt, prompt.XLookupUserContent(query, latest, limit), []string{"x_search"}, options...); e == nil {
				cost += out.CostUSD
				e = incompleteAnswer(out)
			} else if ge, ok := grok.AsError(e); ok {
				cost += ge.CostUSD
			}
			return e
		}, breakerOutcome)
		return out, err
	})
	if err != nil {
		return nil, cost, err
	}
	if out.ServerToolCallsKnown && out.ServerToolCalls == 0 {
		return nil, cost, errors.New("the model answered without searching")
	}
	var ids []string
	for _, r := range xposts.Refs(out.Content) {
		if !slices.Contains(ids, r.ID) {
			ids = append(ids, r.ID)
		}
	}
	return ids[:min(len(ids), limit)], cost, nil
}

// FormatXList lists the posts for a reader who picks what to open.
func FormatXList(res *XResult) string {
	var b strings.Builder
	for i, p := range res.Posts {
		limit := xLongText
		if i >= xDetailed {
			limit = xShortText
		}
		text := p.Text
		if p.Article != nil {
			text = "Article: " + p.Article.Title
		}
		fmt.Fprintf(&b, "%d. %s · %d likes, %d reposts · %s\n   %s\n", i+1, p.PostedAt.Format("2006-01-02 15:04 UTC"), p.Likes, p.Reposts, p.URL, xposts.Excerpt(text, limit))
		if q := p.Quoted; q != nil {
			fmt.Fprintf(&b, "   quotes @%s: %s\n", q.Author, xposts.Excerpt(q.Text, xShortText))
		}
		for _, l := range p.Links[:min(len(p.Links), 2)] {
			b.WriteString("   link: " + l + "\n")
		}
		if !res.Media {
			if n := len(p.Media); n > 0 {
				fmt.Fprintf(&b, "   media: %d (%s)\n", n, p.Media[0].Type)
			}
			continue
		}
		for _, m := range p.Media {
			b.WriteString("   " + m.String() + "\n")
		}
	}
	if len(res.Unread) > 0 {
		b.WriteString("\nFound, but not read or checked because the post data services did not answer:\n")
		for _, id := range res.Unread {
			at, _ := xposts.PostedAt(id)
			fmt.Fprintf(&b, "- %s · https://x.com/i/status/%s\n", at.Format("2006-01-02 15:04 UTC"), id)
		}
	}
	return b.String()
}

// FormatXQueries tells the reader how productive each query was, so that a
// follow-up search can be aimed better.
func FormatXQueries(queries []XQuery) string {
	var b strings.Builder
	b.WriteString("Queries (posts kept / returned):\n")
	for i, q := range queries {
		fmt.Fprintf(&b, "%d. `%s`: ", i+1, q.Query)
		if q.Err != nil {
			fmt.Fprintf(&b, "FAILED: %v\n", q.Err)
			continue
		}
		fmt.Fprintf(&b, "%d / %d", q.Kept, q.Found)
		var notes []string
		for _, n := range []struct {
			count int
			why   string
		}{{q.Unliked, "with fewer likes than asked for"}, {q.Old, "older than the time range"}, {q.OtherKind, "replies or without photos and videos"}, {q.Unread, "deleted or could not be read"}} {
			if n.count > 0 {
				notes = append(notes, fmt.Sprintf("%d %s", n.count, n.why))
			}
		}
		if q.Kept == q.Limit {
			notes = append(notes, "limit reached, more posts match; a higher min_likes shows more popular ones")
		}
		if len(notes) > 0 {
			b.WriteString(" (" + strings.Join(notes, "; ") + ")")
		}
		b.WriteString("\n")
	}
	return b.String()
}
