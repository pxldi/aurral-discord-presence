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
	"image/jpeg"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/webp"
)

const (
	caaTTLHit  = 24 * time.Hour
	caaTTLMiss = 4 * time.Hour
	assetTTL   = 4 * time.Hour
	// uguu.se deletes uploads after 3 hours.
	uguuTTL = 150 * time.Minute

	// Discord answers some user-token requests from non-browser clients
	// with 401, so requests carry a browser User-Agent like the web client.
	browserUA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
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
	uguu     bool       // upload Aurral's own cover to uguu.se
	host     *coverHost // serve Aurral's own cover from COVER_BASE_URL; nil when unset
	log      *slog.Logger

	caa     ttlCache // albumID -> CAA image URL ("" = none)
	assets  ttlCache // image URL -> "mp:..."
	uploads ttlCache // coverArt ID -> uguu.se URL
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
	req.Header.Set("User-Agent", browserUA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		// Discord's error body names the reason; it holds no credentials.
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return "", fmt.Errorf("external-assets: HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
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

// uguuURL uploads the song's cover from Aurral to uguu.se, as the plugin's
// uguu option did, and returns the public URL.
func (r *coverResolver) uguuURL(ctx context.Context, s Song) (string, error) {
	if s.CoverArt == "" {
		return "", errors.New("song has no coverArt ID")
	}
	if v, ok := r.uploads.get(s.CoverArt); ok {
		return v, nil
	}
	data, ct, err := r.aurral.CoverArt(ctx, s.CoverArt, 300)
	if err != nil {
		return "", err
	}
	if data, ct, err = discordFormat(data, ct); err != nil {
		return "", err
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	h := textproto.MIMEHeader{}
	// uguu.se picks the served Content-Type from the file extension. Without
	// one it serves application/octet-stream, which Discord shows as "?".
	ext := ".jpg"
	switch ct {
	case "image/png":
		ext = ".png"
	case "image/webp":
		ext = ".webp"
	case "image/gif":
		ext = ".gif"
	}
	h.Set("Content-Disposition", `form-data; name="files[]"; filename="cover`+ext+`"`)
	h.Set("Content-Type", ct)
	part, err := mw.CreatePart(h)
	if err != nil {
		return "", err
	}
	_, _ = part.Write(data)
	_ = mw.Close()

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://uguu.se/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("uguu upload: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("uguu upload: HTTP %d", resp.StatusCode)
	}
	var res struct {
		Success bool `json:"success"`
		Files   []struct {
			URL string `json:"url"`
		} `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", fmt.Errorf("uguu upload: %w", err)
	}
	if !res.Success || len(res.Files) == 0 || res.Files[0].URL == "" {
		return "", errors.New("uguu upload: no URL in the answer")
	}
	r.uploads.set(s.CoverArt, res.Files[0].URL, uguuTTL)
	return res.Files[0].URL, nil
}

// hostedURL puts the song's cover from Aurral on this service's own cover
// host and returns its public URL.
func (r *coverResolver) hostedURL(ctx context.Context, s Song) (string, error) {
	if s.CoverArt == "" {
		return "", errors.New("song has no coverArt ID")
	}
	data, ct, err := r.aurral.CoverArt(ctx, s.CoverArt, 300)
	if err != nil {
		return "", err
	}
	if data, ct, err = discordFormat(data, ct); err != nil {
		return "", err
	}
	return r.host.Put(s.CoverArt, data, ct)
}

// proxyLoads reports whether Discord's media proxy serves its copy of an
// asset. Discord accepts an external asset without fetching it, so a host
// that is down only shows up later as "?" in the client.
func (r *coverResolver) proxyLoads(ctx context.Context, asset string) bool {
	path, ok := strings.CutPrefix(asset, "mp:")
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://media.discordapp.net/"+path, nil)
	req.Header.Set("User-Agent", browserUA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode == http.StatusOK && strings.HasPrefix(resp.Header.Get("Content-Type"), "image/")
}

// Image returns the large_image value for s and whether it is the song's
// cover. Sources in order: Aurral's cover on this service's own host
// (COVER_BASE_URL), Aurral's cover on uguu.se, the Cover Art Archive. A
// source counts only if Discord's proxy loads it; otherwise Aurral's icon.
func (r *coverResolver) Image(ctx context.Context, s Song) (value string, isCover bool) {
	type source struct {
		name string
		url  func() (string, error)
	}
	var sources []source
	if r.host != nil {
		sources = append(sources, source{"self", func() (string, error) { return r.hostedURL(ctx, s) }})
	}
	if r.uguu {
		sources = append(sources, source{"uguu", func() (string, error) { return r.uguuURL(ctx, s) }})
	}
	sources = append(sources, source{"coverartarchive", func() (string, error) {
		if u := r.caaURL(ctx, s); u != "" {
			return u, nil
		}
		return "", errors.New("no cover in the Cover Art Archive")
	}})

	for _, src := range sources {
		u, err := src.url()
		if err != nil {
			r.log.Debug("cover source skipped", "source", src.name, "err", err)
			continue
		}
		v, err := r.externalAsset(ctx, u)
		if err != nil {
			r.log.Warn("image not accepted by Discord", "source", src.name, "url", u, "err", err)
			continue
		}
		if !r.proxyLoads(ctx, v) {
			r.log.Warn("Discord's proxy cannot load the cover", "source", src.name, "url", u)
			continue
		}
		r.log.Info("cover", "source", src.name, "url", u)
		return v, true
	}
	return r.Badge(ctx), false
}

// Badge returns the fallback image (Aurral's icon) as an asset, or "".
// Discord shows no application icon for an activity a user account sets, so
// the icon goes on the cover as the small image, where Spotify has its logo.
func (r *coverResolver) Badge(ctx context.Context) string {
	if r.fallback == "" {
		return ""
	}
	v, err := r.externalAsset(ctx, r.fallback)
	if err != nil {
		r.log.Warn("image not accepted by Discord", "url", r.fallback, "err", err)
		return ""
	}
	return v
}

// discordFormat converts covers Discord does not display to JPEG. Aurral
// serves some covers as WebP, and Discord showed those as "?" while JPEG and
// PNG covers from the same host worked.
func discordFormat(data []byte, ct string) ([]byte, string, error) {
	if !strings.HasPrefix(ct, "image/webp") {
		return data, ct, nil
	}
	img, err := webp.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("decode webp cover: %w", err)
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 90}); err != nil {
		return nil, "", fmt.Errorf("encode jpeg cover: %w", err)
	}
	return out.Bytes(), "image/jpeg", nil
}
