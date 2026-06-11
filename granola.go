package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"
)

// Granola public REST API client.
// Docs: https://docs.granola.ai/introduction  (base: https://public-api.granola.ai/v1)

const granolaBaseURL = "https://public-api.granola.ai/v1"

// Note-download retry policy: in addition to the HTTP client's quick backoff retries,
// a note that keeps returning a 5xx (or a transport error) is retried at this slower,
// fixed cadence so a transient server outage doesn't drop the note from the migration.
// Declared as vars so tests can shorten them.
var (
	granolaNoteRetryAttempts = 5
	granolaNoteRetryDelay    = 5 * time.Second
)

type granolaClient struct {
	apiKey  string
	baseURL string
	http    *rateLimitedClient
}

func newGranolaClient(apiKey string) *granolaClient {
	// Sustained limit is 5 req/s; we stay comfortably under it.
	return &granolaClient{apiKey: apiKey, baseURL: granolaBaseURL, http: newRateLimitedClient(300 * time.Millisecond)}
}

func (g *granolaClient) headers() map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + g.apiKey,
		"Accept":        "application/json",
	}
}

// ---- API response types -------------------------------------------------

type granolaUser struct {
	Name  *string `json:"name"`
	Email string  `json:"email"`
}

type granolaFolder struct {
	ID             string  `json:"id"`
	Object         string  `json:"object"`
	Name           string  `json:"name"`
	ParentFolderID *string `json:"parent_folder_id"`
}

type granolaInvitee struct {
	Email string `json:"email"`
}

type granolaCalendarEvent struct {
	EventTitle         string           `json:"event_title"`
	Organiser          string           `json:"organiser"`
	CalendarEventID    string           `json:"calendar_event_id"`
	ScheduledStartTime string           `json:"scheduled_start_time"`
	ScheduledEndTime   string           `json:"scheduled_end_time"`
	Invitees           []granolaInvitee `json:"invitees"`
}

type granolaSpeaker struct {
	Source           string `json:"source"` // "microphone" (me) or "speaker" (them)
	DiarizationLabel string `json:"diarization_label,omitempty"`
}

type granolaTranscriptSegment struct {
	Speaker   granolaSpeaker `json:"speaker"`
	Text      string         `json:"text"`
	StartTime string         `json:"start_time"`
	EndTime   string         `json:"end_time"`
}

// granolaNote is the full note object returned by GET /v1/notes/{id}?include=transcript.
type granolaNote struct {
	ID               string                     `json:"id"`
	Object           string                     `json:"object"`
	Title            *string                    `json:"title"`
	Owner            granolaUser                `json:"owner"`
	CreatedAt        string                     `json:"created_at"`
	UpdatedAt        string                     `json:"updated_at"`
	WebURL           string                     `json:"web_url"`
	CalendarEvent    *granolaCalendarEvent      `json:"calendar_event"`
	Attendees        []granolaUser              `json:"attendees"`
	FolderMembership []granolaFolder            `json:"folder_membership"`
	SummaryText      string                     `json:"summary_text"`
	SummaryMarkdown  *string                    `json:"summary_markdown"`
	Transcript       []granolaTranscriptSegment `json:"transcript"`
}

type granolaNoteSummary struct {
	ID        string      `json:"id"`
	Object    string      `json:"object"`
	Title     *string     `json:"title"`
	Owner     granolaUser `json:"owner"`
	CreatedAt string      `json:"created_at"`
	UpdatedAt string      `json:"updated_at"`
}

type granolaListNotesResponse struct {
	Notes   []granolaNoteSummary `json:"notes"`
	HasMore bool                 `json:"hasMore"`
	Cursor  string               `json:"cursor"`
}

// ---- API calls ----------------------------------------------------------

// listAllNotes pages through GET /v1/notes and returns every note summary.
// createdAfter, when non-empty, is passed as the created_after filter.
func (g *granolaClient) listAllNotes(createdAfter string) ([]granolaNoteSummary, error) {
	var all []granolaNoteSummary
	cursor := ""
	for {
		q := url.Values{}
		q.Set("page_size", "30") // max allowed
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		if createdAfter != "" {
			q.Set("created_after", createdAfter)
		}
		endpoint := fmt.Sprintf("%s/notes?%s", g.baseURL, q.Encode())

		body, status, err := g.http.doJSON("GET", endpoint, g.headers(), nil)
		if err != nil {
			return nil, err
		}
		if status != 200 {
			return nil, fmt.Errorf("list notes: HTTP %d: %s", status, truncate(string(body), 400))
		}

		var page granolaListNotesResponse
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("list notes: decode: %w", err)
		}
		all = append(all, page.Notes...)
		if !page.HasMore || page.Cursor == "" {
			break
		}
		cursor = page.Cursor
	}
	return all, nil
}

