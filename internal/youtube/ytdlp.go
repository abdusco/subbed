package youtube

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"subbed/internal/logger"
)

const (
	defaultYtDlpBaseURL  = "https://github.com/yt-dlp/yt-dlp-nightly-builds/releases/latest/download/"
	ytDlpDownloadTimeout = 5 * time.Minute
	// killWaitDelay is how long a canceled yt-dlp may take to close its output before it is cut off
	killWaitDelay = 2 * time.Second
)

// YtDlp runs yt-dlp. A yt-dlp found in PATH is preferred and left alone: whoever installed it updates it.
// Otherwise it uses its own copy at path, downloaded when missing and updated manually to nightly builds.
type YtDlp struct {
	path    string
	baseURL string
	http    *http.Client
	// mutex keeps an update from replacing the binary while a download is using it
	mutex sync.RWMutex
	// lookPath is replaced in tests
	lookPath func(file string) (string, error)
}

// NewYtDlp uses the yt-dlp in PATH if there is one, else manages the binary at path.
func NewYtDlp(path string) *YtDlp {
	return &YtDlp{
		path:     path,
		baseURL:  defaultYtDlpBaseURL,
		http:     &http.Client{Timeout: ytDlpDownloadTimeout},
		lookPath: exec.LookPath,
	}
}

// ytDlpAssetName is the file of a release that runs on the given platform. musl is true on Alpine and similar.
func ytDlpAssetName(goos, goarch string, musl bool) (string, error) {
	suffix := ""
	switch goarch {
	case "amd64":
	case "arm64":
		suffix = "_aarch64"
	default:
		return "", fmt.Errorf("no yt-dlp build for %s/%s", goos, goarch)
	}
	switch {
	case goos == "darwin":
		return "yt-dlp_macos", nil
	case goos == "linux" && musl:
		return "yt-dlp_musllinux" + suffix, nil
	case goos == "linux":
		return "yt-dlp_linux" + suffix, nil
	}
	return "", fmt.Errorf("no yt-dlp build for %s/%s", goos, goarch)
}

func runsOnMusl() bool {
	matches, _ := filepath.Glob("/lib/ld-musl-*")
	return len(matches) > 0
}

type binaryResult struct {
	Path     string
	FromPath bool
}

// binary returns the yt-dlp to run, and whether it is the one from PATH.
func (y *YtDlp) binary() binaryResult {
	if found, err := y.lookPath("yt-dlp"); err == nil {
		return binaryResult{Path: found, FromPath: true}
	}
	return binaryResult{Path: y.path}
}

// Ensure downloads the latest nightly build if there is no yt-dlp in PATH and no copy of our own yet.
func (y *YtDlp) Ensure(ctx context.Context) error {
	y.mutex.Lock()
	defer y.mutex.Unlock()
	return y.ensure(ctx)
}

func (y *YtDlp) ensure(ctx context.Context) error {
	if y.binary().FromPath {
		return nil
	}
	if _, err := os.Stat(y.path); err == nil {
		return nil
	}
	asset, err := ytDlpAssetName(runtime.GOOS, runtime.GOARCH, runsOnMusl())
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(y.path), 0o755); err != nil {
		return err
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, y.baseURL+asset, nil)
	if err != nil {
		return err
	}
	response, err := y.http.Do(request)
	if err != nil {
		return fmt.Errorf("failed to download yt-dlp: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to download yt-dlp: status %d", response.StatusCode)
	}

	// write next to the target and rename, so a failed download never leaves a broken binary behind
	partial, err := os.CreateTemp(filepath.Dir(y.path), ".yt-dlp-download-*")
	if err != nil {
		return err
	}
	defer os.Remove(partial.Name())
	if _, err := io.Copy(partial, response.Body); err != nil {
		partial.Close()
		return fmt.Errorf("failed to download yt-dlp: %w", err)
	}
	if err := partial.Close(); err != nil {
		return err
	}
	if err := os.Chmod(partial.Name(), 0o755); err != nil {
		return err
	}
	return os.Rename(partial.Name(), y.path)
}

// Version returns the installed version, or an error if yt-dlp is missing or broken.
func (y *YtDlp) Version(ctx context.Context) (string, error) {
	y.mutex.RLock()
	defer y.mutex.RUnlock()
	return y.version(ctx)
}

