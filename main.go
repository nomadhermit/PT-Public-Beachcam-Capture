// Beachcam frame/video capture, ported from beachcam-capturev2.sh.
//
// CLI:
//   beachcam-capture                # no flags: prints help, runs nothing
//   beachcam-capture -i 10 -f Barra # 10 frames, name filter
//   beachcam-capture -v 30          # 30s video from every Beachcam
//
// Web frontend (form-driven runs + captures browser):
//   beachcam-capture -serve 127.0.0.1:8080
//
// Flags: -i frames, -fps spacing, -v seconds, -f filter, -j parallel,
//        -timeout limit, -playlist path, -dry-run, -serve address
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	playlistURL = "https://raw.githubusercontent.com/LITUATUI/M3UPT/refs/heads/main/M3U/M3UPT.m3u"
	userAgent   = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36"
	maxAge      = 24 * time.Hour
	defaultFps  = "1/8" // one frame every 8 seconds; overridable with -fps
	capturesDir = "captures"
	thumbsDir   = ".thumbs" // cached gallery thumbnails, mirroring the captures tree
	thumbWidth  = 200       // px; keeps a 1000-file gallery light on one page
)

type stream struct {
	name string
	url  string
}

// options mirrors the command-line flags; the web form produces the same struct.
type options struct {
	mode        string
	frames      int
	seconds     int
	filter      string
	parallel    int
	hardTimeout time.Duration
	playlist    string
	dryRun      bool
	fps         string
}

// logger receives one line per event; the console prints them, the web
// frontend keeps them for the live log panel.
type logger interface {
	printf(format string, args ...any)
}

type consoleLogger struct{}

func (consoleLogger) printf(format string, args ...any) {
	fmt.Printf("[%s] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// counters are shared between the worker pool and whoever reports progress.
type counters struct {
	total, done, failed, started atomic.Int64
}

// fpsInterval converts an ffmpeg fps value ("1/8", "2", "1/10") into the
// seconds between frames, so the time budget follows the chosen spacing.
// ok=false for anything ffmpeg would not accept, which is how -fps is checked.
func fpsInterval(v string) (secs float64, ok bool) {
	num, den, hasDen := strings.Cut(v, "/")
	n, err := strconv.Atoi(num)
	if err != nil || n <= 0 {
		return 0, false
	}
	if !hasDen {
		return 1 / float64(n), true
	}
	d, err := strconv.Atoi(den)
	if err != nil || d <= 0 {
		return 0, false
	}
	return float64(d) / float64(n), true
}

// helpFlags prints the flags in task order (what to capture, which cams, how to
// run it, preview/web) instead of flag.PrintDefaults' alphabetical dump.
func helpFlags(groups [][2]string) {
	for _, g := range groups {
		fmt.Println(g[0])
		for _, name := range strings.Fields(g[1]) {
			f := flag.Lookup(name)
			if f == nil {
				continue
			}
			if f.DefValue == "" || f.DefValue == "false" {
				fmt.Printf("      -%s\n          %s\n", name, f.Usage)
			} else {
				fmt.Printf("      -%s\n          %s (default %s)\n", name, f.Usage, f.DefValue)
			}
		}
	}
}

func main() {
	frameCount := flag.Int("i", 4, "frames to capture (frame mode)")
	videoSeconds := flag.Int("v", 0, "capture N seconds of video (overrides frame mode)")
	filter := flag.String("f", "", "filter cams by literal name, case-insensitive")
	parallel := flag.Int("j", 3, "concurrent captures")
	hardTimeout := flag.Duration("timeout", 0, "hard limit per capture; it adds headroom, never cuts a capture short")
	playlistPath := flag.String("playlist", "playlist.m3u", "cached playlist location")
	dryRun := flag.Bool("dry-run", false, "print matched streams, do not run ffmpeg")
	serveAddr := flag.String("serve", "", "host the web frontend on this address (e.g. 127.0.0.1:8080); the CLI run is skipped")
	fpsFlag := flag.String("fps", defaultFps, "frame spacing as an ffmpeg fps value, e.g. 1/8 = one frame every 8 seconds")
	flag.Parse()

	// No flags means the user asked for nothing specific, so show help rather
	// than capturing every Beachcam with the defaults.
	set := 0
	flag.Visit(func(f *flag.Flag) { set++ })
	if set == 0 {
		fmt.Println("no flags given, so no capture was run. Examples:")
		fmt.Println("  beachcam-capture -i 10 -f Barra        # 10 frames, name filter")
		fmt.Println("  beachcam-capture -v 30                 # 30s video from every Beachcam")
		fmt.Println("  beachcam-capture -dry-run -f Barra     # list matches, no ffmpeg")
		fmt.Println("  beachcam-capture -serve 127.0.0.1:8080 # web frontend on that port")
		fmt.Println("flags, in the order you are most likely to need them (defaults shown):")
		helpFlags([][2]string{
			{"1. What to capture (pick one):", "v i fps"},
			{"2. Which cams:", "f"},
			{"3. How to run it:", "j timeout"},
			{"4. Preview, plumbing, web:", "dry-run playlist serve"},
		})
		os.Exit(0)
	}

	base := options{
		mode:        "frames",
		frames:      *frameCount,
		seconds:     *videoSeconds,
		filter:      *filter,
		parallel:    *parallel,
		hardTimeout: *hardTimeout,
		playlist:    *playlistPath,
		dryRun:      *dryRun,
		fps:         *fpsFlag,
	}
	if _, ok := fpsInterval(base.fps); !ok {
		fmt.Printf("warning: -fps %q is not a valid fps value; using %s\n", base.fps, defaultFps)
		base.fps = defaultFps
	}
	if base.parallel < 1 {
		fmt.Fprintln(os.Stderr, "ERROR: -j must be >= 1")
		os.Exit(2)
	}
	if base.seconds > 0 {
		base.mode = "video"
	}

	// A -timeout below the capture duration is a self-contradictory config:
	// warn, because the clamp will ignore it and every cam runs full length.
	if base.hardTimeout > 0 {
		needed := time.Duration(base.seconds) * time.Second
		if base.mode != "video" {
			// frames * (seconds per frame) is the stream span the run needs.
			interval, ok := fpsInterval(base.fps)
			if !ok {
				interval = 8
			}
			needed = time.Duration(float64(base.frames) * interval * float64(time.Second))
		}
		if base.hardTimeout < needed {
			fmt.Printf("warning: -timeout %s is below the %s capture time (%s); it will not cut captures short\n",
				base.hardTimeout, base.mode, needed)
		}
	}

	if _, err := exec.LookPath("ffmpeg"); err != nil {
		fmt.Fprintln(os.Stderr, "Error: ffmpeg is not installed or not in your PATH.")
		os.Exit(1)
	}

	if *serveAddr != "" {
		logf("web frontend on http://%s (form-driven runs + captures browser)", *serveAddr)
		if err := serve(*serveAddr, base); err != nil {
			logf("server: %v", err)
			os.Exit(1)
		}
		return
	}

	c := &counters{}
	if err := runCapture(base, consoleLogger{}, c, context.Background()); err != nil {
		logf("run failed: %v", err)
		os.Exit(1)
	}
	logf("completed: %d ok, %d failed (of %d)", c.total.Load()-c.failed.Load(), c.failed.Load(), c.total.Load())
	if c.failed.Load() > 0 {
		os.Exit(1)
	}
}

// runCapture does one full run: refresh playlist, find streams, capture them
// in parallel, and report through the logger. Both CLI and web use it. The
// context ends the run early when it is cancelled.
func runCapture(o options, lg logger, c *counters, ctx context.Context) error {
	// Day is computed once per run: the output dir cannot drift at midnight.
	day := time.Now().Format("2006-01-02")
	outDir := filepath.Join(capturesDir, day)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("cannot create %s: %w", outDir, err)
	}

	if err := ensurePlaylist(o.playlist, lg); err != nil {
		return fmt.Errorf("playlist: %w", err)
	}
	streams, err := parseStreams(o.playlist, o.filter)
	if err != nil {
		return fmt.Errorf("playlist parse: %w", err)
	}

	c.total.Store(int64(len(streams)))
	c.done.Store(0)
	c.failed.Store(0)
	c.started.Store(0)

	if len(streams) == 0 {
		lg.printf("no beachcams found matching filter %q", o.filter)
		return nil
	}
	lg.printf("found %d beachcam(s) -> starting capture (mode=%s)", len(streams), o.mode)

	if o.dryRun {
		for _, s := range streams {
			lg.printf("%s %s", s.name, s.url)
		}
		return nil
	}

	jobs := make(chan stream)
	var wg sync.WaitGroup
	for i := 0; i < o.parallel; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for s := range jobs {
				// A frame run takes frames*8 seconds, so log the start too:
				// without it the web log looks frozen for the whole first batch.
				n := c.started.Add(1)
				lg.printf("[%d/%d] > %s", n, c.total.Load(), s.name)
				note, err := capture(s, ctx, o.mode, o.frames, o.seconds, o.hardTimeout, o.fps, outDir)
				d := c.done.Add(1)
				if err != nil {
					c.failed.Add(1)
					lg.printf("[%d/%d] x %s: %v", d, c.total.Load(), s.name, err)
					continue
				}
				lg.printf("[%d/%d] + %s: %s", d, c.total.Load(), s.name, note)
			}
		}()
	}
	// Feed the pool, stopping as soon as the run context is cancelled.
