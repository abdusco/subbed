package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"subbed/internal/subtitle"
	"subbed/internal/youtube"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "subbed: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		outDir          string
		workDir         string
		cookiesFile     string
		addr            string
		noOpen          bool
		transcribeModel string
		translateModel  string
		ytdlpPath       string
		debug           bool
	)

	defaultWorkDir := filepath.Join(os.TempDir(), "subbed")
	flag.StringVar(&outDir, "out", ".", "directory where exported videos and subtitles are saved")
	flag.StringVar(&workDir, "work-dir", defaultWorkDir, "directory where downloaded source videos are cached")
	flag.StringVar(&cookiesFile, "cookies", "", "path to a Netscape cookies.txt file for yt-dlp")
	flag.StringVar(&addr, "addr", "127.0.0.1:0", "local address to listen on")
	flag.BoolVar(&noOpen, "no-open", false, "do not open the browser automatically")
	flag.StringVar(&transcribeModel, "transcribe-model", subtitle.DefaultTranscribeModel, "OpenRouter speech-to-text model")
	flag.StringVar(&translateModel, "translate-model", subtitle.DefaultTranslateModel, "OpenRouter translation model")
	flag.StringVar(&ytdlpPath, "ytdlp", "", "path to yt-dlp binary (defaults to yt-dlp in PATH or cached copy)")
	flag.BoolVar(&debug, "debug", false, "enable debug logging")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: subbed [flags] [url-or-video-file]\n\n")
		fmt.Fprintf(os.Stderr, "Downloads a video (from X/Twitter, YouTube, Vimeo, TikTok, etc. via yt-dlp)\n")
		fmt.Fprintf(os.Stderr, "or opens a local video file in a browser studio to transcribe, translate,\n")
		fmt.Fprintf(os.Stderr, "edit subtitles, preview hard-coded styles, and export.\n\n")
		fmt.Fprintf(os.Stderr, "Environment:\n")
		fmt.Fprintf(os.Stderr, "  OPENROUTER_API_KEY   API key for AI transcription and translation\n\n")
		fmt.Fprintf(os.Stderr, "Flags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	absOut, err := filepath.Abs(outDir)
	if err != nil {
		return fmt.Errorf("resolve output directory: %w", err)
	}
	if err := os.MkdirAll(absOut, 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}

	if cookiesFile != "" {
		absCookies, err := filepath.Abs(cookiesFile)
		if err != nil {
			return fmt.Errorf("resolve cookies file: %w", err)
		}
		if _, err := os.Stat(absCookies); err != nil {
			return fmt.Errorf("cookies file: %w", err)
		}
		cookiesFile = absCookies
	}

	absWork, err := filepath.Abs(workDir)
	if err != nil {
		return fmt.Errorf("resolve work directory: %w", err)
	}
	if err := os.MkdirAll(absWork, 0o755); err != nil {
		return fmt.Errorf("create work directory: %w", err)
	}
	workDir = absWork

	if ytdlpPath == "" {
		cacheDir, err := os.UserCacheDir()
		if err != nil {
			cacheDir = workDir
		}
		ytdlpPath = cmp.Or(os.Getenv("YTDLP_PATH"), filepath.Join(cacheDir, "subbed", "yt-dlp"))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	studio := newStudio(studioConfig{
		ctx:             ctx,
		workDir:         workDir,
		outDir:          absOut,
		cookiesFile:     cookiesFile,
		apiKey:          os.Getenv("OPENROUTER_API_KEY"),
		transcribeModel: transcribeModel,
		translateModel:  translateModel,
		ytdlp:           youtube.NewYtDlp(ytdlpPath),
		logger:          log,
	})

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	url := "http://" + listener.Addr().String()

	srv := &http.Server{
		Handler:           studio.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	if source := flag.Arg(0); source != "" {
		studio.startLoad(source)
	}

	fmt.Fprintf(os.Stderr, "subbed studio running at %s\n", url)
	fmt.Fprintf(os.Stderr, "Downloads cached in %s\n", workDir)
	fmt.Fprintf(os.Stderr, "Exports will be saved to %s (press Ctrl+C to quit)\n", absOut)
	if !noOpen {
		openBrowser(url)
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		fmt.Fprintln(os.Stderr, "\nShutting down...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

func openBrowser(targetURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "windows":
		cmd = exec.Command("cmd", "/c", "start", "", targetURL)
	default:
		cmd = exec.Command("xdg-open", targetURL)
	}
	_ = cmd.Start()
}
