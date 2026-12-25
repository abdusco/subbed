package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeTestVideo(t *testing.T, dir string) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	out := filepath.Join(dir, "sample.mp4")
	cmd := exec.Command("ffmpeg", "-y",
		"-f", "lavfi", "-i", "color=c=blue:s=160x90:d=2:r=25",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono:d=2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-shortest", out,
	)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "ffmpeg sample video: %s", string(output))
	return out
}

func makeSolidPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, color.NRGBA(c))
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func TestSanitizeFilenameAndUniquePath(t *testing.T) {
	assert.Equal(t, "Hello-World-2026", sanitizeFilename("  Hello / World: 2026!  "))
	assert.Equal(t, "video", sanitizeFilename("///"))

	dir := t.TempDir()
	first := uniqueOutputPath(dir, "clip", ".mp4")
	assert.Equal(t, filepath.Join(dir, "clip.mp4"), first)
	require.NoError(t, os.WriteFile(first, []byte("x"), 0o644))

	second := uniqueOutputPath(dir, "clip", ".mp4")
	assert.Equal(t, filepath.Join(dir, "clip-2.mp4"), second)
}

func TestBuildConcatScript(t *testing.T) {
	script := buildConcatScript([]overlaySegment{
		{Start: 0.5, End: 1.5, ImageIndex: 0},
		{Start: 2.0, End: 2.5, ImageIndex: 1},
	}, 3.0)

	assert.Contains(t, script, "file 'blank.png'\nduration 0.500000\n")
	assert.Contains(t, script, "file 'cue_0.png'\nduration 1.000000\n")
	assert.Contains(t, script, "file 'cue_1.png'\nduration 0.500000\n")
	assert.True(t, strings.HasSuffix(script, "file 'blank.png'\n"))
}

