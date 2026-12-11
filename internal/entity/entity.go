// Package entity extracts URLs accurately using Telegram's UTF-16 message
// entities (with regex fallback for raw text), detects whole-word bot markers
// (nocut, anon), and renders rewritten messages to Telegram HTML while
// preserving all original user formatting (bold, italic, spoilers, quotes,
// code blocks, text links, etc.).
package entity

import (
	"fmt"
	"html"
	"regexp"
	"sort"
	"strings"
	"unicode/utf16"

	tele "gopkg.in/telebot.v4"
)

// Span identifies a URL found in a message along with its UTF-16 bounds.
type Span struct {
	Start      int    // UTF-16 offset in original text
	End        int    // UTF-16 end offset (exclusive)
	RawURL     string // The URL to clean (either text slice or EntityTextLink.URL)
	IsTextLink bool   // True if this came from a Markdown/HTML [label](url) entity
}

// urlRegex is used when Telegram Message.Entities are not provided (e.g., inline
// queries or unit tests passing plain text).
var urlRegex = regexp.MustCompile(`https?://[^\s<>"]+`)

var (
	wordNoCutRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])nocut(?:$|[^a-z0-9_])`)
	wordAnonRe  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])anon(?:$|[^a-z0-9_])`)
)

// HasKeywordNoCut reports whether text contains "nocut" as a standalone word
// outside of any URL span.
func HasKeywordNoCut(text string, spans []Span) bool {
	return hasWordOutsideURLs(text, spans, wordNoCutRe)
}

// HasKeywordAnon reports whether text contains "anon" as a standalone word
// outside of any URL span.
func HasKeywordAnon(text string, spans []Span) bool {
	return hasWordOutsideURLs(text, spans, wordAnonRe)
}

func hasWordOutsideURLs(text string, spans []Span, re *regexp.Regexp) bool {
	masked := maskURLSpans(text, spans)
	return re.MatchString(masked)
}

// maskURLSpans replaces URL text spans with spaces so keyword matching never
// triggers on URL paths/queries like "https://example.com/anon/post".
func maskURLSpans(text string, spans []Span) string {
	if len(spans) == 0 {
		return text
	}
	u16 := utf16.Encode([]rune(text))
	out := make([]uint16, len(u16))
	copy(out, u16)
	for _, s := range spans {
		if s.IsTextLink {
			continue
		}
		start := clamp(s.Start, 0, len(out))
		end := clamp(s.End, start, len(out))
		for i := start; i < end; i++ {
			out[i] = ' '
		}
	}
	return string(utf16.Decode(out))
}

// ExtractURLSpans extracts all http(s) URL spans from text using Telegram's
// entities when provided, or falling back to regex detection on plain text.
func ExtractURLSpans(text string, entities tele.Entities) []Span {
	u16 := utf16.Encode([]rune(text))
	var spans []Span

	if len(entities) > 0 {
		for _, e := range entities {
			start := clamp(e.Offset, 0, len(u16))
			end := clamp(e.Offset+e.Length, start, len(u16))
			switch e.Type {
			case tele.EntityURL:
				raw := string(utf16.Decode(u16[start:end]))
				if !strings.HasPrefix(strings.ToLower(raw), "http://") && !strings.HasPrefix(strings.ToLower(raw), "https://") {
					// Telegram sometimes detects bare domains like "x.com/foo?s=20"
					raw = "https://" + raw
				}
				spans = append(spans, Span{
					Start:  start,
					End:    end,
					RawURL: raw,
				})
			case tele.EntityTextLink:
				if strings.HasPrefix(strings.ToLower(e.URL), "http://") || strings.HasPrefix(strings.ToLower(e.URL), "https://") {
					spans = append(spans, Span{
						Start:      start,
						End:        end,
						RawURL:     e.URL,
						IsTextLink: true,
					})
				}
			}
		}
	} else {
		// Fallback for plain text / inline queries without Telegram entities.
		matches := urlRegex.FindAllStringIndex(text, -1)
		for _, m := range matches {
			raw := text[m[0]:m[1]]
			trimmed := trimTrailingPunctuation(raw)
			if trimmed == "" {
				continue
			}
			byteEnd := m[0] + len(trimmed)
			startU16 := len(utf16.Encode([]rune(text[:m[0]])))
			endU16 := len(utf16.Encode([]rune(text[:byteEnd])))
			spans = append(spans, Span{
				Start:  startU16,
				End:    endU16,
				RawURL: trimmed,
			})
		}
	}

	sort.Slice(spans, func(i, j int) bool {
		if spans[i].Start != spans[j].Start {
			return spans[i].Start < spans[j].Start
		}
		return spans[i].End < spans[j].End
	})
	return spans
}

