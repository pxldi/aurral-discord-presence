package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Song is the part of a Subsonic song entry this service uses.
type Song struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	Artist        string `json:"artist"`
	Album         string `json:"album"`
	AlbumID       string `json:"albumId"`
	Duration      int    `json:"duration"` // seconds
	MusicBrainzID string `json:"musicBrainzId"`
	CoverArt      string `json:"coverArt"`
}

// NowPlayingEntry is one getNowPlaying entry. Aurral lists the caller and the
// people who share their listening with the caller.
type NowPlayingEntry struct {
	Song
	Username   string `json:"username"`
	MinutesAgo int    `json:"minutesAgo"`
}

// PlayQueue is the account's saved play queue. The web player saves it every
// 5 s while playing and Aurral Pocket every 30 s, so a position that stops
// moving is the only pause signal Aurral exposes.
type PlayQueue struct {
	Current   string    `json:"current"`
	Position  int64     `json:"position"` // ms
	Changed   time.Time `json:"changed"`
	ChangedBy string    `json:"changedBy"`
	Entry     []Song    `json:"entry"`
}

// entryIDs identifies the queue's tracks and their order.
func (q *PlayQueue) entryIDs() string {
	ids := make([]string, len(q.Entry))
	for i := range q.Entry {
		ids[i] = q.Entry[i].ID
	}
	return strings.Join(ids, ",")
}

func (q *PlayQueue) song(id string) *Song {
	for i := range q.Entry {
		if q.Entry[i].ID == id {
			return &q.Entry[i]
		}
	}
	return nil
}

type aurralClient struct {
	baseURL  string
	user     string
	password string
	http     *http.Client
}

type subsonicError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type subsonicEnvelope struct {
	Response struct {
		Status     string         `json:"status"`
		Error      *subsonicError `json:"error"`
		NowPlaying *struct {
			Entry []NowPlayingEntry `json:"entry"`
		} `json:"nowPlaying"`
		PlayQueue *PlayQueue `json:"playQueue"`
		Album     *struct {
			MusicBrainzID string `json:"musicBrainzId"`
		} `json:"album"`
	} `json:"subsonic-response"`
}

func (c *aurralClient) requestURL(method string, extra url.Values) string {
	// Aurral answers apiKey with error 42, and token auth (t/s) works only
	// once a password login has stored the Subsonic copy of the password.
	// Password auth checks the account's own password hash, so it always works.
	q := url.Values{}
	q.Set("u", c.user)
	q.Set("p", "enc:"+hex.EncodeToString([]byte(c.password)))
	q.Set("v", "1.16.1")
	q.Set("c", "aurral-discord-presence")
	q.Set("f", "json")
	for k, vs := range extra {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	return strings.TrimRight(c.baseURL, "/") + "/rest/" + method + ".view?" + q.Encode()
}

func (c *aurralClient) get(ctx context.Context, method string, extra url.Values) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.requestURL(method, extra), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// url.Error carries the full URL, password included; log only the cause.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	return resp, nil
}

func (c *aurralClient) call(ctx context.Context, method string, extra url.Values) (*subsonicEnvelope, error) {
	resp, err := c.get(ctx, method, extra)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", method, resp.StatusCode)
	}
	var env subsonicEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return nil, fmt.Errorf("%s: decode: %w", method, err)
	}
	if env.Response.Status != "ok" {
		if e := env.Response.Error; e != nil {
			return nil, fmt.Errorf("%s: subsonic error %d: %s", method, e.Code, e.Message)
		}
		return nil, fmt.Errorf("%s: status %q", method, env.Response.Status)
	}
	return &env, nil
}

// NowPlaying returns this account's own entry, or nil.
func (c *aurralClient) NowPlaying(ctx context.Context) (*NowPlayingEntry, error) {
	env, err := c.call(ctx, "getNowPlaying", nil)
	if err != nil {
		return nil, err
	}
	if env.Response.NowPlaying == nil {
		return nil, nil
	}
	for i, e := range env.Response.NowPlaying.Entry {
		if strings.EqualFold(e.Username, c.user) {
			return &env.Response.NowPlaying.Entry[i], nil
		}
	}
	return nil, nil
}

// PlayQueue returns the saved queue, or nil when there is none.
func (c *aurralClient) PlayQueue(ctx context.Context) (*PlayQueue, error) {
	env, err := c.call(ctx, "getPlayQueue", nil)
	if err != nil {
		return nil, err
	}
	q := env.Response.PlayQueue
	if q == nil || q.Current == "" {
		return nil, nil
	}
	return q, nil
}

// AlbumMBID returns the album's MusicBrainz ID, or "".
func (c *aurralClient) AlbumMBID(ctx context.Context, albumID string) (string, error) {
	env, err := c.call(ctx, "getAlbum", url.Values{"id": {albumID}})
	if err != nil {
		return "", err
	}
	if env.Response.Album == nil {
		return "", nil
	}
	return env.Response.Album.MusicBrainzID, nil
}

// CoverArt returns the cover image for a coverArt ID and its content type.
func (c *aurralClient) CoverArt(ctx context.Context, id string, size int) ([]byte, string, error) {
	resp, err := c.get(ctx, "getCoverArt", url.Values{"id": {id}, "size": {fmt.Sprint(size)}})
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	ct := resp.Header.Get("Content-Type")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(ct, "image/") {
		// Subsonic reports errors as JSON with status 200.
		return nil, "", fmt.Errorf("getCoverArt: HTTP %d, %s", resp.StatusCode, ct)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, "", fmt.Errorf("getCoverArt: %w", err)
	}
	return data, ct, nil
}
