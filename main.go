// Command granola-to-notion migrates meeting notes from Granola into a Notion database.
//
// It uses the Granola public REST API (https://docs.granola.ai) for meetings, summaries
// and transcripts, and the Notion REST API to create one page per meeting. Hand-written
// notes are not exposed by the public Granola API; pass --local-notes to additionally
// pull them from the local Granola desktop app (best-effort).
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
)

type config struct {
	granolaKey       string
	notionToken      string
	parentPageID     string
	databaseID       string
	dbName           string
	since            string
	limit            int
	localNotes       bool
	tokenPath        string
	localAccessToken string
	keychainService  string
	force            bool
	dryRun           bool
	saveDir          string
	fromFile         string
}

func loadConfig() config {
	var c config
	flag.StringVar(&c.granolaKey, "granola-key", os.Getenv("GRANOLA_API_KEY"), "Granola public API key (env GRANOLA_API_KEY)")
	flag.StringVar(&c.notionToken, "notion-token", os.Getenv("NOTION_TOKEN"), "Notion integration token (env NOTION_TOKEN)")
	flag.StringVar(&c.parentPageID, "parent-page", os.Getenv("NOTION_PARENT_PAGE_ID"), "Notion page ID to create the database under (env NOTION_PARENT_PAGE_ID)")
	flag.StringVar(&c.databaseID, "database-id", os.Getenv("NOTION_DATABASE_ID"), "Existing Notion database ID to reuse instead of creating one (env NOTION_DATABASE_ID)")
	flag.StringVar(&c.dbName, "db-name", "Granola Meetings", "Title for the Notion database when creating it")
	flag.StringVar(&c.since, "since", "", "Only migrate notes created after this date/time (e.g. 2026-01-01)")
	flag.IntVar(&c.limit, "limit", 0, "Maximum number of meetings to process (0 = all); useful for testing")
	flag.BoolVar(&c.localNotes, "local-notes", false, "Also pull hand-written notes from the local Granola desktop app (best-effort)")
	flag.StringVar(&c.tokenPath, "granola-token-path", "", "Path to the local Granola supabase.json (implies --local-notes)")
	flag.StringVar(&c.localAccessToken, "granola-access-token", os.Getenv("GRANOLA_ACCESS_TOKEN"), "Local notes: use this Granola access token instead of auto-discovering one (implies --local-notes)")
	flag.StringVar(&c.keychainService, "granola-keychain-service", "", "Local notes: macOS Keychain service for Granola's encrypted store (default \"Granola Safe Storage\")")
	flag.BoolVar(&c.force, "force", false, "Re-migrate meetings that already exist (archives the existing page first)")
	flag.BoolVar(&c.dryRun, "dry-run", false, "Show what would happen without writing to Notion")
	flag.StringVar(&c.saveDir, "save", "", "Save mode: download all Granola notes into this directory (JSON + CSV + Markdown; no Notion needed)")
	flag.StringVar(&c.fromFile, "from-file", "", "Migrate from a previously saved export (the --save directory or its meetings.json) instead of the live Granola API")
	flag.Parse()
	if c.tokenPath != "" || c.localAccessToken != "" {
		c.localNotes = true
	}
	return c
}

func (c config) localTokens() localTokenConfig {
	return localTokenConfig{
		supabasePath:    c.tokenPath,
		accessToken:     c.localAccessToken,
		keychainService: c.keychainService,
	}
}

func validate(c config) error {
	if c.saveDir != "" && c.fromFile != "" {
		return fmt.Errorf("--save and --from-file cannot be combined")
	}

	// Save mode talks only to Granola.
	if c.saveDir != "" {
		if c.granolaKey == "" {
			return fmt.Errorf("Granola API key required for --save (--granola-key or GRANOLA_API_KEY)")
		}
		return nil
	}

	// Both migration paths need Notion and a target database.
	if c.notionToken == "" {
		return fmt.Errorf("Notion token required (--notion-token or NOTION_TOKEN)")
	}
	if c.databaseID == "" && c.parentPageID == "" {
		return fmt.Errorf("provide --database-id to reuse a database, or --parent-page to create one")
	}

	// Live migration also needs Granola; --from-file reads everything from the file.
	if c.fromFile == "" && c.granolaKey == "" {
		return fmt.Errorf("Granola API key required (--granola-key or GRANOLA_API_KEY)")
	}
	return nil
}

