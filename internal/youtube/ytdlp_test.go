package youtube

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"subbed/internal/logger"
)

// fakeYtDlpScript logs its arguments to $FAKE_LOG and answers like yt-dlp for the commands the app uses.
const fakeYtDlpScript = `#!/bin/sh
echo "$@" >> "$FAKE_LOG"
case "$1" in
--version) echo 2026.10.10; exit 0 ;;
--update-to) echo "Updated yt-dlp to nightly@2026.10.10"; exit 0 ;;
esac
if [ -n "$FAKE_FAIL" ]; then
	echo "ERROR: Sign in to confirm you're not a bot" >&2
	exit 1
fi
printf '[youtube] Extracting URL\nWARNING: slow\npartial' >&2
echo "PROGRESS 100 400 NA"
echo "PROGRESS 400 400 NA"
echo "$FAKE_AUDIO"
`

// newTestYtDlp manages the binary at path and ignores whatever yt-dlp or node the machine running the tests has.
func newTestYtDlp(path string) *YtDlp {
	ytdlp := NewYtDlp(path)
	ytdlp.lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	return ytdlp
}

// newFakeYtDlp installs the stand-in binary and returns the manager and the file its calls are logged to.
func newFakeYtDlp(t *testing.T) (*YtDlp, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bin", "yt-dlp")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(fakeYtDlpScript), 0o755))
	log := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("FAKE_LOG", log)
	return newTestYtDlp(path), log
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if !os.IsNotExist(err) {
		require.NoError(t, err)
	}
	return string(data)
}

func TestYtDlpAssetName(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch string
		musl         bool
		want         string
		wantErr      bool
	}{
		{"linux", "amd64", true, "yt-dlp_musllinux", false},
		{"linux", "arm64", true, "yt-dlp_musllinux_aarch64", false},
		{"linux", "amd64", false, "yt-dlp_linux", false},
		{"linux", "arm64", false, "yt-dlp_linux_aarch64", false},
		{"darwin", "arm64", false, "yt-dlp_macos", false},
		{"linux", "riscv64", false, "", true},
		{"windows", "amd64", false, "", true},
	} {
		got, err := ytDlpAssetName(tc.goos, tc.goarch, tc.musl)
		assert.Equal(t, tc.want, got, "%s/%s musl=%v", tc.goos, tc.goarch, tc.musl)
		assert.Equal(t, tc.wantErr, err != nil, "%s/%s musl=%v: %v", tc.goos, tc.goarch, tc.musl, err)
	}
}

func TestYtDlpEnsureDownloadsOnlyWhenMissing(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Write([]byte("#!/bin/sh\necho downloaded\n"))
	}))
	defer server.Close()

	ytdlp := newTestYtDlp(filepath.Join(t.TempDir(), "bin", "yt-dlp"))
	ytdlp.baseURL = server.URL + "/"
	for range 2 {
		require.NoError(t, ytdlp.Ensure(context.Background()))
	}

	info, err := os.Stat(ytdlp.path)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode().Perm()&0o100, "the binary is executable")
	assert.EqualValues(t, 1, requests.Load(), "downloads")
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(ytdlp.path), ".yt-dlp-download-*"))
	assert.Empty(t, leftovers, "temporary files")
}

func TestYtDlpEnsureLeavesNothingBehindOnFailure(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	ytdlp := newTestYtDlp(filepath.Join(t.TempDir(), "bin", "yt-dlp"))
	ytdlp.baseURL = server.URL + "/"
	assert.ErrorContains(t, ytdlp.Ensure(context.Background()), "404")
	entries, _ := os.ReadDir(filepath.Dir(ytdlp.path))
	assert.Empty(t, entries)
}

func TestYtDlpVersionAndUpdate(t *testing.T) {
	ytdlp, log := newFakeYtDlp(t)

	version, err := ytdlp.Version(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "2026.10.10", version)

	result, err := ytdlp.Update(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "2026.10.10", result.Version)
	assert.Contains(t, result.Output, "Updated yt-dlp")
	assert.Contains(t, readLog(t, log), "--update-to nightly")

	missing := newTestYtDlp(filepath.Join(t.TempDir(), "nope"))
	_, err = missing.Version(context.Background())
	assert.Error(t, err, "a missing binary has no version")
}