// getNote fetches the full note including transcript. It returns both the decoded
// struct and the raw response bytes (used verbatim for the JSON attachment).
//
// Server errors (5xx) and transport errors are retried a few times at a fixed delay
// (granolaNoteRetryDelay) so a transient outage doesn't drop the note. Client errors
// (4xx) are not retried.
func (g *granolaClient) getNote(id string) (*granolaNote, []byte, error) {
	endpoint := fmt.Sprintf("%s/notes/%s?include=transcript", g.baseURL, url.PathEscape(id))
	var lastErr error
	for attempt := 0; attempt <= granolaNoteRetryAttempts; attempt++ {
		if attempt > 0 {
			log.Printf("get note %s: %v; retrying in %s (attempt %d/%d)", id, lastErr, granolaNoteRetryDelay, attempt, granolaNoteRetryAttempts)
			time.Sleep(granolaNoteRetryDelay)
		}

		body, status, err := g.http.doJSON("GET", endpoint, g.headers(), nil)
		switch {
		case err != nil:
			lastErr = err // transport error: retry
			continue
		case status >= 500:
			lastErr = fmt.Errorf("HTTP %d: %s", status, truncate(strings.TrimSpace(string(body)), 300))
			continue // server error: retry
		case status != 200:
			return nil, nil, fmt.Errorf("get note %s: HTTP %d: %s", id, status, truncate(string(body), 400))
		}

		var note granolaNote
		if err := json.Unmarshal(body, &note); err != nil {
			return nil, nil, fmt.Errorf("get note %s: decode: %w", id, err)
		}
		return &note, body, nil
	}
	return nil, nil, fmt.Errorf("get note %s: failed after %d retries: %w", id, granolaNoteRetryAttempts, lastErr)
}

// ---- helpers ------------------------------------------------------------

// meetingTime returns the best timestamp for the meeting: the scheduled calendar
// start time if present, otherwise created_at. The second return is RFC3339 for the
// Notion date property.
func (n *granolaNote) meetingTime() string {
	if n.CalendarEvent != nil && n.CalendarEvent.ScheduledStartTime != "" {
		return n.CalendarEvent.ScheduledStartTime
	}
	return n.CreatedAt
}

func (n *granolaNote) titleOrDefault() string {
	if n.Title != nil && *n.Title != "" {
		return *n.Title
	}
	if n.CalendarEvent != nil && n.CalendarEvent.EventTitle != "" {
		return n.CalendarEvent.EventTitle
	}
	return "Untitled Granola meeting"
}

// attendeeList merges note attendees with calendar invitees, deduped by email,
// and returns "Name <email>" (or just the email/name when one is missing).
func (n *granolaNote) attendeeList() []string {
	seen := map[string]bool{}
	var out []string
	add := func(name, email string) {
		key := email
		if key == "" {
			key = name
		}
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		switch {
		case name != "" && email != "":
			out = append(out, fmt.Sprintf("%s <%s>", name, email))
		case email != "":
			out = append(out, email)
		default:
			out = append(out, name)
		}
	}
	for _, a := range n.Attendees {
		name := ""
		if a.Name != nil {
			name = *a.Name
		}
		add(name, a.Email)
	}
	if n.CalendarEvent != nil {
		for _, inv := range n.CalendarEvent.Invitees {
			add("", inv.Email)
		}
	}
	return out
}

func (n *granolaNote) folderNames() []string {
	var out []string
	for _, f := range n.FolderMembership {
		if f.Name != "" {
			out = append(out, f.Name)
		}
	}
	return out
}

func (u granolaUser) display() string {
	name := ""
	if u.Name != nil {
		name = *u.Name
	}
	switch {
	case name != "" && u.Email != "":
		return fmt.Sprintf("%s <%s>", name, u.Email)
	case u.Email != "":
		return u.Email
	default:
		return name
	}
}
