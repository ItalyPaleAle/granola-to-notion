package main

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// maxCSVBytes caps the size of a single CSV part. Larger exports are split across
// meetings.csv, meetings-2.csv, … Declared as a var so tests can shrink it.
var maxCSVBytes int64 = 50 * 1000 * 1000 // 50 MB

// Notion-importable artifacts produced alongside the JSON save file:
//   - a CSV (the database table; first column is the title) — import via Notion's CSV import
//   - a folder of one Markdown file per meeting (full page bodies) — import via Markdown import
//
// The CSV and folder share a base name, mirroring Notion's own "Markdown & CSV" export, so
// zipping the pair lets Notion reconstruct the database with page bodies in one import.
// See https://www.notion.com/help/import-data-into-notion

// csvHeader: the first column becomes the page title on import. The CSV includes the
// note content (summary, notes, transcript) alongside the metadata columns. The raw
// Granola JSON is intentionally excluded from the CSV (it lives in meetings.json and in
// each Markdown page).
var csvHeader = []string{
	"Title", "Date", "Attendees", "Folders", "Owner", "Granola ID", "Granola URL",
	"Summary", "My Notes", "Transcript",
}

// writeImportFiles writes the CSV (split into parts if it would exceed maxCSVBytes) and
// the Markdown folder inside dir. The first CSV part and the folder share a base name
// (mirroring Notion's "Markdown & CSV" export) so zipping the pair lets Notion
// reconstruct a database with page bodies.
func writeImportFiles(dir string, records []exportRecord) (csvPaths []string, mdDir string, err error) {
	mdDir = filepath.Join(dir, exportMDDirName)

	csvPaths, err = writeCSV(filepath.Join(dir, exportCSVName), records)
	if err != nil {
		return nil, "", err
	}
	if err := writeMarkdownFiles(mdDir, records); err != nil {
		return nil, "", err
	}
	return csvPaths, mdDir, nil
}

// writeCSV writes records to one or more CSV parts, each no larger than maxCSVBytes
// (every part repeats the header row). It returns the paths written: basePath, then
// basePath with "-2", "-3", … suffixes. A single row larger than the cap can't be split
// and is written as an oversized part with a warning.
func writeCSV(basePath string, records []exportRecord) ([]string, error) {
	header, err := encodeCSVRow(csvHeader)
	if err != nil {
		return nil, err
	}

	var paths []string
	var f *os.File
	var size int64
	part := 0

	openNext := func() error {
		if f != nil {
			if err := f.Close(); err != nil {
				return err
			}
		}
		part++
		p := csvPartPath(basePath, part)
		nf, err := os.Create(p)
		if err != nil {
			return err
		}
		if _, err := nf.Write(header); err != nil {
			nf.Close()
			return err
		}
		f, size = nf, int64(len(header))
		paths = append(paths, p)
		return nil
	}

	if err := openNext(); err != nil {
		return nil, err
	}

	for _, r := range records {
		row, err := encodeCSVRow(csvRow(r))
		if err != nil {
			f.Close()
			return nil, err
		}
		if int64(len(header)+len(row)) > maxCSVBytes {
			log.Printf("warning: meeting %s is %d bytes on its own, exceeding the %d-byte CSV part limit; writing it as an oversized part", r.ID, len(row), maxCSVBytes)
		}
		// Roll to a new part if this row won't fit and the current part already has data.
		if size > int64(len(header)) && size+int64(len(row)) > maxCSVBytes {
			if err := openNext(); err != nil {
				return nil, err
			}
		}
		if _, err := f.Write(row); err != nil {
			f.Close()
			return nil, err
		}
		size += int64(len(row))
	}
	if f != nil {
		if err := f.Close(); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

func csvRow(r exportRecord) []string {
	summary := r.SummaryText
	if strings.TrimSpace(r.SummaryMarkdown) != "" {
		summary = r.SummaryMarkdown
	}
	return []string{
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
	}
}

// encodeCSVRow encodes a single record as CSV (including the trailing newline) so its
// exact on-disk size is known before writing.
func encodeCSVRow(row []string) ([]byte, error) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	if err := w.Write(row); err != nil {
		return nil, err
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// csvPartPath returns basePath for part 1 and a "-N"-suffixed name for later parts
// (e.g. meetings.csv, meetings-2.csv).
func csvPartPath(basePath string, part int) string {
	if part <= 1 {
		return basePath
	}
	ext := filepath.Ext(basePath)
	return fmt.Sprintf("%s-%d%s", strings.TrimSuffix(basePath, ext), part, ext)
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