func main() {
	log.SetFlags(log.Ltime)
	c := loadConfig()
	if err := validate(c); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n\n", err)
		flag.Usage()
		os.Exit(2)
	}
	if err := run(c); err != nil {
		log.Fatalf("error: %v", err)
	}
}

func run(c config) error {
	// Save mode: download from Granola to a directory and stop (no Notion involved).
	if c.saveDir != "" {
		return runSave(c)
	}

	n := newNotionClient(c.notionToken)

	// Resolve (or create) the target data source.
	dataSourceID, err := resolveDataSource(n, c)
	if err != nil {
		return err
	}

	// Build the list of meetings to migrate, either from a saved file or live Granola.
	items, err := collectItems(c)
	if err != nil {
		return err
	}

	return migrateItems(n, dataSourceID, items, c)
}

// migrateItem is one meeting to migrate. load() fetches the full note, raw response,
// and custom notes on demand (so already-migrated meetings are never fetched).
type migrateItem struct {
	granolaID string
	title     string
	load      func() (note *granolaNote, raw []byte, custom string, err error)
}

// collectItems assembles the meetings to migrate from the configured source.
func collectItems(c config) ([]migrateItem, error) {
	if c.fromFile != "" {
		ef, err := loadExportFile(c.fromFile)
		if err != nil {
			return nil, err
		}
		log.Printf("Loaded %d meeting(s) from %s (exported %s)", len(ef.Meetings), c.fromFile, ef.ExportedAt)
		return itemsFromExport(ef), nil
	}

	g := newGranolaClient(c.granolaKey)

	// Optional: load hand-written notes from the local Granola desktop app.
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
		return nil, fmt.Errorf("list notes: %w", err)
	}
	log.Printf("Found %d note(s) in Granola", len(summaries))

	return itemsFromLive(g, summaries, localNotes), nil
}

// itemsFromLive turns note summaries into items that fetch their content from Granola.
func itemsFromLive(g *granolaClient, summaries []granolaNoteSummary, localNotes map[string]string) []migrateItem {
	items := make([]migrateItem, 0, len(summaries))
	for _, s := range summaries {
		items = append(items, migrateItem{
			granolaID: s.ID,
			title:     summaryTitle(s),
			load: func() (*granolaNote, []byte, string, error) {
				note, raw, err := g.getNote(s.ID)
				if err != nil {
					return nil, nil, "", err
				}
				custom := ""
				if uuid := note.granolaDocUUID(); uuid != "" {
					custom = localNotes[uuid]
				}
				return note, raw, custom, nil
			},
		})
	}
	return items
}

// failedMeeting records a meeting that couldn't be processed, for the end-of-run report.
type failedMeeting struct {
	id    string
	title string
}

// reportFailures logs the failed meetings (id + title) and returns a summary error.
func reportFailures(failures []failedMeeting, action string) error {
	log.Printf("%d meeting(s) failed to %s:", len(failures), action)
	for _, f := range failures {
		title := f.title
		if title == "" {
			title = "(untitled)"
		}
		log.Printf("  - %s — %s", f.id, title)
	}
	return fmt.Errorf("%d meeting(s) failed to %s", len(failures), action)
}

