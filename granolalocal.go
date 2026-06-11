package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Optional, best-effort retrieval of the user's hand-written notes from the local
// Granola desktop app. The public REST API does not expose these notes, so this path
// reads the desktop app's auth token and calls Granola's internal endpoint.
//
// Modern Granola stores its tokens in an encrypted store (supabase.json.enc) protected
// by Electron safeStorage (the macOS Keychain). We decrypt that to obtain the *current*
// access token — the running app keeps it fresh, so this avoids token expiry. Fallbacks:
// the plaintext supabase.json (older versions) with a WorkOS refresh if expired, and a
// manual --granola-access-token override. All failures are non-fatal and logged.

const (
	granolaInternalURL    = "https://api.granola.ai"
	granolaClientVersion  = "7.319.1"
	defaultKeychainSvc    = "Granola Safe Storage"
	safeStorageSalt       = "saltysalt"
	safeStorageIterations = 1003
	safeStorageKeyLen     = 16
)

type localTokenConfig struct {
	supabasePath    string // path to supabase.json; its directory also holds .enc + storage.dek
	accessToken     string // manual override (skips discovery)
	keychainService string // macOS Keychain service name for safeStorage
}

func (c localTokenConfig) dir() string { return filepath.Dir(c.supabasePath) }
func (c localTokenConfig) svc() string {
	if c.keychainService != "" {
		return c.keychainService
	}
	return defaultKeychainSvc
}

// defaultSupabasePath returns the standard location of the Granola token file.
func defaultSupabasePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "Library", "Application Support", "Granola", "supabase.json")
}

// ---- documents ----------------------------------------------------------

type granolaLocalDoc struct {
	ID            string          `json:"id"`
	Title         string          `json:"title"`
	NotesMarkdown string          `json:"notes_markdown"`
	NotesPlain    string          `json:"notes_plain"`
	Notes         json.RawMessage `json:"notes"`
}

type granolaGetDocsResponse struct {
	Docs []granolaLocalDoc `json:"docs"`
}

// loadLocalNotes acquires a token, fetches all documents, and returns a map of
// document UUID -> hand-written notes (as markdown).
func loadLocalNotes(cfg localTokenConfig) (map[string]string, error) {
	if cfg.supabasePath == "" {
		cfg.supabasePath = defaultSupabasePath()
	}
	token, err := acquireGranolaToken(cfg)
	if err != nil {
		return nil, err
	}
	docs, err := fetchLocalDocs(token)
	if err != nil {
		return nil, err
	}
	notes := map[string]string{}
	for _, d := range docs {
		if md := docCustomNotes(d); strings.TrimSpace(md) != "" {
			notes[d.ID] = md
		}
	}
	log.Printf("local notes: %d document(s) fetched, %d with hand-written notes", len(docs), len(notes))
	return notes, nil
}

// fetchLocalDocs pages through the internal get-documents endpoint, stopping when a
// page yields no new documents (guards against an API that ignores the offset).
func fetchLocalDocs(token string) ([]granolaLocalDoc, error) {
	client := newRateLimitedClient(300 * time.Millisecond)
	headers := map[string]string{
		"Authorization":    "Bearer " + token,
		"Accept":           "application/json",
		"User-Agent":       "Granola/" + granolaClientVersion,
		"X-Client-Version": granolaClientVersion,
	}
	var docs []granolaLocalDoc
	seen := map[string]bool{}
	offset := 0
	for page := 0; page < 500; page++ {
		body, _ := json.Marshal(map[string]any{"limit": 100, "offset": offset})
		resp, status, err := client.doJSON("POST", granolaInternalURL+"/v2/get-documents", headers, body)
		if err != nil {
			return docs, err
		}
		if status != 200 {
			return docs, fmt.Errorf("get-documents: HTTP %d: %s", status, truncate(string(resp), 300))
		}
		var pageResp granolaGetDocsResponse
		if err := json.Unmarshal(resp, &pageResp); err != nil {
			return docs, fmt.Errorf("get-documents: decode: %w", err)
		}
		newCount := 0
		for _, d := range pageResp.Docs {
			if d.ID == "" || seen[d.ID] {
				continue
			}
			seen[d.ID] = true
			docs = append(docs, d)
			newCount++
		}
		if len(pageResp.Docs) < 100 || newCount == 0 {
			break
		}
		offset += 100
	}
	return docs, nil
}