dispatch:
	for _, s := range streams {
		select {
		case jobs <- s:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(jobs)
	wg.Wait()

	if ctx.Err() == context.Canceled {
		lg.printf("cancelled: %d started, %d ok, %d failed (of %d)",
			c.started.Load(), c.total.Load()-c.failed.Load(), c.failed.Load(), c.total.Load())
		return nil
	}
	lg.printf("completed: %d ok, %d failed (of %d)", c.total.Load()-c.failed.Load(), c.failed.Load(), c.total.Load())
	return nil
}

// capture runs one ffmpeg invocation and verifies the output. The parent
// context lets a web cancel kill an in-flight ffmpeg, so a cancel takes effect
// within a second instead of waiting for every capture to run its full length.
func capture(s stream, parent context.Context, mode string, frames, seconds int, hardTimeout time.Duration, fps, outDir string) (string, error) {
	budget := time.Duration(seconds)*time.Second + 60*time.Second
	if mode != "video" {
		// fps is the spacing ffmpeg applies, so the run needs frames*spacing.
		interval, ok := fpsInterval(fps)
		if !ok {
			interval = 8
		}
		budget = time.Duration(float64(frames)*interval*float64(time.Second)) + 60*time.Second
	}
	// -timeout can only add headroom, never cut the capture short.
	if hardTimeout > budget {
		budget = hardTimeout
	}

	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()

	// "MST" is the Go layout token for the host's zone abbreviation, so the
	// filename ends with the local time zone, e.g. "2026-12-29_15-04-05 (EST)".
	ts := time.Now().Format("2006-01-02_15-04-05 (MST)")
	// -ss before -i: fast, keyframe-aligned seek, works with -c copy.
	args := []string{
		"-nostdin", "-y",
		"-reconnect", "1",
		"-reconnect_streamed", "1",
		"-reconnect_delay_max", "5",
		"-headers", "Referer: https://www.iol.pt/\r\n",
		"-user_agent", userAgent,
		"-ss", "1.5",
		"-i", s.url,
		"-loglevel", "error",
	}

	if mode == "video" {
		out := filepath.Join(outDir, fmt.Sprintf("%s-%s.mp4", s.name, ts))
		// +faststart moves the moov atom to the head of the file. Without it,
		// browsers cannot read metadata until the whole file has downloaded, so
		// gallery thumbnails stay blank and the popup shows a black stage.
		args = append(args, "-t", strconv.Itoa(seconds), "-c", "copy", "-movflags", "+faststart", out)
		if err := runFFmpeg(ctx, args, budget); err != nil {
			os.Remove(out)
			return "", err
		}
		sz := fileSize(out)
		if sz == 0 {
			os.Remove(out)
			return "", fmt.Errorf("empty file")
		}
		return fmt.Sprintf("video, %s", humanSize(sz)), nil
	}

	pattern := filepath.Join(outDir, fmt.Sprintf("%s-%s_%%03d.jpg", s.name, ts))
	args = append(args, "-frames:v", strconv.Itoa(frames), "-vf", "fps="+fps, "-q:v", "2", pattern)
	if err := runFFmpeg(ctx, args, budget); err != nil {
		return "", err
	}
	// Tight glob on this run's own files, not a loose prefix match.
	matches, err := filepath.Glob(filepath.Join(outDir, s.name+"-"+ts+"_"+"*.jpg"))
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("no frames captured")
	}
	return fmt.Sprintf("%d frames", len(matches)), nil
}

