package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"subbed/internal/logger"
	"subbed/internal/subtitle"
	"subbed/internal/youtube"
	"subbed/static"
)

//go:embed ui/*
var embeddedUI embed.FS

type studioConfig struct {
	ctx             context.Context
	workDir         string
	outDir          string
	cookiesFile     string
	apiKey          string
	transcribeModel string
	translateModel  string
	ytdlp           *youtube.YtDlp
	logger          *slog.Logger
}

type track struct {
	ID       string `json:"id"`
	Language string `json:"language"`
	Label    string `json:"label"`
	Content  string `json:"content"`
}

type taskState struct {
	ID       int     `json:"id"`
	Kind     string  `json:"kind"`
	Status   string  `json:"status"` // running | done | error
	Progress float64 `json:"progress"`
	Stage    string  `json:"stage"`
	Error    string  `json:"error,omitempty"`
	CostUSD  float64 `json:"cost_usd,omitempty"`
}

type exportItem struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"` // hard | soft | srt
	SavedPath   string `json:"saved_path"`
	DownloadURL string `json:"download_url"`
	SizeBytes   int64  `json:"size_bytes"`
	CreatedAt   int64  `json:"created_at"`
}

type stateSnapshot struct {
	VideoStatus      string                    `json:"video_status"` // idle | probing | select | downloading | ready | error
	VideoError       string                    `json:"video_error,omitempty"`
	DownloadProgress float64                   `json:"download_progress"`
	Source           string                    `json:"source"`
	Title            string                    `json:"title"`
	Thumbnail        string                    `json:"thumbnail,omitempty"`
	Resolutions      []youtube.VideoResolution `json:"resolutions"`
	SelectedHeight   int                       `json:"selected_height"`
	Info             videoInfo                 `json:"info"`
	Tracks           []track                   `json:"tracks"`
	Task             *taskState                `json:"task"`
	Exports          []exportItem              `json:"exports"`
	OutDir           string                    `json:"out_dir"`
	HasAPIKey        bool                      `json:"has_api_key"`
	TranscribeModel  string                    `json:"transcribe_model"`
	TranslateModel   string                    `json:"translate_model"`
	Languages        []subtitle.LanguageOption `json:"languages"`
}

type studio struct {
	cfg studioConfig

	mu               sync.RWMutex
	videoStatus      string
	videoError       string
	downloadProgress float64
	source           string
	title            string
	thumbnail        string
	resolutions      []youtube.VideoResolution
	selectedHeight   int
	videoPath        string
	info             videoInfo
	tracks           []track
	nextTrackID      int
	task             *taskState
	nextTaskID       int
	exports          []exportItem
	loadCancel       context.CancelFunc
	taskCancel       context.CancelFunc
}

func newStudio(cfg studioConfig) *studio {
	if cfg.ctx == nil {
		cfg.ctx = context.Background()
	}
	if cfg.logger == nil {
		cfg.logger = slog.Default()
	}
	return &studio{
		cfg:         cfg,
		videoStatus: "idle",
		resolutions: []youtube.VideoResolution{},
		tracks:      []track{},
		exports:     []exportItem{},
	}
}

func (s *studio) routes() http.Handler {
	mux := http.NewServeMux()
	uiFS, err := fs.Sub(embeddedUI, "ui")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET /", http.FileServerFS(uiFS))
	mux.Handle("GET /static/", http.StripPrefix("/static", http.FileServerFS(static.Libraries)))
	mux.HandleFunc("GET /api/state", s.handleState)
	mux.HandleFunc("POST /api/load", s.handleLoad)
	mux.HandleFunc("POST /api/download", s.handleDownload)
	mux.HandleFunc("GET /api/video", s.handleVideo)
	mux.HandleFunc("POST /api/tracks", s.handleAddTrack)
	mux.HandleFunc("PUT /api/tracks/{id}", s.handleUpdateTrack)
	mux.HandleFunc("DELETE /api/tracks/{id}", s.handleDeleteTrack)
	mux.HandleFunc("POST /api/transcribe", s.handleTranscribe)
	mux.HandleFunc("POST /api/translate", s.handleTranslate)
	mux.HandleFunc("POST /api/export/soft", s.handleExportSoft)
	mux.HandleFunc("POST /api/export/hard", s.handleExportHard)
	mux.HandleFunc("POST /api/export/srt", s.handleExportSRT)
	mux.HandleFunc("GET /api/exports/{name}", s.handleDownloadExport)
	return mux
}

