package main

import (
	"bytes"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func strptr(s string) *string { return &s }

func TestFormatTranscript(t *testing.T) {
	segs := []granolaTranscriptSegment{
		{Speaker: granolaSpeaker{Source: "microphone"}, Text: "Hello there."},
		{Speaker: granolaSpeaker{Source: "microphone"}, Text: "How are you?"},
		{Speaker: granolaSpeaker{Source: "speaker"}, Text: "I'm good."},
		{Speaker: granolaSpeaker{Source: "speaker"}, Text: " "}, // whitespace-only, dropped
		{Speaker: granolaSpeaker{Source: "microphone"}, Text: "Great."},
	}
	lines := formatTranscript(segs)
	if len(lines) != 3 {
		t.Fatalf("expected 3 merged lines, got %d: %+v", len(lines), lines)
	}
	if lines[0].Speaker != "me" || lines[0].Text != "Hello there. How are you?" {
		t.Errorf("line0 wrong: %+v", lines[0])
	}
	if lines[1].Speaker != "them" || lines[1].Text != "I'm good." {
		t.Errorf("line1 wrong: %+v", lines[1])
	}
	if lines[2].Speaker != "me" || lines[2].Text != "Great." {
		t.Errorf("line2 wrong: %+v", lines[2])
	}
}

func TestSplitSegsChunking(t *testing.T) {
	long := strings.Repeat("a", 2500)
	groups := splitSegs([]richSeg{{text: long}})
	if len(groups) != 2 {
		t.Fatalf("expected 2 chunks for 2500 chars, got %d", len(groups))
	}
	if got := len([]rune(groups[0][0].text)); got != maxRichTextLen {
		t.Errorf("first chunk should be %d chars, got %d", maxRichTextLen, got)
	}
	if got := len([]rune(groups[1][0].text)); got != 500 {
		t.Errorf("second chunk should be 500 chars, got %d", got)
	}
}

func TestSplitSegsRuneSafe(t *testing.T) {
	// Multibyte runes must not be split mid-byte.
	long := strings.Repeat("é", 2100) // 2 bytes each
	groups := splitSegs([]richSeg{{text: long}})
	rejoined := ""
	for _, g := range groups {
		for _, s := range g {
			rejoined += s.text
		}
	}
	if rejoined != long {
		t.Errorf("rune-safe split corrupted text")
	}
}

func TestParseInline(t *testing.T) {
	segs := parseInline("plain **bold** and *italic* and `code` and [link](https://x.com)")
	// Verify the styled segments are recognized.
	var bold, italic, code, link bool
	for _, s := range segs {
		if s.text == "bold" && s.bold {
			bold = true
		}
		if s.text == "italic" && s.italic {
			italic = true
		}
		if s.text == "code" && s.code {
			code = true
		}
		if s.text == "link" && s.link == "https://x.com" {
			link = true
		}
	}
	if !bold || !italic || !code || !link {
		t.Errorf("inline parse missed a style: bold=%v italic=%v code=%v link=%v (%+v)", bold, italic, code, link, segs)
	}
}

func TestMarkdownToBlocks(t *testing.T) {
	md := "# Heading\n\nA paragraph.\n\n- one\n- two\n\n1. first\n2. second\n\n> a quote"
	blocks := markdownToBlocks(md)
	types := blockTypes(blocks)
	want := []string{"heading_1", "paragraph", "bulleted_list_item", "bulleted_list_item", "numbered_list_item", "numbered_list_item", "quote"}
	if strings.Join(types, ",") != strings.Join(want, ",") {
		t.Errorf("block types mismatch:\n got %v\nwant %v", types, want)
	}
}

func blockTypes(blocks []any) []string {
	var out []string
	for _, b := range blocks {
		m := b.(map[string]any)
		out = append(out, m["type"].(string))
	}
	return out
}

func TestSanitizeSelect(t *testing.T) {
	if got := sanitizeSelect("A, B, C"); strings.Contains(got, ",") {
		t.Errorf("commas not stripped: %q", got)
	}
	long := strings.Repeat("x", 200)
	if got := len([]rune(sanitizeSelect(long))); got != 100 {
		t.Errorf("expected truncation to 100, got %d", got)
	}
}

func TestParseWorkosTokens(t *testing.T) {
	cases := []struct {
		name, data, access, refresh string
	}{
		{"workos json-string", `{"workos_tokens":"{\"access_token\":\"abc\",\"refresh_token\":\"r1\",\"expires_in\":3600}"}`, "abc", "r1"},
		{"cognito json-string", `{"cognito_tokens":"{\"access_token\":\"def\"}"}`, "def", ""},
		{"top level", `{"access_token":"top","refresh_token":"r2"}`, "top", "r2"},
		{"nested object", `{"session":{"access_token":"obj","refresh_token":"r3"}}`, "obj", "r3"},
		{"missing", `{"foo":"bar"}`, "", ""},
	}
	for _, c := range cases {
		a, r, _ := parseWorkosTokens([]byte(c.data))
		if a != c.access || r != c.refresh {
			t.Errorf("%s: got access=%q refresh=%q want access=%q refresh=%q", c.name, a, r, c.access, c.refresh)
		}
	}
}

func TestJWTExpired(t *testing.T) {
	// Build a tiny unsigned JWT with a given exp.
	mk := func(exp int64) string {
		payload := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":` + itoa(exp) + `}`))
		return "h." + payload + ".s"
	}
	if !jwtExpired(mk(1000)) { // far past
		t.Error("expected expired for past exp")
	}
	if jwtExpired(mk(4102444800)) { // year 2100
		t.Error("expected not-expired for future exp")
	}
	if jwtExpired("not-a-jwt") { // unparseable -> treated as usable
		t.Error("unparseable token should be treated as not-expired")
	}
}

func itoa(n int64) string {
	return strconv.FormatInt(n, 10)
}

func TestProseMirrorToMarkdown(t *testing.T) {
	doc := `{"type":"doc","content":[
		{"type":"heading","attrs":{"level":2},"content":[{"type":"text","text":"Title"}]},
		{"type":"paragraph","content":[{"type":"text","text":"Hello "},{"type":"text","text":"world","marks":[{"type":"bold"}]}]},
		{"type":"bulletList","content":[
			{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"item1"}]}]},
			{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"item2"}]}]}
		]}
	]}`
	md := proseMirrorToMarkdown(json.RawMessage(doc))
	for _, want := range []string{"## Title", "Hello **world**", "- item1", "- item2"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q in:\n%s", want, md)
		}
	}
}