// runFFmpeg runs ffmpeg with a deadline and returns ffmpeg's own error text
// on failure, so a failed capture says why.
func runFFmpeg(ctx context.Context, args []string, budget time.Duration) error {
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = io.Discard
	if err := cmd.Run(); err != nil {
		detail := lastLine(stderr.String())
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("timed out after %s%s", budget, suffix(detail))
		}
		if ctx.Err() == context.Canceled {
			return fmt.Errorf("cancelled while capturing%s", suffix(detail))
		}
		return fmt.Errorf("%v%s", err, suffix(detail))
	}
	return nil
}

func suffix(detail string) string {
	if detail == "" {
		return ""
	}
	return ": " + detail
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\r\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1fM", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0fK", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%dB", n)
	}
}

// ensurePlaylist downloads the M3U list when the cached copy is missing or stale,
// and rejects a body that is not a real playlist. Progress goes through the
// logger so the web log shows what a run is doing; a stalled download is cut
// off after 20s instead of hanging the run with nothing visible on screen.
func ensurePlaylist(path string, lg logger) error {
	if st, err := os.Stat(path); err == nil {
		age := time.Since(st.ModTime())
		if age <= maxAge {
			lg.printf("playlist: cached copy is %s old, using it", age.Round(time.Second))
			return nil
		}
		lg.printf("playlist: cached copy is %s old, refreshing", age.Round(time.Second))
	} else {
		lg.printf("playlist: no cached copy, downloading")
	}
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Get(playlistURL)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("playlist HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if !bytes.Contains(body, []byte("#EXTM3U")) {
		return fmt.Errorf("downloaded body is not an M3U playlist")
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	lg.printf("playlist refreshed (%d bytes)", len(body))
	return nil
}

// Allowed in a filename: any Unicode letter (so accents, cedillas, and
// diacritics survive) plus digits, underscore, and hyphen. Runs of anything
// else collapse into a single underscore.
var sanitize = regexp.MustCompile(`[^\p{L}\p{N}_-]+`)

// foldMap maps accented letters to their base ASCII letter, so a filter typed
// without accents ("Sao") matches a name that carries them ("São").
var foldMap = map[rune]rune{
	'á': 'a', 'à': 'a', 'â': 'a', 'ã': 'a', 'ä': 'a', 'ā': 'a', 'å': 'a',
	'é': 'e', 'è': 'e', 'ê': 'e', 'ë': 'e', 'ē': 'e',
	'í': 'i', 'ì': 'i', 'î': 'i', 'ï': 'i', 'ī': 'i',
	'ó': 'o', 'ò': 'o', 'ô': 'o', 'õ': 'o', 'ö': 'o', 'ō': 'o',
	'ú': 'u', 'ù': 'u', 'û': 'u', 'ü': 'u', 'ū': 'u',
	'ý': 'y', 'ÿ': 'y',
	'ç': 'c', 'č': 'c',
	'ñ': 'n', 'ń': 'n',
	'ş': 's', 'š': 's',
	'ț': 't',
}

// fold lowercases and strips diacritics, giving a comparison key for filtering.
func fold(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if m, ok := foldMap[r]; ok {
			b.WriteRune(m)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// nameMatches applies the filter to a stream name: every whitespace-separated
// word must appear in the name as a literal, case-insensitive substring. A
// filter like "Barra Norte" keeps names containing both words, so one box can
// express "all of these" instead of a single substring. Matching is accent
// agnostic: "Sao" finds "São".
func nameMatches(name, filter string) bool {
	if filter == "" {
		return true
	}
	lname := fold(name)
	for _, w := range strings.Fields(filter) {
		if !strings.Contains(lname, fold(w)) {
			return false
		}
	}
	return true
}

// parseStreams pulls Beachcam entries, keeping the #EXTINF name, and applies
// the filter as literal, case-insensitive words that must all be present.
func parseStreams(path, filter string) ([]stream, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []stream
	var metadata string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "#EXTINF") {
			if strings.Contains(line, `group-title="Beachcam"`) {
				metadata = line
			}
			continue
		}
		if metadata == "" {
			continue
		}
		if strings.HasPrefix(line, "http://") || strings.HasPrefix(line, "https://") {
			name := sanitizeName(metadata)
			if nameMatches(name, filter) {
				out = append(out, stream{name: name, url: line})
			}
			metadata = ""
		}
	}
	return out, scanner.Err()
}

// sanitizeName takes the display name after the last comma of #EXTINF and
// reduces it to filename-safe characters.
func sanitizeName(meta string) string {
	if i := strings.LastIndex(meta, ","); i >= 0 {
		meta = meta[i+1:]
	}
	name := strings.Trim(sanitize.ReplaceAllString(meta, "_"), "_")
	if name == "" {
		return "beachcam_unknown"
	}
	return name
}

func logf(format string, args ...any) {
	fmt.Printf("[%s] %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
}

// ------------------------------- web frontend ------------------------------

type galleryFile struct {
	Name     string `json:"name"`
	Path     string `json:"path"` // relative to captures/, served as /captures/<path>
	Size     int64  `json:"size"`
	Kind     string `json:"kind"` // image | video
	Thumb    string `json:"thumb"`      // relative to .thumbs/, served as /thumbs/<thumb>
	HasThumb bool   `json:"has_thumb"`  // true when the cached thumbnail exists
}

type galleryDir struct {
	Name  string        `json:"name"`
	Files []galleryFile `json:"files"`
}

type status struct {
	Running    bool     `json:"running"`
	Total      int64    `json:"total"`
	Started    int64    `json:"started"`
	Done       int64    `json:"done"`
	Failed     int64    `json:"failed"`
	Lines      []string `json:"lines"`
	Indexing   bool     `json:"indexing"`
	IndexTotal int64    `json:"index_total"`
	IndexDone  int64    `json:"index_done"`
}

// webState tracks one run at a time; a second request is refused while running.
// The thumbnail index runs in the background and is reported separately.
type webState struct {
	mu        sync.Mutex
	running   bool
	c         *counters
	lines     []string
	cancel    context.CancelFunc
	indexing  bool
	indexCancel context.CancelFunc
	indexTotal atomic.Int64
	indexDone  atomic.Int64
}

func (w *webState) printf(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lines = append(w.lines, fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...)))
}

func (w *webState) start(c *counters, cancel context.CancelFunc) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.running {
		return false
	}
	w.running = true
	w.c = c
	w.lines = nil
	w.cancel = cancel
	return true
}

