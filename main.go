package main

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"

	"subbed/internal/logger"
	"subbed/internal/youtube"
)

//go:embed static/*.html static/*.js static/*.json static/admin static/player
var embeddedStatic embed.FS

const (
	maxRequestBody  = "4M"
	shutdownTimeout = 10 * time.Second
)

// adminOnlyFile is served through the admin route only. It must never be reachable via the public static handler.
const adminOnlyFile = "admin.html"

type Video struct {
	ID          int    `json:"id" db:"id"`
	OriginalURL string `json:"original_url" db:"original_url"`
	Title       string `json:"title" db:"title"`
}

type Subtitle struct {
	ID       int     `json:"id" db:"id"`
	VideoID  int     `json:"video_id" db:"video_id"`
	Language string  `json:"language" db:"language"`
	Type     string  `json:"type" db:"type"`
	Content  string  `json:"content" db:"content"`
	Title    *string `json:"title" db:"title"`
}

type VideoResponse struct {
	Video     Video      `json:"video"`
	Subtitles []Subtitle `json:"subtitles"`
}

type Credentials struct {
	Username string
	Password string
}

func main() {
	if err := run(); err != nil {
		slog.Error("Application failed to start", "error", err)
		os.Exit(1)
	}
}

// debugEnabled reports whether DEBUG is set to a true value ("1", "true", "t", ...).
func debugEnabled() bool {
	enabled, _ := strconv.ParseBool(os.Getenv("DEBUG"))
	return enabled
}

func newLogger(debug bool) *slog.Logger {
	options := &slog.HandlerOptions{Level: slog.LevelInfo}
	if debug {
		options.Level = slog.LevelDebug
		return slog.New(slog.NewTextHandler(os.Stdout, options))
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, options))
}

func listenAddress() string {
	if addr := os.Getenv("LISTEN_ADDR"); addr != "" {
		return addr
	}
	host := os.Getenv("HOST")
	if host == "" {
		host = "127.0.0.1"
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "3000"
	}
	return host + ":" + port
}

// staticAssets returns the web files: read from ./static in debug mode so edits show on reload, otherwise
// the copy embedded in the binary.
func staticAssets(debug bool) (fs.FS, error) {
	if debug {
		return os.DirFS("static"), nil
	}
	assets, err := fs.Sub(embeddedStatic, "static")
	if err != nil {
		return nil, fmt.Errorf("failed to load static files: %w", err)
	}
	return assets, nil
}

func run() error {
	debug := debugEnabled()
	logger := newLogger(debug)
	slog.SetDefault(logger)

	dbPath := os.Getenv("DATABASE_PATH")
	if dbPath == "" {
		dbPath = "./subbed.db"
	}

	creds, err := newCredentialsFromEnvironment("ADMIN_CREDENTIALS")
	if err != nil {
		return fmt.Errorf("failed to parse admin credentials: %w", err)
	}

	repo, err := NewRepository(dbPath)
	if err != nil {
		return fmt.Errorf("failed to initialize database: %w", err)
	}
	defer repo.Close()

	assets, err := staticAssets(debug)
	if err != nil {
		return err
	}

	sessionKey, err := sessionKeyFromEnvironment("SESSION_SECRET", logger)
	if err != nil {
		return err
	}

	// the binary lives next to the database, so it is on the persistent volume and can update itself
	ytdlp := youtube.NewYtDlp(cmp.Or(os.Getenv("YTDLP_PATH"), filepath.Join(filepath.Dir(dbPath), "bin", "yt-dlp")))

	runner := NewJobRunner(repo, aiTools{
		ytdlp:  ytdlp,
		apiKey: os.Getenv("OPENROUTER_API_KEY"),
	}, logger)

	e := newServer(serverConfig{repo: repo, assets: assets, creds: creds, sessionKey: sessionKey, debug: debug, logger: logger, ytdlp: ytdlp, jobs: runner})

	addr := listenAddress()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// stops before the database closes, so a running job never writes to a closed database
	runnerCtx, stopRunner := context.WithCancel(ctx)
	runner.Start(runnerCtx)
	defer func() {
		stopRunner()
		runner.Wait()
	}()

	go func() {
		// the first download can take a while, so it must not hold up the server
		if err := ytdlp.Ensure(ctx); err != nil {
			logger.Error("Couldn't install yt-dlp", "error", err)
		}
	}()

	serverErr := make(chan error, 1)
	go func() {
		logger.Info("Listening", "addr", addr, "debug", debug)
		serverErr <- e.Start(addr)
	}()

	select {
	case err := <-serverErr:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("server failed to start: %w", err)
		}
		return nil
	case <-ctx.Done():
		logger.Info("Shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		return e.Shutdown(shutdownCtx)
	}
}

