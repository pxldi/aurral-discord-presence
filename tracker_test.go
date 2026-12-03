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

// saveEvery feeds the tracker a queue saved every step while songA plays,
// from 0 to end, with a poll between saves, and returns the last result.
func saveEvery(tr *tracker, step, end time.Duration) *Playing {
	var p *Playing
	for at := time.Duration(0); at <= end; at += step {
		now := t0.Add(at)
		p = tr.Decide(now, np(songA, int(at/time.Minute)), queue(songA, at.Milliseconds(), now))
	}
	return p
}

func TestQueueSaverPauseClears(t *testing.T) {
	tr := newTracker(5 * time.Second)
	// Pocket saves every 30 s while playing.
	if p := saveEvery(tr, 30*time.Second, 90*time.Second); p == nil || p.Source != "queue" || !p.Start.Equal(t0) {
		t.Fatalf("got %+v", p)
	}
	// Paused at 100 s: one last save, then quiet.
	pause := t0.Add(100 * time.Second)
	if p := tr.Decide(pause, np(songA, 1), queue(songA, 100000, pause)); p == nil {
		t.Fatal("the pause save alone cleared the status")
	}
	if p := tr.Decide(pause.Add(60*time.Second), np(songA, 2), queue(songA, 100000, pause)); p == nil {
		t.Fatal("cleared too early")
	}
	if p := tr.Decide(pause.Add(85*time.Second), np(songA, 3), queue(songA, 100000, pause)); p != nil {
		t.Fatalf("still playing after the queue went quiet: %+v", p)
	}
	// Resumed a minute later: the next save moves the position again.
	resume := pause.Add(120 * time.Second)
	p := tr.Decide(resume, np(songA, 3), queue(songA, 102000, resume))
	if p == nil || p.Source != "queue" || !p.Start.Equal(resume.Add(-102*time.Second)) {
		t.Fatalf("after resume got %+v", p)
	}
}

// The client seen live on 2026-12-03 saves every 5 s.
func TestFiveSecondSaverPauseClears(t *testing.T) {
	tr := newTracker(5 * time.Second)
	if p := saveEvery(tr, 5*time.Second, 40*time.Second); p == nil || p.Source != "queue" {
		t.Fatalf("got %+v", p)
	}
	pause := t0.Add(42 * time.Second)
	tr.Decide(pause, np(songA, 0), queue(songA, 42000, pause))
	if p := tr.Decide(pause.Add(10*time.Second), np(songA, 0), queue(songA, 42000, pause)); p == nil {
		t.Fatal("cleared too early")
	}
	if p := tr.Decide(pause.Add(25*time.Second), np(songA, 1), queue(songA, 42000, pause)); p != nil {
		t.Fatalf("still playing 25 s after the pause: %+v", p)
	}
}

// The trace from 2026-12-03: a save at the track change, one more a few
// seconds in, then nothing for three minutes while the track played.
func TestStartSavesDoNotClear(t *testing.T) {
	tr := newTracker(5 * time.Second)
	tr.Decide(t0, np(songA, 0), queue(songA, 0, t0))
	tr.Decide(t0.Add(5*time.Second), np(songA, 0), queue(songA, 5000, t0.Add(5*time.Second)))
	for at := 10 * time.Second; at < 177*time.Second; at += 5 * time.Second {
		if p := tr.Decide(t0.Add(at), np(songA, int(at/time.Minute)), queue(songA, 5000, t0.Add(5*time.Second))); p == nil {
			t.Fatalf("blank at +%v", at)
		}
	}
	for _, at := range []time.Duration{177 * time.Second, 182 * time.Second, 187 * time.Second} {
		saved := min(at, 182*time.Second)
		if p := tr.Decide(t0.Add(at), np(songA, 2), queue(songA, saved.Milliseconds(), t0.Add(saved))); p == nil {
			t.Fatalf("blank at +%v", at)
		}
	}
}

// An off-rhythm save while playing (buffering, a skip back in the queue
// view) must not count as the pause save.
func TestExtraSaveWhilePlayingKeepsShowing(t *testing.T) {
	tr := newTracker(5 * time.Second)
	saveEvery(tr, 30*time.Second, 60*time.Second)
	extra := t0.Add(68 * time.Second)
	if p := tr.Decide(extra, np(songA, 1), queue(songA, 68000, extra)); p == nil {
		t.Fatal("cleared on an extra save")
	}
	for at := 73 * time.Second; at < 98*time.Second; at += 5 * time.Second {
		if p := tr.Decide(t0.Add(at), np(songA, 1), queue(songA, 68000, extra)); p == nil {
			t.Fatalf("blank at +%v", at)
		}
	}
	next := t0.Add(98 * time.Second)
	if p := tr.Decide(next, np(songA, 1), queue(songA, 98000, next)); p == nil || p.Source != "queue" {
		t.Fatalf("got %+v", p)
	}
}

// A background tab saved after a long gap once. Later 30 s saves must still
// count as playing.
func TestLongGapDoesNotBreakLaterSaves(t *testing.T) {
	tr := newTracker(5 * time.Second)
	saveEvery(tr, 30*time.Second, 60*time.Second)
	at := 230 * time.Second
	tr.Decide(t0.Add(at), np(songA, 3), queue(songA, at.Milliseconds(), t0.Add(at)))
	for i := 1; i <= 3; i++ {
		at += 30 * time.Second
		if p := tr.Decide(t0.Add(at), np(songA, 4), queue(songA, at.Milliseconds(), t0.Add(at))); p == nil || p.Source != "queue" {
			t.Fatalf("save %d: got %+v", i, p)
		}
	}
	if tr.qInterval != 30*time.Second {
		t.Fatalf("interval %v", tr.qInterval)
	}
}

func TestQueueEditWhilePlayingKeepsShowing(t *testing.T) {
	tr := newTracker(5 * time.Second)
	saveEvery(tr, 30*time.Second, 60*time.Second)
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
