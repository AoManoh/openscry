// Package xposts reads public X (Twitter) posts through two third-party JSON
// services, FxTwitter and vxTwitter. x.com itself serves nothing useful without
// a login, and page extractors return posts without media URLs or days late.
//
// The two services complement each other: FxTwitter returns expanded links and
// media for a single post, but its timeline endpoint is often down; vxTwitter
// lists an account's latest posts, but drops links from the text and may serve
// a list that is hours or days old, so callers must look at Timeline.UpdatedAt.
// Neither needs a key. Only the handle or post ID is sent to them.
package xposts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AoManoh/openscry/internal/version"
)

const (
	// DefaultFxTwitterURL and DefaultVxTwitterURL are the public instances.
	// Both projects can be self-hosted.
	DefaultFxTwitterURL = "https://api.fxtwitter.com"
	DefaultVxTwitterURL = "https://api.vxtwitter.com"
	// Disabled 作为服务地址时停用该服务。
	Disabled = "none"

	maxBody        = 8 << 20
	lookupWorkers  = 24 // 接口第一次读取一条帖子要 3 秒左右，读 40 多条时少了会很慢
	timelineDetail = 12 // 时间线只有 vxTwitter 可用时，补全链接的帖子数，也是返回的条数
)

// ErrNotFound 表示帖子或账号不存在，或不公开。
var ErrNotFound = errors.New("not found (deleted, protected, or a wrong link)")

var (
	// vxTwitter 找不到帖子时返回 200 和一个网页。
	errWebPage = errors.New("a web page instead of data")
	// 接口改了格式、内容不完整或缺少帖子。属于接口故障，不能说成帖子不存在。
	errUnexpected = errors.New("unexpected response")
)

// Media is one photo or video attached to a post. URL points at the file itself.
type Media struct {
	Type    string `json:"type"` // photo | video | gif
	URL     string `json:"url"`
	Width   int    `json:"width,omitempty"`
	Height  int    `json:"height,omitempty"`
	Seconds int    `json:"seconds,omitempty"`
}

// Post is a public post.
type Post struct {
	ID       string    `json:"id"`
	URL      string    `json:"url"`
	Author   string    `json:"author"` // 不带 @
	Name     string    `json:"name,omitempty"`
	PostedAt time.Time `json:"posted_at"`
	Text     string    `json:"text"`
	Links    []string  `json:"links,omitempty"` // 正文中的外部链接，已展开短链接
	Media    []Media   `json:"media,omitempty"`
	Likes    int64     `json:"likes"`
	Reposts  int64     `json:"reposts"`
	Replies  int64     `json:"replies"`
	Views    int64     `json:"views,omitempty"`
	ReplyTo  string    `json:"reply_to,omitempty"`
	Repost   bool      `json:"repost,omitempty"` // 账号转发的别人的帖子
	// RepostedAt 是转发的时间，零值表示接口没有给出。
	RepostedAt time.Time `json:"-"`
	notBefore  time.Time // 转发时间未知时的下限，只用于排序
	Quoted     *Post     `json:"quoted,omitempty"`
	// Article 是 X 长文。这类帖子的 Text 只有一个需要登录才能打开的链接，正文在这里。
	Article *Article `json:"article,omitempty"`
	// Partial 表示内容来自 vxTwitter：它会删掉正文里的链接。
	Partial bool `json:"partial,omitempty"`
}

// At is when the post appeared on the account's page: when it was written, or
// when the account reposted it.
func (p Post) At() time.Time {
	switch {
	case !p.RepostedAt.IsZero():
		return p.RepostedAt
	case p.notBefore.After(p.PostedAt):
		return p.notBefore
	}
	return p.PostedAt
}

// Article is the long-form text attached to a post.
type Article struct {
	Title string `json:"title"`
	Text  string `json:"-"` // Markdown；批量结果里只给标题
}

// Target is what an X address points at: one post, or an account's posts.
type Target struct {
	Handle    string
	ID        string // 为空表示账号页
	MediaOnly bool   // 账号的 /media 页：只要带图片或视频的帖子
	Replies   bool   // 账号的 /with_replies 页：包括回复别人的帖子
}

