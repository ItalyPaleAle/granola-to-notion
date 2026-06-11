package main

import "fmt"

// Notion database property names (shared between the schema and page writes).
const (
	propTitle     = "Title"
	propDate      = "Date"
	propGranolaID = "Granola ID"
	propAttendees = "Attendees"
	propFolders   = "Folders"
	propOwner     = "Owner"
	propURL       = "Granola URL"
)

// Notion limits the content of a single rich_text object to 2000 characters.
const maxRichTextLen = 2000

// richSeg is one styled run of text used to build a rich_text array.
type richSeg struct {
	text   string
	bold   bool
	italic bool
	code   bool
	link   string
}

// databaseSchema is the property schema for the meetings database.
func databaseSchema() map[string]any {
	return map[string]any{
		propTitle:     map[string]any{"type": "title", "title": map[string]any{}},
		propDate:      map[string]any{"type": "date", "date": map[string]any{}},
		propGranolaID: map[string]any{"type": "rich_text", "rich_text": map[string]any{}},
		propAttendees: map[string]any{"type": "rich_text", "rich_text": map[string]any{}},
		propFolders:   map[string]any{"type": "multi_select", "multi_select": map[string]any{}},
		propOwner:     map[string]any{"type": "rich_text", "rich_text": map[string]any{}},
		propURL:       map[string]any{"type": "url", "url": map[string]any{}},
	}
}

// ---- property value builders --------------------------------------------

func titleProp(s string) map[string]any {
	return map[string]any{"title": richTextObjects([]richSeg{{text: truncateRunes(s, maxRichTextLen)}})}
}

func richTextProp(s string) map[string]any {
	return map[string]any{"rich_text": richTextObjects([]richSeg{{text: truncateRunes(s, maxRichTextLen)}})}
}

func dateProp(start string) map[string]any {
	return map[string]any{"date": map[string]any{"start": start}}
}

func urlProp(u string) map[string]any {
	return map[string]any{"url": u}
}

func multiSelectProp(names []string) map[string]any {
	opts := make([]any, 0, len(names))
	seen := map[string]bool{}
	for _, name := range names {
		clean := sanitizeSelect(name)
		if clean == "" || seen[clean] {
			continue
		}
		seen[clean] = true
		opts = append(opts, map[string]any{"name": clean})
	}
	return map[string]any{"multi_select": opts}
}

// sanitizeSelect makes a string safe as a multi_select option name: Notion forbids
// commas and caps option names at 100 characters.
func sanitizeSelect(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r == ',' {
			r = ';'
		}
		out = append(out, r)
	}
	return truncateRunes(string(out), 100)
}

// ---- rich text -----------------------------------------------------------

// richTextObjects renders styled segments into Notion rich_text objects, dropping
// empty runs. Callers are responsible for ensuring each segment is <= 2000 chars
// (see splitSegs).
func richTextObjects(segs []richSeg) []any {
	out := make([]any, 0, len(segs))
	for _, s := range segs {
		if s.text == "" {
			continue
		}
		text := map[string]any{"content": s.text}
		if s.link != "" {
			text["link"] = map[string]any{"url": s.link}
		}
		obj := map[string]any{"type": "text", "text": text}
		ann := map[string]any{}
		if s.bold {
			ann["bold"] = true
		}
		if s.italic {
			ann["italic"] = true
		}
		if s.code {
			ann["code"] = true
		}
		if len(ann) > 0 {
			obj["annotations"] = ann
		}
		out = append(out, obj)
	}
	return out
}

// splitSegs splits a list of segments into groups, each with a total length <= 2000
// characters, splitting individual segments across groups when necessary. Splitting
// is rune-based so multi-byte characters are never broken. Empty input yields no groups.
func splitSegs(segs []richSeg) [][]richSeg {
	var groups [][]richSeg
	var cur []richSeg
	curLen := 0
	flush := func() {
		if len(cur) > 0 {
			groups = append(groups, cur)
			cur = nil
			curLen = 0
		}
	}
	for _, s := range segs {
		if s.text == "" {
			continue
		}
		runes := []rune(s.text)
		for len(runes) > 0 {
			room := maxRichTextLen - curLen
			if room <= 0 {
				flush()
				room = maxRichTextLen
			}
			take := len(runes)
			if take > room {
				take = room
			}
			cur = append(cur, richSeg{text: string(runes[:take]), bold: s.bold, italic: s.italic, code: s.code, link: s.link})
			curLen += take
			runes = runes[take:]
		}
	}
	flush()
	return groups
}

// ---- block builders ------------------------------------------------------

func block(kind string, segs []richSeg) any {
	return map[string]any{
		"object": "block",
		"type":   kind,
		kind:     map[string]any{"rich_text": richTextObjects(segs)},
	}
}

// textBlocks builds one or more blocks of the given kind from segments, chunking to
// respect the 2000-char limit. Used for paragraphs, list items, and quotes.
func textBlocks(kind string, segs []richSeg) []any {
	var blocks []any
	for _, g := range splitSegs(segs) {
		blocks = append(blocks, block(kind, g))
	}
	return blocks
}

func headingBlock(level int, text string) any {
	kind := fmt.Sprintf("heading_%d", level)
	return map[string]any{
		"object": "block",
		"type":   kind,
		kind:     map[string]any{"rich_text": richTextObjects([]richSeg{{text: truncateRunes(text, maxRichTextLen)}})},
	}
}

func dividerBlock() any {
	return map[string]any{"object": "block", "type": "divider", "divider": map[string]any{}}
}

// notionCodeLanguages is the subset of Notion's allowed code-block languages we map to.
var notionCodeLanguages = map[string]bool{
	"bash": true, "css": true, "go": true, "html": true, "java": true,
	"javascript": true, "json": true, "markdown": true, "python": true,
	"ruby": true, "rust": true, "shell": true, "sql": true, "typescript": true,
	"yaml": true,
}

func codeBlocks(text, lang string) []any {
	if !notionCodeLanguages[lang] {
		lang = "plain text"
	}
	var blocks []any
	for _, g := range splitSegs([]richSeg{{text: text}}) {
		blocks = append(blocks, map[string]any{
			"object": "block",
			"type":   "code",
			"code":   map[string]any{"rich_text": richTextObjects(g), "language": lang},
		})
	}
	if len(blocks) == 0 {
		blocks = append(blocks, map[string]any{
			"object": "block",
			"type":   "code",
			"code":   map[string]any{"rich_text": []any{}, "language": lang},
		})
	}
	return blocks
}

// fileBlock references a previously uploaded file by its file upload id.
func fileBlock(uploadID, caption string) any {
	f := map[string]any{"type": "file_upload", "file_upload": map[string]any{"id": uploadID}}
	if caption != "" {
		f["caption"] = richTextObjects([]richSeg{{text: truncateRunes(caption, maxRichTextLen)}})
	}
	return map[string]any{"object": "block", "type": "file", "file": f}
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