func TestAttendeeList(t *testing.T) {
	note := &granolaNote{
		Attendees: []granolaUser{
			{Name: strptr("Alice"), Email: "alice@x.com"},
			{Email: "bob@x.com"}, // no name
		},
		CalendarEvent: &granolaCalendarEvent{
			Invitees: []granolaInvitee{
				{Email: "alice@x.com"}, // duplicate, should dedupe
				{Email: "carol@x.com"},
			},
		},
	}
	got := note.attendeeList()
	want := []string{"Alice <alice@x.com>", "bob@x.com", "carol@x.com"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("attendeeList:\n got %v\nwant %v", got, want)
	}
}

func TestGranolaDocUUID(t *testing.T) {
	note := &granolaNote{WebURL: "https://notes.granola.ai/d/f3e45e0f-24cc-480b-9a6c-8b1f5e3d7a2c"}
	if got := note.granolaDocUUID(); got != "f3e45e0f-24cc-480b-9a6c-8b1f5e3d7a2c" {
		t.Errorf("granolaDocUUID got %q", got)
	}
	if got := (&granolaNote{}).granolaDocUUID(); got != "" {
		t.Errorf("expected empty UUID for empty web_url, got %q", got)
	}
}

func TestChunkBlocks(t *testing.T) {
	var blocks []any
	for i := 0; i < 250; i++ {
		blocks = append(blocks, headingBlock(2, "x"))
	}
	batches := chunkBlocks(blocks)
	if len(batches) != 3 { // 100 + 100 + 50
		t.Fatalf("expected 3 batches, got %d", len(batches))
	}
	for i, b := range batches {
		if len(b) > 100 {
			t.Errorf("batch %d exceeds 100 blocks: %d", i, len(b))
		}
	}
}