var (
	hostPattern    = regexp.MustCompile(`^(?:www\.|mobile\.|m\.)?(?:x|twitter)\.com$`)
	statusPath     = regexp.MustCompile(`^/(\w{1,20})(?:/web)?/status(?:es)?/(\d{1,20})(?:/.*)?$`)
	profilePath    = regexp.MustCompile(`^/(\w{1,20})(/media|/with_replies)?/?$`)
	statusLink     = regexp.MustCompile(`(?i)https?://(?:www\.|mobile\.|m\.)?(?:x|twitter)\.com/(\w{1,20})(?:/web)?/status(?:es)?/(\d{1,20})`)
	repostText     = regexp.MustCompile(`^RT @(\w{1,20}): `)
	reservedHandle = map[string]bool{"home": true, "explore": true, "search": true, "i": true, "settings": true, "messages": true, "notifications": true, "compose": true, "hashtag": true, "intent": true, "share": true, "login": true, "signup": true, "tos": true, "privacy": true, "jobs": true, "about": true}
)

// ParseURL reports whether raw is the address of an X post or account.
func ParseURL(raw string) (Target, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !hostPattern.MatchString(strings.ToLower(u.Host)) {
		return Target{}, false
	}
	if m := statusPath.FindStringSubmatch(u.Path); m != nil {
		return Target{Handle: m[1], ID: m[2]}, true
	}
	if m := profilePath.FindStringSubmatch(u.Path); m != nil && !reservedHandle[strings.ToLower(m[1])] {
		return Target{Handle: m[1], MediaOnly: m[2] == "/media", Replies: m[2] == "/with_replies"}, true
	}
	return Target{}, false
}

// Ref is a link to a post found in a text. Handle is what the link claims.
type Ref struct{ Handle, ID string }

// Refs lists the distinct post links in text, in order of appearance.
func Refs(text string) []Ref {
	var refs []Ref
	for _, m := range statusLink.FindAllStringSubmatch(text, -1) {
		if r := (Ref{Handle: m[1], ID: m[2]}); !slices.Contains(refs, r) {
			refs = append(refs, r)
		}
	}
	return refs
}

// PostedAt 由帖子编号换算发布时间：编号的高位是毫秒时间戳，不用联网，也不会写错。
// 2010 年 11 月以前的编号不是这种格式。
func PostedAt(id string) (time.Time, bool) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n < 29700859247 {
		return time.Time{}, false
	}
	return time.UnixMilli(n>>22 + 1288834974657).UTC(), true
}

// Client reads posts. It is safe for concurrent use.
type Client struct {
	http   *http.Client
	fx, vx string // 空表示停用
}

// New builds a Client. An empty address selects the public instance and
// Disabled turns that service off.
func New(fxURL, vxURL string) *Client {
	pick := func(raw, def string) string {
		switch raw = strings.TrimRight(strings.TrimSpace(raw), "/"); {
		case raw == "":
			return def
		case strings.EqualFold(raw, Disabled):
			return ""
		}
		return raw
	}
	return &Client{http: &http.Client{}, fx: pick(fxURL, DefaultFxTwitterURL), vx: pick(vxURL, DefaultVxTwitterURL)}
}

// Available reports whether at least one service is enabled.
func (c *Client) Available() bool { return c != nil && (c.fx != "" || c.vx != "") }

// Thread returns the post followed by the rest of its author's thread, oldest first.
func (c *Client) Thread(ctx context.Context, id string) ([]Post, error) {
	if c.fx != "" {
		var out struct {
			Status *fxStatus  `json:"status"`
			Thread []fxStatus `json:"thread"`
		}
		threadCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		err := c.get(threadCtx, c.fx+"/2/thread/"+id, &out)
		cancel()
		if err == nil && out.Status != nil && out.Status.valid() {
			posts := []Post{out.Status.post()}
			for _, t := range out.Thread {
				if t.valid() && t.ID != id {
					posts = append(posts, t.post())
				}
			}
			return posts, nil
		}
	}
	p, err := c.Post(ctx, id)
	if err != nil {
		return nil, err
	}
	return []Post{*p}, nil
}