func TestYtDlpDownloadAudio(t *testing.T) {
	ytdlp, log := newFakeYtDlp(t)
	t.Setenv("FAKE_AUDIO", "/data/jNQXAC9IVRw.webm")

	logs := &bytes.Buffer{}
	ctx := logger.ToCtx(context.Background(), slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	var fractions []float64
	progress := func(fraction float64) { fractions = append(fractions, fraction) }
	path, err := ytdlp.DownloadAudio(ctx, DownloadAudioParams{VideoURL: "https://www.youtube.com/watch?v=jNQXAC9IVRw", Directory: t.TempDir(), CookiesFile: "/tmp/cookies.txt", Progress: progress})
	require.NoError(t, err)
	assert.Equal(t, "/data/jNQXAC9IVRw.webm", path, "the path is the last line that isn't progress")
	assert.Equal(t, []float64{0.25, 1}, fractions)

	called := readLog(t, log)
	for _, want := range []string{"--no-playlist", "--format bestaudio/best", "--extract-audio", "--remote-components ejs:github", "--cookies /tmp/cookies.txt", "-- https://www.youtube.com/watch?v=jNQXAC9IVRw"} {
		assert.Contains(t, called, want)
	}
	for _, want := range []string{`msg="yt-dlp: [youtube] Extracting URL"`, `msg="yt-dlp: WARNING: slow"`, `msg="yt-dlp: partial"`} {
		assert.Contains(t, logs.String(), want)
	}

	_, err = ytdlp.DownloadAudio(context.Background(), DownloadAudioParams{VideoURL: "https://youtu.be/x", Directory: t.TempDir()})
	require.NoError(t, err)
	calls := strings.Split(strings.TrimSpace(readLog(t, log)), "\n")
	assert.NotContains(t, calls[len(calls)-1], "--cookies", "cookies are only passed with a file")
}

// A real yt-dlp starts ffmpeg and a JavaScript runtime. Canceling must stop those as well, and must not wait for
// them to finish by themselves: a child that outlives yt-dlp keeps its output open.
func TestYtDlpDownloadAudioStopsPromptlyWhenCanceledEvenWithChildProcesses(t *testing.T) {
	ytdlp, _ := newFakeYtDlp(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("CHILD_PID_FILE", pidFile)
	slow := `#!/bin/sh
sleep 60 &
echo $! > "$CHILD_PID_FILE"
echo "PROGRESS 10 100 NA"
wait
echo /tmp/never.opus
`
	require.NoError(t, os.WriteFile(ytdlp.path, []byte(slow), 0o755))
	t.Cleanup(func() {
		// whatever the outcome, don't leave the sleeping child behind
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	var once sync.Once
	progress := func(float64) { once.Do(func() { close(started) }) }
	result := make(chan error, 1)
	go func() {
		_, err := ytdlp.DownloadAudio(ctx, DownloadAudioParams{VideoURL: "https://youtu.be/x", Directory: t.TempDir(), Progress: progress})
		result <- err
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the download never started")
	}
	cancel()
	select {
	case err := <-result:
		assert.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("a canceled download kept waiting for its child process")
	}

	data, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH }, 3*time.Second, 20*time.Millisecond,
		"the child process was left running after the download was canceled")
}

func TestParseProgress(t *testing.T) {
	for _, tc := range []struct {
		line string
		want float64
		ok   bool
	}{
		{"PROGRESS 100 400 NA", 0.25, true},
		{"PROGRESS 400 400 NA", 1, true},
		{"PROGRESS 50 NA 200", 0.25, true},
		{"PROGRESS 500 400 NA", 1, true},
		{"PROGRESS 0 400 NA", 0, true},
		{"PROGRESS 50 NA NA", 0, false},
		{"PROGRESS NA 400 NA", 0, false},
		{"PROGRESS 100 0 NA", 0, false},
		{"PROGRESS 100 400", 0, false},
		{"/data/video.opus", 0, false},
		{"[download] 25.0% of 1MiB", 0, false},
	} {
		got, ok := parseProgress(tc.line)
		assert.Equal(t, tc.ok, ok, tc.line)
		assert.Equal(t, tc.want, got, tc.line)
	}
}

func TestYtDlpDownloadAudioReportsTheError(t *testing.T) {
	ytdlp, _ := newFakeYtDlp(t)
	t.Setenv("FAKE_FAIL", "1")
	_, err := ytdlp.DownloadAudio(context.Background(), DownloadAudioParams{VideoURL: "https://youtu.be/x", Directory: t.TempDir()})
	assert.ErrorContains(t, err, "Sign in to confirm")
}

// newPathYtDlp returns a manager whose own copy is missing and whose PATH holds the fake yt-dlp and node.
func newPathYtDlp(t *testing.T) (*YtDlp, string) {
	t.Helper()
	fake, log := newFakeYtDlp(t)
	ytdlp := newTestYtDlp(filepath.Join(t.TempDir(), "bin", "yt-dlp"))
	ytdlp.lookPath = func(name string) (string, error) {
		if name == "yt-dlp" {
			return fake.path, nil
		}
		return "/usr/bin/" + name, nil
	}
	return ytdlp, log
}

func TestYtDlpPrefersTheOneInPath(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	defer server.Close()
	ytdlp, log := newPathYtDlp(t)
	ytdlp.baseURL = server.URL + "/"
	t.Setenv("FAKE_AUDIO", "/data/a.webm")

	require.NoError(t, ytdlp.Ensure(context.Background()))
	assert.Zero(t, requests.Load(), "downloads")
	_, err := os.Stat(ytdlp.path)
	assert.True(t, os.IsNotExist(err), "own copy was created")

	version, err := ytdlp.Version(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "2026.10.10", version)

	_, err = ytdlp.DownloadAudio(context.Background(), DownloadAudioParams{VideoURL: "https://youtu.be/x", Directory: t.TempDir()})
	require.NoError(t, err)
	assert.Contains(t, readLog(t, log), "--js-runtimes node")
}

func TestYtDlpDoesNotUpdateTheOneInPath(t *testing.T) {
	ytdlp, log := newPathYtDlp(t)
	result, err := ytdlp.Update(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "2026.10.10", result.Version)
	assert.Contains(t, result.Output, "from PATH")
	assert.NotContains(t, readLog(t, log), "--update-to")
}

func TestYtDlpDownloadVideo(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "yt-dlp")
	require.NoError(t, os.WriteFile(script, []byte(`#!/bin/sh
echo "TITLE Sample X Video"
echo "PROGRESS 50 100 NA"
echo "PROGRESS 100 100 NA"
echo "/tmp/2136114724777435206.mp4"
`), 0o755))

	ytdlp := newTestYtDlp(script)
	var seen []float64
	res, err := ytdlp.DownloadVideo(context.Background(), DownloadVideoParams{
		VideoURL:  "https://x.com/Rainmaker1973/status/2136114724777435206",
		Directory: dir,
		Progress:  func(f float64) { seen = append(seen, f) },
	})
	require.NoError(t, err)
	assert.Equal(t, "Sample X Video", res.Title)
	assert.Equal(t, "/tmp/2136114724777435206.mp4", res.Path)
	assert.Equal(t, []float64{0.5, 1}, seen)
}

func TestYtDlpFetchFormats(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "yt-dlp")
	require.NoError(t, os.WriteFile(script, []byte(`#!/bin/sh
cat <<'EOF'
{
  "title": "Sample Video",
  "thumbnail": "https://example.com/thumb.jpg",
  "duration": 31.1,
  "formats": [
    {"vcodec": "none", "height": 0},
    {"vcodec": "avc1", "width": 480, "height": 854, "filesize": 1200000},
    {"vcodec": "avc1", "width": 720, "height": 1280, "filesize": 3500000},
    {"vcodec": "vp9", "width": 720, "height": 1280, "filesize": 2800000}
  ]
}
EOF
`), 0o755))

	ytdlp := newTestYtDlp(script)
	res, err := ytdlp.FetchFormats(context.Background(), FetchFormatsParams{VideoURL: "https://x.com/test/status/1"})
	require.NoError(t, err)
	assert.Equal(t, "Sample Video", res.Title)
	assert.Equal(t, "https://example.com/thumb.jpg", res.Thumbnail)
	require.Len(t, res.Resolutions, 2)
	assert.Equal(t, 1280, res.Resolutions[0].Height)
	assert.Equal(t, "1280p (720×1280)", res.Resolutions[0].Label)
	assert.Equal(t, 854, res.Resolutions[1].Height)
}