func (s *studio) snapshot() stateSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	resolutions := make([]youtube.VideoResolution, len(s.resolutions))
	copy(resolutions, s.resolutions)
	tracks := make([]track, len(s.tracks))
	copy(tracks, s.tracks)
	exports := make([]exportItem, len(s.exports))
	copy(exports, s.exports)
	var taskCopy *taskState
	if s.task != nil {
		c := *s.task
		taskCopy = &c
	}

	return stateSnapshot{
		VideoStatus:      s.videoStatus,
		VideoError:       s.videoError,
		DownloadProgress: s.downloadProgress,
		Source:           s.source,
		Title:            s.title,
		Thumbnail:        s.thumbnail,
		Resolutions:      resolutions,
		SelectedHeight:   s.selectedHeight,
		Info:             s.info,
		Tracks:           tracks,
		Task:             taskCopy,
		Exports:          exports,
		OutDir:           s.cfg.outDir,
		HasAPIKey:        s.cfg.apiKey != "",
		TranscribeModel:  s.cfg.transcribeModel,
		TranslateModel:   s.cfg.translateModel,
		Languages:        subtitle.CommonLanguages,
	}
}

func (s *studio) startLoad(source string) {
	source = strings.TrimSpace(source)
	if source == "" {
		return
	}

	s.mu.Lock()
	if s.loadCancel != nil {
		s.loadCancel()
	}
	if s.taskCancel != nil {
		s.taskCancel()
		s.taskCancel = nil
	}
	ctx, cancel := context.WithCancel(logger.ToCtx(s.cfg.ctx, s.cfg.logger))
	s.loadCancel = cancel
	s.videoStatus = "probing"
	s.videoError = ""
	s.downloadProgress = 0
	s.source = source
	s.title = ""
	s.thumbnail = ""
	s.resolutions = []youtube.VideoResolution{}
	s.selectedHeight = 0
	s.videoPath = ""
	s.info = videoInfo{}
	s.tracks = []track{}
	s.task = nil
	s.mu.Unlock()

	go s.probeSource(ctx, source)
}

func (s *studio) probeSource(ctx context.Context, source string) {
	// If source points to a local file, load it immediately without yt-dlp.
	if stat, err := os.Stat(source); err == nil && !stat.IsDir() {
		absPath, err := filepath.Abs(source)
		if err != nil {
			s.setVideoError(err)
			return
		}
		info, err := probeVideo(ctx, absPath)
		if err != nil {
			s.setVideoError(err)
			return
		}
		title := strings.TrimSuffix(filepath.Base(absPath), filepath.Ext(absPath))
		s.mu.Lock()
		if ctx.Err() == nil {
			s.videoPath = absPath
			s.title = title
			s.info = info
			s.downloadProgress = 1
			s.videoStatus = "ready"
		}
		s.mu.Unlock()
		return
	}

	if err := s.cfg.ytdlp.Ensure(ctx); err != nil {
		s.setVideoError(fmt.Errorf("yt-dlp setup failed: %w", err))
		return
	}

	formats, err := s.cfg.ytdlp.FetchFormats(ctx, youtube.FetchFormatsParams{
		VideoURL:    source,
		CookiesFile: s.cfg.cookiesFile,
	})
	if err != nil {
		s.setVideoError(err)
		return
	}

	s.mu.Lock()
	if ctx.Err() == nil {
		s.title = formats.Title
		s.thumbnail = formats.Thumbnail
		s.resolutions = formats.Resolutions
		if len(formats.Resolutions) > 0 {
			s.selectedHeight = formats.Resolutions[0].Height
		}
		s.videoStatus = "select"
	}
	s.mu.Unlock()
}

func (s *studio) startDownload(maxHeight int) error {
	s.mu.Lock()
	if s.source == "" {
		s.mu.Unlock()
		return errors.New("no video URL loaded")
	}
	if s.videoStatus == "probing" || s.videoStatus == "downloading" {
		s.mu.Unlock()
		return errors.New("video is already loading")
	}
	if s.loadCancel != nil {
		s.loadCancel()
	}
	ctx, cancel := context.WithCancel(logger.ToCtx(s.cfg.ctx, s.cfg.logger))
	s.loadCancel = cancel
	s.videoStatus = "downloading"
	s.videoError = ""
	s.downloadProgress = 0
	s.selectedHeight = maxHeight
	source := s.source
	s.mu.Unlock()

	go s.downloadSource(ctx, source, maxHeight)
	return nil
}