// Post returns one post, preferring FxTwitter for its expanded links.
func (c *Client) Post(ctx context.Context, id string) (*Post, error) {
	p, fxErr := c.fxPost(ctx, id)
	if p != nil {
		return p, nil
	}
	var vxErr error
	if c.vx != "" {
		var t vxTweet
		if vxErr = c.get(ctx, c.vx+"/i/status/"+id, &t); vxErr == nil && t.valid() {
			p := t.post()
			return &p, nil
		}
		if vxErr == nil {
			vxErr = errUnexpected
		}
	}
	// 服务出故障时也可能返回 404，两家都没有才算不存在。
	if (c.fx == "" || errors.Is(fxErr, ErrNotFound)) && (c.vx == "" || errors.Is(vxErr, ErrNotFound) || errors.Is(vxErr, errWebPage)) {
		return nil, ErrNotFound
	}
	return nil, joinErrors(fxErr, vxErr)
}

func (c *Client) fxPost(ctx context.Context, id string) (*Post, error) {
	if c.fx == "" {
		return nil, nil
	}
	// 首次读取一条帖子通常要 3 到 4 秒；限时是为了给 vxTwitter 留出时间。
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	var out struct {
		Status *fxStatus `json:"status"`
	}
	if err := c.get(ctx, c.fx+"/2/status/"+id, &out); err != nil {
		return nil, err
	}
	if out.Status == nil || !out.Status.valid() {
		return nil, errUnexpected
	}
	p := out.Status.post()
	return &p, nil
}

// Lookup is the outcome of reading one post.
type Lookup struct {
	Post *Post
	Err  error
}

// Lookup reads several posts at once. Every requested ID has an entry.
func (c *Client) Lookup(ctx context.Context, ids []string) map[string]Lookup {
	return lookup(ctx, ids, c.Post)
}

func lookup(ctx context.Context, ids []string, read func(context.Context, string) (*Post, error)) map[string]Lookup {
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out = make(map[string]Lookup, len(ids))
		sem = make(chan struct{}, lookupWorkers)
	)
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			p, err := read(ctx, id)
			mu.Lock()
			out[id] = Lookup{Post: p, Err: err}
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

// Timeline is what an account page shows.
type Timeline struct {
	Posts   []Post // newest first
	Replies int    // 没有列出的、回复别人的帖子数
	// UpdatedAt 是列表的更新时间。vxTwitter 每 30 分钟更新一次列表；它自己读不到 X 时会继续返回旧列表，
	// 可能是几天前的，而且不说明。
	UpdatedAt time.Time
	Bio       string // 没有帖子时用来判断原因，例如账号已改名
	Protected bool
}

