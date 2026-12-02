package main

import (
	"testing"
	"time"
)

var (
	songA = Song{ID: "a", Title: "Nude", Artist: "Radiohead", Duration: 255}
	songB = Song{ID: "b", Title: "Reckoner", Artist: "Radiohead", Duration: 290}
	t0    = time.Date(2026, 12, 2, 20, 0, 0, 0, time.UTC)
)

func np(s Song, minutesAgo int) *NowPlayingEntry {
	return &NowPlayingEntry{Song: s, Username: "me", MinutesAgo: minutesAgo}
}

func queue(s Song, posMs int64, changed time.Time) *PlayQueue {
	return &PlayQueue{Current: s.ID, Position: posMs, Changed: changed, Entry: []Song{songA, songB}}
}

func TestNowPlayingOnlyClient(t *testing.T) {
	tr := newTracker(5 * time.Second)
	p := tr.Decide(t0, np(songA, 0), nil)
	if p == nil || p.Song.ID != "a" || !p.Start.Equal(t0) || p.Source != "nowplaying" {
		t.Fatalf("got %+v", p)
	}
	if !p.End.Equal(t0.Add(255 * time.Second)) {
		t.Fatalf("end %v", p.End)
	}
	// Two minutes later the start stays where it was.
	p = tr.Decide(t0.Add(2*time.Minute+10*time.Second), np(songA, 2), nil)
	if !p.Start.Equal(t0) {
		t.Fatalf("start moved to %v", p.Start)
	}
	// Aurral drops the entry: nothing playing.
	if p = tr.Decide(t0.Add(5*time.Minute), nil, nil); p != nil {
		t.Fatalf("want nil, got %+v", p)
	}
}

func TestReplayResetsStart(t *testing.T) {
	tr := newTracker(5 * time.Second)
	tr.Decide(t0, np(songA, 0), nil)
	later := t0.Add(3 * time.Minute)
	p := tr.Decide(later, np(songA, 0), nil)
	if !p.Start.Equal(later) {
		t.Fatalf("start %v, want %v", p.Start, later)
	}
}

func TestQueueSaverPauseClears(t *testing.T) {
	tr := newTracker(5 * time.Second)
	// Web player: now playing reported, queue saved every 5 s.
	if p := tr.Decide(t0, np(songA, 0), queue(songA, 0, t0)); p == nil || p.Source != "nowplaying" {
		t.Fatalf("got %+v", p)
	}
	p := tr.Decide(t0.Add(5*time.Second), np(songA, 0), queue(songA, 5000, t0.Add(5*time.Second)))
	if p == nil || p.Source != "queue" || !p.Start.Equal(t0) {
		t.Fatalf("got %+v", p)
	}
	// Paused at 12 s: one last save, then quiet.
	pause := t0.Add(12 * time.Second)
	tr.Decide(pause, np(songA, 0), queue(songA, 12000, pause))
	if p := tr.Decide(pause.Add(10*time.Second), np(songA, 0), queue(songA, 12000, pause)); p == nil {
		t.Fatal("cleared too early")
	}
	if p := tr.Decide(pause.Add(30*time.Second), np(songA, 0), queue(songA, 12000, pause)); p != nil {
		t.Fatalf("still playing after the queue went quiet: %+v", p)
	}
	// Resume a minute later: saves start again and the start time shifts.
	resume := pause.Add(60 * time.Second)
	tr.Decide(resume, np(songA, 1), queue(songA, 12000, resume))
	p = tr.Decide(resume.Add(5*time.Second), np(songA, 1), queue(songA, 17000, resume.Add(5*time.Second)))
	if p == nil || p.Source != "queue" || !p.Start.Equal(t0.Add(60*time.Second)) {
		t.Fatalf("after resume got %+v", p)
	}
}

func TestPocketPauseClearsAtOnce(t *testing.T) {
	tr := newTracker(5 * time.Second)
	// Pocket: queue saved every 30 s while playing.
	for i := 0; i <= 2; i++ {
		at := t0.Add(time.Duration(i) * 30 * time.Second)
		tr.Decide(at, np(songA, i/2), queue(songA, int64(i)*30000, at))
	}
	if p := tr.Decide(t0.Add(70*time.Second), np(songA, 1), queue(songA, 60000, t0.Add(60*time.Second))); p == nil || p.Source != "queue" {
		t.Fatalf("got %+v", p)
	}
	// Paused at 75 s: Pocket saves at once, 15 s after the last save.
	pause := t0.Add(75 * time.Second)
	if p := tr.Decide(pause, np(songA, 1), queue(songA, 75000, pause)); p != nil {
		t.Fatalf("still playing after the pause save: %+v", p)
	}
	// Resumed a minute later: the next save moves the position again.
	resume := pause.Add(62 * time.Second)
	p := tr.Decide(resume, np(songA, 2), queue(songA, 77000, resume))
	if p == nil || p.Source != "queue" || !p.Start.Equal(resume.Add(-77*time.Second)) {
		t.Fatalf("after resume got %+v", p)
	}
	// The pause did not stretch the 30 s rhythm.
	if tr.qInterval != 30*time.Second {
		t.Fatalf("interval %v", tr.qInterval)
	}
}

