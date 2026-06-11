# granola-to-notion

A Go CLI that migrates your [Granola](https://www.granola.ai/) meeting notes into a
Notion database — one page per meeting.

It uses the **Granola public REST API** (`https://public-api.granola.ai/v1`) for
meetings, summaries and transcripts, and the **Notion REST API**
(`https://api.notion.com/v1`, version `2026-03-11`) to create the database and pages.

## What gets migrated

For every Granola meeting, the script creates a Notion page with:

| Data | Where it lands in Notion |
|------|--------------------------|
| Title | Page title + `Title` property |
| Date | `Date` property (scheduled calendar time, else created time) |
| Granola note ID | `Granola ID` property — **used for deduplication** |
| Attendees (with emails) | `Attendees` property + "Attendees" section (merged with calendar invitees, deduped) |
| Folder names | `Folders` multi-select property + "Folders" section |
| Owner | `Owner` property |
| Granola link | `Granola URL` property |
| AI summary | "Summary" section (markdown rendered to Notion blocks) |
| Full transcript | "Transcript" section, each line prefixed `me:` (your mic) or `them:` (others) |
| Raw API response | "Raw Granola JSON" section — the **full JSON attached as a file** |
| Your hand-written notes | "My Notes" section — **only with `--local-notes`**, see below |

### ⚠️ Hand-written ("custom") notes

The Granola **public** API does not expose your own typed notes — only the
AI-generated summary and the transcript. Pass `--local-notes` to additionally pull
your hand-written notes from the **local Granola desktop app** and call Granola's
internal `get-documents` endpoint. Notes are matched to meetings by the document UUID
in each note's `web_url`. This path is undocumented and best-effort: if anything fails
it logs the reason and the migration continues without custom notes.

How it finds a token (macOS):

1. `--granola-access-token` / `GRANOLA_ACCESS_TOKEN`, if you provide one; else
2. the app's **encrypted** token store (`supabase.json.enc`), decrypted via the macOS
   Keychain (Electron `safeStorage`). This is the current token the running app keeps
   fresh. **The first run shows a one-time Keychain prompt — click "Always Allow"** so
   later runs are non-interactive; else
3. the legacy plaintext `supabase.json`, refreshing it via WorkOS if the token expired.

Notes:
- Encrypted-store decryption is **macOS-only**. On other platforms, sign in is rarely
  needed there anyway — use `--granola-access-token`, or rely on the plaintext fallback.
- If you see `local notes: encrypted store unavailable` or an expired-token message,
  the simplest fix is to open the Granola desktop app (so it refreshes its token) and
  re-run, or pass `--granola-access-token`.

## Prerequisites

1. **Granola API key** — create one in Granola (Business/Enterprise plan). It looks
   like `grn_...`.
2. **Notion integration** — create an internal integration at
   <https://www.notion.so/my-integrations> and copy its token (`ntn_...`).
3. **Share a parent page** with the integration — open the Notion page you want the
   database created under, then **⋯ → Connections → (your integration)**. Copy that
   page's ID (the 32-hex string in its URL).

## Configuration

Configure via flags or environment variables (flags win):

| Env var | Flag | Required | Purpose |
|---------|------|----------|---------|
| `GRANOLA_API_KEY` | `--granola-key` | yes (except `--from-file`) | Granola public API key |
| `NOTION_TOKEN` | `--notion-token` | yes (except `--save`) | Notion integration token |
| `NOTION_PARENT_PAGE_ID` | `--parent-page` | to create a DB | Page the new database is created under |
| `NOTION_DATABASE_ID` | `--database-id` | to reuse a DB | Reuse an existing database instead of creating one |

Other flags: `--db-name` (default `Granola Meetings`), `--since 2026-01-01`,
`--limit N` (test with a few), `--local-notes`, `--granola-token-path PATH`,
`--granola-access-token` (env `GRANOLA_ACCESS_TOKEN`; skips token auto-discovery),
`--granola-keychain-service` (default `Granola Safe Storage`),
`--force` (re-migrate existing, archiving the old page), `--dry-run`.

## Usage

```sh
go build -o granola-to-notion .

export GRANOLA_API_KEY=grn_xxx
export NOTION_TOKEN=ntn_xxx
export NOTION_PARENT_PAGE_ID=xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx

# Preview without writing anything:
./granola-to-notion --dry-run --parent-page "$NOTION_PARENT_PAGE_ID"

# First run: creates the database and migrates everything.
./granola-to-notion

# Also capture your hand-written notes from the local desktop app:
./granola-to-notion --local-notes
```

On the first run the tool prints the new `database_id`. Set
`NOTION_DATABASE_ID=<that id>` on subsequent runs to keep adding meetings to the same
database.

## Offline save / restore (when Notion is unavailable)

You can download everything from Granola into a single JSON file now, and push it to
Notion later. Save mode needs only the Granola key — no Notion token.

```sh
# 1. Download all meetings into a directory (add --local-notes for hand-written notes):
./granola-to-notion --save granola-backup --local-notes

# 2a. Later, migrate via the API (no Granola key needed; reads everything from the dir):
./granola-to-notion --from-file granola-backup

# 2b. ...or import manually into Notion (see "Manual import" below).
```

The value of `--save` is a **directory**. The tool creates it and writes everything inside:

```
granola-backup/
  meetings.json    full backup (extracted fields + raw API response + notes); feeds --from-file
  meetings.csv     metadata + note content, one row per meeting (see below)
  meetings-2.csv   only if the CSV would exceed 50 MB — see "split" below
  meetings/        one Markdown file per meeting (full page body)
    <Meeting title>.md
```

`--from-file` accepts either the directory (it reads `meetings.json` inside) or the
JSON file path directly.

The CSV carries the metadata columns (Title, Date, Attendees, Folders, Owner, Granola
ID, Granola URL) plus the note content — `Summary`, `My Notes`, and the full
`Transcript` — one row per meeting. The raw Granola JSON is **not** in the CSV; it's in
`meetings.json` and in each Markdown page.

Full transcripts can still make rows large, so the CSV is **split into ~50 MB parts**
when needed: `meetings.csv`, `meetings-2.csv`, `meetings-3.csv`, … Each part repeats the
header row, so each is independently importable into Notion.

### Manual import into Notion

Two reliable, documented paths (see [Notion: Import data](https://www.notion.com/help/import-data-into-notion)):

- **The full table** — In Notion, **Import → CSV**, choose `meetings.csv`. You get a
  database where every meeting is a row with all of its content in columns. The first
  column is the title. After import you can switch the `Date` column to a Date property
  and `Attendees`/`Folders` to Multi-select (Notion splits comma-separated values into
  options). If the export was split (`meetings-2.csv`, …), import the first part to
  create the database, then use Notion's **Merge with CSV** on that database for each
  remaining part.
- **Pages with rendered bodies** — **Import → Markdown**, and select the `.md` files in
  the `meetings/` folder. Each becomes a page with the notes, summary, transcript and
  raw JSON laid out as formatted blocks rather than packed into table cells.

`meetings.csv` and the `meetings/` folder share a base name, mirroring Notion's own
"Markdown & CSV" export. To get the table **and** the rendered page bodies in one
database, zip the two together and import the zip. (Plain CSV import puts everything in
properties; it won't render page bodies — a Notion limitation.)

> Note: very long values (a big transcript in a CSV cell, or the raw-JSON code block in
> a Markdown page) may be truncated by Notion's importer. The authoritative, untruncated
> copy is always `meetings.json`.

The saved JSON file contains, per meeting: the extracted fields ("what gets migrated"
above — title, date, attendees, folders, owner, summary, and the `me:`/`them:`
transcript), your hand-written notes (if `--local-notes` was used), and the **full raw
Granola API response** under `raw`. Shape:

```json
{
  "exported_at": "2026-06-11T09:00:00Z",
  "source": "granola-public-api",
  "includes_local_notes": true,
  "count": 42,
  "meetings": [
    {
      "id": "not_…", "title": "…", "date": "…", "web_url": "…", "owner": "…",
      "attendees": ["Name <email>", "…"],
      "folders": ["…"],
      "summary_text": "…", "summary_markdown": "…",
      "transcript": [{"speaker": "me", "text": "…"}, {"speaker": "them", "text": "…"}],
      "custom_notes": "…",
      "raw": { /* full Granola API response */ }
    }
  ]
}
```

`--from-file` rebuilds each meeting from its `raw` response, so the resulting Notion
pages are identical to a live run (same dedup, same JSON attachment). It's safe to
re-run; already-migrated meetings are skipped.

## Behavior notes

- **Deduplication** — before creating a page the tool queries the database for an
  existing page with the same `Granola ID` and skips it. Safe to re-run. Use
  `--force` to overwrite (the old page is archived first).
- **Idempotency / resume** — because of dedup, an interrupted run can simply be
  re-run; already-migrated meetings are skipped.
- **Rate limits** — both clients throttle requests and retry on `429`/`5xx` with
  exponential backoff (honoring `Retry-After`).
- **Note-download retries** — if downloading a meeting keeps returning a `5xx` (or a
  transport error) after those quick retries, the fetch is retried at a slower fixed
  cadence (5 s, up to 5 times) so a transient server outage doesn't drop the meeting.
  `4xx` responses are not retried.
- **Large content** — transcripts and summaries are chunked to respect Notion's
  2000-character-per-text and 100-blocks-per-request limits.
- **Attachment size** — single-part uploads are limited to 20 MB; a meeting whose raw
  JSON exceeds that logs a warning and the page is created without the attachment.

## Development

```sh
go test ./...   # unit tests for the conversion logic
go vet ./...
```

## Source layout

| File | Responsibility |
|------|----------------|
| `main.go` | CLI flags, config, orchestration |
| `granola.go` | Granola public API client + types |
| `granolalocal.go` | Optional local-app notes (token discovery, ProseMirror→Markdown) |
| `notion.go` | Notion API client (database, pages, blocks, file upload) |
| `blocks.go` | Notion block/property builders + rune-safe chunking |
| `markdown.go` | Markdown → Notion blocks converter |
| `content.go` | Per-meeting property/body assembly + transcript formatting |
| `export.go` | Offline `--save` / `--from-file` JSON export format |
| `notionimport.go` | CSV + Markdown generation for manual Notion import |
| `httpclient.go` | Shared rate-limited HTTP client with retries |