// Timeline returns an account's latest posts the way the account page shows
// them: replies to other people are left out unless asked for. Both services
// are asked at the same time and their results merged.
func (c *Client) Timeline(ctx context.Context, t Target) (*Timeline, error) {
	list := "/statuses"
	switch {
	case t.MediaOnly:
		list = "/media"
	case t.Replies:
		list += "?with_replies=true"
	}
	var mu sync.Mutex
	replies := make(map[string]bool) // 两家都列出的只算一条
	wanted := func(p Post) bool {
		if t.MediaOnly {
			return len(p.Media) > 0 && !p.Repost
		}
		if t.Replies || p.Repost || p.ReplyTo == "" || strings.EqualFold(p.ReplyTo, t.Handle) {
			return true
		}
		mu.Lock()
		replies[p.ID] = true
		mu.Unlock()
		return false
	}
	var (
		wg               sync.WaitGroup
		fxErr, vxErr     error
		fxPosts, vxPosts []Post
		profile          struct {
			Tweets    []vxTweet `json:"latest_tweets"`
			FetchedOn int64     `json:"fetched_on"`
			Bio       string    `json:"description"`
			Protected bool      `json:"protected"`
		}
	)
	if c.fx != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out struct {
				Results []fxStatus `json:"results"`
			}
			fxErr = c.get(ctx, c.fx+"/2/profile/"+t.Handle+list, &out)
			usable := 0
			for _, s := range out.Results {
				if !s.valid() {
					continue
				}
				usable++
				if p := s.post(); wanted(p) {
					fxPosts = append(fxPosts, p)
				}
			}
			if fxErr == nil && usable == 0 && len(out.Results) > 0 {
				fxErr = errUnexpected
			}
		}()
	}
	if c.vx != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if vxErr = c.get(ctx, c.vx+"/"+t.Handle+"?with_tweets=true", &profile); vxErr != nil {
				return
			}
			usable := 0
			for _, tweet := range profile.Tweets {
				if !tweet.valid() {
					continue // 已删除等不完整的条目
				}
				usable++
				if p := tweet.post(); wanted(p) {
					vxPosts = append(vxPosts, p)
				}
			}
			if usable == 0 && len(profile.Tweets) > 0 {
				vxErr = errUnexpected
			}
			newestFirst(vxPosts)
			vxPosts = c.complete(ctx, vxPosts)
		}()
	}
	wg.Wait()

	fxOK, vxOK := c.fx != "" && fxErr == nil, c.vx != "" && vxErr == nil
	switch {
	case fxOK || vxOK:
	// FxTwitter 的时间线出故障时对正常账号也返回 404，账号是否存在以 vxTwitter 为准。
	case errors.Is(vxErr, ErrNotFound) || (c.vx == "" && errors.Is(fxErr, ErrNotFound)):
		return nil, ErrNotFound
	default:
		return nil, joinErrors(fxErr, vxErr)
	}
	// FxTwitter 按转发时间排列转发的帖子，但不给出时间；vxTwitter 有时间。都没有时，至少不早于下一条。
	repostedAt := make(map[string]time.Time)
	for _, tweet := range profile.Tweets {
		if p := tweet.post(); p.Repost {
			repostedAt[p.ID] = p.RepostedAt
		}
	}
	for i := len(fxPosts) - 1; i >= 0; i-- {
		if p := &fxPosts[i]; p.Repost {
			p.RepostedAt = repostedAt[p.ID]
			if i+1 < len(fxPosts) {
				p.notBefore = fxPosts[i+1].At()
			}
		}
	}
	newestFirst(fxPosts)
	out := &Timeline{Posts: Join(fxPosts, vxPosts, 1), Replies: len(replies), Bio: profile.Bio, Protected: profile.Protected, UpdatedAt: time.Now().UTC()}
	if !fxOK {
		out.UpdatedAt = time.Unix(profile.FetchedOn, 0).UTC()
	}
	return out, nil
}

// Join merges two lists of one account's posts, newest first; newer holds at
// most limit posts. If it is full and older starts before it ends, posts are
// missing in between, and older is dropped: readers could not see the gap.
func Join(newer, older []Post, limit int) []Post {
	if len(newer) == 0 {
		return older
	}
	if len(older) == 0 || (len(newer) >= limit && older[0].At().Before(newer[len(newer)-1].At())) {
		return newer
	}
	posts, seen := slices.Clone(newer), make(map[string]bool)
	for _, p := range newer {
		seen[p.ID] = true
	}
	for _, p := range older {
		if !seen[p.ID] {
			posts = append(posts, p)
		}
	}
	newestFirst(posts)
	return posts
}

// complete 把 vxTwitter 列表中最新的帖子换成 FxTwitter 的完整内容，其余舍去：没有链接的帖子会让
// 调用方以为原文就没有链接。单条读取失败时保留原内容，由 Partial 说明。
func (c *Client) complete(ctx context.Context, posts []Post) []Post {
	posts = posts[:min(len(posts), timelineDetail)]
	ids := make([]string, len(posts))
	for i, p := range posts {
		ids[i] = p.ID
	}
	found := lookup(ctx, ids, c.fxPost)
	for i, p := range posts {
		if l := found[p.ID]; l.Post != nil {
			posts[i] = *l.Post
			posts[i].Repost, posts[i].RepostedAt = p.Repost, p.RepostedAt
		}
	}
	return posts
}

