// paperfull: a small, self-hosted document archive with OCR, auto-sorting and full-text search.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"paperfull/internal/classify"
	"paperfull/internal/consume"
	"paperfull/internal/ingest"
	"paperfull/internal/llm"
	"paperfull/internal/ocr"
	"paperfull/internal/settings"
	"paperfull/internal/store"
	"paperfull/internal/system"
	"paperfull/internal/web"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	if v, err := strconv.ParseBool(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

// version is set at build time: go build -ldflags "-X main.version=…"
var version = "dev"

const usage = `paperfull - document archive with OCR, auto-sorting and full-text search

Usage:
  paperfull [flags]            run the server (default)
  paperfull reindex [flags]    rebuild the search index
  paperfull retrain [flags]    train the classifier once and print stats
  paperfull check [flags]      compare database and files, report problems
                               (they are repaired, where possible, when
                               paperfull starts)
  paperfull version            print the version

Start it and open http://localhost:8484: languages, watched folder,
password and AI are set up there. None of the flags are needed.

Every flag can also be set with an environment variable (shown in brackets).
A setting given this way wins over the browser settings.

Flags:
`

func main() {
	cmd := "serve"
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	if cmd == "version" || cmd == "--version" {
		fmt.Println("paperfull", version)
		return
	}

	fs := flag.NewFlagSet("paperfull", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, usage)
		fs.PrintDefaults()
	}
	dataDir := fs.String("data", env("PAPERFULL_DATA", "./data"), "data directory: database, originals, archive [PAPERFULL_DATA]")
	port := fs.Int("port", envInt("PAPERFULL_PORT", 8484), "port for the web interface [PAPERFULL_PORT]")
	dpi := fs.Int("dpi", envInt("PAPERFULL_OCR_DPI", 300), "resolution for OCR of scanned PDFs [PAPERFULL_OCR_DPI]")
	ocrMode := fs.String("ocr", env("PAPERFULL_OCR_MODE", "auto"), "auto = skip PDFs that already have text, always = OCR everything [PAPERFULL_OCR_MODE]")
	psm := fs.Int("psm", envInt("PAPERFULL_OCR_PSM", 0), "tesseract page segmentation mode, 0 = pick automatically [PAPERFULL_OCR_PSM]")
	jobs := fs.Int("ocr-jobs", envInt("PAPERFULL_OCR_JOBS", max(1, runtime.NumCPU()-1)), "pages OCR'd in parallel [PAPERFULL_OCR_JOBS]")
	workers := fs.Int("workers", envInt("PAPERFULL_WORKERS", 1), "documents processed in parallel [PAPERFULL_WORKERS]")
	format := fs.String("filename-format", env("PAPERFULL_FILENAME_FORMAT", ingest.DefaultFilenameFormat),
		"where files are stored inside the data dir; placeholders: {correspondent} {type} {title} {created} {year} {month} {day} {id} {tags} {original_name} [PAPERFULL_FILENAME_FORMAT]")
	subdirTags := fs.Bool("consume-subdir-tags", envBool("PAPERFULL_CONSUME_SUBDIR_TAGS", true), "tag documents with the names of the sub-folders they were dropped into [PAPERFULL_CONSUME_SUBDIR_TAGS]")
	loFlag := fs.String("libreoffice", env("PAPERFULL_LIBREOFFICE", "auto"), "LibreOffice for real PDF previews of office files: auto (use it if installed), off, or the path to soffice [PAPERFULL_LIBREOFFICE]")
	toolTimeout := fs.Duration("tool-timeout", envDuration("PAPERFULL_TOOL_TIMEOUT", ocr.ToolTimeout), "how long one run of tesseract, pdftoppm etc. may take before it is stopped; 0 = no limit [PAPERFULL_TOOL_TIMEOUT]")
	debug := fs.Bool("debug", envBool("PAPERFULL_DEBUG", false), "verbose logging [PAPERFULL_DEBUG]")
	// These are normally set up in the browser (Settings). Given here, they
	// are fixed and shown that way there.
	consumeDir := fs.String("consume", env("PAPERFULL_CONSUME", ""), "folder to watch for new documents, empty = off [PAPERFULL_CONSUME] (usually set in the browser)")
	listen := fs.String("listen", env("PAPERFULL_LISTEN", ""), "listen address, e.g. 0.0.0.0:8484 [PAPERFULL_LISTEN] (usually set in the browser)")
	token := fs.String("token", env("PAPERFULL_TOKEN", ""), "password for the web interface and API [PAPERFULL_TOKEN] (usually set in the browser)")
	lang := fs.String("lang", env("PAPERFULL_OCR_LANG", ""), "tesseract languages, e.g. deu+eng [PAPERFULL_OCR_LANG] (usually set in the browser)")
	dateOrder := fs.String("date-order", env("PAPERFULL_DATE_ORDER", ""), "how to read dates like 03/04/2024: DMY or MDY [PAPERFULL_DATE_ORDER] (usually set in the browser)")
	llmURL := fs.String("ai", env("PAPERFULL_AI_URL", ""), "Ollama address for AI suggestions, e.g. http://127.0.0.1:11434; empty = off [PAPERFULL_AI_URL] (usually set in the browser)")
	llmModel := fs.String("ai-model", env("PAPERFULL_AI_MODEL", "qwen3.6:35b-a3b"), "Ollama model to use [PAPERFULL_AI_MODEL] (usually set in the browser)")
	trashDays := fs.Int("trash-days", envInt("PAPERFULL_TRASH_DAYS", 30), "deleted documents stay in the trash this many days; 0 = until you empty it [PAPERFULL_TRASH_DAYS] (usually set in the browser)")
	fs.Parse(args)
	ocr.ToolTimeout = *toolTimeout

	// Which browser settings were given as flags or environment variables.
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	from := func(flagName, envName string) (string, bool) {
		if given[flagName] {
			return "-" + flagName, true
		}
		if _, ok := os.LookupEnv(envName); ok {
			return envName, true
		}
		return "", false
	}

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	if err := os.MkdirAll(*dataDir, 0o755); err != nil {
		fatal(log, "creating data dir", err)
	}
	st, err := store.Open(filepath.Join(*dataDir, "paperfull.db"))
	if err != nil {
		fatal(log, "opening database", err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cls := classify.New(st, log)
	switch cmd {
	case "reindex":
		if err := st.Reindex(ctx); err != nil {
			fatal(log, "reindex", err)
		}
		log.Info("search index rebuilt")
		return
	case "retrain":
		if err := cls.Train(ctx); err != nil {
			fatal(log, "retrain", err)
		}
		return
	case "serve", "check":
	default:
		fs.Usage()
		os.Exit(2)
	}

	if cmd == "check" {
		in, err := ingest.New(ingest.Config{DataDir: *dataDir, FilenameFormat: *format}, st, cls, log)
		if err != nil {
			fatal(log, "opening data folder", err)
		}
		rep, err := in.Check(ctx, false)
		if err != nil {
			fatal(log, "check", err)
		}
		fmt.Printf("%d documents checked.\n", rep.Documents)
		for _, f := range rep.Fixed {
			fmt.Println("repaired on next start:", f)
		}
		for _, p := range rep.Problems {
			fmt.Println("problem:", p)
		}
		if len(rep.Fixed)+len(rep.Problems) == 0 {
			fmt.Println("Everything is in order.")
		}
		if len(rep.Problems) > 0 {
			os.Exit(1)
		}
		return
	}

	// ---- settings ----
	fixed := settings.Fixed{}
	over := settings.Overrides{Token: *token}
	if src, ok := from("lang", "PAPERFULL_OCR_LANG"); ok && *lang != "" {
		fixed[settings.FieldLanguages], over.Languages = src, strings.Split(*lang, "+")
	}
	if src, ok := from("date-order", "PAPERFULL_DATE_ORDER"); ok && *dateOrder != "" {
		fixed[settings.FieldDateOrder], over.DateOrder = src, strings.ToUpper(*dateOrder)
	}
	if src, ok := from("consume", "PAPERFULL_CONSUME"); ok {
		fixed[settings.FieldConsume], over.ConsumeDir = src, *consumeDir
	}
	if src, ok := from("listen", "PAPERFULL_LISTEN"); ok && *listen != "" {
		fixed[settings.FieldNetwork], over.Network = src, !isLoopback(*listen)
	}
	if src, ok := from("token", "PAPERFULL_TOKEN"); ok && *token != "" {
		fixed[settings.FieldPassword] = src
	}
	if src, ok := from("ai", "PAPERFULL_AI_URL"); ok {
		fixed[settings.FieldAI], over.AIURL, over.AIModel = src, *llmURL, *llmModel
	}
	if src, ok := from("trash-days", "PAPERFULL_TRASH_DAYS"); ok {
		fixed[settings.FieldTrash], over.TrashDays = src, *trashDays
	}
	sets, err := settings.Load(ctx, st, settings.Defaults(*dataDir), fixed, over)
	if err != nil {
		fatal(log, "loading settings", err)
	}
	cur := sets.Get()

	if err := ocr.CheckTools(); err != nil {
		// Keep going: the browser shows what's missing and how to install it.
		log.Error("documents can't be added until this is fixed", "err", err)
	}
	hasOSD := system.HasOSD()
	if *psm == 0 {
		*psm = 3
		if hasOSD {
			*psm = 1 // also copes with rotated text
		}
	}
	if *ocrMode != "auto" && *ocrMode != "always" {
		fatal(log, "flags", errors.New("-ocr must be auto or always"))
	}
	lo := ""
	switch *loFlag {
	case "off", "no", "false", "":
	case "auto":
		lo = ocr.FindLibreOffice()
	default:
		lo = *loFlag
	}

	in, err := ingest.New(ingest.Config{
		DataDir:        *dataDir,
		FilenameFormat: *format,
		Workers:        *workers,
		OCR: ocr.Config{DPI: *dpi, Jobs: *jobs, Mode: *ocrMode, PSM: *psm, Rotate: hasOSD,
			LibreOffice: lo, LibreOfficeProfile: absPath(filepath.Join(*dataDir, "libreoffice-profile"))},
	}, st, cls, log)
	if err != nil {
		fatal(log, "setting up storage", err)
	}
	applyProcessing := func(s settings.Settings) {
		var ai *llm.Client
		if s.AIURL != "" && s.AIModel != "" {
			ai = llm.New(s.AIURL, s.AIModel)
		}
		in.Reconfigure(ocrLanguages(s.Languages, log), s.DateOrder != "MDY", ai)
	}
	applyProcessing(cur)

	in.ClearTmp()
	if rep, err := in.Check(ctx, true); err != nil {
		log.Error("checking database against files", "err", err)
	} else {
		for _, f := range rep.Fixed {
			log.Warn("repaired", "what", f)
		}
		for _, p := range rep.Problems {
			log.Warn("needs a look", "problem", p)
		}
	}

	go func() {
		for {
			if days := sets.Get().TrashDays; days > 0 {
				if n, err := in.PurgeTrash(ctx, time.Duration(days)*24*time.Hour); err != nil {
					log.Error("emptying old documents from the trash", "err", err)
				} else if n > 0 {
					log.Info("deleted old documents from the trash", "count", n, "older than days", days)
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
			}
		}
	}()
	go cls.Run(ctx, 10*time.Second)
	ingestDone := make(chan struct{})
	go func() {
		in.Run(ctx)
		close(ingestDone)
	}()

	// The watched folder, restarted when it changes.
	var watchStop context.CancelFunc = func() {}
	watch := func(dir string) {
		watchStop()
		if dir == "" {
			watchStop = func() {}
			return
		}
		wctx, cancel := context.WithCancel(ctx)
		watchStop = cancel
		w := &consume.Watcher{Dir: dir, SubdirTags: *subdirTags, Ingester: in, Store: st, Log: log}
		go func() {
			if err := w.Run(wctx); err != nil {
				log.Error("watched folder", "dir", dir, "err", err)
			}
		}()
	}
	watch(cur.ConsumeDir)

	ws := &web.Server{Store: st, Ingester: in, Cls: cls, Settings: sets, Log: log, Port: *port}
	if _, p, err := net.SplitHostPort(*listen); err == nil && *listen != "" {
		ws.Port, _ = strconv.Atoi(p)
	}
	srv := &http.Server{
		Handler:           ws.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// Request contexts end on shutdown, which closes live event streams.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	addrFor := func(s settings.Settings) string {
		if *listen != "" {
			return *listen
		}
		if s.Network {
			return fmt.Sprintf(":%d", *port)
		}
		return fmt.Sprintf("127.0.0.1:%d", *port)
	}
	var ln net.Listener
	serve := func(addr string) error {
		// Close first: the old address may overlap the new one.
		old := ln
		if old != nil {
			old.Close()
		}
		l, err := net.Listen("tcp", addr)
		if err != nil {
			if old != nil {
				if back, err2 := net.Listen("tcp", old.Addr().String()); err2 == nil {
					ln = back
					go srv.Serve(back)
				}
			}
			return fmt.Errorf("can't listen on %s: %w", addr, err)
		}
		ln = l
		ws.LocalOnly.Store(isLoopback(addr))
		go func() {
			if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				log.Error("web server", "err", err)
			}
		}()
		log.Info("web interface", "url", "http://"+displayAddr(addr))
		return nil
	}
	if err := serve(addrFor(cur)); err != nil {
		fatal(log, "starting the web interface", err)
	}

	var applyMu sync.Mutex
	sets.OnChange = func(old, next settings.Settings) error {
		applyMu.Lock()
		defer applyMu.Unlock()
		applyProcessing(next)
		if next.ConsumeDir != old.ConsumeDir {
			watch(next.ConsumeDir)
		}
		if addrFor(next) != addrFor(old) {
			return serve(addrFor(next))
		}
		return nil
	}

	if !sets.PasswordRequired() && !isLoopback(addrFor(cur)) {
		log.Warn("no password set and reachable from the network: anyone there can read your documents")
	}
	if !cur.SetupDone {
		log.Info("open the address above in your browser to finish setting up")
	}
	log.Info("paperfull running", "version", version, "data", *dataDir)
	<-ctx.Done()
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	srv.Shutdown(sctx)
	cancel()
	// Let running jobs stop cleanly, so nothing is left half-stored.
	select {
	case <-ingestDone:
	case <-time.After(15 * time.Second):
		log.Warn("gave up waiting for running jobs")
	}
}

// ocrLanguages turns the chosen languages into tesseract's form, leaving
// out those that aren't installed (the browser says so).
func ocrLanguages(want []string, log *slog.Logger) string {
	have := system.InstalledLanguages()
	var use []string
	for _, l := range want {
		if have == nil || slices.Contains(have, l) {
			use = append(use, l)
		} else {
			log.Warn("OCR language not installed, skipping it", "language", l)
		}
	}
	if len(use) == 0 {
		switch {
		case slices.Contains(have, "eng"):
			use = []string{"eng"}
		case len(have) > 0:
			use = have[:1]
		default:
			use = []string{"eng"}
		}
	}
	return strings.Join(use, "+")
}

// displayAddr turns a listen address into one to type into a browser.
func displayAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost"
	}
	return net.JoinHostPort(host, port)
}

// isLoopback reports whether a listen address only accepts connections
// from this machine.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func fatal(log *slog.Logger, what string, err error) {
	log.Error(what, "err", err)
	os.Exit(1)
}

func absPath(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}