func (s *studio) downloadSource(ctx context.Context, source string, maxHeight int) {
	cacheKey := sourceHash(fmt.Sprintf("%s#%d", source, maxHeight))
	dlDir := filepath.Join(s.cfg.workDir, "videos", cacheKey)
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		s.setVideoError(err)
		return
	}

	var videoPath, title string
	if cachedPath, cachedTitle, ok := findCachedVideo(dlDir); ok {
		videoPath, title = cachedPath, cachedTitle
	} else {
		if err := s.cfg.ytdlp.Ensure(ctx); err != nil {
			s.setVideoError(fmt.Errorf("yt-dlp setup failed: %w", err))
			return
		}
		res, err := s.cfg.ytdlp.DownloadVideo(ctx, youtube.DownloadVideoParams{
			VideoURL:    source,
			Directory:   dlDir,
			CookiesFile: s.cfg.cookiesFile,
			MaxHeight:   maxHeight,
			Progress: func(fraction float64) {
				s.mu.Lock()
				if ctx.Err() == nil {
					s.downloadProgress = fraction
				}
				s.mu.Unlock()
			},
		})
		if err != nil {
			s.setVideoError(err)
			return
		}
		videoPath, title = res.Path, res.Title
		saveCachedMeta(dlDir, videoPath, title)
	}

	info, err := probeVideo(ctx, videoPath)
	if err != nil {
		s.setVideoError(err)
		return
	}

	if title == "" {
		title = strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath))
	}

	s.mu.Lock()
	if ctx.Err() == nil {
		s.videoPath = videoPath
		if title != "" {
			s.title = title
		}
		s.info = info
		s.downloadProgress = 1
		s.videoStatus = "ready"
	}
	s.mu.Unlock()
}

func sourceHash(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:8])
}

type cachedMeta struct {
	File  string `json:"file"`
	Title string `json:"title"`
}

func saveCachedMeta(dir, videoPath, title string) {
	data, err := json.Marshal(cachedMeta{File: filepath.Base(videoPath), Title: title})
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, "meta.json"), data, 0o644)
}

func findCachedVideo(dir string) (string, string, bool) {
	data, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return "", "", false
	}
	var meta cachedMeta
	if err := json.Unmarshal(data, &meta); err != nil || meta.File == "" {
		return "", "", false
	}
	full := filepath.Join(dir, filepath.Base(meta.File))
	if stat, err := os.Stat(full); err != nil || stat.IsDir() || stat.Size() == 0 {
		return "", "", false
	}
	return full, meta.Title, true
}

func (s *studio) setVideoError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.videoStatus == "downloading" || s.videoStatus == "probing" {
		s.videoStatus = "error"
		s.videoError = err.Error()
	}
}

func (s *studio) upsertTrack(language, content string) track {
	language = strings.ToLower(strings.TrimSpace(language))
	if language == "" {
		language = "und"
	}
	label := subtitle.LanguageName(language)
	if strings.HasPrefix(label, "the language") {
		label = strings.ToUpper(language)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.tracks {
		if s.tracks[i].Language == language {
			s.tracks[i].Content = content
			s.tracks[i].Label = label
			return s.tracks[i]
		}
	}
	s.nextTrackID++
	t := track{
		ID:       strconv.Itoa(s.nextTrackID),
		Language: language,
		Label:    label,
		Content:  content,
	}
	s.tracks = append(s.tracks, t)
	return t
}

func (s *studio) beginTask(kind, stage string) (context.Context, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.task != nil && s.task.Status == "running" {
		return nil, 0, errors.New("another task is already running")
	}
	s.nextTaskID++
	id := s.nextTaskID
	ctx, cancel := context.WithCancel(logger.ToCtx(s.cfg.ctx, s.cfg.logger))
	s.taskCancel = cancel
	s.task = &taskState{
		ID:     id,
		Kind:   kind,
		Status: "running",
		Stage:  stage,
	}
	return ctx, id, nil
}

func (s *studio) updateTask(id int, progress float64, stage string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.task == nil || s.task.ID != id {
		return
	}
	if progress > s.task.Progress {
		s.task.Progress = min(progress, 1)
	}
	if stage != "" {
		s.task.Stage = stage
	}
}

func (s *studio) finishTask(id int, costUSD float64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.task == nil || s.task.ID != id {
		return
	}
	s.task.CostUSD = costUSD
	if err != nil {
		s.task.Status = "error"
		s.task.Error = err.Error()
	} else {
		s.task.Status = "done"
		s.task.Progress = 1
		s.task.Stage = "Done"
	}
}

func (s *studio) recordExport(kind, savedPath string) exportItem {
	var size int64
	if stat, err := os.Stat(savedPath); err == nil {
		size = stat.Size()
	}
	name := filepath.Base(savedPath)
	item := exportItem{
		Name:        name,
		Kind:        kind,
		SavedPath:   savedPath,
		DownloadURL: "/api/exports/" + name,
		SizeBytes:   size,
		CreatedAt:   time.Now().Unix(),
	}
	s.mu.Lock()
	s.exports = append([]exportItem{item}, s.exports...)
	s.mu.Unlock()
	return item
}

// ---- HTTP handlers ----

func (s *studio) handleState(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.snapshot())
}