func TestBuildBlocksStructure(t *testing.T) {
	note := &granolaNote{
		Title:       strptr("Test Meeting"),
		SummaryText: "A summary.",
		Attendees:   []granolaUser{{Name: strptr("Alice"), Email: "alice@x.com"}},
		Transcript: []granolaTranscriptSegment{
			{Speaker: granolaSpeaker{Source: "microphone"}, Text: "Hi."},
			{Speaker: granolaSpeaker{Source: "speaker"}, Text: "Hello."},
		},
	}
	blocks := buildBlocks(note, "My custom note", "file-upload-id-123")
	joined := mustJSON(t, blocks)
	for _, want := range []string{"Attendees", "My Notes", "My custom note", "Summary", "Transcript", "me: ", "them: ", "Raw Granola JSON", "file-upload-id-123"} {
		if !strings.Contains(joined, want) {
			t.Errorf("buildBlocks output missing %q", want)
		}
	}
}

func TestFormatDate(t *testing.T) {
	if got := formatDate("2026-06-01T10:00:00Z"); got != "2026-06-01" {
		t.Errorf("RFC3339: got %q want 2026-06-01", got)
	}
	if got := formatDate("2026-06-01"); got != "2026-06-01" {
		t.Errorf("date-only: got %q want 2026-06-01", got)
	}
	if got := formatDate(""); got != "" {
		t.Errorf("empty: got %q", got)
	}
}

func TestSanitizeAndUniqueFilename(t *testing.T) {
	if got := sanitizeFilename(`a/b:c*d?"e`); strings.ContainsAny(got, `/\:*?"<>|`) {
		t.Errorf("unsanitized chars remain: %q", got)
	}
	if got := sanitizeFilename("   "); got != "Untitled" {
		t.Errorf("blank title should become Untitled, got %q", got)
	}
	used := map[string]bool{}
	a := uniqueFilename(used, "Sync")
	b := uniqueFilename(used, "Sync")
	c := uniqueFilename(used, "Sync")
	if a != "Sync" || b != "Sync (2)" || c != "Sync (3)" {
		t.Errorf("dedup wrong: %q %q %q", a, b, c)
	}
}

