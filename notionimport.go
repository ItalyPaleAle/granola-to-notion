package main

import (
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Notion-importable artifacts produced alongside the JSON save file:
//   - a CSV (the database table; first column is the title) — import via Notion's CSV import
//   - a folder of one Markdown file per meeting (full page bodies) — import via Markdown import
//
// The CSV and folder share a base name, mirroring Notion's own "Markdown & CSV" export, so
// zipping the pair lets Notion reconstruct the database with page bodies in one import.
// See https://www.notion.com/help/import-data-into-notion

// csvHeader: the first column becomes the page title on import. The CSV is a complete
// export — it includes the full note content (summary, notes, transcript) and the raw
// Granola JSON, not just the metadata columns.
var csvHeader = []string{
	"Title", "Date", "Attendees", "Folders", "Owner", "Granola ID", "Granola URL",
	"Summary", "My Notes", "Transcript", "Raw JSON",
}

// writeImportFiles writes the CSV and the Markdown folder inside dir, returning their
// paths. The CSV and the folder share a base name (mirroring Notion's "Markdown & CSV"
// export) so zipping the pair lets Notion reconstruct a database with page bodies.
func writeImportFiles(dir string, records []exportRecord) (csvPath, mdDir string, err error) {
	csvPath = filepath.Join(dir, exportCSVName)
	mdDir = filepath.Join(dir, exportMDDirName)

	if err := writeCSV(csvPath, records); err != nil {
		return "", "", err
	}
	if err := writeMarkdownFiles(mdDir, records); err != nil {
		return "", "", err
	}
	return csvPath, mdDir, nil
}

func writeCSV(path string, records []exportRecord) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()

	w := csv.NewWriter(f)
	if err := w.Write(csvHeader); err != nil {
		return err
	}
	for _, r := range records {
		summary := r.SummaryText
		if strings.TrimSpace(r.SummaryMarkdown) != "" {
			summary = r.SummaryMarkdown
		}
		row := []string{
			r.Title,
			formatDate(r.Date),
			strings.Join(r.Attendees, ", "),
			strings.Join(r.Folders, ", "),
			r.Owner,
			r.ID,
			r.WebURL,
			summary,
			r.CustomNotes,
			transcriptText(r.Transcript),
			string(r.Raw),
		}
		if err := w.Write(row); err != nil {
			return err
		}
	}
	w.Flush()
	return w.Error()
}

// transcriptText renders transcript lines as "me: …" / "them: …", one per line.
func transcriptText(lines []transcriptLine) string {
	var b strings.Builder
	for i, l := range lines {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%s: %s", l.Speaker, l.Text)
	}
	return b.String()
}

func writeMarkdownFiles(dir string, records []exportRecord) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	used := map[string]bool{}
	for _, r := range records {
		name := uniqueFilename(used, sanitizeFilename(r.Title))
		path := filepath.Join(dir, name+".md")
		if err := os.WriteFile(path, []byte(meetingMarkdown(r)), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// meetingMarkdown renders one meeting as a Markdown page body.
func meetingMarkdown(r exportRecord) string {
	var b strings.Builder

	title := r.Title
	if title == "" {
		title = "Untitled Granola meeting"
	}
	fmt.Fprintf(&b, "# %s\n\n", title)

	// Metadata.
	if r.Date != "" {
		fmt.Fprintf(&b, "- **Date:** %s\n", formatDate(r.Date))
	}
	if len(r.Attendees) > 0 {
		fmt.Fprintf(&b, "- **Attendees:** %s\n", strings.Join(r.Attendees, ", "))
	}
	if len(r.Folders) > 0 {
		fmt.Fprintf(&b, "- **Folders:** %s\n", strings.Join(r.Folders, ", "))
	}
	if r.Owner != "" {
		fmt.Fprintf(&b, "- **Owner:** %s\n", r.Owner)
	}
	if r.ID != "" {
		fmt.Fprintf(&b, "- **Granola ID:** %s\n", r.ID)
	}
	if r.WebURL != "" {
		fmt.Fprintf(&b, "- **Granola URL:** %s\n", r.WebURL)
	}
	b.WriteString("\n")

	// Hand-written notes.
	if strings.TrimSpace(r.CustomNotes) != "" {
		b.WriteString("## My Notes\n\n")
		b.WriteString(strings.TrimSpace(r.CustomNotes))
		b.WriteString("\n\n")
	}

	// Summary.
	b.WriteString("## Summary\n\n")
	summary := r.SummaryText
	if strings.TrimSpace(r.SummaryMarkdown) != "" {
		summary = r.SummaryMarkdown
	}
	if strings.TrimSpace(summary) != "" {
		b.WriteString(strings.TrimSpace(summary))
	} else {
		b.WriteString("_No summary available._")
	}
	b.WriteString("\n\n")

	// Transcript.
	b.WriteString("## Transcript\n\n")
	if len(r.Transcript) > 0 {
		for _, line := range r.Transcript {
			fmt.Fprintf(&b, "**%s:** %s\n\n", line.Speaker, line.Text)
		}
	} else {
		b.WriteString("_No transcript available._\n\n")
	}

	// Full raw Granola API response.
	b.WriteString("## Raw Granola JSON\n\n")
	if len(r.Raw) > 0 {
		b.WriteString("```json\n")
		b.Write(prettyJSON(r.Raw))
		b.WriteString("\n```\n")
	} else {
		b.WriteString("_Not available._\n")
	}

	return b.String()
}

// formatDate converts an ISO timestamp to a YYYY-MM-DD date string. Notion's CSV
// importer accepts this format; full timestamps are preserved in the raw response.
func formatDate(s string) string {
	if s == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Format("2006-01-02")
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.Format("2006-01-02")
	}
	return s
}

// sanitizeFilename makes a title safe as a filename across platforms.
func sanitizeFilename(name string) string {
	name = strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|', '\n', '\r', '\t':
			return '-'
		}
		return r
	}, name)
	name = strings.Trim(name, ". ")
	if name == "" {
		name = "Untitled"
	}
	return truncateRunes(name, 100)
}

// uniqueFilename appends " (n)" until the (case-insensitive) name is unused.
func uniqueFilename(used map[string]bool, base string) string {
	name := base
	for i := 2; used[strings.ToLower(name)]; i++ {
		name = fmt.Sprintf("%s (%d)", base, i)
	}
	used[strings.ToLower(name)] = true
	return name
}