type serverConfig struct {
	repo   *Repository
	assets fs.FS
	creds  Credentials
	// sessionKey signs the session cookies
	sessionKey []byte
	debug      bool
	logger     *slog.Logger
	oembed     *youtube.OEmbedClient
	// ytdlp is optional; without it the yt-dlp routes are not served
	ytdlp ytDlpTool
	// jobs is optional; without it the subtitle generation routes are not served
	jobs *JobRunner
}

// newServer builds the HTTP server with all routes and middleware.
func newServer(cfg serverConfig) *echo.Echo {
	e := echo.New()
	e.HideBanner = true
	e.HidePort = true
	e.HTTPErrorHandler = jsonErrorHandler()
	// c.File serves from here
	e.Filesystem = cfg.assets

	// handlers log with the logger in the request's context
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			request := c.Request()
			c.SetRequest(request.WithContext(logger.ToCtx(request.Context(), cfg.logger)))
			return next(c)
		}
	})
	e.Use(middleware.RecoverWithConfig(middleware.RecoverConfig{
		LogErrorFunc: func(c echo.Context, err error, stack []byte) error {
			logger.FromCtx(c.Request().Context()).Error("Panic", "error", err, "path", c.Request().URL.Path, "stack", string(stack))
			return err
		},
	}))
	e.Use(middleware.BodyLimit(maxRequestBody))

	session := newSessions(cfg.creds, cfg.sessionKey)
	adminPage := session.requireSession(true)
	adminAPI := session.requireSession(false)

	e.GET("/", servePlayer(cfg.assets, playerMetadata{}))
	e.GET("/api/video", handleVideoRequest(cfg.repo))

	e.GET(loginPath, session.loginPage(servePage("login.html")))
	e.POST("/api/login", session.handleLogin, loginRateLimit())
	e.POST("/api/logout", session.handleLogout)

	e.GET("/admin", servePage(adminOnlyFile), adminPage)
	// the service worker must live outside /static so its scope can cover /admin
	e.GET("/admin-sw.js", servePage("admin-sw.js"))

	admin := e.Group("/api/admin", adminAPI)
	admin.GET("/videos", listVideos(cfg.repo))
	admin.POST("/videos", addVideo(cfg.repo))
	admin.PATCH("/videos/:id", updateVideo(cfg.repo))
	admin.DELETE("/videos/:id", deleteVideo(cfg.repo, cfg.jobs))
	admin.POST("/subtitles", uploadSubtitle(cfg.repo))
	admin.DELETE("/subtitles/:id", deleteSubtitle(cfg.repo))
	if cfg.oembed == nil {
		cfg.oembed = youtube.NewOEmbedClient(nil, "")
	}
	admin.GET("/oembed", handleOEmbed(cfg.oembed))
	admin.GET("/cookies", getCookies(cfg.repo))
	admin.PUT("/cookies", saveCookies(cfg.repo))
	admin.DELETE("/cookies", deleteCookies(cfg.repo))
	admin.GET("/settings", getSettings(cfg.repo))
	admin.PUT("/settings", updateSettings(cfg.repo))
	if cfg.jobs != nil {
		admin.POST("/videos/:id/transcribe", transcribeVideo(cfg.repo, cfg.jobs))
		admin.POST("/videos/:id/translate", translateVideo(cfg.repo, cfg.jobs))
		admin.GET("/jobs", listJobs(cfg.repo))
		admin.GET("/jobs/:id/logs", getJobLogs(cfg.repo))
		admin.POST("/jobs/:id/cancel", cancelJob(cfg.repo, cfg.jobs))
		admin.DELETE("/jobs/:id", deleteJob(cfg.repo, cfg.jobs))
	}
	if cfg.ytdlp != nil {
		admin.GET("/yt-dlp", ytDlpInfo(cfg.ytdlp))
		admin.POST("/yt-dlp/update", ytDlpUpdate(cfg.ytdlp))
	}

	e.GET("/static/index.html", servePlayer(cfg.assets, playerMetadata{}))
	e.GET("/static/*", serveStatic(cfg.debug))
	// the player is addressed as /<youtube url>
	e.GET("/*", func(c echo.Context) error {
		videoURL, ok := youtubeURLFromPath(c.Request().URL.EscapedPath())
		if !ok {
			return echo.ErrNotFound
		}
		if c.Request().URL.RawQuery != "" {
			videoURL += "?" + c.Request().URL.RawQuery
		}
		id, ok := youtubeVideoIDFromURL(videoURL)
		if !ok {
			return servePlayer(cfg.assets, playerMetadata{})(c)
		}
		video, err := cfg.repo.GetVideoByURL(c.Request().Context(), id)
		if errors.Is(err, sql.ErrNoRows) {
			return servePlayer(cfg.assets, playerMetadata{})(c)
		}
		if err != nil {
			return err
		}
		return servePlayer(cfg.assets, playerMetadata{
			Title:    video.Title,
			ImageURL: "https://i.ytimg.com/vi/" + id + "/hqdefault.jpg",
		})(c)
	})

	return e
}