func TestWriteImportFiles(t *testing.T) {
	note := &granolaNote{
		ID:          "not_kickoff01",
		Title:       strptr("Kickoff/Plan"),
		WebURL:      "https://notes.granola.ai/d/uuid-1",
		CreatedAt:   "2026-03-15T09:00:00Z",
		SummaryText: "We kicked off.",
		Attendees:   []granolaUser{{Name: strptr("Alice"), Email: "alice@x.com"}, {Email: "bob@x.com"}},
		FolderMembership: []granolaFolder{
			{Name: "Projects"}, {Name: "Q2"},
		},
		Transcript: []granolaTranscriptSegment{
			{Speaker: granolaSpeaker{Source: "microphone"}, Text: "Hi."},
			{Speaker: granolaSpeaker{Source: "speaker"}, Text: "Hello."},
		},
	}
	raw, _ := json.Marshal(note)
	records := []exportRecord{
		buildExportRecord(note, raw, "- my note **bold**"),
		buildExportRecord(&granolaNote{ID: "not_min02", Title: strptr("Minimal")}, []byte(`{"id":"not_min02"}`), ""),
	}

	dir := t.TempDir()
	csvPaths, mdDir, err := writeImportFiles(dir, records)
	if err != nil {
		t.Fatal(err)
	}
	if len(csvPaths) != 1 || csvPaths[0] != filepath.Join(dir, exportCSVName) {
		t.Errorf("unexpected csv paths %v", csvPaths)
	}
	if mdDir != filepath.Join(dir, exportMDDirName) {
		t.Errorf("unexpected md dir %q (should share stem with csv)", mdDir)
	}

	// CSV: header + 2 rows, first column is the title, last columns carry full content.
	f, err := os.Open(csvPaths[0])
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("expected header + 2 rows, got %d", len(rows))
	}
	if strings.Join(rows[0], ",") != strings.Join(csvHeader, ",") {
		t.Errorf("csv header mismatch: %v", rows[0])
	}
	if len(rows[1]) != len(csvHeader) {
		t.Fatalf("row has %d columns, want %d", len(rows[1]), len(csvHeader))
	}
	col := func(row []string, name string) string {
		for i, h := range csvHeader {
			if h == name {
				return row[i]
			}
		}
		t.Fatalf("no such column %q", name)
		return ""
	}
	if col(rows[1], "Title") != "Kickoff/Plan" {
		t.Errorf("Title column wrong: %q", col(rows[1], "Title"))
	}
	if col(rows[1], "Date") != "2026-03-15" {
		t.Errorf("Date column should be YYYY-MM-DD, got %q", col(rows[1], "Date"))
	}
	if col(rows[1], "Folders") != "Projects, Q2" {
		t.Errorf("Folders column wrong: %q", col(rows[1], "Folders"))
	}
	if col(rows[1], "My Notes") != "- my note **bold**" {
		t.Errorf("My Notes column wrong: %q", col(rows[1], "My Notes"))
	}
	if !strings.Contains(col(rows[1], "Transcript"), "me: Hi.") || !strings.Contains(col(rows[1], "Transcript"), "them: Hello.") {
		t.Errorf("Transcript column missing content: %q", col(rows[1], "Transcript"))
	}
	if !strings.Contains(col(rows[1], "Raw JSON"), "not_kickoff01") {
		t.Errorf("Raw JSON column should contain the full response, got %q", col(rows[1], "Raw JSON"))
	}

	// Markdown: one file per meeting; filenames sanitized.
	entries, err := os.ReadDir(mdDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 markdown files, got %d", len(entries))
	}
	for _, e := range entries {
		if strings.ContainsAny(e.Name(), `/\:*?"<>|`) {
			t.Errorf("markdown filename not sanitized: %q", e.Name())
		}
	}

	// Content of the rich meeting page.
	md := meetingMarkdown(records[0])
	for _, want := range []string{"# Kickoff/Plan", "**Attendees:** Alice <alice@x.com>, bob@x.com", "## My Notes", "my note **bold**", "## Summary", "## Transcript", "**me:** Hi.", "**them:** Hello.", "## Raw Granola JSON", "```json"} {
		if !strings.Contains(md, want) {
			t.Errorf("meeting markdown missing %q", want)
		}
	}
}

