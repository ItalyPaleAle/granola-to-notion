package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

// File names written inside the --save output directory. The CSV and the Markdown
// folder share a base name ("meetings") to mirror Notion's "Markdown & CSV" export.
const (
	exportJSONName  = "meetings.json"
	exportCSVName   = "meetings.csv"
	exportMDDirName = "meetings"
)

// Offline export format. `--save` downloads everything from Granola into one JSON file
// so the data can be migrated to Notion later (via `--from-file`) when Notion is
// available. Each record carries both the human-friendly extracted fields and the full
// raw Granola API response, plus optional hand-written notes.

type exportFile struct {
	ExportedAt         string         `json:"exported_at"`
	Source             string         `json:"source"`
	GranolaAPIBase     string         `json:"granola_api_base"`
	IncludesLocalNotes bool           `json:"includes_local_notes"`
	Count              int            `json:"count"`
	Meetings           []exportRecord `json:"meetings"`
}

type exportRecord struct {
	ID              string           `json:"id"`
	Title           string           `json:"title"`
	Date            string           `json:"date"`
	WebURL          string           `json:"web_url"`
	Owner           string           `json:"owner"`
	Attendees       []string         `json:"attendees"`
	Folders         []string         `json:"folders"`
	SummaryText     string           `json:"summary_text"`
	SummaryMarkdown string           `json:"summary_markdown,omitempty"`
	Transcript      []transcriptLine `json:"transcript"`
	CustomNotes     string           `json:"custom_notes,omitempty"`
	// Raw is the full, verbatim Granola API response for the note.
	Raw json.RawMessage `json:"raw"`
}

// buildExportRecord derives the export fields from a note plus its raw response and
// (optional) hand-written notes.
func buildExportRecord(note *granolaNote, raw []byte, custom string) exportRecord {
	summaryMd := ""
	if note.SummaryMarkdown != nil {
		summaryMd = *note.SummaryMarkdown
	}
	rawCopy := make(json.RawMessage, len(raw))
	copy(rawCopy, raw)
	return exportRecord{
		ID:              note.ID,
		Title:           note.titleOrDefault(),
		Date:            formatDate(note.meetingTime()),
		WebURL:          note.WebURL,
		Owner:           note.Owner.display(),
		Attendees:       note.attendeeList(),
		Folders:         note.folderNames(),
		SummaryText:     note.SummaryText,
		SummaryMarkdown: summaryMd,
		Transcript:      formatTranscript(note.Transcript),
		CustomNotes:     custom,
		Raw:             rawCopy,
	}
}

// runSave downloads all meetings from Granola and writes them to a JSON file. It does
// not touch Notion.
func runSave(c config) error {
	g := newGranolaClient(c.granolaKey)

	localNotes := map[string]string{}
	if c.localNotes {
		log.Println("Loading hand-written notes from the local Granola app…")
		m, err := loadLocalNotes(c.localTokens())
		if err != nil {
			log.Printf("WARNING: local notes unavailable (%v); continuing without custom notes", err)
		} else {
			localNotes = m
			log.Printf("Loaded hand-written notes for %d local documents", len(localNotes))
		}
	}

	log.Println("Listing Granola notes…")
	summaries, err := g.listAllNotes(c.since)
	if err != nil {
		return fmt.Errorf("list notes: %w", err)
	}
	log.Printf("Found %d note(s) in Granola", len(summaries))

	var records []exportRecord
	var failures []failedMeeting
	for i, s := range summaries {
		if c.limit > 0 && i >= c.limit {
			log.Printf("Reached --limit=%d; stopping", c.limit)
			break
		}
		tag := fmt.Sprintf("[%d/%d]", i+1, len(summaries))
		note, raw, err := g.getNote(s.ID)
		if err != nil {
			log.Printf("%s FAILED to fetch %s: %v", tag, s.ID, err)
			failures = append(failures, failedMeeting{s.ID, summaryTitle(s)})
			continue
		}
		custom := ""
		if uuid := note.granolaDocUUID(); uuid != "" {
			custom = localNotes[uuid]
		}
		records = append(records, buildExportRecord(note, raw, custom))
		log.Printf("%s saved: %s — %s", tag, note.ID, note.titleOrDefault())
	}

	ef := exportFile{
		ExportedAt:         time.Now().UTC().Format(time.RFC3339),
		Source:             "granola-public-api",
		GranolaAPIBase:     granolaBaseURL,
		IncludesLocalNotes: c.localNotes,
		Count:              len(records),
		Meetings:           records,
	}
	if err := os.MkdirAll(c.saveDir, 0o755); err != nil {
		return fmt.Errorf("create output directory %s: %w", c.saveDir, err)
	}

	// Full JSON backup.
	jsonPath := filepath.Join(c.saveDir, exportJSONName)
	if err := writeJSONFile(jsonPath, ef); err != nil {
		return fmt.Errorf("write %s: %w", jsonPath, err)
	}
	log.Printf("Wrote %d meeting(s) to %s", len(records), jsonPath)

	// Notion-importable artifacts: a complete CSV and a folder of Markdown page bodies.
	csvPaths, mdDir, err := writeImportFiles(c.saveDir, records)
	if err != nil {
		return fmt.Errorf("write Notion import files: %w", err)
	}
	if len(csvPaths) == 1 {
		log.Printf("Wrote Notion CSV (full export): %s", csvPaths[0])
	} else {
		log.Printf("Wrote Notion CSV (full export) split into %d parts (each ≤ %d MB):", len(csvPaths), maxCSVBytes/(1000*1000))
		for _, p := range csvPaths {
			log.Printf("  - %s", p)
		}
	}
	log.Printf("Wrote %d Markdown page(s) for import: %s%c", len(records), mdDir, os.PathSeparator)

	log.Printf("Tip: migrate via API later with  --from-file %s", c.saveDir)
	log.Printf("Tip: or import manually — see the README for CSV / Markdown import steps")
	if len(failures) > 0 {
		return reportFailures(failures, "download")
	}
	return nil
}

// loadExportFile reads and parses a previously saved export. The path may be the save
// directory (in which case the JSON inside it is used) or the JSON file directly.
func loadExportFile(path string) (*exportFile, error) {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		path = filepath.Join(path, exportJSONName)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var ef exportFile
	if err := json.Unmarshal(data, &ef); err != nil {
		return nil, fmt.Errorf("parse export file %s: %w", path, err)
	}
	return &ef, nil
}

// itemsFromExport turns saved records into migratable items. Each item reconstructs
// its note from the stored raw response, so migration behaves identically to a live run.
func itemsFromExport(ef *exportFile) []migrateItem {
	items := make([]migrateItem, 0, len(ef.Meetings))
	for _, rec := range ef.Meetings {
		items = append(items, migrateItem{
			granolaID: rec.ID,
			title:     rec.Title,
			load: func() (*granolaNote, []byte, string, error) {
				if len(rec.Raw) == 0 {
					return nil, nil, "", fmt.Errorf("record %s has no raw response", rec.ID)
				}
				var note granolaNote
				if err := json.Unmarshal(rec.Raw, &note); err != nil {
					return nil, nil, "", fmt.Errorf("decode raw for %s: %w", rec.ID, err)
				}
				return &note, rec.Raw, rec.CustomNotes, nil
			},
		})
	}
	return items
}

// writeJSONFile marshals v as indented JSON and writes it atomically (temp + rename).
func writeJSONFile(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