// migrateItems runs deduplication and migration over the items, shared by the live and
// from-file paths.
func migrateItems(n *notionClient, dataSourceID string, items []migrateItem, c config) error {
	created, skipped := 0, 0
	var failures []failedMeeting
	for i, it := range items {
		if c.limit > 0 && i >= c.limit {
			log.Printf("Reached --limit=%d; stopping", c.limit)
			break
		}
		tag := fmt.Sprintf("[%d/%d]", i+1, len(items))

		// Deduplicate by Granola note ID.
		if dataSourceID != "" {
			existing, err := n.findPageByGranolaID(dataSourceID, it.granolaID)
			if err != nil {
				log.Printf("%s dedup query failed for %s: %v", tag, it.granolaID, err)
				failures = append(failures, failedMeeting{it.granolaID, it.title})
				continue
			}
			if existing != "" {
				if !c.force {
					log.Printf("%s skip (already migrated): %s — %s", tag, it.granolaID, it.title)
					skipped++
					continue
				}
				if c.dryRun {
					log.Printf("%s [dry-run] would re-create (force): %s — %s", tag, it.granolaID, it.title)
					created++
					continue
				}
				if err := n.archivePage(existing); err != nil {
					log.Printf("%s archive of existing page failed: %v", tag, err)
					failures = append(failures, failedMeeting{it.granolaID, it.title})
					continue
				}
			}
		}

		if c.dryRun {
			log.Printf("%s [dry-run] would migrate: %s — %s", tag, it.granolaID, it.title)
			created++
			continue
		}

		note, raw, custom, err := it.load()
		if err != nil {
			log.Printf("%s FAILED to load %s: %v", tag, it.granolaID, err)
			failures = append(failures, failedMeeting{it.granolaID, it.title})
			continue
		}
		if err := migrateLoaded(n, dataSourceID, note, raw, custom); err != nil {
			log.Printf("%s FAILED: %s — %s: %v", tag, it.granolaID, it.title, err)
			failures = append(failures, failedMeeting{it.granolaID, it.title})
			continue
		}
		log.Printf("%s migrated: %s — %s", tag, it.granolaID, it.title)
		created++
	}

	log.Printf("Done. created=%d skipped=%d failed=%d", created, skipped, len(failures))
	if len(failures) > 0 {
		return reportFailures(failures, "migrate")
	}
	return nil
}

// resolveDataSource returns the data source id to write pages into, creating a new
// database when one isn't supplied (unless in dry-run mode).
func resolveDataSource(n *notionClient, c config) (string, error) {
	if c.databaseID != "" {
		ds, err := n.retrieveDatabase(c.databaseID)
		if err != nil {
			return "", fmt.Errorf("resolve existing database %s: %w", c.databaseID, err)
		}
		log.Printf("Using existing database %s (data source %s)", c.databaseID, ds)
		return ds, nil
	}
	if c.dryRun {
		log.Printf("[dry-run] would create database %q under page %s", c.dbName, c.parentPageID)
		return "", nil
	}
	dbID, ds, err := n.createDatabase(c.parentPageID, c.dbName, databaseSchema())
	if err != nil {
		return "", fmt.Errorf("create database: %w", err)
	}
	log.Printf("Created database %q (database_id=%s, data_source_id=%s)", c.dbName, dbID, ds)
	log.Printf("Tip: set NOTION_DATABASE_ID=%s to add future meetings to this same database", dbID)
	return ds, nil
}

// migrateLoaded writes an already-fetched meeting as a Notion page.
func migrateLoaded(n *notionClient, dataSourceID string, note *granolaNote, raw []byte, custom string) error {
	// Upload the full raw JSON response as a file attachment (best-effort).
	fileUploadID := ""
	if id, err := n.uploadFile(fmt.Sprintf("granola-%s.json", note.ID), "application/json", prettyJSON(raw)); err != nil {
		log.Printf("  warning: JSON attachment upload failed: %v", err)
	} else {
		fileUploadID = id
	}

	props := buildProperties(note)
	batches := chunkBlocks(buildBlocks(note, custom, fileUploadID))

	var first []any
	if len(batches) > 0 {
		first = batches[0]
	}
	pageID, err := n.createPage(dataSourceID, props, first)
	if err != nil {
		return fmt.Errorf("create page: %w", err)
	}
	for bi := 1; bi < len(batches); bi++ {
		if err := n.appendChildren(pageID, batches[bi]); err != nil {
			return fmt.Errorf("append blocks (batch %d): %w", bi, err)
		}
	}
	return nil
}

func summaryTitle(s granolaNoteSummary) string {
	if s.Title != nil && *s.Title != "" {
		return *s.Title
	}
	return "(untitled)"
}

// granolaDocUUID extracts the underlying document UUID from a note's web_url
// (https://notes.granola.ai/d/<uuid>), used to match local hand-written notes.
func (n *granolaNote) granolaDocUUID() string {
	if n.WebURL == "" {
		return ""
	}
	trimmed := strings.TrimRight(n.WebURL, "/")
	if idx := strings.LastIndex(trimmed, "/"); idx >= 0 {
		return trimmed[idx+1:]
	}
	return ""
}
