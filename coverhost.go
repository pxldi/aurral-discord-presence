// Serves the covers this service uploads itself, so Discord's image proxy can
// fetch them from a public hostname instead of a free file host. It answers
// only GET/HEAD /c/<32 hex>.jpg from memory; everything else is 404. The IDs
// are random, so nobody can list or guess covers.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	coverHostTTL = 6 * time.Hour
	coverHostMax = 200
)

var coverPath = regexp.MustCompile(`^/c/([0-9a-f]{32})\.jpg$`)

type hostedCover struct {
	data    []byte
	ct      string
	expires time.Time
}

type coverHost struct {
	baseURL string
	mu      sync.Mutex
	byID    map[string]hostedCover
	byKey   map[string]string // coverArt ID -> hosted ID
}

func newCoverHost(baseURL string) *coverHost {
	return &coverHost{
		baseURL: strings.TrimRight(baseURL, "/"),
		byID:    map[string]hostedCover{},
		byKey:   map[string]string{},
	}
}

// Put stores a cover under a new random ID, or returns the URL it already
// has, and returns its public URL.
func (h *coverHost) Put(key string, data []byte, ct string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if id, ok := h.byKey[key]; ok {
		if c, ok := h.byID[id]; ok && now.Before(c.expires) {
			return h.baseURL + "/c/" + id + ".jpg", nil
		}
	}
	h.prune(now)
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b)
	h.byID[id] = hostedCover{data: data, ct: ct, expires: now.Add(coverHostTTL)}
	h.byKey[key] = id
	return h.baseURL + "/c/" + id + ".jpg", nil
}

// prune drops expired covers and, past coverHostMax, the ones expiring first.
func (h *coverHost) prune(now time.Time) {
	for id, c := range h.byID {
		if now.After(c.expires) {
			delete(h.byID, id)
		}
	}
	for len(h.byID) >= coverHostMax {
		var oldest string
		for id, c := range h.byID {
			if oldest == "" || c.expires.Before(h.byID[oldest].expires) {
				oldest = id
			}
		}
		delete(h.byID, oldest)
	}
	for k, id := range h.byKey {
		if _, ok := h.byID[id]; !ok {
			delete(h.byKey, k)
		}
	}
}

func (h *coverHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	m := coverPath.FindStringSubmatch(r.URL.Path)
	if m == nil {
		http.NotFound(w, r)
		return
	}
	h.mu.Lock()
	c, ok := h.byID[m[1]]
	h.mu.Unlock()
	if !ok || time.Now().After(c.expires) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", c.ct)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(c.data)
}

func serveCovers(addr string, h *coverHost, log *slog.Logger) {
	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      20 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	if err := srv.ListenAndServe(); err != nil {
		log.Error("cover server stopped", "err", err)
	}
}