// docCustomNotes extracts the hand-written notes, preferring markdown, then converting
// the ProseMirror document, then plain text. (In practice notes_markdown/notes_plain are
// usually empty and the content lives in the ProseMirror `notes` field.)
func docCustomNotes(d granolaLocalDoc) string {
	if strings.TrimSpace(d.NotesMarkdown) != "" {
		return d.NotesMarkdown
	}
	if len(d.Notes) > 0 {
		if md := proseMirrorToMarkdown(d.Notes); strings.TrimSpace(md) != "" {
			return md
		}
	}
	return d.NotesPlain
}

// ---- token acquisition --------------------------------------------------

// acquireGranolaToken returns a usable access token, trying: an explicit override, the
// encrypted store (decrypted current token), then the plaintext file (refreshing if the
// access token is expired).
func acquireGranolaToken(cfg localTokenConfig) (string, error) {
	if cfg.accessToken != "" {
		log.Println("local notes: using provided --granola-access-token")
		return cfg.accessToken, nil
	}

	var access, refresh, issuer string

	// Primary: the encrypted store holds the token the running app keeps fresh.
	if data, err := decryptSafeStorageFile(cfg.dir(), "supabase.json.enc", cfg.svc()); err == nil {
		access, refresh, issuer = parseWorkosTokens(data)
		if access != "" {
			log.Println("local notes: recovered token from the encrypted Granola store")
		}
	} else {
		log.Printf("local notes: encrypted store unavailable (%v); trying plaintext supabase.json", err)
	}

	// Fallback: the (often stale) plaintext file.
	if access == "" && refresh == "" {
		if data, err := os.ReadFile(cfg.supabasePath); err == nil {
			access, refresh, issuer = parseWorkosTokens(data)
		} else {
			log.Printf("local notes: could not read %s (%v)", cfg.supabasePath, err)
		}
	}

	if access == "" && refresh == "" {
		return "", fmt.Errorf("no Granola credentials found; open the Granola desktop app, or pass --granola-access-token")
	}

	if access != "" && !jwtExpired(access) {
		return access, nil
	}
	if access != "" {
		log.Println("local notes: stored access token is expired")
	}
	if refresh != "" && issuer != "" {
		log.Println("local notes: refreshing access token via WorkOS")
		fresh, err := refreshAccessToken(refresh, issuer)
		if err != nil {
			return "", fmt.Errorf("token expired and refresh failed: %w (tip: open the Granola app to refresh, or pass --granola-access-token)", err)
		}
		return fresh, nil
	}
	return "", fmt.Errorf("access token expired and no refresh token available (tip: open the Granola app, or pass --granola-access-token)")
}

// parseWorkosTokens extracts access_token, refresh_token, and the issuer from a decoded
// supabase.json(.enc) payload. It handles the token blob being either a nested object or
// a JSON-encoded string (workos_tokens / cognito_tokens).
func parseWorkosTokens(data []byte) (access, refresh, issuer string) {
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil {
		return "", "", ""
	}
	tryObj := func(obj map[string]json.RawMessage) bool {
		a := jsonString(obj["access_token"])
		r := jsonString(obj["refresh_token"])
		if a == "" && r == "" {
			return false
		}
		access, refresh = a, r
		return true
	}
	// Token may be at the root, inside a nested object, or inside a JSON-encoded
	// string (workos_tokens / cognito_tokens).
	if !tryObj(top) {
		for _, v := range top {
			if s := jsonString(v); s != "" && strings.Contains(s, "access_token") {
				var inner map[string]json.RawMessage
				if json.Unmarshal([]byte(s), &inner) == nil && tryObj(inner) {
					break
				}
			}
			var inner map[string]json.RawMessage
			if json.Unmarshal(v, &inner) == nil && tryObj(inner) {
				break
			}
		}
	}
	if access != "" {
		issuer = jwtIssuer(access)
	}
	return access, refresh, issuer
}

func jsonString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

// ---- JWT helpers --------------------------------------------------------

func jwtClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return nil
	}
	return claims
}