func (w *webState) finish() {
	w.mu.Lock()
	w.running = false
	w.cancel = nil
	w.mu.Unlock()
}

// cancelRun stops the current run: no new captures start and in-flight ffmpeg
// processes are killed. Returns false when no run is in progress.
func (w *webState) cancelRun() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.running || w.cancel == nil {
		return false
	}
	w.cancel()
	return true
}

// startIndex marks an indexing pass as running and returns false when a pass is
// already in flight, so finishing runs cannot stack two indexers.
func (w *webState) startIndex(total int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.indexing {
		return false
	}
	w.indexing = true
	w.indexTotal.Store(int64(total))
	w.indexDone.Store(0)
	return true
}

// setIndexCancel stores the pass's cancel function so a capture run can stop it.
func (w *webState) setIndexCancel(c context.CancelFunc) {
	w.mu.Lock()
	w.indexCancel = c
	w.mu.Unlock()
}

// cancelIndex stops the current pass; captures take priority over thumbnails, so
// starting a run kills in-flight ffmpeg thumbnail jobs.
func (w *webState) cancelIndex() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.indexCancel != nil {
		w.indexCancel()
	}
}

func (w *webState) endIndex() {
	w.mu.Lock()
	w.indexing = false
	w.indexCancel = nil
	w.mu.Unlock()
}

// ensureIndex starts a background thumbnail pass at startup and after each run.
func (w *webState) ensureIndex(root string) {
	w.mu.Lock()
	if w.indexing {
		w.mu.Unlock()
		return
	}
	w.mu.Unlock()
	go indexThumbs(root, w)
}

func (w *webState) snapshot() status {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := status{
		Running:    w.running,
		Lines:      w.lines,
		Indexing:   w.indexing,
		IndexTotal: w.indexTotal.Load(),
		IndexDone:  w.indexDone.Load(),
	}
	if s.Lines == nil {
		// A nil slice encodes as JSON null, which breaks s.lines.join(...).
		s.Lines = []string{}
	}
	if w.c != nil {
		s.Total, s.Started, s.Done, s.Failed = w.c.total.Load(), w.c.started.Load(), w.c.done.Load(), w.c.failed.Load()
	}
	return s
}

// serve exposes: the form page, /api/run, /api/status, /api/gallery, and the
// captures tree as a read-only file server.
func serve(addr string, base options) error {
	st := &webState{}
	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(indexHTML))
	})

	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, st.snapshot())
	})

	mux.HandleFunc("/api/gallery", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, buildGallery(capturesDir))
	})

	mux.HandleFunc("/api/run", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		o := formOptions(r, base)
		c := &counters{}
		runCtx, cancel := context.WithCancel(context.Background())
		if !st.start(c, cancel) {
			cancel()
			http.Error(w, "a run is already in progress", http.StatusConflict)
			return
		}
		st.printf("run queued: mode=%s frames=%d fps=%s seconds=%d filter=%q parallel=%d dry-run=%v",
			o.mode, o.frames, o.fps, o.seconds, o.filter, o.parallel, o.dryRun)
		// Captures outrank thumbnails: stop any indexing pass so ffmpeg jobs
		// for the run get the CPU and the network.
		st.cancelIndex()
		go func() {
			defer cancel()
			if err := runCapture(o, st, c, runCtx); err != nil {
				st.printf("run failed: %v", err)
			}
			st.finish()
			// New captures need posters; the pass is a no-op when nothing is
			// pending.
			st.ensureIndex(capturesDir)
		}()
		w.WriteHeader(http.StatusAccepted)
	})

	mux.HandleFunc("/api/cancel", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		if !st.cancelRun() {
			http.Error(w, "no run in progress", http.StatusConflict)
			return
		}
		st.printf("cancel requested: stopping dispatch and killing in-flight ffmpeg")
		w.WriteHeader(http.StatusAccepted)
	})

	mux.Handle("/captures/", http.StripPrefix("/captures/", http.FileServer(http.Dir(capturesDir))))
	mux.Handle("/thumbs/", http.StripPrefix("/thumbs/", http.FileServer(http.Dir(filepath.Join(capturesDir, thumbsDir)))))

	// Warm the cache on startup so a large library becomes browsable without a
	// manual refresh; new captures trigger a pass after each run.
	st.ensureIndex(capturesDir)

	srv := &http.Server{Addr: addr, Handler: mux}
	return srv.ListenAndServe()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		fmt.Fprintln(os.Stderr, "json encode:", err)
	}
}

// formOptions turns the submitted form into options, starting from the
// command-line defaults.
func formOptions(r *http.Request, base options) options {
	o := base
	if r.FormValue("mode") == "video" {
		o.mode = "video"
	} else {
		o.mode = "frames"
	}
	if n, err := strconv.Atoi(r.FormValue("frames")); err == nil && n > 0 {
		o.frames = n
	}
	if n, err := strconv.Atoi(r.FormValue("seconds")); err == nil && n > 0 {
		o.seconds = n
	}
	if n, err := strconv.Atoi(r.FormValue("parallel")); err == nil && n > 0 {
		o.parallel = n
	}
	// Empty fps field keeps the default spacing; a valid value overrides it,
	// and an invalid one is ignored rather than passed to ffmpeg.
	if f := strings.TrimSpace(r.FormValue("fps")); f != "" {
		if _, ok := fpsInterval(f); ok {
			o.fps = f
		}
	}
	o.filter = r.FormValue("filter")
	if d, err := time.ParseDuration(r.FormValue("timeout")); err == nil {
		o.hardTimeout = d
	}
	o.dryRun = r.FormValue("dry") == "on"
	return o
}

// buildGallery lists date folders (newest first) with the images and videos
// inside them. Paths stay relative to captures/ so the browser can fetch them.
func buildGallery(root string) []galleryDir {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []galleryDir
	// ReadDir sorts by name; date names sort lexicographically, so walking
	// backwards gives the newest folder first.
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if !e.IsDir() {
			continue
		}
		// The thumbnail cache lives inside captures/, so skip hidden dirs.
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dir := filepath.Join(root, e.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		var g []galleryFile
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			var kind string
			switch strings.ToLower(filepath.Ext(f.Name())) {
			case ".jpg", ".jpeg", ".png":
				kind = "image"
			case ".mp4", ".mkv", ".webm":
				kind = "video"
			default:
				continue
			}
			info, err := f.Info()
			if err != nil {
				continue
			}
			rel, err := filepath.Rel(root, filepath.Join(dir, f.Name()))
			if err != nil {
				continue
			}
			relSlash := filepath.ToSlash(rel)
			thumbRel := relSlash + ".jpg"
			_, terr := os.Stat(filepath.Join(root, thumbsDir, filepath.FromSlash(thumbRel)))
			g = append(g, galleryFile{
				Name: f.Name(), Path: relSlash, Size: info.Size(), Kind: kind,
				Thumb: thumbRel, HasThumb: terr == nil,
			})
		}
		if len(g) == 0 {
			continue
		}
		out = append(out, galleryDir{Name: e.Name(), Files: g})
	}
	return out
}