// trimTrailingPunctuation removes unbalanced closing punctuation (e.g. '.', '!',
// ')', ']', ',') that commonly follows a URL in natural prose while keeping
// balanced parentheses like Wikipedia URLs (https://en.wikipedia.org/wiki/Go_(programming_language)).
func trimTrailingPunctuation(raw string) string {
	for len(raw) > 0 {
		last := raw[len(raw)-1]
		switch last {
		case '.', ',', '!', '?', ';', ':', '\'', '"':
			raw = raw[:len(raw)-1]
		case ')':
			if strings.Count(raw, ")") > strings.Count(raw, "(") {
				raw = raw[:len(raw)-1]
			} else {
				return raw
			}
		case ']':
			if strings.Count(raw, "]") > strings.Count(raw, "[") {
				raw = raw[:len(raw)-1]
			} else {
				return raw
			}
		case '}':
			if strings.Count(raw, "}") > strings.Count(raw, "{") {
				raw = raw[:len(raw)-1]
			} else {
				return raw
			}
		default:
			return raw
		}
	}
	return raw
}

// RenderOptions configures RenderHTML.
type RenderOptions struct {
	// URLReplacements maps each span index (from ExtractURLSpans) to its
	// sanitized URL string.
	URLReplacements map[int]string
	// StripAnon removes the standalone "anon" keyword from non-URL text.
	StripAnon bool
}

// RenderHTML converts text + Telegram entities into Telegram-compatible HTML,
// replacing URLs according to opts.URLReplacements while preserving all
// formatting entities (bold, italic, spoiler, code, pre, blockquote, etc.).
func RenderHTML(text string, entities tele.Entities, spans []Span, opts RenderOptions) string {
	u16 := utf16.Encode([]rune(text))
	n := len(u16)

	// Map visible URL span replacements by UTF-16 range.
	type urlReplace struct {
		start int
		end   int
		text  string
	}
	var replacements []urlReplace
	textLinkURLs := make(map[[2]int]string)

	for i, sp := range spans {
		rep, ok := opts.URLReplacements[i]
		if !ok {
			rep = sp.RawURL
		}
		if sp.IsTextLink {
			textLinkURLs[[2]int{sp.Start, sp.End}] = rep
		} else {
			replacements = append(replacements, urlReplace{
				start: clamp(sp.Start, 0, n),
				end:   clamp(sp.End, 0, n),
				text:  rep,
			})
		}
	}

	// Build open/close tag events at UTF-16 boundaries for formatting entities.
	type tagEvent struct {
		pos     int
		isOpen  bool
		order   int // original entity index for deterministic nesting
		spanLen int // longer spans open first and close last
		tag     string
	}
	var events []tagEvent
	for idx, e := range entities {
		start := clamp(e.Offset, 0, n)
		end := clamp(e.Offset+e.Length, start, n)
		if start == end {
			continue
		}
		openTag, closeTag := htmlTagsForEntity(e, textLinkURLs[[2]int{start, end}])
		if openTag == "" {
			continue
		}
		spanLen := end - start
		events = append(events,
			tagEvent{pos: start, isOpen: true, order: idx, spanLen: spanLen, tag: openTag},
			tagEvent{pos: end, isOpen: false, order: idx, spanLen: spanLen, tag: closeTag},
		)
	}

	sort.Slice(events, func(i, j int) bool {
		if events[i].pos != events[j].pos {
			return events[i].pos < events[j].pos
		}
		// Close tags before open tags at the same offset.
		if events[i].isOpen != events[j].isOpen {
			return !events[i].isOpen
		}
		if events[i].isOpen {
			// Longer spans open before shorter spans.
			if events[i].spanLen != events[j].spanLen {
				return events[i].spanLen > events[j].spanLen
			}
			return events[i].order < events[j].order
		}
		// Shorter spans close before longer spans.
		if events[i].spanLen != events[j].spanLen {
			return events[i].spanLen < events[j].spanLen
		}
		return events[i].order > events[j].order
	})

	// Index replacements by start position.
	repByStart := make(map[int]urlReplace, len(replacements))
	for _, r := range replacements {
		repByStart[r.start] = r
	}

	// Compute anon-word removal ranges if requested (only outside URLs).
	skipMask := make([]bool, n)
	if opts.StripAnon {
		markAnonRemoval(u16, spans, skipMask)
	}

	var sb strings.Builder
	sb.Grow(len(text) + 64)
	evIdx := 0

	flushEvents := func(pos int) {
		for evIdx < len(events) && events[evIdx].pos == pos {
			sb.WriteString(events[evIdx].tag)
			evIdx++
		}
	}

	for pos := 0; pos < n; {
		flushEvents(pos)

		if rep, ok := repByStart[pos]; ok && rep.end > pos {
			sb.WriteString(html.EscapeString(rep.text))
			// Emit any events strictly inside [pos+1, rep.end) before advancing.
			for p := pos + 1; p < rep.end; p++ {
				flushEvents(p)
			}
			pos = rep.end
			continue
		}

		if skipMask[pos] {
			pos++
			continue
		}

		// Find contiguous plain text run until next event, URL replacement, or skipped unit.
		end := pos + 1
		for end < n {
			if evIdx < len(events) && events[evIdx].pos == end {
				break
			}
			if _, ok := repByStart[end]; ok {
				break
			}
			if skipMask[end] {
				break
			}
			end++
		}
		// Avoid splitting a UTF-16 surrogate pair.
		if end < n && utf16.IsSurrogate(rune(u16[end-1])) {
			end++
		}
		chunk := string(utf16.Decode(u16[pos:end]))
		sb.WriteString(html.EscapeString(chunk))
		pos = end
	}
	flushEvents(n)

	res := sb.String()
	if opts.StripAnon {
		res = strings.TrimSpace(res)
	}
	return res
}

