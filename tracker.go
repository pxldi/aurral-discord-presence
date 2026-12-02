package main

import (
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

	// Last saved queue seen.
	qChanged  time.Time
	qCurrent  string
	qPosition int64
	qInterval time.Duration // gap between two saves while playing throughout
	qEntries  string        // IDs of the saved queue, to tell edits from position saves
	qMoving   bool          // the last save moved the position forward
	// Song for which a moving queue has been seen. While this matches the
	// now-playing song, a quiet queue counts as a pause.
	saverSong string

	// Start of the current now-playing entry, kept across polls because
	// getNowPlaying only reports whole minutes.
	npSong  string
	npStart time.Time
}

func newTracker(poll time.Duration) *tracker {
	return &tracker{poll: poll}
}

// staleAfter is how long a moving queue may go without a save before it
// counts as paused: 2.5 save intervals plus one poll, kept within 15-120 s.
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
		return
	}
	if q.Changed.Equal(t.qChanged) {
		return
	}
	first := t.qChanged.IsZero()
	sameSong := q.Current == t.qCurrent
	entries := q.entryIDs()
	moved := !first && sameSong && q.Position > t.qPosition
	if moved {
		gap := q.Changed.Sub(t.qChanged)
		advance := time.Duration(q.Position-t.qPosition) * time.Millisecond
		switch {
		case t.qInterval > 0 && gap < t.qInterval*7/10 && entries == t.qEntries:
			// Clients save the position on a fixed rhythm while playing and
			// once more straight away when paused. An early save of the same
			// queue is that pause save.
			moved = false
		case absDuration(advance-gap) < 3*time.Second:
			// Only a gap played from end to end is the rhythm; one with a
			// pause in it would stretch the interval.
			t.qInterval = gap
		}
		t.saverSong = q.Current
	}
	if !sameSong && t.saverSong != q.Current {
		// A queue saved for a new song says nothing yet about whether the
		// client keeps saving.
		t.saverSong = ""
	}
	t.qMoving = moved
	t.qChanged = q.Changed
	t.qCurrent = q.Current
	t.qPosition = q.Position
	t.qEntries = entries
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
