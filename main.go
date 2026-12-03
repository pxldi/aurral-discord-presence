// aurral-discord-presence sets a Discord "Listening to" status from what an
// Aurral account is playing. It polls Aurral's Subsonic API and talks to the
// Discord gateway with the account owner's user token.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

type config struct {
	aurralURL    string
	aurralUser   string
	aurralPass   string
	discordToken string
	clientID     string
	activityName string
	status       string
	fallbackURL  string
	poll         time.Duration
	healthAddr   string
	uguu         bool
	coverBaseURL string
	coverAddr    string
	showAlbum    bool
	showBadge    bool
	buttonLabel  string
	buttonURL    string
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func loadConfig() config {
	poll, err := time.ParseDuration(env("POLL_INTERVAL", "5s"))
	if err != nil || poll < time.Second {
		poll = 5 * time.Second
	}
	return config{
		aurralURL:    env("AURRAL_URL", "http://aurral.media.svc.cluster.local:3001"),
		aurralUser:   env("AURRAL_USER", ""),
		aurralPass:   os.Getenv("AURRAL_PASSWORD"),
		discordToken: env("DISCORD_TOKEN", ""),
		clientID:     env("DISCORD_CLIENT_ID", ""),
		activityName: env("ACTIVITY_NAME", "Aurral"),
		// The Navidrome plugin always sent "dnd"; kept so the status looks
		// the way it did before.
		status:      env("DISCORD_STATUS", "dnd"),
		fallbackURL: env("FALLBACK_IMAGE_URL", "https://raw.githubusercontent.com/lklynet/aurral/v3.2.0/frontend/public/icons/aurral-icon-512.png"),
		poll:        poll,
		healthAddr:  env("HEALTH_ADDR", ":8080"),
		// Aurral's covers are only reachable in the house; without the
		// upload, songs missing from the Cover Art Archive show no cover.
		uguu: env("COVER_UPLOAD", "uguu") == "uguu",
		// Public URL of this service's own cover host (port COVER_ADDR),
		// e.g. https://covers.example.org. Unset: the host stays off.
		coverBaseURL: env("COVER_BASE_URL", ""),
		coverAddr:    env("COVER_ADDR", ":8081"),
		// Experiments, off by default: the album as large_text (tooltip on
		// the cover, or a third line under the artist) and one button.
		showAlbum: env("SHOW_ALBUM", "false") == "true",
		// Aurral's icon as a badge on the cover, where Spotify has its logo.
		showBadge:   env("SHOW_BADGE", "false") == "true",
		buttonLabel: env("BUTTON_LABEL", ""),
		buttonURL:   env("BUTTON_URL", ""),
	}
}

func main() {
	level := slog.LevelInfo
	if strings.EqualFold(os.Getenv("LOG_LEVEL"), "debug") {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	cfg := loadConfig()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	var lastTick atomic.Int64
	lastTick.Store(time.Now().Unix())
	go serveHealth(cfg.healthAddr, cfg.poll, &lastTick, log)

	if cfg.aurralUser == "" || cfg.aurralPass == "" {
		log.Error("AURRAL_USER or AURRAL_PASSWORD is empty; nothing to poll until the secret is filled and the pod restarted")
		idle(ctx, &lastTick)
		return
	}

	aurral := &aurralClient{
		baseURL:  cfg.aurralURL,
		user:     cfg.aurralUser,
		password: cfg.aurralPass,
		http:     &http.Client{Timeout: 10 * time.Second},
	}

	var dc *discordClient
	var covers *coverResolver
	if cfg.discordToken == "" || cfg.clientID == "" {
		log.Warn("DISCORD_TOKEN or DISCORD_CLIENT_ID is empty; polling Aurral and logging only")
	} else {
		dc = &discordClient{token: cfg.discordToken, clientID: cfg.clientID, status: cfg.status, log: log}
		covers = &coverResolver{
			aurral: aurral,
			http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}},
			token:    cfg.discordToken,
			clientID: cfg.clientID,
			fallback: cfg.fallbackURL,
			uguu:     cfg.uguu,
			log:      log,
		}
		if cfg.coverBaseURL != "" {
			covers.host = newCoverHost(cfg.coverBaseURL)
			go serveCovers(cfg.coverAddr, covers.host, log)
			log.Info("serving covers", "addr", cfg.coverAddr, "base", cfg.coverBaseURL)
		}
	}

	r := &runner{cfg: cfg, log: log, aurral: aurral, discord: dc, covers: covers, tracker: newTracker(cfg.poll)}
	r.tracker.log = log
	r.run(ctx, &lastTick)
}

