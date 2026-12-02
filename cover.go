// Cover art for the presence.
//
// Discord fetches images itself, and Aurral's getCoverArt is reachable only
// from the house network, so covers come from the Cover Art Archive by the
// album's MusicBrainz ID, as in the plugin's coverart.go (GPL-3.0). Discord
// then has to turn the URL into an "mp:" external asset.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

const (
	caaTTLHit  = 24 * time.Hour
	caaTTLMiss = 4 * time.Hour
	assetTTL   = 4 * time.Hour
)

type cacheEntry struct {
	value   string
	expires time.Time
}

type ttlCache struct {
	mu sync.Mutex
	m  map[string]cacheEntry
}

func (c *ttlCache) get(k string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	if !ok || time.Now().After(e.expires) {
		return "", false
	}
	return e.value, true
}

func (c *ttlCache) set(k, v string, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]cacheEntry{}
	}
	c.m[k] = cacheEntry{v, time.Now().Add(ttl)}
}

type coverResolver struct {
	aurral   *aurralClient
	http     *http.Client // does not follow redirects
	token    string
	clientID string
	fallback string
	log      *slog.Logger

	caa    ttlCache // albumID -> CAA image URL ("" = none)
	assets ttlCache // image URL -> "mp:..."
}

// headCAA returns the image location on 307, ("", true) on 404 and
// ("", false) on anything else, which is not cached.
func (r *coverResolver) headCAA(ctx context.Context, url string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	resp, err := r.http.Do(req)
	if err != nil {
		return "", false
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusTemporaryRedirect, http.StatusFound:
		return resp.Header.Get("Location"), true
	case http.StatusNotFound:
		return "", true
	default:
		return "", false
	}
}

func (r *coverResolver) caaURL(ctx context.Context, s Song) string {
	if s.AlbumID == "" {
		return ""
	}
	if v, ok := r.caa.get(s.AlbumID); ok {
		return v
	}
	mbid, err := r.aurral.AlbumMBID(ctx, s.AlbumID)
	if err != nil {
		r.log.Debug("album lookup failed", "err", err)
		return ""
	}
	if mbid == "" {
		r.caa.set(s.AlbumID, "", caaTTLMiss)
		return ""
	}
	// Aurral's album MBID is the release group; a release ID is tried second
	// in case a library entry carries one.
	url, definitive := r.headCAA(ctx, "https://coverartarchive.org/release-group/"+mbid+"/front-500")
	if url == "" {
		var d2 bool
		url, d2 = r.headCAA(ctx, "https://coverartarchive.org/release/"+mbid+"/front-500")
		definitive = definitive && d2
	}
	switch {
	case url != "":
		r.caa.set(s.AlbumID, url, caaTTLHit)
	case definitive:
		r.caa.set(s.AlbumID, "", caaTTLMiss)
	}
	return url
}

// externalAsset asks Discord to proxy imageURL and returns "mp:<path>".
func (r *coverResolver) externalAsset(ctx context.Context, imageURL string) (string, error) {
	if v, ok := r.assets.get(imageURL); ok {
		return v, nil
	}
	body, _ := json.Marshal(map[string][]string{"urls": {imageURL}})
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("https://discord.com/api/v9/applications/%s/external-assets", r.clientID),
		bytes.NewReader(body))
	req.Header.Set("Authorization", r.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("external-assets: HTTP %d", resp.StatusCode)
	}
	var data []map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return "", err
	}
	if len(data) == 0 || data[0]["external_asset_path"] == "" {
		return "", errors.New("external-assets: empty answer")
	}
	v := "mp:" + data[0]["external_asset_path"]
	r.assets.set(imageURL, v, assetTTL)
	return v, nil
}

// Image returns the large_image value for s: its cover, else the fallback
// image, else "".
func (r *coverResolver) Image(ctx context.Context, s Song) string {
	if u := r.caaURL(ctx, s); u != "" {
		if v, err := r.externalAsset(ctx, u); err == nil {
			return v
		} else {
			r.log.Warn("cover not accepted by Discord, using fallback", "err", err)
		}
	}
	if r.fallback == "" {
		return ""
	}
	v, err := r.externalAsset(ctx, r.fallback)
	if err != nil {
		r.log.Warn("fallback image not accepted by Discord", "err", err)
		return ""
	}
	return v
}