// thumbTarget is the cached thumbnail path for a captures-relative file.
func thumbTarget(root, relSlash string) string {
	return filepath.Join(root, thumbsDir, filepath.FromSlash(relSlash)+".jpg")
}

// makeThumb writes a small JPEG for one capture file: a poster frame for video,
// a scaled copy for images. ffmpeg gets a short deadline so one corrupt file
// cannot stall the indexer, and the deadline is built from the caller's context
// so a cancel kills the job.
func makeThumb(ctx context.Context, root, relSlash, kind string) error {
	dst := thumbTarget(root, relSlash)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	src := filepath.Join(root, filepath.FromSlash(relSlash))
	args := []string{"-nostdin", "-y", "-loglevel", "error"}
	if kind == "video" {
		// -ss before -i seeks to a keyframe, so the poster stays cheap.
		args = append(args, "-ss", "1", "-i", src)
	} else {
		args = append(args, "-i", src)
	}
	args = append(args, "-frames:v", "1", "-vf", fmt.Sprintf("scale=%d:-2", thumbWidth), "-q:v", "4", dst)
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if err := runFFmpeg(ctx, args, 25*time.Second); err != nil {
		os.Remove(dst)
		return err
	}
	return nil
}

// thumbWorkers bounds the ffmpeg pool used for thumbnails. The grid is a
// low-priority job, so it stays well below the capture parallelism.
const thumbWorkers = 3

// indexThumbs caches a thumbnail for every capture file that lacks one and
// reports progress through webState. Pending files come newest-folder-first, so
// the part of the gallery a person is looking at fills in first. A bounded pool
// of thumbWorkers ffmpeg jobs keeps a 1000-file library warm in minutes instead
// of hours.
func indexThumbs(root string, st *webState) {
	var pending []galleryFile
	for _, d := range buildGallery(root) {
		for _, f := range d.Files {
			if !f.HasThumb {
				pending = append(pending, f)
			}
		}
	}
	if len(pending) == 0 {
		return
	}
	if !st.startIndex(len(pending)) {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	st.setIndexCancel(cancel)
	st.printf("indexing media: %d files need thumbnails (%d workers)", len(pending), thumbWorkers)
	var wg sync.WaitGroup
	jobs := make(chan galleryFile)
	for i := 0; i < thumbWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range jobs {
				// A cancel drains the queue without starting new ffmpeg jobs.
				if ctx.Err() != nil {
					continue
				}
				// Re-check on the way in: a capture run may have made this file
				// and its thumbnail, or the file may have been deleted.
				if _, terr := os.Stat(thumbTarget(root, f.Path)); terr == nil {
					st.indexDone.Add(1)
					continue
				}
				if err := makeThumb(ctx, root, f.Path, f.Kind); err != nil {
					if ctx.Err() == nil {
						st.printf("thumb skipped: %s: %v", f.Path, err)
					}
				}
				st.indexDone.Add(1)
			}
		}()
	}
	for _, f := range pending {
		jobs <- f
	}
	close(jobs)
	wg.Wait()
	cancel()
	st.endIndex()
	if ctx.Err() == nil {
		st.printf("indexing media: finished")
	}
}

const indexHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Beachcam capture</title>
<style>
  :root { color-scheme: dark; }
  body { font: 14px/1.5 system-ui, sans-serif; background:#12161b; color:#d7dde3; margin:0; }
  header { padding:14px 20px; background:#182026; border-bottom:1px solid #2a343d; }
  main { padding:20px; max-width:1100px; margin:0 auto; }
  .panel { background:#182026; border:1px solid #2a343d; border-radius:10px; padding:16px; margin-bottom:18px; }
  form { display:block; }
  .row { display:flex; gap:12px; align-items:end; flex-wrap:wrap; margin-bottom:10px; padding:6px 10px; border-left:3px solid transparent; border-radius:6px; }
  .row.active { background:#111a22; border-left-color:#2b6f4d; }
  label { display:block; font-size:12px; color:#8b98a4; margin-bottom:4px; }
  label.mode { display:flex; align-items:center; gap:6px; min-width:96px; align-self:center; margin-bottom:0; font-size:14px; color:#d7dde3; }
  input[type=radio] { width:auto; padding:0; background:none; border:0; accent-color:#2b6f4d; }
  .field { flex:1 1 150px; max-width:240px; }
  .field.narrow { flex:0 1 120px; }
  .hint.tail { padding-left:20px; }
  input, select { width:100%; padding:7px 9px; background:#0f1418; color:#d7dde3; border:1px solid #2a343d; border-radius:6px; }
  button { padding:9px 14px; background:#2b6f4d; color:#fff; border:0; border-radius:6px; cursor:pointer; }
  button:hover { background:#327a55; }
  #runbtn.cancel { background:#8b3a3a; }
  #runbtn.cancel:hover { background:#9c4444; }
  .bar { height:10px; background:#0f1418; border-radius:5px; overflow:hidden; margin:8px 0; }
  .bar div { height:100%; background:#2b6f4d; width:0%; }
  #log { background:#0f1418; border-radius:6px; padding:10px; max-height:260px; overflow:auto; white-space:pre-wrap; font:12px/1.4 ui-monospace, monospace; }
  .grid { display:grid; grid-template-columns:repeat(auto-fill,minmax(160px,1fr)); gap:10px; margin-top:8px; }
  .item { background:#0f1418; border-radius:8px; padding:6px; }
  .item img, .item video { width:100%; height:110px; object-fit:cover; border-radius:4px; background:#000; }
  .cap { font-size:11px; color:#8b98a4; margin-top:4px; word-break:break-all; }
  h3 { margin:14px 0 0; font-size:13px; color:#8b98a4; font-weight:600; }
  #msg { color:#e08a6b; min-height:20px; }
  .hint { font-size:12px; color:#8b98a4; }
  .item { cursor:pointer; }
  .item.video-thumb video { pointer-events:none; }
  .novideo { height:110px; display:flex; align-items:center; justify-content:center; color:#8b98a4; background:#0f1418; border-radius:4px; font-size:11px; text-align:center; }
  .nothumb { height:110px; display:flex; align-items:center; justify-content:center; color:#5f6a75; background:#111a22; border:1px dashed #2a343d; border-radius:4px; font-size:11px; text-align:center; }
  .idxbar { margin:4px 0 8px; }
  .idxbar[hidden] { display:none; }
  #viewer { position:fixed; inset:0; background:rgba(6,9,12,.93); display:none; z-index:50; }
  #viewer.open { display:flex; flex-direction:column; }
  #vhead { display:flex; gap:10px; align-items:center; padding:10px 16px; background:#182026; border-bottom:1px solid #2a343d; flex-wrap:wrap; }
  #vhead .spacer { flex:1; }
  #vname { color:#d7dde3; font-size:13px; }
  #vpos { color:#8b98a4; font-size:12px; }
  .vbtn { background:#2a343d; color:#d7dde3; border:1px solid #3a4652; border-radius:6px; padding:7px 10px; cursor:pointer; }
  .vbtn:hover { background:#3a4652; }
  #stage { flex:1; display:flex; align-items:center; justify-content:center; overflow:hidden; padding:10px; }
  #stage img { max-width:100%; max-height:100%; transform-origin:center center; }
  #stage video { max-width:100%; max-height:100%; }
  .navbtn { position:absolute; top:50%; transform:translateY(-50%); font-size:22px; line-height:1; }
  #prev { left:8px; }
  #next { right:8px; }
  .zoomlabel { color:#8b98a4; font-size:12px; min-width:44px; text-align:center; }
  .filters { display:flex; gap:10px; align-items:center; flex-wrap:wrap; margin-bottom:10px; }
  .filters #ftext { width:260px; }
  .filters #ftype { width:auto; }
  .foldhead { cursor:pointer; color:#b8c3cc; }
  .foldhead:hover { color:#e6edf3; }
  .foldhead:focus { outline:1px solid #3a4652; }
</style>
</head>
<body>
<header>Beachcam capture &mdash; run form and captures browser</header>
<main>
  <div class="panel">
    <form id="form" method="post" action="/api/run">
      <div class="row" id="row-video">
        <label class="mode"><input type="radio" name="mode" value="video" id="mvideo"> Video</label>
        <div class="field"><label>Video seconds (-v)</label><input name="seconds" type="number" min="1" value="20"></div>
        <span class="hint tail">one clip per cam</span>
      </div>
      <div class="row" id="row-frames">
        <label class="mode"><input type="radio" name="mode" value="frames" id="mframes" checked> Frames</label>
        <div class="field"><label>Frames (-i)</label><input name="frames" type="number" min="1" value="4"></div>
        <div class="field"><label>Fps (-fps)</label><input name="fps" type="text" value="1/8" placeholder="1/8"></div>
        <span class="hint tail">frames spaced fps apart</span>
      </div>
      <div class="row" id="row-both">
        <label class="mode">Both modes</label>
        <div class="field"><label>Filter (-f)</label><input name="filter" type="text" placeholder="e.g. Barra Norte (every word)"></div>
        <div class="field narrow"><label>Parallel (-j)</label><input name="parallel" type="number" min="1" value="3"></div>
        <div class="field narrow"><label>Timeout (-timeout)</label><input name="timeout" type="text" placeholder="e.g. 90s"></div>
        <div class="field narrow"><label>Dry run (-dry-run)</label><select name="dry"><option value="">off</option><option value="on">on</option></select></div>
        <button type="submit" id="runbtn">Run Capture</button>
      </div>
    </form>
    <p class="hint">Timeout adds headroom, never cuts a capture short. Empty filter runs every Beachcam. Separate filter words with spaces: every word must appear in the name. Fps is ffmpeg frame spacing: 1/8 = one frame every 8 seconds; empty uses the default.</p>
    <p id="msg"></p>
    <div id="counts"></div>
    <div class="bar"><div id="fill"></div></div>
    <pre id="log"></pre>
  </div>

  <div class="panel">
    <div id="idxbar" class="idxbar" hidden>
      <span id="idxtext" class="hint"></span>
      <div class="bar"><div id="idxfill"></div></div>
    </div>
    <div class="filters">
      <input id="ftext" type="text" placeholder="filter by filename, e.g. Barra Norte (every word)" autocomplete="off">
      <select id="ftype">
        <option value="all">images + videos</option>
        <option value="image">images only</option>
        <option value="video">videos only</option>
      </select>
      <button type="button" id="refresh">Refresh captures</button>
      <span id="fcount" class="hint"></span>
    </div>
    <div id="gallery"></div>
  </div>
</main>

<div id="viewer">
  <div id="vhead">
    <button class="vbtn" id="vclose" type="button">Close (Esc)</button>
    <span id="vname"></span>
    <span id="vpos"></span>
    <span class="spacer"></span>
    <button class="vbtn" id="zout" type="button">Zoom &minus;</button>
    <span class="zoomlabel" id="zoomval">100%</span>
    <button class="vbtn" id="zin" type="button">Zoom +</button>
    <button class="vbtn" id="zreset" type="button">Reset</button>
    <span class="hint">shift + arrows pan the zoomed image</span>
  </div>
  <div id="stage"><img id="vimg" alt=""><video id="vvid" controls></video></div>
  <button class="vbtn navbtn" id="prev" type="button">&larr;</button>
  <button class="vbtn navbtn" id="next" type="button">&rarr;</button>
</div>

<script>
function el(t, c) { var e = document.createElement(t); if (c) e.className = c; return e; }

function setRunButton(running) {
  var btn = document.getElementById('runbtn');
  btn.disabled = false;
  btn.textContent = running ? 'Cancel Capture' : 'Run Capture';
  if (running) { btn.classList.add('cancel'); } else { btn.classList.remove('cancel'); }
}

function poll() {
  fetch('/api/status').then(function (r) { return r.json(); }).then(function (s) {
    var pct = s.total > 0 ? Math.round(s.done * 100 / s.total) : 0;
    document.getElementById('fill').style.width = pct + '%';
    setRunButton(s.running);
    document.getElementById('counts').textContent =
      s.done + '/' + s.total + ' done, ' + s.started + ' started, ' + s.failed + ' failed'
      + (s.running ? ' (running)' : '');
    var log = document.getElementById('log');
    log.textContent = (s.lines || []).join('\n');
    log.scrollTop = log.scrollHeight;
    // Indexing progress sits inline in the gallery panel, not in a modal popup:
    // the grid stays usable and tiles fill in as posters land.
    var idxbar = document.getElementById('idxbar');
    if (s.indexing) {
      var ipct = s.index_total > 0 ? Math.round(s.index_done * 100 / s.index_total) : 0;
      document.getElementById('idxtext').textContent =
        'Indexing media: ' + s.index_done + ' / ' + s.index_total + ' thumbnails (' + ipct + '%)';
      document.getElementById('idxfill').style.width = ipct + '%';
      idxbar.hidden = false;
      if (s.index_done !== lastIdxDone) { lastIdxDone = s.index_done; idxChanged = true; }
      idxTick++;
      // Repaint only when work landed, and at most every second poll.
      if (idxChanged && idxTick % 2 === 0) { idxChanged = false; loadGallery(); }
    } else {
      if (!idxbar.hidden) {
        idxbar.hidden = true;
        loadGallery(); // pass finished: repaint the tiles that just landed
      }
      lastIdxDone = -1;
    }
    if (s.running) {
      setTimeout(poll, 1000);
    } else {
      // Keep polling while idle so background indexing reports progress too.
      setTimeout(poll, 2500);
      if (prevRunning) { loadGallery(); } // run ended: list the new captures
    }
    prevRunning = s.running;
  }).catch(function (e) {
    document.getElementById('msg').textContent = 'status request failed: ' + e;
    setTimeout(poll, 2000);
  });
}

var lastIdxDone = -1;
var idxTick = 0;
var idxChanged = false;
var prevRunning = false;

var items = [];
var cur = -1;
var zoom = 1;
var panX = 0;
var panY = 0;

// applyTransform combines the pan offset and the zoom scale, clamping the
// offset so a zoomed image cannot be pushed completely out of the stage.
function applyTransform() {
  var img = document.getElementById('vimg');
  var stage = document.getElementById('stage');
  var ovX = Math.max(0, (img.offsetWidth * zoom - stage.clientWidth) / 2);
  var ovY = Math.max(0, (img.offsetHeight * zoom - stage.clientHeight) / 2);
  if (panX > ovX) { panX = ovX; }
  if (panX < -ovX) { panX = -ovX; }
  if (panY > ovY) { panY = ovY; }
  if (panY < -ovY) { panY = -ovY; }
  img.style.transform = 'translate(' + panX + 'px, ' + panY + 'px) scale(' + zoom + ')';
}

function resetView() {
  panX = 0;
  panY = 0;
  zoom = 1;
  applyTransform();
  document.getElementById('zoomval').textContent = '100%';
}

function pan(dx, dy) {
  var step = 60;
  panX += dx * step;
  panY += dy * step;
  applyTransform();
}

function setZoom(z) {
  zoom = Math.min(8, Math.max(0.2, z));
  document.getElementById('zoomval').textContent = Math.round(zoom * 100) + '%';
  applyTransform();
}

function show(i) {
  if (!items.length) return;
  cur = ((i % items.length) + items.length) % items.length;
  var it = items[cur];
  curName = it.name;
  var img = document.getElementById('vimg');
  var vid = document.getElementById('vvid');
  if (it.kind === 'video') {
    img.style.display = 'none';
    img.removeAttribute('src');
    vid.style.display = '';
    vid.src = it.url;
    // load() forces the element to re-fetch when the src changes, so next/
    // previous navigation cannot leave the stage showing the previous file.
    vid.load();
    vid.play().catch(function () {});
  } else {
    vid.pause();
    vid.style.display = 'none';
    vid.removeAttribute('src');
    img.style.display = '';
    img.src = it.url;
    resetView();
  }
  document.getElementById('vname').textContent = it.name;
  document.getElementById('vpos').textContent = (cur + 1) + ' / ' + items.length;
}

function openViewer(i) {
  document.getElementById('viewer').classList.add('open');
  show(i);
}

function closeViewer() {
  document.getElementById('vvid').pause();
  document.getElementById('viewer').classList.remove('open');
  cur = -1;
}

var rawDirs = [];
var collapsed = {};
var curName = '';

function currentFilter() {
  return {
    text: document.getElementById('ftext').value.trim().toLowerCase(),
    type: document.getElementById('ftype').value
  };
}

// foldStr lowercases and strips diacritics: NFD splits an accented letter into
// base + combining mark, the marks are removed, and ç is replaced by hand.
function foldStr(s) {
  return s.normalize('NFD').replace(/[\u0300-\u036f]/g, '').replace(/ç/g, 'c');
}

function matches(f, filter) {
  if (filter.type !== 'all' && f.kind !== filter.type) return false;
  // Space-separated words all have to be present: "Barra Norte" keeps filenames
  // containing both words, not just one of them. Accent agnostic: "Sao" finds
  // "São".
  var lname = foldStr(f.name.toLowerCase());
  var words = foldStr(filter.text).split(/\s+/);
  for (var i = 0; i < words.length; i++) {
    if (words[i] && lname.indexOf(words[i]) < 0) return false;
  }
  return true;
}

function toggleFolder(name) {
  collapsed[name] = !collapsed[name];
  renderGallery();
}

// renderGallery rebuilds items and the thumbnail grid from the cached dirs
// using the current filename/type filter plus the collapsed folders. Files in
// a collapsed folder get no thumbnails, so they are absent from items and the
// popup viewer's next/previous navigation skips them: collapsed folders act as
// an extra filter on navigation.
function renderGallery() {
  var filter = currentFilter();
  items = [];
  var g = document.getElementById('gallery');
  g.innerHTML = '';
  var shown = 0, total = 0, hidden = 0;
  rawDirs.forEach(function (d) {
    total += d.files.length;
    var keep = d.files.filter(function (f) { return matches(f, filter); });
    if (!keep.length) return;
    var h = el('h3', 'foldhead');
    h.title = 'click to collapse/expand';
    h.tabIndex = 0;
    h.setAttribute('role', 'button');
    if (collapsed[d.name]) {
      hidden += keep.length;
      h.textContent = '> ' + d.name + ' (' + keep.length + ' files, collapsed)';
      h.addEventListener('click', function () { toggleFolder(d.name); });
      h.addEventListener('keydown', function (e) {
        if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); toggleFolder(d.name); }
      });
      g.appendChild(h);
      return;
    }
    shown += keep.length;
    h.textContent = 'v ' + d.name + ' (' + keep.length + ' of ' + d.files.length + ' files)';
    h.addEventListener('click', function () { toggleFolder(d.name); });
    h.addEventListener('keydown', function (e) {
      if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); toggleFolder(d.name); }
    });
    g.appendChild(h);
    var grid = el('div', 'grid');
    keep.forEach(function (f) {
      var url = '/captures/' + f.path;
      var idx = items.length;
      items.push({ url: url, name: d.name + '/' + f.name, kind: f.kind });
      var box = el('div', 'item' + (f.kind === 'video' ? ' video-thumb' : ''));
      // Tiles use the cached 200px poster, not the source file: a video tile
      // that loads its mp4 pulls ~7MB per tile, so a 1000-file page becomes a
      // multi-gigabyte download. Files with no cached poster show a pending
      // tile, which the next gallery refresh swaps for the image as indexing
      // lands. Clicking either tile opens the popup with the full file.
      if (f.has_thumb) {
        var img = el('img');
        img.src = '/thumbs/' + f.thumb;
        img.loading = 'lazy';
        img.alt = f.name;
        box.appendChild(img);
      } else {
        var p = el('div', 'nothumb');
        p.textContent = 'thumbnail pending';
        box.appendChild(p);
      }
      var cap = el('div', 'cap');
      cap.textContent = (f.kind === 'video' ? '▶ ' : '') + f.name + ' ' + (f.size / 1024).toFixed(0) + 'K';
      box.appendChild(cap);
      box.addEventListener('click', function () { openViewer(idx); });
      grid.appendChild(box);
    });
    g.appendChild(grid);
  });
  var msg = shown + ' visible of ' + total + ' files';
  if (hidden) { msg += ' (' + hidden + ' in collapsed folders)'; }
  if (!shown) { msg += ' (nothing visible)'; }
  document.getElementById('fcount').textContent = msg;
  if (document.getElementById('viewer').classList.contains('open')) {
    if (!items.length) { closeViewer(); return; }
    var pos = -1;
    for (var k = 0; k < items.length; k++) {
      if (items[k].name === curName) { pos = k; break; }
    }
    show(pos >= 0 ? pos : Math.min(cur, items.length - 1));
  }
}

function loadGallery() {
  fetch('/api/gallery').then(function (r) { return r.json(); }).then(function (dirs) {
    rawDirs = dirs;
    renderGallery();
  });
}

document.getElementById('form').addEventListener('submit', function (e) {
  e.preventDefault();
  var msg = document.getElementById('msg');
  var btn = document.getElementById('runbtn');
  if (btn.classList.contains('cancel')) {
    msg.textContent = 'cancel requested...';
    btn.disabled = true;
    fetch('/api/cancel', { method: 'POST' })
      .then(function (r) {
        if (!r.ok) { return r.text().then(function (t) { msg.textContent = t; }); }
        msg.textContent = 'cancelling: stopping dispatch, killing in-flight ffmpeg';
      })
      .catch(function (e2) { msg.textContent = 'cancel request failed: ' + e2; })
      .then(function () { btn.disabled = false; });
    return;
  }
  msg.textContent = 'run submitted, waiting for status...';
  btn.disabled = true;
  fetch('/api/run', { method: 'POST', body: new FormData(document.getElementById('form')) })
    .then(function (r) {
      if (!r.ok) {
        return r.text().then(function (t) {
          msg.textContent = t;
          btn.disabled = false;
        });
      }
      msg.textContent = 'run accepted, streaming progress below';
      poll();
    })
    .catch(function (e) {
      msg.textContent = 'request failed: ' + e + ' (is the -serve process still running?)';
      btn.disabled = false;
    });
});

// syncModeRows highlights the row whose radio is checked, so the fields that
// belong to the chosen mode are visually grouped with it.
function syncModeRows() {
  var checked = document.querySelector('input[name="mode"]:checked');
  var v = checked ? checked.value : 'frames';
  document.getElementById('row-video').classList.toggle('active', v === 'video');
  document.getElementById('row-frames').classList.toggle('active', v === 'frames');
}
document.querySelectorAll('input[name="mode"]').forEach(function (r) {
  r.addEventListener('change', syncModeRows);
});
syncModeRows();

document.getElementById('refresh').addEventListener('click', loadGallery);
document.getElementById('ftext').addEventListener('input', renderGallery);
document.getElementById('ftype').addEventListener('change', renderGallery);

document.getElementById('zin').addEventListener('click', function () { setZoom(zoom + 0.2); });
document.getElementById('zout').addEventListener('click', function () { setZoom(zoom - 0.2); });
document.getElementById('zreset').addEventListener('click', function () { resetView(); });
document.getElementById('prev').addEventListener('click', function () { show(cur - 1); });
document.getElementById('next').addEventListener('click', function () { show(cur + 1); });
document.getElementById('vclose').addEventListener('click', closeViewer);
document.getElementById('viewer').addEventListener('click', function (e) {
  if (e.target === document.getElementById('viewer')) closeViewer();
});

document.addEventListener('keydown', function (e) {
  if (!document.getElementById('viewer').classList.contains('open')) return;
  var t = e.target;
  if (t && (t.tagName === 'INPUT' || t.tagName === 'SELECT' || t.tagName === 'TEXTAREA')) return;
  if (e.key === 'Escape') { closeViewer(); return; }
  // shift + arrow pans a zoomed image; plain arrows navigate next/previous.
  if (e.shiftKey && (e.key === 'ArrowRight' || e.key === 'ArrowLeft' || e.key === 'ArrowUp' || e.key === 'ArrowDown')) {
    e.preventDefault();
    if (document.getElementById('vimg').style.display === 'none') return;
    // inverted: shift + Right pulls the image left, shift + Up pulls it down
    if (e.key === 'ArrowRight') { pan(-1, 0); }
    if (e.key === 'ArrowLeft') { pan(1, 0); }
    if (e.key === 'ArrowDown') { pan(0, -1); }
    if (e.key === 'ArrowUp') { pan(0, 1); }
    return;
  }
  if (e.key === 'ArrowRight') { e.preventDefault(); show(cur + 1); return; }
  if (e.key === 'ArrowLeft') { e.preventDefault(); show(cur - 1); return; }
  if (e.key === '+' || e.key === '=') { setZoom(zoom + 0.2); return; }
  if (e.key === '-' || e.key === '_') { setZoom(zoom - 0.2); return; }
});

loadGallery();
poll();
</script>
</body>
</html>
`
