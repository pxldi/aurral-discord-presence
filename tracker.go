package main

import (
	"log/slog"
	"strings"
	"time"
)

// Playing is what the presence should show.
type Playing struct {
	Song   Song
	Start  time.Time
	End    time.Time // zero when the duration is unknown
	Source string    // "queue" or "nowplaying", for the logs
}

// tracker turns successive polls into "playing this" or "nothing".
//
// Aurral keeps a now-playing entry from the moment a client reports a track
// until one track length later, and nothing removes it early: a pause or a
// stop leaves it up. The saved play queue is the second signal. A client that
// saves it periodically while playing (web player, Pocket) stops saving when
// it pauses, so a queue that was moving and then goes quiet means paused. A
// client that never saves the queue (most Subsonic apps) is only covered by
// the now-playing window.
type tracker struct {
	poll time.Duration
	log  *slog.Logger

	// Last saved queue seen.
	qChanged  time.Time
	qCurrent  string
	qPosition int64
	qInterval time.Duration // gap between the last two on-rhythm saves
	qMoving   bool          // the last save moved the position forward
	// On-rhythm saves seen in a row for qCurrent. Clients also save off the
	// rhythm (at a track change, while buffering, on pause), and one such
	// save cannot be told from another, so only a rhythm says the client
	// keeps saving while it plays.
	rhythm  int
	lastGap time.Duration // gap of the last save that played through
	// Song for which the queue has kept a rhythm. While this matches the
	// now-playing song, a quiet queue counts as a pause.
	saverSong string

	// Start of the current now-playing entry, kept across polls because
	// getNowPlaying only reports whole minutes.
	npSong  string
	npStart time.Time
}

// Clients save on a steady rhythm while playing: 5 s and 30 s have both been
// seen live, and a browser that throttles a background tab stretches it to
// about a minute. Gaps outside this range are track changes or a frozen tab.
const (
	minRhythm = 3 * time.Second
	maxRhythm = 65 * time.Second
	// Rhythm saves needed for the song before a quiet queue means paused.
	// Two were not enough: a save at the track change and one 5 s later were
	// followed by three minutes of play without a save.
	rhythmToTrust = 3
)

func newTracker(poll time.Duration) *tracker {
	return &tracker{poll: poll, log: slog.New(slog.DiscardHandler)}
}

// staleAfter is how long a saving client may stay quiet before it counts as
// paused: 2.5 save intervals plus one poll, kept within 15-120 s.
func (t *tracker) staleAfter() time.Duration {
	d := t.qInterval*5/2 + t.poll
	if d < 15*time.Second {
		d = 15 * time.Second
	}
	if d > 120*time.Second {
		d = 120 * time.Second
	}
	return d
}

func (t *tracker) observeQueue(q *PlayQueue) {
	if q == nil {
		t.qMoving = false
		t.qCurrent = ""
		t.qChanged = time.Time{}
		t.rhythm = 0
		return
	}
	if q.Changed.Equal(t.qChanged) {
		return
	}
	first := t.qChanged.IsZero()
	sameSong := q.Current == t.qCurrent
	moved := !first && sameSong && q.Position > t.qPosition
	gap := q.Changed.Sub(t.qChanged)
	advance := time.Duration(q.Position-t.qPosition) * time.Millisecond
	kind := "off-rhythm"
	switch {
	case !sameSong:
		kind = "new song"
		t.rhythm = 0
	case moved && gap >= minRhythm && gap <= maxRhythm && absDuration(advance-gap) < 3*time.Second:
		// Played from end to end since the last save. It keeps the rhythm
		// when the gap matches the one before; an extra save in between
		// (buffering, a pause) breaks the match and leaves the interval alone.
		if t.lastGap == 0 || absDuration(gap-t.lastGap) <= t.lastGap*3/10+time.Second {
			kind = "rhythm"
			t.rhythm++
			t.qInterval = gap
			if t.rhythm >= rhythmToTrust {
				t.saverSong = q.Current
			}
		}
		t.lastGap = gap
	case !moved:
		kind = "still"
	}
	if !sameSong && t.saverSong != q.Current {
		t.saverSong = ""
	}
	if !first {
		t.log.Info("queue save", "kind", kind, "song", q.Current, "position", time.Duration(q.Position)*time.Millisecond,
			"gap", gap.Round(time.Second), "advance", advance.Round(time.Second), "rhythm", t.rhythm, "interval", t.qInterval)
	}
	t.qMoving = moved
	t.qChanged = q.Changed
	t.qCurrent = q.Current
	t.qPosition = q.Position
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// Decide returns what should be shown now, or nil.
func (t *tracker) Decide(now time.Time, np *NowPlayingEntry, q *PlayQueue) *Playing {
	t.observeQueue(q)

	queueLive := t.qMoving && now.Sub(t.qChanged) < t.staleAfter()
	if queueLive && q != nil {
		if s := q.song(q.Current); s != nil {
			start := t.qChanged.Add(-time.Duration(t.qPosition) * time.Millisecond)
			return playingFrom(*s, start, "queue")
		}
	}

	if np == nil {
		t.npSong = ""
		return nil
	}

	// A client that saved the queue for this song and then stopped saving
	// has paused or stopped.
	if t.saverSong == np.ID && t.qCurrent == np.ID && !queueLive {
		return nil
	}

	reported := now.Add(-time.Duration(np.MinutesAgo) * time.Minute)
	switch {
	case np.ID != t.npSong:
		t.npSong = np.ID
		t.npStart = reported
	case reported.Sub(t.npStart) > 90*time.Second:
		// minutesAgo went back: the client reported the song again (replay,
		// or a resume on clients that do that).
		t.npStart = reported
	}
	return playingFrom(np.Song, t.npStart, "nowplaying")
}

func playingFrom(s Song, start time.Time, source string) *Playing {
	p := &Playing{Song: s, Start: start, Source: source}
	if s.Duration > 0 {
		p.End = start.Add(time.Duration(s.Duration) * time.Second)
	}
	return p
}

// sameShown reports whether a and b would look the same in Discord, allowing
// a few seconds of drift in the start time.
func sameShown(a, b *Playing) bool {
	if a == nil || b == nil {
		return a == b
	}
	d := a.Start.Sub(b.Start)
	if d < 0 {
		d = -d
	}
	return a.Song.ID == b.Song.ID && d < 8*time.Second
}

// dedupeArtists drops names that repeat in an artist credit, keeping the
// separators of the names it keeps. MusicBrainz sometimes credits one artist
// twice ("zetuv & zetuv"), and Aurral writes that credit into the tags as is.
func dedupeArtists(s string) string {
	seps := []string{" & ", ", ", " feat. ", " ft. ", " x "}
	type part struct{ sep, name string }
	var parts []part
	rest, sep := s, ""
	for {
		cut, cutSep := -1, ""
		for _, sp := range seps {
			if i := strings.Index(rest, sp); i >= 0 && (cut < 0 || i < cut) {
				cut, cutSep = i, sp
			}
		}
		if cut < 0 {
			parts = append(parts, part{sep, rest})
			break
		}
		parts = append(parts, part{sep, rest[:cut]})
		rest, sep = rest[cut+len(cutSep):], cutSep
	}
	seen := map[string]bool{}
	var b strings.Builder
	for _, p := range parts {
		key := strings.ToLower(strings.TrimSpace(p.name))
		if seen[key] {
			continue
		}
		seen[key] = true
		if b.Len() > 0 {
			b.WriteString(p.sep)
		}
		b.WriteString(p.name)
	}
	return b.String()
}