func (s *studio) handleLoad(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Source string `json:"source"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request")
		return
	}
	if strings.TrimSpace(req.Source) == "" {
		writeError(w, http.StatusBadRequest, "URL or file path is required")
		return
	}
	s.startLoad(req.Source)
	writeJSON(w, http.StatusAccepted, s.snapshot())
}

func (s *studio) handleDownload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MaxHeight int `json:"max_height"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	if req.MaxHeight < 0 {
		writeError(w, http.StatusBadRequest, "Invalid resolution")
		return
	}
	if err := s.startDownload(req.MaxHeight); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, s.snapshot())
}

func (s *studio) handleVideo(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	path := s.videoPath
	status := s.videoStatus
	s.mu.RUnlock()

	if status != "ready" || path == "" {
		writeError(w, http.StatusNotFound, "Video not ready")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.ServeFile(w, r, path)
}

func (s *studio) handleAddTrack(w http.ResponseWriter, r *http.Request) {
	var language, content string

	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid multipart upload")
			return
		}
		language = strings.ToLower(strings.TrimSpace(r.FormValue("language")))
		file, header, err := r.FormFile("file")
		if err != nil {
			writeError(w, http.StatusBadRequest, "No subtitle file uploaded")
			return
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, 2<<20))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to read file")
			return
		}
		content = strings.TrimPrefix(string(data), "\xef\xbb\xbf")
		if strings.HasSuffix(strings.ToLower(header.Filename), ".vtt") || strings.HasPrefix(strings.TrimSpace(content), "WEBVTT") {
			content = subtitle.VTTToSRT(content)
		}
	} else {
		var req struct {
			Language string `json:"language"`
			Content  string `json:"content"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "Invalid request")
			return
		}
		language = strings.ToLower(strings.TrimSpace(req.Language))
		content = strings.TrimPrefix(req.Content, "\xef\xbb\xbf")
		if strings.HasPrefix(strings.TrimSpace(content), "WEBVTT") {
			content = subtitle.VTTToSRT(content)
		}
	}

	if language == "" || !subtitle.LanguageCodePattern.MatchString(language) {
		writeError(w, http.StatusBadRequest, "Invalid language code (e.g. en, tr, es)")
		return
	}
	t := s.upsertTrack(language, content)
	writeJSON(w, http.StatusOK, t)
}

func (s *studio) handleUpdateTrack(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.tracks {
		if s.tracks[i].ID == id {
			s.tracks[i].Content = req.Content
			writeJSON(w, http.StatusOK, s.tracks[i])
			return
		}
	}
	writeError(w, http.StatusNotFound, "Track not found")
}

func (s *studio) handleDeleteTrack(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.tracks {
		if s.tracks[i].ID == id {
			s.tracks = append(s.tracks[:i], s.tracks[i+1:]...)
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
	}
	writeError(w, http.StatusNotFound, "Track not found")
}

func (s *studio) handleTranscribe(w http.ResponseWriter, r *http.Request) {
	if s.cfg.apiKey == "" {
		writeError(w, http.StatusServiceUnavailable, "OPENROUTER_API_KEY is not set")
		return
	}
	var req struct {
		SourceLanguage string `json:"source_language"`
		Model          string `json:"model"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)
	sourceLang := strings.ToLower(strings.TrimSpace(req.SourceLanguage))
	if sourceLang != "" && !subtitle.LanguageCodePattern.MatchString(sourceLang) {
		writeError(w, http.StatusBadRequest, "Invalid source language code")
		return
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = s.cfg.transcribeModel
	}

	s.mu.RLock()
	videoPath := s.videoPath
	ready := s.videoStatus == "ready"
	s.mu.RUnlock()
	if !ready || videoPath == "" {
		writeError(w, http.StatusBadRequest, "Video is not ready yet")
		return
	}

	ctx, taskID, err := s.beginTask("transcribe", "Transcribing with "+model)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	go func() {
		tr := subtitle.NewTranscriber(subtitle.NewClient(s.cfg.apiKey, ""), model)
		tr.Language = sourceLang
		tr.Progress = func(fraction float64, stage string) {
			s.updateTask(taskID, fraction, stage)
		}
		res, err := tr.Transcribe(ctx, videoPath)
		if err != nil {
			s.finishTask(taskID, res.CostUSD, err)
			return
		}
		lang := sourceLang
		if lang == "" {
			lang = strings.ToLower(strings.TrimSpace(res.Language))
		}
		if !subtitle.LanguageCodePattern.MatchString(lang) {
			lang = "en"
		}
		s.upsertTrack(lang, res.SRT)
		s.finishTask(taskID, res.CostUSD, nil)
	}()

	writeJSON(w, http.StatusAccepted, s.snapshot())
}

