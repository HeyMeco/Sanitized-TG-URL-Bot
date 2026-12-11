// Package cleaner removes tracking query parameters using ClearURLs-style
// exact, wildcard, and domain-scoped rules, unwraps redirect links, and
// canonicalizes known platform paths (e.g., Amazon ASIN URLs).
package cleaner

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"sanitizetelebot/internal/netutil"
)

// Rule represents one compiled tracking-parameter rule.
type Rule struct {
	ParamPattern string // Exact match unless it contains '*'
	HostPattern  string // Empty = universal; supports leading "*." and "*" globs
}

// Cleaner sanitizes URLs according to its compiled rule set.
type Cleaner struct {
	universal    []Rule
	domainScoped []Rule
}

// New compiles raw ClearURLs-style rules (see DefaultRules) into a Cleaner.
func New(rawRules []string) *Cleaner {
	c := &Cleaner{}
	for _, raw := range rawRules {
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.HasPrefix(raw, "#") {
			continue
		}
		param, host, hasDomain := strings.Cut(raw, "@")
		r := Rule{
			ParamPattern: strings.ToLower(strings.TrimSpace(param)),
			HostPattern:  strings.ToLower(strings.TrimSpace(host)),
		}
		if r.ParamPattern == "" {
			continue
		}
		if hasDomain && r.HostPattern != "" {
			c.domainScoped = append(c.domainScoped, r)
		} else {
			c.universal = append(c.universal, r)
		}
	}
	return c
}

// Default is the pre-compiled global Cleaner using DefaultRules.
var Default = New(DefaultRules)

// CleanResult describes the outcome of cleaning a URL.
type CleanResult struct {
	URL     *url.URL
	Changed bool
}

// Clean unwraps known redirect wrappers, canonicalizes paths (Amazon, Instagram
// profilecard, etc.), and removes tracking query parameters. u is never mutated.
func (c *Cleaner) Clean(u *url.URL) CleanResult {
	if u == nil {
		return CleanResult{}
	}
	cur := cloneURL(u)
	changed := false

	// 1. Unwrap known redirect wrappers (up to 3 nested layers).
	for i := 0; i < 3; i++ {
		if unwrapped, ok := unwrapRedirect(cur); ok {
			cur = unwrapped
			changed = true
		} else {
			break
		}
	}

	// 2. Platform-specific canonicalization (Amazon ASIN, Instagram allowlist, etc.).
	if canonical, ok := canonicalizeURL(cur); ok {
		cur = canonical
		changed = true
	}

	// 3. Query parameter filtering.
	if cur.RawQuery != "" {
		host := netutil.StripPort(cur.Host)
		q := cur.Query()
		paramsModified := false
		for paramName := range q {
			if c.shouldStripParam(host, paramName) {
				q.Del(paramName)
				paramsModified = true
			}
		}
		if paramsModified {
			cur.RawQuery = q.Encode()
			changed = true
		}
	}

	return CleanResult{URL: cur, Changed: changed}
}

func (c *Cleaner) shouldStripParam(host, paramName string) bool {
	lowerParam := strings.ToLower(paramName)
	for _, r := range c.universal {
		if matchPattern(r.ParamPattern, lowerParam) {
			return true
		}
	}
	for _, r := range c.domainScoped {
		if matchHostPattern(r.HostPattern, host) && matchPattern(r.ParamPattern, lowerParam) {
			return true
		}
	}
	return false
}

// matchPattern matches a lowercased query parameter name against pattern.
// If pattern has no '*', it performs an EXACT match (preventing false
// positives like "t" deleting "tab" or "s" deleting "search").
func matchPattern(pattern, value string) bool {
	if !strings.ContainsRune(pattern, '*') {
		return pattern == value
	}
	return matchGlob(pattern, value)
}

// matchHostPattern matches a lowercased hostname against a domain pattern.
// A leading "*." matches both the apex domain ("youtube.com") and any
// subdomain ("www.youtube.com", "m.youtube.com"), never "evil-youtube.com".
func matchHostPattern(pattern, host string) bool {
	if pattern == "" || host == "" {
		return false
	}
	if strings.HasPrefix(pattern, "*.") {
		rest := pattern[2:]
		if matchGlob(rest, host) {
			return true
		}
		// Match "<anything>.<rest>"
		idx := strings.IndexByte(host, '.')
		for idx >= 0 {
			sub := host[idx+1:]
			if matchGlob(rest, sub) {
				return true
			}
			next := strings.IndexByte(sub, '.')
			if next < 0 {
				break
			}
			idx += 1 + next
		}
		return false
	}
	return matchGlob(pattern, host)
}

// matchGlob matches s against a simple '*' wildcard pattern in linear time.
func matchGlob(pattern, s string) bool {
	pIdx, sIdx := 0, 0
	starIdx, matchIdx := -1, 0
	for sIdx < len(s) {
		if pIdx < len(pattern) && pattern[pIdx] == s[sIdx] {
			pIdx++
			sIdx++
		} else if pIdx < len(pattern) && pattern[pIdx] == '*' {
			starIdx = pIdx
			matchIdx = sIdx
			pIdx++
		} else if starIdx != -1 {
			pIdx = starIdx + 1
			matchIdx++
			sIdx = matchIdx
		} else {
			return false
		}
	}
	for pIdx < len(pattern) && pattern[pIdx] == '*' {
		pIdx++
	}
	return pIdx == len(pattern)
}

