package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// buildProperties maps a Granola note onto the Notion database columns.
func buildProperties(note *granolaNote) map[string]any {
	props := map[string]any{
		propTitle:     titleProp(note.titleOrDefault()),
		propGranolaID: richTextProp(note.ID),
		propOwner:     richTextProp(note.Owner.display()),
	}
	if t := note.meetingTime(); t != "" {
		props[propDate] = dateProp(formatDate(t))
	}
	if att := note.attendeeList(); len(att) > 0 {
		props[propAttendees] = richTextProp(strings.Join(att, ", "))
	}
	if folders := note.folderNames(); len(folders) > 0 {
		props[propFolders] = multiSelectProp(folders)
	}
	if note.WebURL != "" {
		props[propURL] = urlProp(note.WebURL)
	}
	return props
}

// buildBlocks assembles the full ordered list of page body blocks for a meeting.
// customNotes is the (optional) hand-written notes markdown; fileUploadID references
// the uploaded raw-JSON attachment (empty if the upload failed/was skipped).
func buildBlocks(note *granolaNote, customNotes, fileUploadID string) []any {
	var blocks []any

	// Attendees.
	blocks = append(blocks, headingBlock(2, "Attendees"))
	if att := note.attendeeList(); len(att) > 0 {
		for _, a := range att {
			blocks = append(blocks, textBlocks("bulleted_list_item", []richSeg{{text: a}})...)
		}
	} else {
		blocks = append(blocks, textBlocks("paragraph", []richSeg{{text: "No attendees recorded.", italic: true}})...)
	}

	// Folders.
	if folders := note.folderNames(); len(folders) > 0 {
		blocks = append(blocks, headingBlock(2, "Folders"))
		for _, f := range folders {
			blocks = append(blocks, textBlocks("bulleted_list_item", []richSeg{{text: f}})...)
		}
	}

	// My notes (optional, sourced from the local Granola app).
	if strings.TrimSpace(customNotes) != "" {
		blocks = append(blocks, headingBlock(2, "My Notes"))
		blocks = append(blocks, markdownToBlocks(customNotes)...)
	}

	// Summary (prefer the markdown form; fall back to plain text).
	blocks = append(blocks, headingBlock(2, "Summary"))
	summary := note.SummaryText
	if note.SummaryMarkdown != nil && strings.TrimSpace(*note.SummaryMarkdown) != "" {
		summary = *note.SummaryMarkdown
	}
	if strings.TrimSpace(summary) != "" {
		blocks = append(blocks, markdownToBlocks(summary)...)
	} else {
		blocks = append(blocks, textBlocks("paragraph", []richSeg{{text: "No summary available.", italic: true}})...)
	}

	// Transcript (each line prefixed "me:" / "them:").
	blocks = append(blocks, headingBlock(2, "Transcript"))
	if lines := formatTranscript(note.Transcript); len(lines) > 0 {
		for _, line := range lines {
			segs := []richSeg{{text: line.Speaker + ": ", bold: true}, {text: line.Text}}
			blocks = append(blocks, textBlocks("paragraph", segs)...)
		}
	} else {
		blocks = append(blocks, textBlocks("paragraph", []richSeg{{text: "No transcript available.", italic: true}})...)
	}

	// Raw JSON attachment.
	blocks = append(blocks, headingBlock(2, "Raw Granola JSON"))
	if fileUploadID != "" {
		blocks = append(blocks, fileBlock(fileUploadID, fmt.Sprintf("granola-%s.json — full API response", note.ID)))
	} else {
		blocks = append(blocks, textBlocks("paragraph", []richSeg{{text: "JSON attachment unavailable.", italic: true}})...)
	}

	return blocks
}

type transcriptLine struct {
	Speaker string `json:"speaker"`
	Text    string `json:"text"`
}

// formatTranscript maps speaker sources to "me"/"them" and merges consecutive
// segments from the same speaker into one line.
func formatTranscript(segs []granolaTranscriptSegment) []transcriptLine {
	var lines []transcriptLine
	for _, s := range segs {
		text := strings.TrimSpace(s.Text)
		if text == "" {
			continue
		}
		speaker := "them"
		if s.Speaker.Source == "microphone" {
			speaker = "me"
		}
		if len(lines) > 0 && lines[len(lines)-1].Speaker == speaker {
			lines[len(lines)-1].Text += " " + text
		} else {
			lines = append(lines, transcriptLine{Speaker: speaker, Text: text})
		}
	}
	return lines
}

// chunkBlocks splits blocks into batches that respect Notion's append limits:
// at most 100 blocks per request, and a conservative serialized-size cap.
func chunkBlocks(blocks []any) [][]any {
	const maxCount = 100
	const maxBytes = 400 * 1024
	var out [][]any
	var cur []any
	curBytes := 0
	for _, b := range blocks {
		size := approxJSONSize(b)
		if len(cur) > 0 && (len(cur) >= maxCount || curBytes+size > maxBytes) {
			out = append(out, cur)
			cur = nil
			curBytes = 0
		}
		cur = append(cur, b)
		curBytes += size
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

func approxJSONSize(b any) int {
	data, err := json.Marshal(b)
	if err != nil {
		return 2048
	}
	return len(data)
}

// prettyJSON re-indents raw JSON for the attachment; falls back to the raw bytes.
func prettyJSON(raw []byte) []byte {
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return raw
	}
	return buf.Bytes()
}