// jwtExpired reports whether the token is expired (with a small leeway). Tokens whose
// expiry can't be parsed are treated as usable, letting the API surface any error.
func jwtExpired(token string) bool {
	claims := jwtClaims(token)
	exp, ok := claims["exp"].(float64)
	if !ok {
		return false
	}
	return time.Now().Add(60 * time.Second).After(time.Unix(int64(exp), 0))
}

func jwtIssuer(token string) string {
	if claims := jwtClaims(token); claims != nil {
		if iss, ok := claims["iss"].(string); ok {
			return iss
		}
	}
	return ""
}

// ---- WorkOS refresh -----------------------------------------------------

// refreshAccessToken exchanges a refresh token for a fresh access token via the WorkOS
// AuthKit endpoint derived from the token issuer.
func refreshAccessToken(refreshToken, issuer string) (string, error) {
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("bad issuer %q", issuer)
	}
	authURL := u.Scheme + "://" + u.Host + "/user_management/authenticate"
	clientID := path.Base(u.Path)

	body, _ := json.Marshal(map[string]string{
		"client_id":     clientID,
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
	})
	client := newRateLimitedClient(0)
	resp, status, err := client.doJSON("POST", authURL, map[string]string{"Accept": "application/json"}, body)
	if err != nil {
		return "", err
	}
	if status != 200 {
		return "", fmt.Errorf("HTTP %d: %s", status, truncate(string(resp), 300))
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(resp, &out); err != nil {
		return "", err
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("no access_token in refresh response")
	}
	return out.AccessToken, nil
}

// ---- Electron safeStorage decryption (macOS) ----------------------------

// decryptSafeStorageFile decrypts one of Granola's encrypted files (e.g.
// supabase.json.enc). The data key lives in storage.dek, itself encrypted with the
// macOS Keychain-derived safeStorage key.
func decryptSafeStorageFile(dir, name, keychainService string) ([]byte, error) {
	if runtime.GOOS != "darwin" {
		return nil, fmt.Errorf("encrypted-store decryption is only implemented on macOS")
	}
	password, err := keychainPassword(keychainService)
	if err != nil {
		return nil, fmt.Errorf("read Keychain %q: %w", keychainService, err)
	}

	dek, err := decryptDataKey(dir, password)
	if err != nil {
		return nil, err
	}
	enc, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	return aesGCMDecrypt(dek, enc)
}

// decryptDataKey reads storage.dek and returns the raw AES key used for the .enc files.
func decryptDataKey(dir, keychainPassword string) ([]byte, error) {
	blob, err := os.ReadFile(filepath.Join(dir, "storage.dek"))
	if err != nil {
		return nil, err
	}
	// safeStorage key derivation (macOS): PBKDF2-HMAC-SHA1, fixed salt/iterations.
	key, err := pbkdf2.Key(sha1.New, keychainPassword, []byte(safeStorageSalt), safeStorageIterations, safeStorageKeyLen)
	if err != nil {
		return nil, err
	}
	plain, err := aesCBCDecrypt(key, bytes.TrimPrefix(blob, []byte("v10")))
	if err != nil {
		return nil, fmt.Errorf("decrypt storage.dek: %w", err)
	}
	// The decrypted DEK is stored base64-encoded.
	if k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(plain))); err == nil && validAESKeyLen(len(k)) {
		return k, nil
	}
	if validAESKeyLen(len(plain)) {
		return plain, nil
	}
	return nil, fmt.Errorf("unexpected data-key length %d", len(plain))
}

func validAESKeyLen(n int) bool { return n == 16 || n == 24 || n == 32 }

// keychainPassword reads a generic password from the macOS Keychain via the security CLI.
// The first read may show a one-time authorization prompt; choosing "Always Allow" makes
// subsequent runs non-interactive.
func keychainPassword(service string) (string, error) {
	out, err := exec.Command("security", "find-generic-password", "-ws", service).Output()
	if err != nil {
		return "", fmt.Errorf("security find-generic-password: %w", err)
	}
	pw := strings.TrimRight(string(out), "\n")
	if pw == "" {
		return "", fmt.Errorf("empty password for service %q", service)
	}
	return pw, nil
}