func TestQueueEditWhilePlayingKeepsShowing(t *testing.T) {
	tr := newTracker(5 * time.Second)
	for i := 0; i <= 2; i++ {
		at := t0.Add(time.Duration(i) * 30 * time.Second)
		tr.Decide(at, np(songA, 0), queue(songA, int64(i)*30000, at))
	}
	// A track added to the queue 10 s later is saved at once.
	edit := t0.Add(70 * time.Second)
	q := queue(songA, 70000, edit)
	q.Entry = append(q.Entry, Song{ID: "c"})
	if p := tr.Decide(edit, np(songA, 1), q); p == nil || p.Source != "queue" {
		t.Fatalf("got %+v", p)
	}
}

func TestQueueResumeAfterNowPlayingExpired(t *testing.T) {
	tr := newTracker(5 * time.Second)
	at := t0
	tr.Decide(at, nil, queue(songB, 1000, at))
	p := tr.Decide(at.Add(5*time.Second), nil, queue(songB, 6000, at.Add(5*time.Second)))
	if p == nil || p.Song.ID != "b" {
		t.Fatalf("got %+v", p)
	}
}

func TestStaleQueueOfOtherSongIgnored(t *testing.T) {
	tr := newTracker(5 * time.Second)
	// The web player was playing A and paused; Feishin now plays B.
	tr.Decide(t0, nil, queue(songA, 0, t0))
	tr.Decide(t0.Add(5*time.Second), nil, queue(songA, 5000, t0.Add(5*time.Second)))
	later := t0.Add(10 * time.Minute)
	p := tr.Decide(later, np(songB, 0), queue(songA, 5000, t0.Add(5*time.Second)))
	if p == nil || p.Song.ID != "b" || p.Source != "nowplaying" {
		t.Fatalf("got %+v", p)
	}
}

func TestNextTrackShowsBeforeSecondSave(t *testing.T) {
	tr := newTracker(5 * time.Second)
	tr.Decide(t0, np(songA, 0), queue(songA, 0, t0))
	tr.Decide(t0.Add(5*time.Second), np(songA, 0), queue(songA, 5000, t0.Add(5*time.Second)))
	next := t0.Add(255 * time.Second)
	p := tr.Decide(next, np(songB, 0), queue(songB, 0, next))
	if p == nil || p.Song.ID != "b" {
		t.Fatalf("got %+v", p)
	}
}

func TestSameShown(t *testing.T) {
	a := &Playing{Song: songA, Start: t0}
	if !sameShown(a, &Playing{Song: songA, Start: t0.Add(3 * time.Second)}) {
		t.Fatal("3 s drift should count as the same")
	}
	if sameShown(a, &Playing{Song: songA, Start: t0.Add(20 * time.Second)}) {
		t.Fatal("20 s shift should be resent")
	}
	if sameShown(a, nil) || !sameShown(nil, nil) {
		t.Fatal("nil handling")
	}
}

func TestDedupeArtists(t *testing.T) {
	for in, want := range map[string]string{
		"zetuv & zetuv":         "zetuv",
		"zetuv":                 "zetuv",
		"A & B":                 "A & B",
		"A, B & A":              "A, B",
		"A feat. B":             "A feat. B",
		"Radiohead & radiohead": "Radiohead",
	} {
		if got := dedupeArtists(in); got != want {
			t.Errorf("dedupeArtists(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDiscordFormatLeavesJPEGAlone(t *testing.T) {
	data := []byte{0xff, 0xd8, 0xff}
	out, ct, err := discordFormat(data, "image/jpeg")
	if err != nil || ct != "image/jpeg" || len(out) != 3 {
		t.Fatalf("got %d bytes, %q, %v", len(out), ct, err)
	}
	if _, _, err := discordFormat([]byte("not webp"), "image/webp"); err == nil {
		t.Fatal("broken webp should fail")
	}
}