func newestFirst(posts []Post) {
	slices.SortStableFunc(posts, func(a, b Post) int { return b.At().Compare(a.At()) })
}

func joinErrors(fxErr, vxErr error) error {
	var parts []string
	if fxErr != nil {
		parts = append(parts, "fxtwitter: "+fxErr.Error())
	}
	if vxErr != nil {
		parts = append(parts, "vxtwitter: "+vxErr.Error())
	}
	if len(parts) == 0 {
		return nil
	}
	return errors.New(strings.Join(parts, "; "))
}

// get decodes a JSON response. The user agent names the project: vxTwitter
// rejects clients that pretend to be a browser.
func (c *Client) get(ctx context.Context, address string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "openscry/"+version.Value()+" (+https://github.com/AoManoh/openscry)")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return errors.New("timed out")
		}
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return ErrNotFound
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	switch {
	case bytes.HasPrefix(bytes.TrimSpace(body), []byte("<")):
		return errWebPage
	case err != nil || json.Unmarshal(body, out) != nil:
		return errUnexpected
	}
	return nil
}

type fxStatus struct {
	ID      string `json:"id"`
	Text    string `json:"text"`
	RawText struct {
		Facets []struct {
			Type        string `json:"type"`
			Replacement string `json:"replacement"`
		} `json:"facets"`
	} `json:"raw_text"`
	Author struct {
		ScreenName string `json:"screen_name"`
		Name       string `json:"name"`
	} `json:"author"`
	Likes   int64 `json:"likes"`
	Reposts int64 `json:"reposts"`
	Replies int64 `json:"replies"`
	Views   int64 `json:"views"`
	Media   struct {
		All []struct {
			Type     string  `json:"type"`
			URL      string  `json:"url"`
			Width    int     `json:"width"`
			Height   int     `json:"height"`
			Duration float64 `json:"duration"`
		} `json:"all"`
	} `json:"media"`
	ReplyingTo *struct {
		ScreenName string `json:"screen_name"`
	} `json:"replying_to"`
	RepostedBy *struct {
		ScreenName string `json:"screen_name"`
	} `json:"reposted_by"`
	CreatedTimestamp int64      `json:"created_timestamp"`
	Quote            *fxStatus  `json:"quote"`
	Article          *fxArticle `json:"article"`
}

