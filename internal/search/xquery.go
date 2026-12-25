package search

import (
	"regexp"
	"strings"
)

// sharedOperator 匹配对整条检索式起作用的条件：写在 OR 列表的最前或最后时，调用方的意思是限定全部选项。
var sharedOperator = regexp.MustCompile(`^(?:-.+|(?:min_faves|min_retweets|min_replies|lang|filter|since|until|since_time|until_time|within_time):\S+)$`)

// normalizeXQuery makes the meaning of an X query explicit, so that further
// conditions can be appended. X returns next to nothing for a list such as
// `VR OR Vision Pro OR Quest`, where one option has several words, and applies
// a trailing `lang:ja` to the last option only (a leading one to the first).
// Options of several words are
// put in parentheses, conditions are moved behind the list, and the list
// itself is put in parentheses. A query with unbalanced quotes or parentheses
// is returned unchanged.
func normalizeXQuery(q string) string {
	items, ok := splitXQuery(q)
	if !ok {
		return q
	}
	if inner, group := strings.CutPrefix(q, "("); group && len(items) == 1 && inner != ")" {
		return normalizeXQuery(strings.TrimSuffix(inner, ")")) // 整条都在一对括号里
	}
	options := [][]string{nil}
	for i, it := range items {
		if inner, group := strings.CutPrefix(it, "("); group {
			it = normalizeXQuery(strings.TrimSuffix(inner, ")"))
			if parts, _ := splitXQuery(it); len(parts) != 1 || !strings.HasPrefix(it, "(") {
				it = "(" + it + ")"
			}
			items[i] = it
		}
		if it == "OR" {
			options = append(options, nil)
			continue
		}
		options[len(options)-1] = append(options[len(options)-1], it)
	}
	if len(options) == 1 { // 没有 OR，空格就是“并且”
		return strings.Join(items, " ")
	}
	var before, after []string
	first := options[0]
	for len(first) > 0 && sharedOperator.MatchString(first[0]) {
		before, first = append(before, first[0]), first[1:]
	}
	options[0] = first
	last := options[len(options)-1]
	for len(last) > 0 && sharedOperator.MatchString(last[len(last)-1]) {
		after, last = append([]string{last[len(last)-1]}, after...), last[:len(last)-1]
	}
	options[len(options)-1] = last
	var list []string
	for _, o := range options {
		if len(o) > 1 {
			o = []string{"(" + strings.Join(o, " ") + ")"}
		}
		list = append(list, o...)
	}
	joined := strings.Join(list, " OR ")
	if len(list) > 1 {
		joined = "(" + joined + ")"
	}
	return strings.TrimSpace(joined + " " + strings.Join(append(before, after...), " "))
}

// splitXQuery splits a query at top-level spaces, keeping quoted phrases and
// parenthesised groups whole.
func splitXQuery(q string) (items []string, ok bool) {
	var cur strings.Builder
	depth, quoted := 0, false
	flush := func() {
		if cur.Len() > 0 {
			items = append(items, cur.String())
			cur.Reset()
		}
	}
	for _, r := range q {
		switch {
		case r == '"':
			quoted = !quoted
		case quoted:
		case r == '(':
			if depth == 0 && cur.String() != "-" {
				flush()
			}
			depth++
		case r == ')':
			if depth--; depth < 0 {
				return nil, false
			}
		case r == ' ' && depth == 0:
			flush()
			continue
		}
		cur.WriteRune(r)
		if r == ')' && depth == 0 && !quoted {
			flush()
		}
	}
	flush()
	return items, depth == 0 && !quoted
}