func TestWriteCSVSplitsBySize(t *testing.T) {
	old := maxCSVBytes
	maxCSVBytes = 4000 // small cap to force splitting
	defer func() { maxCSVBytes = old }()

	var records []exportRecord
	for i := 0; i < 12; i++ {
		records = append(records, exportRecord{
			ID:          fmt.Sprintf("not_%03d", i),
			Title:       fmt.Sprintf("Meeting %03d", i),
			SummaryText: strings.Repeat("x", 500),
		})
	}

	base := filepath.Join(t.TempDir(), "meetings.csv")
	paths, err := writeCSV(base, records)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) < 2 {
		t.Fatalf("expected the CSV to split into multiple parts, got %d", len(paths))
	}
	if paths[0] != base {
		t.Errorf("first part should keep the base name, got %q", paths[0])
	}

	idCol := indexOf(csvHeader, "Granola ID")
	seen := map[string]bool{}
	total := 0
	for pi, p := range paths {
		want := base
		if pi > 0 {
			want = fmt.Sprintf("%s-%d.csv", strings.TrimSuffix(base, ".csv"), pi+1)
		}
		if p != want {
			t.Errorf("part %d path = %q, want %q", pi+1, p, want)
		}
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		rows := readCSVFile(t, p)
		if len(rows) == 0 || strings.Join(rows[0], ",") != strings.Join(csvHeader, ",") {
			t.Errorf("part %s missing header row", p)
			continue
		}
		data := rows[1:]
		total += len(data)
		if len(data) > 1 && info.Size() > maxCSVBytes {
			t.Errorf("part %s is %d bytes, exceeds cap %d", p, info.Size(), maxCSVBytes)
		}
		for _, r := range data {
			seen[r[idCol]] = true
		}
	}
	if total != len(records) {
		t.Errorf("rows across parts = %d, want %d", total, len(records))
	}
	if len(seen) != len(records) {
		t.Errorf("distinct meetings across parts = %d, want %d", len(seen), len(records))
	}
}

func TestReportFailures(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	err := reportFailures([]failedMeeting{
		{id: "not_a", title: "Alpha"},
		{id: "not_b", title: ""}, // untitled
	}, "download")

	if err == nil || err.Error() != "2 meeting(s) failed to download" {
		t.Fatalf("unexpected error: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"2 meeting(s) failed to download:", "not_a — Alpha", "not_b — (untitled)"} {
		if !strings.Contains(out, want) {
			t.Errorf("log output missing %q; got:\n%s", want, out)
		}
	}
}

func readCSVFile(t *testing.T, path string) [][]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func indexOf(ss []string, want string) int {
	for i, s := range ss {
		if s == want {
			return i
		}
	}
	return -1
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestExportRoundTrip(t *testing.T) {
	note := &granolaNote{
		ID:          "not_abc123",
		Title:       strptr("Round Trip"),
		WebURL:      "https://notes.granola.ai/d/uuid-1",
		SummaryText: "Summary.",
		Attendees:   []granolaUser{{Name: strptr("Alice"), Email: "alice@x.com"}},
		Transcript: []granolaTranscriptSegment{
			{Speaker: granolaSpeaker{Source: "microphone"}, Text: "Hi."},
		},
	}
	raw, err := json.Marshal(note)
	if err != nil {
		t.Fatal(err)
	}

	rec := buildExportRecord(note, raw, "my custom note")
	if rec.ID != "not_abc123" || len(rec.Transcript) != 1 || rec.Transcript[0].Speaker != "me" {
		t.Fatalf("buildExportRecord derived fields wrong: %+v", rec)
	}
	if rec.CustomNotes != "my custom note" {
		t.Errorf("custom notes not stored")
	}

	// Write and read back through a file.
	path := t.TempDir() + "/export.json"
	ef := exportFile{Count: 1, Meetings: []exportRecord{rec}}
	if err := writeJSONFile(path, ef); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadExportFile(path)
	if err != nil {
		t.Fatal(err)
	}
	items := itemsFromExport(loaded)
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(items))
	}

	gotNote, gotRaw, gotCustom, err := items[0].load()
	if err != nil {
		t.Fatal(err)
	}
	if gotNote.ID != "not_abc123" || gotNote.titleOrDefault() != "Round Trip" {
		t.Errorf("reconstructed note wrong: %+v", gotNote)
	}
	if gotCustom != "my custom note" {
		t.Errorf("reconstructed custom notes wrong: %q", gotCustom)
	}
	if len(gotRaw) == 0 {
		t.Errorf("raw response not preserved")
	}
	// The reconstructed note must reproduce the me:/them: transcript.
	if lines := formatTranscript(gotNote.Transcript); len(lines) != 1 || lines[0].Speaker != "me" {
		t.Errorf("transcript not preserved through round trip: %+v", lines)
	}
}
