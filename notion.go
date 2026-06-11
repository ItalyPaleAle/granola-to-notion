package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"time"
)

// Notion REST API client.
// Docs: https://developers.notion.com/reference  (base: https://api.notion.com/v1)
// Uses the 2025-09-03+ data-source model: databases contain data sources, and pages
// are created under a data_source_id parent.

const (
	notionBaseURL = "https://api.notion.com/v1"
	notionVersion = "2026-03-11"
)

type notionClient struct {
	token string
	http  *rateLimitedClient
}

func newNotionClient(token string) *notionClient {
	// Notion's documented average limit is ~3 req/s.
	return &notionClient{token: token, http: newRateLimitedClient(350 * time.Millisecond)}
}

func (n *notionClient) headers() map[string]string {
	return map[string]string{
		"Authorization":  "Bearer " + n.token,
		"Notion-Version": notionVersion,
	}
}

// jsonRequest issues a JSON request and decodes the response into out (if non-nil).
// Non-2xx responses become errors with the Notion error body included.
func (n *notionClient) jsonRequest(method, path string, payload any, out any) error {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}
	respBody, status, err := n.http.doJSON(method, notionBaseURL+path, n.headers(), body)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("notion %s %s: HTTP %d: %s", method, path, status, truncate(string(respBody), 600))
	}
	if out != nil {
		if err := json.Unmarshal(respBody, out); err != nil {
			return fmt.Errorf("notion %s %s: decode response: %w", method, path, err)
		}
	}
	return nil
}

// ---- databases & data sources -------------------------------------------

type notionDataSourceRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type notionDatabase struct {
	ID          string                `json:"id"`
	DataSources []notionDataSourceRef `json:"data_sources"`
}

// createDatabase creates a database under parentPageID with the given title and
// property schema, returning the database id and its (single) data source id.
func (n *notionClient) createDatabase(parentPageID, title string, properties map[string]any) (databaseID, dataSourceID string, err error) {
	payload := map[string]any{
		"parent": map[string]any{"type": "page_id", "page_id": parentPageID},
		"title":  []any{map[string]any{"type": "text", "text": map[string]any{"content": title}}},
		"initial_data_source": map[string]any{
			"properties": properties,
		},
	}
	var db notionDatabase
	if err := n.jsonRequest("POST", "/databases", payload, &db); err != nil {
		return "", "", err
	}
	dsID, err := n.dataSourceID(&db)
	if err != nil {
		return "", "", err
	}
	return db.ID, dsID, nil
}

// retrieveDatabase fetches an existing database and returns its first data source id.
func (n *notionClient) retrieveDatabase(databaseID string) (dataSourceID string, err error) {
	var db notionDatabase
	if err := n.jsonRequest("GET", "/databases/"+databaseID, nil, &db); err != nil {
		return "", err
	}
	return n.dataSourceID(&db)
}

func (n *notionClient) dataSourceID(db *notionDatabase) (string, error) {
	if len(db.DataSources) > 0 && db.DataSources[0].ID != "" {
		return db.DataSources[0].ID, nil
	}
	// Fallback: re-fetch the database to obtain the data_sources array.
	var fresh notionDatabase
	if err := n.jsonRequest("GET", "/databases/"+db.ID, nil, &fresh); err != nil {
		return "", err
	}
	if len(fresh.DataSources) == 0 {
		return "", fmt.Errorf("database %s has no data sources", db.ID)
	}
	return fresh.DataSources[0].ID, nil
}

// ---- pages --------------------------------------------------------------

type notionQueryResponse struct {
	Results []struct {
		ID string `json:"id"`
	} `json:"results"`
}