func (y *YtDlp) version(ctx context.Context) (string, error) {
	output, err := exec.CommandContext(ctx, y.binary().Path, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("yt-dlp --version failed: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

type UpdateResult struct {
	Version string
	Output  string
}

// Update installs our own yt-dlp if it is missing, then switches it to the latest nightly build. It returns the
// new version and what yt-dlp printed. A yt-dlp from PATH is not touched.
func (y *YtDlp) Update(ctx context.Context) (UpdateResult, error) {
	y.mutex.Lock()
	defer y.mutex.Unlock()
	if y.binary().FromPath {
		version, err := y.version(ctx)
		return UpdateResult{Version: version, Output: "Using the yt-dlp from PATH; it is not updated here"}, err
	}
	if err := y.ensure(ctx); err != nil {
		return UpdateResult{}, err
	}
	var combined bytes.Buffer
	command := exec.CommandContext(ctx, y.path, "--update-to", "nightly")
	command.Stdout, command.Stderr = &combined, &combined
	if err := command.Run(); err != nil {
		return UpdateResult{Output: combined.String()}, fmt.Errorf("yt-dlp update failed: %w: %s", err, strings.TrimSpace(combined.String()))
	}
	version, err := y.version(ctx)
	return UpdateResult{Version: version, Output: strings.TrimSpace(combined.String())}, err
}

// progressPrefix starts the progress lines that yt-dlp is asked to print, so they can't be mistaken for the file path.
const (
	progressPrefix = "PROGRESS "
	titlePrefix    = "TITLE "
)

// parseProgress reads a "PROGRESS <downloaded> <total> <estimated total>" line, where the sizes are bytes or "NA".
// It returns the fraction that is downloaded; ok is false for any other line or when no total is known.
func parseProgress(line string) (fraction float64, ok bool) {
	fields := strings.Fields(strings.TrimPrefix(line, progressPrefix))
	if !strings.HasPrefix(line, progressPrefix) || len(fields) != 3 {
		return 0, false
	}
	downloaded, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, false
	}
	for _, total := range fields[1:] {
		if size, err := strconv.ParseFloat(total, 64); err == nil && size > 0 {
			return min(downloaded/size, 1), true
		}
	}
	return 0, false
}

type DownloadAudioParams struct {
	VideoURL    string
	Directory   string
	CookiesFile string
	Progress    func(float64)
}

// DownloadAudio downloads the best audio of a video into directory and returns the file's path. cookiesFile may be
// empty. progress is called with the fraction downloaded (it may be nil), and what yt-dlp prints besides that goes
// to the context's logger line by line, at debug level.
func (y *YtDlp) DownloadAudio(ctx context.Context, p DownloadAudioParams) (string, error) {
	y.mutex.RLock()
	defer y.mutex.RUnlock()

	arguments := []string{
		"--no-playlist", "--newline",
		// --print silences yt-dlp's own progress, so ask for it again in a form that is easy to read
		"--progress", "--progress-template", "download:" + progressPrefix + "%(progress.downloaded_bytes)s %(progress.total_bytes)s %(progress.total_bytes_estimate)s",
		// YouTube serves audio-only streams as Opus or AAC inside a WebM or MP4 container. -x keeps the codec and
		// only gives the file an audio extension (.opus, .m4a); a video that has no audio-only stream is reduced
		// to its audio.
		"--format", "bestaudio/best", "--extract-audio",
		"--output", filepath.Join(p.Directory, "%(id)s.%(ext)s"),
		"--no-simulate", "--print", "after_move:filepath",
	}
	// YouTube needs a JavaScript runtime (yt-dlp only looks for deno by default) and a script that solves its
	// challenges. The standalone builds include the script; a pip install doesn't, so yt-dlp may fetch it from
	// GitHub, as it recommends itself.
	if _, err := y.lookPath("node"); err == nil {
		arguments = append(arguments, "--js-runtimes", "node")
	}
	arguments = append(arguments, "--remote-components", "ejs:github")
	if p.CookiesFile != "" {
		arguments = append(arguments, "--cookies", p.CookiesFile)
	}
	arguments = append(arguments, "--", p.VideoURL)

	// stdout holds the progress lines, and the file's path as the last other line
	var path string
	stdout := &lineWriter{emit: func(line string) {
		if strings.HasPrefix(line, progressPrefix) {
			if fraction, ok := parseProgress(line); ok && p.Progress != nil {
				p.Progress(fraction)
			}
			return
		}
		path = line
	}}
	stderr := &lineWriter{emit: func(line string) {
		logger.FromCtx(ctx).Debug("yt-dlp: " + line)
	}}
	command := exec.CommandContext(ctx, y.binary().Path, arguments...)
	command.Stdout, command.Stderr = stdout, stderr
	stopWithChildren(command)
	err := command.Run()
	stdout.Flush()
	stderr.Flush()
	if err != nil {
		return "", fmt.Errorf("yt-dlp failed: %w: %s", err, stderr.Last())
	}
	if path == "" {
		return "", errors.New("yt-dlp did not report the downloaded file")
	}
	return path, nil
}

type FetchFormatsParams struct {
	VideoURL    string
	CookiesFile string
}

// VideoResolution is one downloadable video resolution option returned by yt-dlp.
type VideoResolution struct {
	Height   int    `json:"height"`
	Width    int    `json:"width"`
	Label    string `json:"label"`
	Filesize int64  `json:"filesize,omitempty"`
}

type VideoFormatsResult struct {
	Title       string            `json:"title"`
	Thumbnail   string            `json:"thumbnail,omitempty"`
	Duration    float64           `json:"duration,omitempty"`
	Resolutions []VideoResolution `json:"resolutions"`
}

// FetchFormats inspects a URL with yt-dlp without downloading the media and returns its title and available resolutions.
func (y *YtDlp) FetchFormats(ctx context.Context, p FetchFormatsParams) (VideoFormatsResult, error) {
	y.mutex.RLock()
	defer y.mutex.RUnlock()

	arguments := []string{
		"--no-playlist",
		"--dump-single-json",
		"--no-download",
		"--no-warnings",
	}
	if _, err := y.lookPath("node"); err == nil {
		arguments = append(arguments, "--js-runtimes", "node")
	}
	arguments = append(arguments, "--remote-components", "ejs:github")
	if p.CookiesFile != "" {
		arguments = append(arguments, "--cookies", p.CookiesFile)
	}
	arguments = append(arguments, "--", p.VideoURL)

	var stdout bytes.Buffer
	stderr := &lineWriter{emit: func(line string) {
		logger.FromCtx(ctx).Debug("yt-dlp: " + line)
	}}
	command := exec.CommandContext(ctx, y.binary().Path, arguments...)
	command.Stdout, command.Stderr = &stdout, stderr
	stopWithChildren(command)
	err := command.Run()
	stderr.Flush()
	if err != nil {
		return VideoFormatsResult{}, fmt.Errorf("yt-dlp format lookup failed: %w: %s", err, stderr.Last())
	}

	var raw struct {
		Title     string  `json:"title"`
		Thumbnail string  `json:"thumbnail"`
		Duration  float64 `json:"duration"`
		Formats   []struct {
			VCodec         string `json:"vcodec"`
			Width          int    `json:"width"`
			Height         int    `json:"height"`
			Filesize       int64  `json:"filesize"`
			FilesizeApprox int64  `json:"filesize_approx"`
		} `json:"formats"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
		return VideoFormatsResult{}, fmt.Errorf("parse yt-dlp metadata: %w", err)
	}

	byHeight := map[int]VideoResolution{}
	for _, f := range raw.Formats {
		if f.Height <= 0 || f.VCodec == "none" {
			continue
		}
		size := f.Filesize
		if size == 0 {
			size = f.FilesizeApprox
		}
		existing, found := byHeight[f.Height]
		if !found || size > existing.Filesize || (existing.Width == 0 && f.Width > 0) {
			label := fmt.Sprintf("%dp", f.Height)
			if f.Width > 0 {
				label = fmt.Sprintf("%dp (%d×%d)", f.Height, f.Width, f.Height)
			}
			byHeight[f.Height] = VideoResolution{
				Height:   f.Height,
				Width:    f.Width,
				Label:    label,
				Filesize: size,
			}
		}
	}

	resolutions := make([]VideoResolution, 0, len(byHeight))
	for _, res := range byHeight {
		resolutions = append(resolutions, res)
	}
	slices.SortFunc(resolutions, func(a, b VideoResolution) int {
		return cmp.Compare(b.Height, a.Height)
	})

	return VideoFormatsResult{
		Title:       strings.TrimSpace(raw.Title),
		Thumbnail:   strings.TrimSpace(raw.Thumbnail),
		Duration:    raw.Duration,
		Resolutions: resolutions,
	}, nil
}

type DownloadVideoParams struct {
	VideoURL    string
	Directory   string
	CookiesFile string
	// MaxHeight caps the downloaded video height (e.g. 720); 0 downloads the best available quality.
	MaxHeight int
	Progress  func(float64)
}

type DownloadVideoResult struct {
	Path  string
	Title string
}

// DownloadVideo downloads the best MP4-compatible video+audio stream for any yt-dlp-supported URL into directory
// and returns the downloaded file path and video title.
func (y *YtDlp) DownloadVideo(ctx context.Context, p DownloadVideoParams) (DownloadVideoResult, error) {
	y.mutex.RLock()
	defer y.mutex.RUnlock()

	formatSpec := "bestvideo[vcodec^=avc1][ext=mp4]+bestaudio[ext=m4a]/bestvideo[ext=mp4]+bestaudio[ext=m4a]/best[ext=mp4]/best"
	if p.MaxHeight > 0 {
		h := p.MaxHeight
		formatSpec = fmt.Sprintf(
			"bestvideo[height<=%d][vcodec^=avc1][ext=mp4]+bestaudio[ext=m4a]/bestvideo[height<=%d][ext=mp4]+bestaudio[ext=m4a]/best[height<=%d][ext=mp4]/best[height<=%d]/best",
			h, h, h, h,
		)
	}

	arguments := []string{
		"--no-playlist", "--newline",
		"--progress", "--progress-template", "download:" + progressPrefix + "%(progress.downloaded_bytes)s %(progress.total_bytes)s %(progress.total_bytes_estimate)s",
		"--format", formatSpec,
		"--merge-output-format", "mp4",
		"--output", filepath.Join(p.Directory, "%(id)s.%(ext)s"),
		"--no-simulate",
		"--print", "before_dl:" + titlePrefix + "%(title)s",
		"--print", "after_move:filepath",
	}
	if _, err := y.lookPath("node"); err == nil {
		arguments = append(arguments, "--js-runtimes", "node")
	}
	arguments = append(arguments, "--remote-components", "ejs:github")
	if p.CookiesFile != "" {
		arguments = append(arguments, "--cookies", p.CookiesFile)
	}
	arguments = append(arguments, "--", p.VideoURL)

	var result DownloadVideoResult
	stdout := &lineWriter{emit: func(line string) {
		if strings.HasPrefix(line, progressPrefix) {
			if fraction, ok := parseProgress(line); ok && p.Progress != nil {
				p.Progress(fraction)
			}
			return
		}
		if title, ok := strings.CutPrefix(line, titlePrefix); ok {
			result.Title = strings.TrimSpace(title)
			return
		}
		result.Path = line
	}}
	stderr := &lineWriter{emit: func(line string) {
		logger.FromCtx(ctx).Debug("yt-dlp: " + line)
	}}
	command := exec.CommandContext(ctx, y.binary().Path, arguments...)
	command.Stdout, command.Stderr = stdout, stderr
	stopWithChildren(command)
	err := command.Run()
	stdout.Flush()
	stderr.Flush()
	if err != nil {
		return DownloadVideoResult{}, fmt.Errorf("yt-dlp failed: %w: %s", err, stderr.Last())
	}
	if result.Path == "" {
		return DownloadVideoResult{}, errors.New("yt-dlp did not report the downloaded file")
	}
	return result, nil
}

// lineWriter splits what is written to it into lines, skipping blank ones.
type lineWriter struct {
	emit    func(line string)
	pending string
	last    string
}

func (w *lineWriter) Write(data []byte) (int, error) {
	w.pending += string(data)
	for {
		line, rest, found := strings.Cut(w.pending, "\n")
		if !found {
			return len(data), nil
		}
		w.pending = rest
		w.line(line)
	}
}

func (w *lineWriter) line(text string) {
	if text = strings.TrimSpace(text); text != "" {
		w.last = text
		w.emit(text)
	}
}

// Flush emits an unfinished last line.
func (w *lineWriter) Flush() {
	w.line(w.pending)
	w.pending = ""
}

// Last is the last non-blank line, which is where yt-dlp puts its error message.
func (w *lineWriter) Last() string { return w.last }