func (s *studio) handleTranslate(w http.ResponseWriter, r *http.Request) {
	if s.cfg.apiKey == "" {
		writeError(w, http.StatusServiceUnavailable, "OPENROUTER_API_KEY is not set")
		return
	}
	var req struct {
		TrackID        string `json:"track_id"`
		TargetLanguage string `json:"target_language"`
		Model          string `json:"model"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request")
		return
	}
	target := strings.ToLower(strings.TrimSpace(req.TargetLanguage))
	if !subtitle.LanguageCodePattern.MatchString(target) {
		writeError(w, http.StatusBadRequest, "Invalid target language code")
		return
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = s.cfg.translateModel
	}

	s.mu.RLock()
	var source *track
	for i := range s.tracks {
		if s.tracks[i].ID == req.TrackID {
			t := s.tracks[i]
			source = &t
			break
		}
	}
	s.mu.RUnlock()
	if source == nil {
		writeError(w, http.StatusNotFound, "Source track not found")
		return
	}
	cues, err := subtitle.ParseSRT(source.Content)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Source subtitle is invalid SRT: "+err.Error())
		return
	}

	ctx, taskID, err := s.beginTask("translate", "Translating to "+subtitle.LanguageName(target))
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	go func() {
		translator := subtitle.NewTranslator(subtitle.NewClient(s.cfg.apiKey, ""), model)
		translator.Progress = func(fraction float64) {
			s.updateTask(taskID, fraction, "")
		}
		res, err := translator.Translate(ctx, cues, subtitle.LanguageName(target))
		if err != nil {
			s.finishTask(taskID, res.CostUSD, err)
			return
		}
		s.upsertTrack(target, subtitle.RenderSRT(res.Cues))
		s.finishTask(taskID, res.CostUSD, nil)
	}()

	writeJSON(w, http.StatusAccepted, s.snapshot())
}

func (s *studio) handleExportSoft(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TrackIDs []string `json:"track_ids"`
		WhatsApp bool     `json:"whatsapp"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req)

	s.mu.RLock()
	videoPath := s.videoPath
	title := s.title
	info := s.info
	ready := s.videoStatus == "ready"
	var chosen []softSubTrack
	if len(req.TrackIDs) == 0 {
		for _, t := range s.tracks {
			chosen = append(chosen, softSubTrack{Language: t.Language, Content: t.Content})
		}
	} else {
		want := map[string]bool{}
		for _, id := range req.TrackIDs {
			want[id] = true
		}
		for _, t := range s.tracks {
			if want[t.ID] {
				chosen = append(chosen, softSubTrack{Language: t.Language, Content: t.Content})
			}
		}
	}
	s.mu.RUnlock()

	if !ready || videoPath == "" {
		writeError(w, http.StatusBadRequest, "Video is not ready yet")
		return
	}
	if len(chosen) == 0 {
		writeError(w, http.StatusBadRequest, "No subtitle tracks to embed")
		return
	}

	ctx, taskID, err := s.beginTask("export-soft", "Muxing soft-coded subtitles")
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	suffix := "-softsub"
	if req.WhatsApp {
		suffix += "-whatsapp"
	}
	outPath := uniqueOutputPath(s.cfg.outDir, sanitizeFilename(title)+suffix, ".mp4")
	go func() {
		if err := exportSoftSub(ctx, videoPath, info, chosen, req.WhatsApp, outPath); err != nil {
			s.finishTask(taskID, 0, err)
			return
		}
		s.recordExport("soft", outPath)
		s.finishTask(taskID, 0, nil)
	}()

	writeJSON(w, http.StatusAccepted, s.snapshot())
}