// findPageByGranolaID returns the page id of an existing meeting page with the given
// Granola note id, or "" if none exists. Used for deduplication.
func (n *notionClient) findPageByGranolaID(dataSourceID, granolaID string) (string, error) {
	payload := map[string]any{
		"filter": map[string]any{
			"property":  propGranolaID,
			"rich_text": map[string]any{"equals": granolaID},
		},
		"page_size": 1,
	}
	var resp notionQueryResponse
	if err := n.jsonRequest("POST", "/data_sources/"+dataSourceID+"/query", payload, &resp); err != nil {
		return "", err
	}
	if len(resp.Results) > 0 {
		return resp.Results[0].ID, nil
	}
	return "", nil
}

type notionPage struct {
	ID string `json:"id"`
}

// createPage creates a page in the data source with the given properties and up to
// 100 initial child blocks.
func (n *notionClient) createPage(dataSourceID string, properties map[string]any, children []any) (string, error) {
	payload := map[string]any{
		"parent":     map[string]any{"type": "data_source_id", "data_source_id": dataSourceID},
		"properties": properties,
	}
	if len(children) > 0 {
		payload["children"] = children
	}
	var page notionPage
	if err := n.jsonRequest("POST", "/pages", payload, &page); err != nil {
		return "", err
	}
	return page.ID, nil
}

// appendChildren appends child blocks (must be <= 100) to a block or page.
func (n *notionClient) appendChildren(blockID string, children []any) error {
	payload := map[string]any{"children": children}
	return n.jsonRequest("PATCH", "/blocks/"+blockID+"/children", payload, nil)
}

// archivePage moves a page to the trash (used by --force before re-creating).
func (n *notionClient) archivePage(pageID string) error {
	return n.jsonRequest("PATCH", "/pages/"+pageID, map[string]any{"archived": true}, nil)
}

// ---- file uploads -------------------------------------------------------

type notionFileUpload struct {
	ID        string `json:"id"`
	UploadURL string `json:"upload_url"`
	Status    string `json:"status"`
}

// uploadFile performs the full direct-upload flow (create -> send) and returns the
// file upload id, which can then be referenced by a file block.
// Single-part direct uploads are limited to 20MB.
func (n *notionClient) uploadFile(filename, contentType string, data []byte) (string, error) {
	const maxSinglePart = 20 * 1024 * 1024
	if len(data) > maxSinglePart {
		return "", fmt.Errorf("file %s is %d bytes, exceeds 20MB single-part upload limit", filename, len(data))
	}

	// Step 1: create the file upload object.
	create := map[string]any{
		"mode":         "single_part",
		"filename":     filename,
		"content_type": contentType,
	}
	var fu notionFileUpload
	if err := n.jsonRequest("POST", "/file_uploads", create, &fu); err != nil {
		return "", fmt.Errorf("create file upload: %w", err)
	}
	if fu.ID == "" {
		return "", fmt.Errorf("create file upload: empty id in response")
	}
	sendURL := fu.UploadURL
	if sendURL == "" {
		sendURL = notionBaseURL + "/file_uploads/" + fu.ID + "/send"
	}

	// Step 2: send the bytes as multipart/form-data with a "file" field.
	multipartBody, boundary, err := buildMultipart("file", filename, contentType, data)
	if err != nil {
		return "", err
	}
	respBody, status, err := n.http.do(func() (*http.Request, error) {
		req, err := http.NewRequest("POST", sendURL, bytes.NewReader(multipartBody))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+n.token)
		req.Header.Set("Notion-Version", notionVersion)
		req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
		return req, nil
	})
	if err != nil {
		return "", fmt.Errorf("send file upload: %w", err)
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("send file upload: HTTP %d: %s", status, truncate(string(respBody), 400))
	}
	return fu.ID, nil
}

// buildMultipart constructs a multipart/form-data body with a single file field,
// returning the body bytes and the boundary string.
func buildMultipart(field, filename, contentType string, data []byte) ([]byte, string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)

	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, field, filename))
	h.Set("Content-Type", contentType)
	part, err := w.CreatePart(h)
	if err != nil {
		return nil, "", err
	}
	if _, err := part.Write(data); err != nil {
		return nil, "", err
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), w.Boundary(), nil
}