func TestProbeAndExportsEndToEnd(t *testing.T) {
	workDir := t.TempDir()
	outDir := t.TempDir()
	videoPath := makeTestVideo(t, workDir)

	s := newStudio(studioConfig{
		ctx:     context.Background(),
		workDir: workDir,
		outDir:  outDir,
	})
	s.startLoad(videoPath)

	// Wait for local probe to finish
	require.Eventually(t, func() bool {
		return s.snapshot().VideoStatus == "ready"
	}, 5*time.Second, 25*time.Millisecond)

	snap := s.snapshot()
	assert.Equal(t, 160, snap.Info.Width)
	assert.Equal(t, 90, snap.Info.Height)
	assert.InDelta(t, 2.0, snap.Info.Duration, 0.2)
	assert.True(t, snap.Info.HasAudio)

	srv := httptest.NewServer(s.routes())
	defer srv.Close()

	// Add a subtitle track via JSON
	srt := "1\n00:00:00,500 --> 00:00:01,500\nHello world\n"
	resp, err := http.Post(srv.URL+"/api/tracks", "application/json", strings.NewReader(`{"language":"en","content":`+mustJSON(t, srt)+`}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var added track
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&added))
	resp.Body.Close()
	assert.Equal(t, "en", added.Language)

	// Export SRT
	resp, err = http.Post(srv.URL+"/api/export/srt", "application/json", strings.NewReader(`{"track_id":"`+added.ID+`"}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var srtExport exportItem
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&srtExport))
	resp.Body.Close()
	assert.FileExists(t, srtExport.SavedPath)

	// Export Soft-coded MP4
	resp, err = http.Post(srv.URL+"/api/export/soft", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	resp.Body.Close()

	require.Eventually(t, func() bool {
		st := s.snapshot()
		return st.Task != nil && st.Task.Status == "done"
	}, 10*time.Second, 50*time.Millisecond)

	// Verify soft-sub MP4 has a subtitle stream
	softExport := s.snapshot().Exports[0]
	assert.Equal(t, "soft", softExport.Kind)
	assert.FileExists(t, softExport.SavedPath)
	ffprobeOut, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "s", "-show_entries", "stream=codec_name", "-of", "csv=p=0", softExport.SavedPath).Output()
	require.NoError(t, err)
	assert.Equal(t, "mov_text", strings.TrimSpace(string(ffprobeOut)))

	// Export Hard-coded MP4 with a red PNG overlay from 0.5s to 1.5s
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	require.NoError(t, mw.WriteField("language", "en"))
	require.NoError(t, mw.WriteField("segments", `[{"start":0.5,"end":1.5,"image_index":0}]`))
	part, err := mw.CreateFormFile("frame_0", "cue_0.png")
	require.NoError(t, err)
	_, err = part.Write(makeSolidPNG(t, 160, 90, color.RGBA{R: 255, G: 0, B: 0, A: 255}))
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	resp, err = http.Post(srv.URL+"/api/export/hard", mw.FormDataContentType(), &body)
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	resp.Body.Close()

	require.Eventually(t, func() bool {
		st := s.snapshot()
		return st.Task != nil && st.Task.Kind == "export-hard" && st.Task.Status != "running"
	}, 15*time.Second, 50*time.Millisecond)

	st := s.snapshot()
	require.Equal(t, "done", st.Task.Status, "hard-sub error: %s", st.Task.Error)
	hardExport := st.Exports[0]
	assert.Equal(t, "hard", hardExport.Kind)
	assert.FileExists(t, hardExport.SavedPath)

	// Download exported file via HTTP
	dlResp, err := http.Get(srv.URL + hardExport.DownloadURL)
	require.NoError(t, err)
	defer dlResp.Body.Close()
	assert.Equal(t, http.StatusOK, dlResp.StatusCode)
	assert.Contains(t, dlResp.Header.Get("Content-Disposition"), "attachment")
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func TestCachedDownloadLookup(t *testing.T) {
	dir := t.TempDir()
	assert.Equal(t, sourceHash("https://x.com/a/status/1"), sourceHash("https://x.com/a/status/1"))
	assert.NotEqual(t, sourceHash("https://x.com/a/status/1"), sourceHash("https://x.com/a/status/2"))

	_, _, ok := findCachedVideo(dir)
	assert.False(t, ok)

	clip := filepath.Join(dir, "clip.mp4")
	require.NoError(t, os.WriteFile(clip, []byte("video-bytes"), 0o644))
	saveCachedMeta(dir, clip, "My Clip")

	gotPath, gotTitle, ok := findCachedVideo(dir)
	require.True(t, ok)
	assert.Equal(t, clip, gotPath)
	assert.Equal(t, "My Clip", gotTitle)
}

func TestWhatsAppCompatibilityCheck(t *testing.T) {
	assert.True(t, videoInfo{Width: 1280, Height: 720, VideoCodec: "h264", PixFmt: "yuv420p", HasAudio: true, AudioCodec: "aac"}.isWhatsAppCompatible())
	assert.True(t, videoInfo{Width: 720, Height: 1280, VideoCodec: "h264", PixFmt: "yuv420p", HasAudio: false}.isWhatsAppCompatible())
	assert.False(t, videoInfo{Width: 1280, Height: 720, VideoCodec: "vp9", PixFmt: "yuv420p", HasAudio: true, AudioCodec: "aac"}.isWhatsAppCompatible())
	assert.False(t, videoInfo{Width: 1280, Height: 720, VideoCodec: "h264", PixFmt: "yuv444p", HasAudio: true, AudioCodec: "aac"}.isWhatsAppCompatible())
	assert.False(t, videoInfo{Width: 1280, Height: 720, VideoCodec: "h264", PixFmt: "yuv420p", HasAudio: true, AudioCodec: "opus"}.isWhatsAppCompatible())
	assert.False(t, videoInfo{Width: 721, Height: 1280, VideoCodec: "h264", PixFmt: "yuv420p", HasAudio: true, AudioCodec: "aac"}.isWhatsAppCompatible())
}

func TestExportIncompatibleSourceProducesWhatsAppMP4(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	// Create a non-WhatsApp source: VP9 + Opus in WebM.
	webm := filepath.Join(dir, "input.webm")
	cmd := exec.Command("ffmpeg", "-y",
		"-f", "lavfi", "-i", "color=c=green:s=160x90:d=1:r=24",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono:d=1",
		"-c:v", "libvpx-vp9", "-c:a", "libopus", "-shortest", webm,
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "create webm: %s", string(out))

	info, err := probeVideo(context.Background(), webm)
	require.NoError(t, err)
	assert.False(t, info.isWhatsAppCompatible())

	// Soft-sub export with whatsapp=true should transcode to WhatsApp-compatible H.264/AAC/yuv420p.
	softOut := filepath.Join(dir, "soft.mp4")
	require.NoError(t, exportSoftSub(context.Background(), webm, info, []softSubTrack{
		{Language: "en", Content: "1\n00:00:00,000 --> 00:00:00,800\nHi\n"},
	}, true, softOut))

	probedSoft, err := probeVideo(context.Background(), softOut)
	require.NoError(t, err)
	assert.True(t, probedSoft.isWhatsAppCompatible(), "soft export info: %+v", probedSoft)

	// Hard-sub export with whatsapp=true should also produce WhatsApp-compatible H.264/AAC/yuv420p.
	hardOut := filepath.Join(dir, "hard.mp4")
	frameDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(frameDir, "cue_0.png"), makeSolidPNG(t, 160, 90, color.RGBA{R: 255, G: 255, B: 255, A: 255}), 0o600))
	require.NoError(t, exportHardSub(context.Background(), hardSubParams{
		VideoPath: webm,
		Info:      info,
		Segments:  []overlaySegment{{Start: 0.1, End: 0.8, ImageIndex: 0}},
		ImageDir:  frameDir,
		WhatsApp:  true,
		OutPath:   hardOut,
	}))

	probedHard, err := probeVideo(context.Background(), hardOut)
	require.NoError(t, err)
	assert.True(t, probedHard.isWhatsAppCompatible(), "hard export info: %+v", probedHard)
}