func idle(ctx context.Context, lastTick *atomic.Int64) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		lastTick.Store(time.Now().Unix())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// serveHealth answers /healthz with 200 while the poll loop keeps ticking.
func serveHealth(addr string, poll time.Duration, lastTick *atomic.Int64, log *slog.Logger) {
	limit := 6*poll + 30*time.Second
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		if time.Since(time.Unix(lastTick.Load(), 0)) > limit {
			http.Error(w, "poll loop stalled", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		log.Error("health server stopped", "err", err)
	}
}

type runner struct {
	cfg     config
	log     *slog.Logger
	aurral  *aurralClient
	discord *discordClient
	covers  *coverResolver
	tracker *tracker

	shown     *Playing // what Discord currently shows
	decided   *Playing // last decision, for logging changes
	failSince time.Time
	nextTry   time.Time
	backoff   time.Duration
	authLog   time.Time
}

func (r *runner) run(ctx context.Context, lastTick *atomic.Int64) {
	r.log.Info("polling Aurral", "url", r.cfg.aurralURL, "every", r.cfg.poll)
	t := time.NewTicker(r.cfg.poll)
	defer t.Stop()
	for {
		lastTick.Store(time.Now().Unix())
		r.tick(ctx)
		select {
		case <-ctx.Done():
			r.shutdown()
			return
		case <-t.C:
		}
	}
}

func (r *runner) shutdown() {
	if r.discord != nil && r.discord.connected() {
		// A pod that dies with the session open leaves the last track up
		// until the next play, so clear it on the way out.
		r.log.Info("shutting down, clearing activity")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r.discord.Clear(ctx)
	}
}

func (r *runner) tick(ctx context.Context) {
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	np, err := r.aurral.NowPlaying(pctx)
	var q *PlayQueue
	if err == nil {
		q, err = r.aurral.PlayQueue(pctx)
	}
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if r.failSince.IsZero() {
			r.failSince = time.Now()
		}
		r.log.Warn("polling Aurral failed", "err", err)
		// Keep what is shown through short outages; clear after two minutes.
		if time.Since(r.failSince) > 2*time.Minute {
			r.apply(ctx, nil)
		}
		return
	}
	r.failSince = time.Time{}

	want := r.tracker.Decide(time.Now(), np, q)
	if !sameShown(want, r.decided) {
		if want == nil {
			r.log.Info("nothing playing")
		} else {
			r.log.Info("playing", "artist", want.Song.Artist, "title", want.Song.Title,
				"source", want.Source, "started", want.Start.Format(time.TimeOnly))
		}
	}
	r.decided = want
	r.apply(ctx, want)
}

// apply brings Discord in line with want.
func (r *runner) apply(ctx context.Context, want *Playing) {
	r.decided = want
	if r.discord == nil {
		return
	}
	if want == nil {
		if r.shown != nil || r.discord.connected() {
			r.log.Info("clearing activity")
			r.discord.Clear(ctx)
		}
		r.shown = nil
		return
	}
	if time.Now().Before(r.nextTry) {
		return
	}
	opened, err := r.discord.ensure(ctx)
	if err != nil {
		r.connectFailed(err)
		return
	}
	r.backoff = 0
	if opened {
		r.shown = nil
	}
	if sameShown(want, r.shown) {
		return
	}

	s := want.Song
	a := activity{
		Name:              r.cfg.activityName,
		Type:              2, // Listening
		Details:           s.Title,
		State:             dedupeArtists(s.Artist),
		Application:       r.cfg.clientID,
		StatusDisplayType: statusDisplayState,
		Timestamps:        activityTimestamps{Start: want.Start.UnixMilli()},
	}
	if r.cfg.showAlbum {
		a.Assets.LargeText = s.Album
	}
	if r.cfg.buttonLabel != "" && r.cfg.buttonURL != "" {
		a.Buttons = []string{truncateButton(r.cfg.buttonLabel)}
		a.Metadata = &activityMetadata{ButtonURLs: []string{r.cfg.buttonURL}}
	}
	img, isCover := r.covers.Image(ctx, s)
	a.Assets.LargeImage = img
	if isCover && r.cfg.showBadge {
		a.Assets.SmallImage = r.covers.Badge(ctx)
		if a.Assets.SmallImage != "" {
			a.Assets.SmallText = r.cfg.activityName
		}
	}
	if !want.End.IsZero() {
		a.Timestamps.End = want.End.UnixMilli()
	}
	r.log.Info("sending activity", "artist", s.Artist, "title", s.Title, "cover", isCover)
	if err := r.discord.SetActivity(ctx, a); err != nil {
		r.log.Warn("sending activity failed", "err", err)
		return
	}
	r.shown = want
}

func (r *runner) connectFailed(err error) {
	if errors.Is(err, errAuthFailed) {
		if time.Since(r.authLog) > 10*time.Minute {
			r.log.Error("Discord rejected DISCORD_TOKEN; presence is off until the token is replaced and the pod restarted")
			r.authLog = time.Now()
		}
		return
	}
	if r.backoff == 0 {
		r.backoff = 10 * time.Second
	} else if r.backoff < 5*time.Minute {
		r.backoff *= 2
	}
	r.nextTry = time.Now().Add(r.backoff)
	r.log.Warn("connecting to Discord failed", "err", err, "retry_in", r.backoff)
}

// truncateButton keeps a button label within Discord's 32 characters.
func truncateButton(s string) string {
	r := []rune(s)
	if len(r) <= 32 {
		return s
	}
	return string(r[:31]) + "…"
}