type fxArticle struct {
	Title   string `json:"title"`
	Content struct {
		Blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"blocks"`
		EntityMap []struct {
			Value struct {
				Type string `json:"type"`
				Data struct {
					URL string `json:"url"`
				} `json:"data"`
			} `json:"value"`
		} `json:"entityMap"`
	} `json:"content"`
	Images []struct {
		Info struct {
			URL    string `json:"original_img_url"`
			Width  int    `json:"original_img_width"`
			Height int    `json:"original_img_height"`
		} `json:"media_info"`
	} `json:"media_entities"`
}

// attach 把长文的正文、链接和图片放进帖子。
func (a *fxArticle) attach(p *Post) {
	prefixes := map[string]string{"header-one": "### ", "header-two": "### ", "header-three": "#### ", "unordered-list-item": "- ", "ordered-list-item": "1. ", "blockquote": "> "}
	var b strings.Builder
	list := false
	for _, block := range a.Content.Blocks {
		if strings.TrimSpace(block.Text) == "" {
			continue // 图片等占位
		}
		if item := strings.HasSuffix(block.Type, "list-item"); b.Len() > 0 {
			b.WriteString("\n")
			if !item || !list {
				b.WriteString("\n")
			}
			list = item
		} else {
			list = item
		}
		b.WriteString(prefixes[block.Type] + block.Text)
	}
	p.Article = &Article{Title: a.Title, Text: b.String()}
	for _, e := range a.Content.EntityMap {
		if u := e.Value.Data.URL; e.Value.Type == "LINK" && u != "" && !slices.Contains(p.Links, u) {
			p.Links = append(p.Links, u)
		}
	}
	for _, m := range a.Images {
		if m.Info.URL != "" {
			p.Media = append(p.Media, Media{Type: "photo", URL: m.Info.URL, Width: m.Info.Width, Height: m.Info.Height})
		}
	}
}

// valid 判断接口是否真的给出了一条帖子。缺编号或作者的内容不能展示，也不能盖住另一个接口的结果。
func (s *fxStatus) valid() bool { return s.ID != "" && s.Author.ScreenName != "" }

func (s *fxStatus) post() Post {
	p := newPost(s.ID, s.Author.ScreenName, s.CreatedTimestamp)
	p.Name, p.Text, p.Repost = s.Author.Name, s.Text, s.RepostedBy != nil
	p.Likes, p.Reposts, p.Replies, p.Views = s.Likes, s.Reposts, s.Replies, s.Views
	for _, f := range s.RawText.Facets {
		if f.Type == "url" && f.Replacement != "" && !slices.Contains(p.Links, f.Replacement) {
			p.Links = append(p.Links, f.Replacement)
		}
	}
	for _, m := range s.Media.All {
		p.Media = append(p.Media, Media{Type: m.Type, URL: m.URL, Width: m.Width, Height: m.Height, Seconds: int(m.Duration + 0.5)})
	}
	if s.ReplyingTo != nil {
		p.ReplyTo = s.ReplyingTo.ScreenName
	}
	if s.Article != nil {
		s.Article.attach(&p)
	}
	if s.Quote != nil {
		q := s.Quote.post()
		q.Quoted = nil
		p.Quoted = &q
	}
	return p
}

type vxTweet struct {
	ID         string  `json:"tweetID"`
	ScreenName string  `json:"user_screen_name"`
	Name       string  `json:"user_name"`
	Text       string  `json:"text"`
	Epoch      int64   `json:"date_epoch"`
	Likes      int64   `json:"likes"`
	Retweets   int64   `json:"retweets"`
	Replies    int64   `json:"replies"`
	ReplyingTo string  `json:"replyingTo"`
	RetweetURL *string `json:"retweetURL"`
	Media      []struct {
		Type string `json:"type"`
		URL  string `json:"url"`
		Size struct {
			Width  int `json:"width"`
			Height int `json:"height"`
		} `json:"size"`
		Millis int64 `json:"duration_millis"`
	} `json:"media_extended"`
}

func (t *vxTweet) valid() bool { return t.ID != "" && t.ScreenName != "" }

func (t *vxTweet) post() Post {
	p := newPost(t.ID, t.ScreenName, t.Epoch)
	p.Name, p.Text, p.ReplyTo, p.Partial = t.Name, t.Text, t.ReplyingTo, true
	p.Likes, p.Reposts, p.Replies = t.Likes, t.Retweets, t.Replies
	if t.RetweetURL != nil {
		// 编号、链接和发布时间换成原帖的。
		p.Repost, p.RepostedAt = true, p.PostedAt
		if m := repostText.FindStringSubmatch(t.Text); m != nil {
			p.Author, p.Name = m[1], ""
		}
		if refs := Refs(*t.RetweetURL); len(refs) > 0 {
			p.ID = refs[0].ID
			if at, ok := PostedAt(p.ID); ok {
				p.PostedAt = at
			}
		}
		p.URL = postURL(p.Author, p.ID)
	}
	for _, m := range t.Media {
		kind := m.Type
		if kind == "image" {
			kind = "photo"
		}
		p.Media = append(p.Media, Media{Type: kind, URL: m.URL, Width: m.Size.Width, Height: m.Size.Height, Seconds: int((m.Millis + 500) / 1000)})
	}
	return p
}

func newPost(id, author string, epoch int64) Post {
	at, ok := PostedAt(id)
	if !ok {
		at = time.Unix(epoch, 0).UTC()
	}
	return Post{ID: id, Author: author, PostedAt: at, URL: postURL(author, id)}
}

func postURL(author, id string) string { return "https://x.com/" + author + "/status/" + id }