type playerMetadata struct {
	Title    string
	ImageURL string
}

func servePlayer(assets fs.FS, metadata playerMetadata) echo.HandlerFunc {
	return func(c echo.Context) error {
		page, err := template.ParseFS(assets, "index.html")
		if err != nil {
			return err
		}
		var body bytes.Buffer
		if err := page.Execute(&body, metadata); err != nil {
			return err
		}
		c.Response().Header().Set(echo.HeaderCacheControl, "no-cache")
		return c.HTMLBlob(http.StatusOK, body.Bytes())
	}
}

// servePage serves one file from the server's assets and makes browsers revalidate it, so a new version is picked up.
func servePage(name string) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.Response().Header().Set(echo.HeaderCacheControl, "no-cache")
		return c.File(name)
	}
}

// serveStatic serves files under /static, except those that are reserved for authenticated routes.
func serveStatic(debug bool) echo.HandlerFunc {
	return func(c echo.Context) error {
		name := path.Clean("/" + c.Param("*"))[1:]
		if !fs.ValidPath(name) || name == adminOnlyFile || strings.HasSuffix(name, ".go") {
			return echo.ErrNotFound
		}
		if debug {
			c.Response().Header().Set(echo.HeaderCacheControl, "no-cache")
		}
		return c.File(name)
	}
}

// errorResponse is the body of every API error.
type errorResponse struct {
	Error string `json:"error"`
}

// jsonErrorHandler answers errors with {"error": "message"}. Unexpected errors are reported as a generic
// 500; this is where they are logged, with their details. Client errors (4xx) are not logged.
func jsonErrorHandler() echo.HTTPErrorHandler {
	return func(err error, c echo.Context) {
		if c.Response().Committed {
			return
		}
		log := logger.FromCtx(c.Request().Context())
		code := http.StatusInternalServerError
		message := http.StatusText(code)
		var httpError *echo.HTTPError
		if errors.As(err, &httpError) {
			code = httpError.Code
			message = http.StatusText(code)
			if text, ok := httpError.Message.(string); ok && text != "" {
				message = text
			}
		}
		if code >= http.StatusInternalServerError {
			log.Error("Request failed",
				"method", c.Request().Method, "path", c.Request().URL.Path, "status", code, "error", err.Error())
		}
		var sendErr error
		if c.Request().Method == http.MethodHead {
			sendErr = c.NoContent(code)
		} else {
			sendErr = c.JSON(code, errorResponse{Error: message})
		}
		if sendErr != nil {
			log.Error("Failed to send error response", "error", sendErr)
		}
	}
}

func newCredentialsFromEnvironment(envVar string) (Credentials, error) {
	username, password, ok := strings.Cut(os.Getenv(envVar), ":")
	if !ok || username == "" || password == "" {
		return Credentials{}, fmt.Errorf("invalid credentials format in %q, expected username:password", envVar)
	}
	return Credentials{Username: username, Password: password}, nil
}