func (s *studio) handleExportHard(w http.ResponseWriter, r *http.Request) {
	// Allow up to 128 MB of rendered PNG frames in memory/disk for long videos.
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid multipart form: "+err.Error())
		return
	}
	defer r.MultipartForm.RemoveAll()

	var segments []overlaySegment
	if err := json.Unmarshal([]byte(r.FormValue("segments")), &segments); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid segments payload")
		return
	}
	lang := strings.ToLower(strings.TrimSpace(r.FormValue("language")))
	if lang == "" {
		lang = "sub"
	}
	whatsapp := r.FormValue("whatsapp") == "true" || r.FormValue("whatsapp") == "1"

	s.mu.RLock()
	videoPath := s.videoPath
	title := s.title
	info := s.info
	ready := s.videoStatus == "ready"
	s.mu.RUnlock()
	if !ready || videoPath == "" {
		writeError(w, http.StatusBadRequest, "Video is not ready yet")
		return
	}

	imageDir, err := os.MkdirTemp(s.cfg.workDir, "frames-*")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Write each uploaded cue_<idx>.png into imageDir.
	savedIndices := map[int]bool{}
	for _, seg := range segments {
		if seg.ImageIndex < 0 || savedIndices[seg.ImageIndex] {
			continue
		}
		field := fmt.Sprintf("frame_%d", seg.ImageIndex)
		file, _, err := r.FormFile(field)
		if err != nil {
			os.RemoveAll(imageDir)
			writeError(w, http.StatusBadRequest, "Missing rendered subtitle frame "+field)
			return
		}
		dst, err := os.Create(filepath.Join(imageDir, fmt.Sprintf("cue_%d.png", seg.ImageIndex)))
		if err != nil {
			file.Close()
			os.RemoveAll(imageDir)
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_, copyErr := io.Copy(dst, file)
		file.Close()
		closeErr := dst.Close()
		if copyErr != nil || closeErr != nil {
			os.RemoveAll(imageDir)
			writeError(w, http.StatusInternalServerError, "Failed to save subtitle frame")
			return
		}
		savedIndices[seg.ImageIndex] = true
	}

	ctx, taskID, err := s.beginTask("export-hard", "Encoding hard-coded subtitles")
	if err != nil {
		os.RemoveAll(imageDir)
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	suffix := "-hardsub-" + lang
	if whatsapp {
		suffix += "-whatsapp"
	}
	outPath := uniqueOutputPath(s.cfg.outDir, sanitizeFilename(title)+suffix, ".mp4")
	go func() {
		defer os.RemoveAll(imageDir)
		err := exportHardSub(ctx, hardSubParams{
			VideoPath: videoPath,
			Info:      info,
			Segments:  segments,
			ImageDir:  imageDir,
			WhatsApp:  whatsapp,
			OutPath:   outPath,
			Progress: func(fraction float64) {
				s.updateTask(taskID, fraction, "Encoding hard-coded subtitles")
			},
		})
		if err != nil {
			s.finishTask(taskID, 0, err)
			return
		}
		s.recordExport("hard", outPath)
		s.finishTask(taskID, 0, nil)
	}()

	writeJSON(w, http.StatusAccepted, s.snapshot())
}

func (s *studio) handleExportSRT(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TrackID string `json:"track_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request")
		return
	}

	s.mu.RLock()
	title := s.title
	var chosen *track
	for i := range s.tracks {
		if s.tracks[i].ID == req.TrackID {
			t := s.tracks[i]
			chosen = &t
			break
		}
	}
	s.mu.RUnlock()
	if chosen == nil {
		writeError(w, http.StatusNotFound, "Track not found")
		return
	}

	outPath := uniqueOutputPath(s.cfg.outDir, sanitizeFilename(title)+"-"+chosen.Language, ".srt")
	if err := os.WriteFile(outPath, []byte(chosen.Content), 0o644); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	item := s.recordExport("srt", outPath)
	writeJSON(w, http.StatusOK, item)
}

func (s *studio) handleDownloadExport(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.mu.RLock()
	var found *exportItem
	for i := range s.exports {
		if s.exports[i].Name == name {
			item := s.exports[i]
			found = &item
			break
		}
	}
	s.mu.RUnlock()
	if found == nil {
		writeError(w, http.StatusNotFound, "Export not found")
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", found.Name))
	http.ServeFile(w, r, found.SavedPath)
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