// aesCBCDecrypt decrypts safeStorage's AES-128-CBC payload (fixed IV of 16 spaces) and
// strips PKCS#7 padding.
func aesCBCDecrypt(key, ct []byte) ([]byte, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("ciphertext not block-aligned (%d bytes)", len(ct))
	}
	iv := bytes.Repeat([]byte{' '}, aes.BlockSize)
	out := make([]byte, len(ct))
	cipher.NewCBCDecrypter(blk, iv).CryptBlocks(out, ct)
	if n := int(out[len(out)-1]); n > 0 && n <= aes.BlockSize && n <= len(out) {
		out = out[:len(out)-n]
	}
	return out, nil
}

// aesGCMDecrypt decrypts a [nonce | ciphertext | tag] blob, trying the common nonce sizes.
func aesGCMDecrypt(key, data []byte) ([]byte, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	for _, ns := range []int{12, 16} {
		g, err := cipher.NewGCMWithNonceSize(blk, ns)
		if err != nil || len(data) < ns+16 {
			continue
		}
		if pt, err := g.Open(nil, data[:ns], data[ns:], nil); err == nil {
			return pt, nil
		}
	}
	return nil, fmt.Errorf("AES-GCM decryption failed (no matching nonce size)")
}

// ---- ProseMirror -> Markdown --------------------------------------------

type pmNode struct {
	Type    string   `json:"type"`
	Content []pmNode `json:"content"`
	Text    string   `json:"text"`
	Attrs   struct {
		Level int `json:"level"`
	} `json:"attrs"`
	Marks []struct {
		Type  string `json:"type"`
		Attrs struct {
			Href string `json:"href"`
		} `json:"attrs"`
	} `json:"marks"`
}

func proseMirrorToMarkdown(raw json.RawMessage) string {
	var doc pmNode
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ""
	}
	return strings.TrimSpace(renderPM(doc, 0))
}

func renderPM(n pmNode, depth int) string {
	switch n.Type {
	case "doc", "":
		return renderPMChildren(n, depth, "\n\n")
	case "paragraph":
		return renderPMInline(n)
	case "heading":
		level := n.Attrs.Level
		if level < 1 {
			level = 2
		}
		if level > 3 {
			level = 3
		}
		return strings.Repeat("#", level) + " " + renderPMInline(n)
	case "bulletList", "bullet_list":
		return renderPMList(n, depth, false)
	case "orderedList", "ordered_list":
		return renderPMList(n, depth, true)
	case "blockquote":
		return prefixLines(renderPMChildren(n, depth, "\n"), "> ")
	case "codeBlock", "code_block":
		return "```\n" + renderPMInline(n) + "\n```"
	case "text":
		return applyPMMarks(n)
	case "hardBreak", "hard_break":
		return "\n"
	default:
		return renderPMChildren(n, depth, "\n\n")
	}
}

func renderPMList(n pmNode, depth int, ordered bool) string {
	var lines []string
	idx := 1
	indent := strings.Repeat("  ", depth)
	for _, item := range n.Content {
		var parts []string
		for _, c := range item.Content {
			parts = append(parts, renderPM(c, depth+1))
		}
		marker := "- "
		if ordered {
			marker = fmt.Sprintf("%d. ", idx)
			idx++
		}
		lines = append(lines, indent+marker+strings.TrimSpace(strings.Join(parts, "\n")))
	}
	return strings.Join(lines, "\n")
}

func renderPMInline(n pmNode) string {
	var b strings.Builder
	for _, c := range n.Content {
		b.WriteString(renderPM(c, 0))
	}
	return b.String()
}

func renderPMChildren(n pmNode, depth int, sep string) string {
	var parts []string
	for _, c := range n.Content {
		if s := renderPM(c, depth); strings.TrimSpace(s) != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, sep)
}

func applyPMMarks(n pmNode) string {
	t := n.Text
	href := ""
	for _, m := range n.Marks {
		switch m.Type {
		case "bold", "strong":
			t = "**" + t + "**"
		case "italic", "em":
			t = "*" + t + "*"
		case "code":
			t = "`" + t + "`"
		case "link":
			href = m.Attrs.Href
		}
	}
	if href != "" {
		t = "[" + t + "](" + href + ")"
	}
	return t
}

func prefixLines(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = prefix + lines[i]
	}
	return strings.Join(lines, "\n")
}
