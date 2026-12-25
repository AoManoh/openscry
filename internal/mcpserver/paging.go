package mcpserver

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/AoManoh/openscry/internal/fetch"
)

const (
	// defaultMaxChars 是 web_fetch 单次返回的默认字符数。常见客户端单次工具结果的上限约为 2.5 万个
	// token，超出时会报错或截断；中文网页一个字符约合一个 token。
	defaultMaxChars = 30000
	maxMaxChars     = 200000

	pageTTL  = 10 * time.Minute
	maxPages = 8
)

// pageCache 保存没有一次返回完的网页，供调用方用 offset 续读：重新抓取要再等一次、再扣一次额度，
// 而且网页可能已经变化，前后两段对不上。
type pageCache struct {
	mu    sync.Mutex
	pages map[string]cachedPage
}

type cachedPage struct {
	res *fetch.Result
	at  time.Time
}

func (c *pageCache) get(url string) *fetch.Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.pages[url]; ok && time.Since(p.at) < pageTTL {
		return p.res
	}
	return nil
}

func (c *pageCache) put(url string, res *fetch.Result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pages == nil {
		c.pages = make(map[string]cachedPage)
	}
	if _, exists := c.pages[url]; !exists && len(c.pages) >= maxPages {
		oldest := ""
		for u, p := range c.pages {
			if oldest == "" || p.at.Before(c.pages[oldest].at) {
				oldest = u
			}
		}
		delete(c.pages, oldest)
	}
	c.pages[url] = cachedPage{res: res, at: time.Now()}
}

// slicePage 取出从 offset 开始、最多 limit 个字符的一段，尽量在换行处结束。next 为 0 表示已到结尾。
func slicePage(content string, offset, limit int) (part string, next, total int, err error) {
	runes := []rune(content)
	total = len(runes)
	if offset > 0 && offset >= total {
		return "", 0, total, fmt.Errorf("web_fetch: offset %d is past the end of the page (%d characters)", offset, total)
	}
	end := offset + limit
	if end >= total {
		return string(runes[offset:]), 0, total, nil
	}
	part = string(runes[offset:end])
	if i := strings.LastIndexByte(part, '\n'); i > 0 && len([]rune(part[:i])) > limit/2 {
		part = part[:i+1]
		end = offset + len([]rune(part))
	}
	return part, end, total, nil
}
