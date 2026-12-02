package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// GIF search, through KLIPY (https://klipy.com, Tenor's API closed in 2026).
// The server proxies searches so the API key stays here. Sent GIFs are
// stored as links only: viewers' browsers load them from KLIPY's CDN.
//
// KLIPY_API_KEY (optional): without it, GIF search answers 503.

const gifsPerPage = 24

var klipyBase = "https://api.klipy.com/api/v1/"

var (
	klipyKey    = strings.TrimSpace(os.Getenv("KLIPY_API_KEY"))
	klipyClient = &http.Client{Timeout: 10 * time.Second}
	// per user: 2 searches a second sustained, bursts of 10 (typing triggers them)
	gifLimiter = newIPLimiter(500*time.Millisecond, 10)
)

// GifMedia is one rendition of a GIF.
type GifMedia struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// GifResult is one search result: a small preview for the picker and the
// version that gets sent.
type GifResult struct {
	ID      string   `json:"id"`
	Title   string   `json:"title,omitempty"`
	Preview GifMedia `json:"preview"`
	Send    GifMedia `json:"send"`
}

// klipy's response, the parts we use
type klipyFile struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}
type klipyFormats struct {
	Gif  *klipyFile `json:"gif"`
	Webp *klipyFile `json:"webp"`
}
type klipyItem struct {
	Type  string `json:"type"` // "ad" items are skipped
	Slug  string `json:"slug"`
	Title string `json:"title"`
	File  struct {
		HD *klipyFormats `json:"hd"`
		MD *klipyFormats `json:"md"`
		SM *klipyFormats `json:"sm"`
		XS *klipyFormats `json:"xs"`
	} `json:"file"`
}
type klipyResponse struct {
	Result bool `json:"result"`
	Data   struct {
		Data    []klipyItem `json:"data"`
		HasNext bool        `json:"has_next"`
	} `json:"data"`
}

// isGifURL accepts only https links to KLIPY's media hosts, the only GIFs
// a message may point at.
func isGifURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" { return false }
	host := strings.ToLower(u.Hostname())
	for _, domain := range []string{"klipy.com", "klipy.co"} {
		if host == domain || strings.HasSuffix(host, "."+domain) { return true }
	}
	return false
}

// first returns the first rendition present, trying sizes in order and the
// GIF before the WebP within each.
func first(sizes ...*klipyFormats) *klipyFile {
	for _, s := range sizes {
		if s == nil { continue }
		for _, f := range []*klipyFile{s.Gif, s.Webp} {
			if f != nil && f.URL != "" && f.Width > 0 && f.Height > 0 && isGifURL(f.URL) { return f }
		}
	}
	return nil
}

// customerID is the stable, opaque id KLIPY asks for per user (for its
// "recent" lists), so usernames never leave this server.
func customerID(username string) string {
	sum := sha256.Sum256([]byte("klipy\x00" + klipyKey + "\x00" + username))
	return hex.EncodeToString(sum[:16])
}

func searchGifs(ctx context.Context, username, query string, page int) ([]GifResult, bool, error) {
	endpoint := "trending"
	params := url.Values{
		"page":        {strconv.Itoa(page)},
		"per_page":    {strconv.Itoa(gifsPerPage)},
		"customer_id": {customerID(username)},
	}
	if query != "" {
		endpoint = "search"
		params.Set("q", query)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, klipyBase+url.PathEscape(klipyKey)+"/gifs/"+endpoint+"?"+params.Encode(), nil)
	if err != nil { return nil, false, err }
	res, err := klipyClient.Do(req)
	if err != nil { return nil, false, err }
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK { return nil, false, errors.New("klipy answered " + res.Status) }
	var body klipyResponse
	if err := json.NewDecoder(http.MaxBytesReader(nil, res.Body, 4<<20)).Decode(&body); err != nil { return nil, false, err }

	out := make([]GifResult, 0, len(body.Data.Data))
	for _, item := range body.Data.Data {
		if item.Type == "ad" || item.Slug == "" { continue }
		f := item.File
		preview := first(f.SM, f.XS, f.MD)
		send := first(f.MD, f.SM, f.HD)
		if preview == nil || send == nil { continue }
		out = append(out, GifResult{
			ID:      item.Slug,
			Title:   item.Title,
			Preview: GifMedia{preview.URL, preview.Width, preview.Height},
			Send:    GifMedia{send.URL, send.Width, send.Height},
		})
	}
	return out, body.Data.HasNext, nil
}

// NOTE. handleGifs serves GET /api/gifs?q=<search>&page=<n>: trending GIFs
// without q, else search results, as {"gifs":[GifResult],"hasNext":bool}.
func handleGifs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet { writeError(w, http.StatusMethodNotAllowed, "method not allowed"); return }
	username, ok := authenticate(r)
	if !ok { writeError(w, http.StatusUnauthorized, "invalid or missing session"); return }
	if klipyKey == "" { writeError(w, http.StatusServiceUnavailable, "GIF search isn't set up on this server"); return }
	if !gifLimiter.getLimiter(username).Allow() { writeError(w, http.StatusTooManyRequests, "slow down"); return }

	q := r.URL.Query()
	query := strings.TrimSpace(q.Get("q"))
	if len(query) > 100 { query = query[:100] }
	page, _ := strconv.Atoi(q.Get("page"))
	if page < 1 || page > 50 { page = 1 }

	gifs, hasNext, err := searchGifs(r.Context(), username, query, page)
	if err != nil {
		log.Println("gif search:", err)
		writeError(w, http.StatusBadGateway, "GIF search failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"gifs": gifs, "hasNext": hasNext})
}