// unwrapRedirect extracts the target URL from common link-tracking redirectors.
func unwrapRedirect(u *url.URL) (*url.URL, bool) {
	host := netutil.StripPort(u.Host)
	q := u.Query()
	var target string

	switch {
	case matchHostPattern("*.google.*", host) && u.Path == "/url":
		target = q.Get("q")
		if target == "" {
			target = q.Get("url")
		}
	case (host == "l.instagram.com" || host == "lm.instagram.com") && (u.Path == "/" || u.Path == ""):
		target = q.Get("u")
	case (host == "l.facebook.com" || host == "lm.facebook.com") && u.Path == "/l.php":
		target = q.Get("u")
	case host == "out.reddit.com":
		target = q.Get("url")
	case netutil.HostMatches(host, "youtube.com") && u.Path == "/redirect":
		target = q.Get("q")
	case host == "link.zhihu.com":
		target = q.Get("target")
	}

	if target == "" {
		return nil, false
	}
	parsed, err := url.Parse(target)
	if err != nil || !netutil.IsHTTPURL(parsed) {
		return nil, false
	}
	return parsed, true
}

var (
	amazonASINRe = regexp.MustCompile(`(?i)/(?:dp|gp/product|gp/aw/d|exec/obidos/ASIN)/([A-Z0-9]{10})(?:[/?#]|$)`)
	// Instagram keeps only these query params; all other tracking tokens are stripped.
	instagramKeptParams = []string{"img_index", "q"}
)

func canonicalizeURL(u *url.URL) (*url.URL, bool) {
	host := netutil.StripPort(u.Host)

	// Amazon: collapse verbose product URLs to https://www.amazon.<tld>/dp/<ASIN>
	if matchHostPattern("*.amazon.*", host) && !strings.HasPrefix(host, "smile.") {
		if m := amazonASINRe.FindStringSubmatch(u.Path); m != nil {
			cleanHost := host
			if !strings.HasPrefix(cleanHost, "www.") && strings.HasPrefix(cleanHost, "amazon.") {
				cleanHost = "www." + cleanHost
			}
			out := &url.URL{
				Scheme: "https",
				Host:   cleanHost,
				Path:   "/dp/" + strings.ToUpper(m[1]),
			}
			if out.String() != u.String() {
				return out, true
			}
		}
	}

	// Instagram: strip /profilecard and drop all query params except img_index & q.
	if netutil.HostMatches(host, "instagram.com") {
		out := cloneURL(u)
		changed := false

		segs := strings.Split(out.Path, "/")
		if len(segs) > 2 && segs[2] == "profilecard" {
			out.Path = "/" + segs[1]
			changed = true
		}

		q := out.Query()
		kept := url.Values{}
		for _, name := range instagramKeptParams {
			if v, ok := q[name]; ok {
				kept[name] = v
			}
		}
		newQuery := kept.Encode()
		if newQuery != out.RawQuery {
			out.RawQuery = newQuery
			changed = true
		}
		if out.Fragment != "" || out.RawFragment != "" {
			out.Fragment, out.RawFragment = "", ""
			changed = true
		}
		if changed {
			return out, true
		}
	}

	return u, false
}

// ShouldExpandShortURL reports whether u is on an allowlisted shortlink host
// that should be expanded before cleaning.
func ShouldExpandShortURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	host := netutil.StripPort(u.Host)
	switch host {
	case "vm.tiktok.com", "vt.tiktok.com", "pro.tiktok.com",
		"amzn.to", "a.co", "amzn.eu", "amzn.asia",
		"redd.it", "fb.watch", "pin.it", "t.co":
		return true
	}
	// tiktok.com/t/<shortid>
	if netutil.HostMatches(host, "tiktok.com") && strings.HasPrefix(u.Path, "/t/") {
		return true
	}
	// reddit.com/r/<sub>/s/<share_id>
	if netutil.HostMatches(host, "reddit.com") && strings.Contains(u.Path, "/s/") {
		return true
	}
	return false
}

// ExpandShortURL resolves u if it is an allowlisted shortlink host, returning
// the resolved URL and true if the URL changed.
func ExpandShortURL(ctx context.Context, client *http.Client, u *url.URL) (*url.URL, bool, error) {
	if !ShouldExpandShortURL(u) {
		return u, false, nil
	}
	expandedStr, err := netutil.ExpandURL(ctx, client, u.String())
	if err != nil {
		return u, false, err
	}
	expanded, err := url.Parse(expandedStr)
	if err != nil || !netutil.IsHTTPURL(expanded) {
		return u, false, err
	}
	return expanded, expanded.String() != u.String(), nil
}

func cloneURL(u *url.URL) *url.URL {
	cp := *u
	return &cp
}