// RenderPlain produces a plain-text version of text with URL spans replaced
// (useful for inline queries and tests).
func RenderPlain(text string, spans []Span, replacements map[int]string, stripAnon bool) string {
	u16 := utf16.Encode([]rune(text))
	n := len(u16)
	repByStart := make(map[int]struct {
		end  int
		text string
	}, len(spans))
	for i, sp := range spans {
		if sp.IsTextLink {
			continue
		}
		rep, ok := replacements[i]
		if !ok {
			rep = sp.RawURL
		}
		repByStart[clamp(sp.Start, 0, n)] = struct {
			end  int
			text string
		}{end: clamp(sp.End, 0, n), text: rep}
	}

	skipMask := make([]bool, n)
	if stripAnon {
		markAnonRemoval(u16, spans, skipMask)
	}

	var sb strings.Builder
	sb.Grow(len(text) + 32)
	for pos := 0; pos < n; {
		if rep, ok := repByStart[pos]; ok && rep.end > pos {
			sb.WriteString(rep.text)
			pos = rep.end
			continue
		}
		if skipMask[pos] {
			pos++
			continue
		}
		end := pos + 1
		for end < n {
			if _, ok := repByStart[end]; ok {
				break
			}
			if skipMask[end] {
				break
			}
			end++
		}
		if end < n && utf16.IsSurrogate(rune(u16[end-1])) {
			end++
		}
		sb.WriteString(string(utf16.Decode(u16[pos:end])))
		pos = end
	}
	out := sb.String()
	if stripAnon {
		out = strings.TrimSpace(out)
	}
	return out
}

func markAnonRemoval(u16 []uint16, spans []Span, skipMask []bool) {
	inURL := make([]bool, len(u16))
	for _, s := range spans {
		if s.IsTextLink {
			continue
		}
		for i := clamp(s.Start, 0, len(u16)); i < clamp(s.End, 0, len(u16)); i++ {
			inURL[i] = true
		}
	}
	for i := 0; i+4 <= len(u16); i++ {
		if inURL[i] || inURL[i+1] || inURL[i+2] || inURL[i+3] {
			continue
		}
		if !isAnonAt(u16, i) {
			continue
		}
		prevOK := i == 0 || !isWordChar(u16[i-1])
		nextOK := i+4 == len(u16) || !isWordChar(u16[i+4])
		if !prevOK || !nextOK {
			continue
		}
		for j := i; j < i+4; j++ {
			skipMask[j] = true
		}
		// Consume one adjacent space so we don't leave double spaces.
		if i+4 < len(u16) && u16[i+4] == ' ' {
			skipMask[i+4] = true
		} else if i > 0 && u16[i-1] == ' ' {
			skipMask[i-1] = true
		}
		i += 3
	}
}

func isAnonAt(u16 []uint16, i int) bool {
	return toLowerASCII(u16[i]) == 'a' &&
		toLowerASCII(u16[i+1]) == 'n' &&
		toLowerASCII(u16[i+2]) == 'o' &&
		toLowerASCII(u16[i+3]) == 'n'
}

func toLowerASCII(c uint16) uint16 {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

func isWordChar(c uint16) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func htmlTagsForEntity(e tele.MessageEntity, replacedURL string) (string, string) {
	switch e.Type {
	case tele.EntityBold:
		return "<b>", "</b>"
	case tele.EntityItalic:
		return "<i>", "</i>"
	case tele.EntityUnderline:
		return "<u>", "</u>"
	case tele.EntityStrikethrough:
		return "<s>", "</s>"
	case tele.EntityCode:
		return "<code>", "</code>"
	case tele.EntityCodeBlock:
		if e.Language != "" {
			return fmt.Sprintf(`<pre><code class="language-%s">`, html.EscapeString(e.Language)), "</code></pre>"
		}
		return "<pre>", "</pre>"
	case tele.EntitySpoiler:
		return "<tg-spoiler>", "</tg-spoiler>"
	case tele.EntityBlockquote:
		return "<blockquote>", "</blockquote>"
	case tele.EntityEBlockquote:
		return "<blockquote expandable>", "</blockquote>"
	case tele.EntityTextLink:
		u := replacedURL
		if u == "" {
			u = e.URL
		}
		return fmt.Sprintf(`<a href="%s">`, html.EscapeString(u)), "</a>"
	case tele.EntityTMention:
		if e.User != nil {
			return fmt.Sprintf(`<a href="tg://user?id=%d">`, e.User.ID), "</a>"
		}
	}
	return "", ""
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
