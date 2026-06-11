package main

import (
	"regexp"
	"strings"
)

// Minimal Markdown -> Notion blocks converter. It handles the block- and inline-level
// constructs that appear in Granola summaries and hand-written notes: headings, bullet
// and numbered lists, blockquotes, fenced code, horizontal rules, and inline
// bold/italic/code/links. Nesting is flattened.

var (
	linkRe      = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]+)\)`)
	inlineCode  = regexp.MustCompile("`([^`]+)`")
	boldRe      = regexp.MustCompile(`\*\*([^*]+)\*\*|__([^_]+)__`)
	italicRe    = regexp.MustCompile(`\*([^*]+)\*|_([^_]+)_`)
	numberedRe  = regexp.MustCompile(`^\d+[.)]\s+(.*)$`)
	mdUnescaper = strings.NewReplacer(`\*`, `*`, `\_`, `_`, "\\`", "`", `\#`, `#`, `\[`, `[`, `\]`, `]`)
)

func markdownToBlocks(md string) []any {
	var blocks []any
	lines := splitLines(md)
	i := 0
	for i < len(lines) {
		trimmed := strings.TrimSpace(lines[i])

		if trimmed == "" {
			i++
			continue
		}

		// Fenced code block.
		if strings.HasPrefix(trimmed, "```") {
			lang := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(trimmed, "```")))
			var code []string
			i++
			for i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
				code = append(code, lines[i])
				i++
			}
			if i < len(lines) {
				i++ // consume closing fence
			}
			blocks = append(blocks, codeBlocks(strings.Join(code, "\n"), lang)...)
			continue
		}

		// Horizontal rule.
		if isHorizontalRule(trimmed) {
			blocks = append(blocks, dividerBlock())
			i++
			continue
		}

		// Heading.
		if lvl, rest, ok := parseHeading(trimmed); ok {
			blocks = append(blocks, headingBlock(lvl, rest))
			i++
			continue
		}

		// Blockquote.
		if strings.HasPrefix(trimmed, ">") {
			content := strings.TrimSpace(strings.TrimPrefix(trimmed, ">"))
			blocks = append(blocks, textBlocks("quote", parseInline(content))...)
			i++
			continue
		}

		// Bulleted list item.
		if rest, ok := parseBullet(trimmed); ok {
			blocks = append(blocks, textBlocks("bulleted_list_item", parseInline(rest))...)
			i++
			continue
		}

		// Numbered list item.
		if m := numberedRe.FindStringSubmatch(trimmed); m != nil {
			blocks = append(blocks, textBlocks("numbered_list_item", parseInline(strings.TrimSpace(m[1])))...)
			i++
			continue
		}

		// Paragraph.
		blocks = append(blocks, textBlocks("paragraph", parseInline(trimmed))...)
		i++
	}
	return blocks
}

// ---- inline parsing ------------------------------------------------------

// parseInline converts a single line of markdown into styled segments. Precedence:
// links -> inline code -> bold -> italic -> plain.
func parseInline(s string) []richSeg {
	var out []richSeg
	idx := 0
	for _, m := range linkRe.FindAllStringSubmatchIndex(s, -1) {
		if m[0] > idx {
			out = append(out, parseCodeLayer(s[idx:m[0]])...)
		}
		out = append(out, richSeg{text: mdUnescaper.Replace(s[m[2]:m[3]]), link: s[m[4]:m[5]]})
		idx = m[1]
	}
	if idx < len(s) {
		out = append(out, parseCodeLayer(s[idx:])...)
	}
	return out
}

func parseCodeLayer(s string) []richSeg {
	return tokenize(s, inlineCode,
		func(in string) []richSeg { return []richSeg{{text: in, code: true}} },
		parseBoldLayer)
}

func parseBoldLayer(s string) []richSeg {
	return tokenize(s, boldRe,
		func(in string) []richSeg { return applyBold(parseItalicLayer(in)) },
		parseItalicLayer)
}

func parseItalicLayer(s string) []richSeg {
	return tokenize(s, italicRe,
		func(in string) []richSeg { return []richSeg{{text: mdUnescaper.Replace(in), italic: true}} },
		parsePlainLayer)
}

func parsePlainLayer(s string) []richSeg {
	s = mdUnescaper.Replace(s)
	if s == "" {
		return nil
	}
	return []richSeg{{text: s}}
}

// tokenize splits s on matches of re. Matched groups are rendered by styled (passed
// the first non-empty capture group); the text between matches is rendered by rest.
func tokenize(s string, re *regexp.Regexp, styled, rest func(string) []richSeg) []richSeg {
	var out []richSeg
	idx := 0
	for _, m := range re.FindAllStringSubmatchIndex(s, -1) {
		if m[0] > idx {
			out = append(out, rest(s[idx:m[0]])...)
		}
		out = append(out, styled(firstSubmatch(s, m))...)
		idx = m[1]
	}
	if idx < len(s) {
		out = append(out, rest(s[idx:])...)
	}
	return out
}

func firstSubmatch(s string, m []int) string {
	for k := 2; k+1 < len(m); k += 2 {
		if m[k] >= 0 {
			return s[m[k]:m[k+1]]
		}
	}
	return ""
}

func applyBold(segs []richSeg) []richSeg {
	for i := range segs {
		segs[i].bold = true
	}
	return segs
}

// ---- block-level helpers -------------------------------------------------

func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Split(s, "\n")
}

func parseHeading(s string) (level int, rest string, ok bool) {
	n := 0
	for n < len(s) && s[n] == '#' {
		n++
	}
	if n == 0 || n >= len(s) || s[n] != ' ' {
		return 0, "", false
	}
	rest = strings.TrimSpace(s[n:])
	if rest == "" {
		return 0, "", false
	}
	if n > 3 {
		n = 3
	}
	return n, rest, true
}

func parseBullet(s string) (string, bool) {
	for _, p := range []string{"- ", "* ", "+ "} {
		if strings.HasPrefix(s, p) {
			return strings.TrimSpace(s[len(p):]), true
		}
	}
	return "", false
}

func isHorizontalRule(s string) bool {
	t := strings.ReplaceAll(s, " ", "")
	if len(t) < 3 {
		return false
	}
	for _, c := range "-*_" {
		if strings.Trim(t, string(c)) == "" {
			return true
		}
	}
	return false
}
