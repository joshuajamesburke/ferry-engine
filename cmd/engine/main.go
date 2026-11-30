// Command engine is the background process the Mac app launches. It speaks
// the protocol in PROTOCOL.md on stdin/stdout and logs JSON to stderr.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/rs/zerolog"

	"androidmessenger/engine/internal/engine"
	"androidmessenger/engine/internal/rpc"
	"androidmessenger/engine/internal/store"
)

// Version is set at build time with -ldflags "-X main.Version=...".
var Version = "dev"

func main() {
	dataDir := flag.String("data-dir", "", "directory for the message database (required)")
	cacheDir := flag.String("cache-dir", "", "directory for downloaded attachments (required)")
	devSession := flag.String("dev-session-file", "", "development only: load/save the pairing session in this file")
	verbose := flag.Bool("verbose", false, "debug logging")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(Version)
		return
	}
	if *dataDir == "" || *cacheDir == "" {
		fmt.Fprintln(os.Stderr, "usage: engine --data-dir DIR --cache-dir DIR [--dev-session-file FILE] [--verbose]")
		os.Exit(2)
	}

	level := zerolog.InfoLevel
	if *verbose {
		level = zerolog.DebugLevel
	}
	log := zerolog.New(os.Stderr).Level(level).With().Timestamp().Str("version", Version).Logger()

	for _, dir := range []string{*dataDir, *cacheDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			log.Fatal().Err(err).Str("dir", dir).Msg("can't create directory")
		}
	}
	st, err := store.Open(filepath.Join(*dataDir, "messages.db"))
	if err != nil {
		log.Fatal().Err(err).Msg("can't open the message database")
	}

	// Two lifetimes: serveCtx ends the request loop (signal, shutdown request,
	// or stdin closing); engineCtx is cancelled only after the engine has
	// disconnected cleanly, so shutdown doesn't look like a dropped connection.
	serveCtx, stopServing := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopServing()
	engineCtx, cancelEngine := context.WithCancel(context.Background())
	defer cancelEngine()

	srv := rpc.NewServer(os.Stdout, log.With().Str("component", "rpc").Logger())
	eng := engine.New(engineCtx, engine.Options{
		DataDir:        *dataDir,
		CacheDir:       *cacheDir,
		DevSessionFile: *devSession,
		Log:            log,
	}, srv, st)
	go func() {
		<-eng.Done()
		stopServing()
	}()

	srv.Emit("status", map[string]any{"state": "starting", "phone_responding": true})
	log.Info().Msg("engine started")
	err = srv.Serve(serveCtx, os.Stdin)
	log.Info().AnErr("reason", err).Msg("engine stopping")
	eng.Close()
	cancelEngine()
	_ = st.Close()
}
