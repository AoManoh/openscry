package search

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var recencyPattern = regexp.MustCompile(`^([1-9]\d{0,4})([hd])$`)

// ParseRecency 解析 "24h"、"7d" 这样的时间范围，空串表示不限。
func ParseRecency(raw string) (time.Duration, error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return 0, nil
	}
	m := recencyPattern.FindStringSubmatch(raw)
	if m == nil {
		return 0, fmt.Errorf("invalid recency %q (want hours or days, such as 24h or 7d)", raw)
	}
	n, _ := strconv.Atoi(m[1])
	unit := time.Hour
	if m[2] == "d" {
		unit = 24 * time.Hour
	}
	return time.Duration(n) * unit, nil
}

// recencyInstruction 把时间范围写进提示。x_search 的日期参数只能精确到天，超出范围的帖子照样计费，因此给出
// 检索式里能用的秒数。网页检索没有时间参数，要靠模型取舍。
func recencyInstruction(since time.Time, recency time.Duration) string {
	return fmt.Sprintf("\n\nTime range: only report items published at or after %s (the last %s). "+
		"In X keyword queries write this as since_time:%d. Give the publication time of each item. "+
		"If your searches find nothing in this range, say what you searched. Do not write that there was little news or that the period was quiet: a search cannot show that. Do not fill up with older items.",
		since.Format("2006-01-02 15:04 UTC"), formatRecency(recency), since.Unix())
}

func formatRecency(d time.Duration) string {
	if days := d / (24 * time.Hour); days > 1 && d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%d days", days)
	}
	return fmt.Sprintf("%d hours", d/time.Hour)
}
