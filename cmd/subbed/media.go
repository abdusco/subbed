package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"subbed/internal/subtitle"
)

type videoInfo struct {
	Width      int     `json:"width"`
	Height     int     `json:"height"`
	Duration   float64 `json:"duration"`
	HasAudio   bool    `json:"has_audio"`
	VideoCodec string  `json:"video_codec"`
	PixFmt     string  `json:"pix_fmt"`
	AudioCodec string  `json:"audio_codec"`
}

// isWhatsAppCompatible reports whether the video streams can be remuxed directly for WhatsApp without re-encoding.
func (v videoInfo) isWhatsAppCompatible() bool {
	return v.VideoCodec == "h264" &&
		v.PixFmt == "yuv420p" &&
		(v.AudioCodec == "aac" || !v.HasAudio) &&
		v.Width > 0 && v.Height > 0 &&
		v.Width%2 == 0 && v.Height%2 == 0
}

// probeVideo inspects a video file with ffprobe and returns its display dimensions, duration and audio presence.
func probeVideo(ctx context.Context, path string) (videoInfo, error) {
	out, err := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		path,
	).Output()
	if err != nil {
		return videoInfo{}, fmt.Errorf("ffprobe failed: %w", err)
	}

	var parsed struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType    string            `json:"codec_type"`
			CodecName    string            `json:"codec_name"`
			PixFmt       string            `json:"pix_fmt"`
			Width        int               `json:"width"`
			Height       int               `json:"height"`
			Duration     string            `json:"duration"`
			Tags         map[string]string `json:"tags"`
			SideDataList []struct {
				Rotation int `json:"rotation"`
			} `json:"side_data_list"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return videoInfo{}, fmt.Errorf("parse ffprobe output: %w", err)
	}

	var info videoInfo
	if d, err := strconv.ParseFloat(parsed.Format.Duration, 64); err == nil && d > 0 {
		info.Duration = d
	}
	for _, stream := range parsed.Streams {
		switch stream.CodecType {
		case "video":
			if info.Width == 0 && stream.Width > 0 && stream.Height > 0 {
				w, h := stream.Width, stream.Height
				rotation := 0
				if raw, ok := stream.Tags["rotate"]; ok {
					rotation, _ = strconv.Atoi(raw)
				}
				for _, sd := range stream.SideDataList {
					if sd.Rotation != 0 {
						rotation = sd.Rotation
					}
				}
				if abs := int(math.Abs(float64(rotation))) % 180; abs == 90 {
					w, h = h, w
				}
				info.Width, info.Height = w, h
				info.VideoCodec = stream.CodecName
				info.PixFmt = stream.PixFmt
				if info.Duration == 0 {
					if d, err := strconv.ParseFloat(stream.Duration, 64); err == nil && d > 0 {
						info.Duration = d
					}
				}
			}
		case "audio":
			if !info.HasAudio {
				info.HasAudio = true
				info.AudioCodec = stream.CodecName
			}
		}
	}
	if info.Width == 0 || info.Height == 0 {
		return videoInfo{}, errors.New("no video stream found in file")
	}
	return info, nil
}

type softSubTrack struct {
	Language string
	Content  string
}

// exportSoftSub muxes one or more SRT subtitle tracks into an MP4.
// When whatsapp is true, incompatible sources are transcoded to WhatsApp-compatible H.264/AAC/yuv420p (max 1280px wide);
// otherwise (or when already compatible), streams are copied without re-encoding.
func exportSoftSub(ctx context.Context, videoPath string, info videoInfo, tracks []softSubTrack, whatsapp bool, outPath string) error {
	if len(tracks) == 0 {
		return errors.New("at least one subtitle track is required")
	}
	tempDir, err := os.MkdirTemp("", "subbed-soft-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tempDir)

	args := []string{"-y", "-i", videoPath}
	for i, track := range tracks {
		srtPath := filepath.Join(tempDir, fmt.Sprintf("track_%d.srt", i))
		if err := os.WriteFile(srtPath, []byte(track.Content), 0o600); err != nil {
			return err
		}
		args = append(args, "-i", srtPath)
	}

	args = append(args, "-map", "0:v:0", "-map", "0:a:0?")
	for i := range tracks {
		args = append(args, "-map", fmt.Sprintf("%d:0", i+1))
	}
	if !whatsapp || info.isWhatsAppCompatible() {
		args = append(args, "-c:v", "copy", "-c:a", "copy")
	} else {
		args = append(args,
			"-vf", "scale='trunc(min(1280,iw)/2)*2':-2,format=yuv420p",
			"-c:v", "libx264", "-preset", "medium", "-crf", "23", "-profile:v", "high", "-level", "4.0",
			"-c:a", "aac", "-b:a", "128k", "-ac", "2",
		)
	}
	args = append(args, "-c:s", "mov_text")
	if whatsapp {
		args = append(args, "-map_metadata", "-1")
	}
	for i, track := range tracks {
		iso := subtitle.ISO639_2(track.Language)
		title := subtitle.LanguageName(track.Language)
		args = append(args,
			fmt.Sprintf("-metadata:s:s:%d", i), "language="+iso,
			fmt.Sprintf("-metadata:s:s:%d", i), "title="+title,
		)
	}
	args = append(args, "-movflags", "+faststart", outPath)

	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg soft-sub mux failed: %w: %s", err, lastNonEmptyLine(stderr.String()))
	}
	return nil
}

type overlaySegment struct {
	Start      float64 `json:"start"`
	End        float64 `json:"end"`
	ImageIndex int     `json:"image_index"`
}

type hardSubParams struct {
	VideoPath string
	Info      videoInfo
	Segments  []overlaySegment
	ImageDir  string
	WhatsApp  bool
	OutPath   string
	Progress  func(float64)
}

// exportHardSub burns rendered transparent PNG subtitle frames onto the video.
// When WhatsApp is true, it caps width at 1280px, uses H.264 High@4.0 CRF 23, AAC audio, and strips metadata.
// Because it only uses core ffmpeg filters (no libass or libfreetype required), it works on minimal ffmpeg builds too.
func exportHardSub(ctx context.Context, p hardSubParams) error {
	blankPath := filepath.Join(p.ImageDir, "blank.png")
	if err := writeBlankPNG(blankPath, p.Info.Width, p.Info.Height); err != nil {
		return fmt.Errorf("create blank overlay: %w", err)
	}

	concatPath := filepath.Join(p.ImageDir, "concat.txt")
	script := buildConcatScript(p.Segments, p.Info.Duration)
	if err := os.WriteFile(concatPath, []byte(script), 0o600); err != nil {
		return fmt.Errorf("write concat script: %w", err)
	}

	filter := "[0:v][1:v]overlay=0:0:eof_action=pass,scale='trunc(iw/2)*2':'trunc(ih/2)*2',format=yuv420p[v]"
	if p.WhatsApp {
		filter = "[0:v][1:v]overlay=0:0:eof_action=pass,scale='trunc(min(1280,iw)/2)*2':-2,format=yuv420p[v]"
	}

	args := []string{
		"-y",
		"-i", p.VideoPath,
		"-f", "concat", "-safe", "0", "-i", concatPath,
		"-filter_complex", filter,
		"-map", "[v]",
		"-map", "0:a:0?",
	}
	if p.WhatsApp {
		args = append(args, "-c:v", "libx264", "-preset", "medium", "-crf", "23", "-profile:v", "high", "-level", "4.0", "-pix_fmt", "yuv420p")
	} else {
		args = append(args, "-c:v", "libx264", "-preset", "medium", "-crf", "20", "-pix_fmt", "yuv420p")
	}
	if p.Info.AudioCodec == "aac" {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "aac", "-b:a", "128k", "-ac", "2")
	}
	args = append(args, "-movflags", "+faststart")
	if p.WhatsApp {
		args = append(args, "-map_metadata", "-1")
	}
	args = append(args,
		"-progress", "pipe:1", "-nostats",
		p.OutPath,
	)

	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start ffmpeg: %w", err)
	}

	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if raw, ok := strings.CutPrefix(line, "out_time_us="); ok && p.Info.Duration > 0 && p.Progress != nil {
			if us, err := strconv.ParseFloat(raw, 64); err == nil && us >= 0 {
				p.Progress(min(max((us/1_000_000)/p.Info.Duration, 0), 0.99))
			}
		}
	}

	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("ffmpeg hard-sub encode failed: %w: %s", err, lastNonEmptyLine(stderr.String()))
	}
	if p.Progress != nil {
		p.Progress(1)
	}
	return nil
}

// buildConcatScript produces an ffmpeg concat demuxer script covering [0, totalDuration] with blank.png in gaps
// and cue_<index>.png during active subtitle intervals.
func buildConcatScript(segments []overlaySegment, totalDuration float64) string {
	var b strings.Builder
	cursor := 0.0
	lastFile := "blank.png"

	emit := func(file string, dur float64) {
		if dur <= 0.001 {
			return
		}
		fmt.Fprintf(&b, "file '%s'\nduration %.6f\n", file, dur)
		lastFile = file
	}

	for _, seg := range segments {
		start := max(seg.Start, cursor)
		end := seg.End
		if end <= start+0.001 {
			continue
		}
		if start > cursor+0.001 {
			emit("blank.png", start-cursor)
		}
		file := "blank.png"
		if seg.ImageIndex >= 0 {
			file = fmt.Sprintf("cue_%d.png", seg.ImageIndex)
		}
		emit(file, end-start)
		cursor = end
	}

	if totalDuration > cursor+0.001 {
		emit("blank.png", totalDuration-cursor)
	}
	if b.Len() == 0 {
		emit("blank.png", max(totalDuration, 1))
	}
	// ffmpeg concat demuxer requires the final file to be listed again without duration
	fmt.Fprintf(&b, "file '%s'\n", lastFile)
	return b.String()
}

func writeBlankPNG(path string, width, height int) error {
	img := image.NewNRGBA(image.Rect(0, 0, max(width, 1), max(height, 1)))
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, img)
}

func lastNonEmptyLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(lines[i]); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// sanitizeFilename turns a video title into a clean, cross-platform filename stem.
func sanitizeFilename(title string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.TrimSpace(title) {
		if b.Len() >= 60 {
			break
		}
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == '_' || r == ' ' || r == '.':
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	stem := strings.Trim(b.String(), "-.")
	if stem == "" {
		return "video"
	}
	return stem
}

// uniqueOutputPath returns dir/stem.ext, or dir/stem-2.ext, etc. if the file already exists.
func uniqueOutputPath(dir, stem, ext string) string {
	if !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	candidate := filepath.Join(dir, stem+ext)
	if _, err := os.Stat(candidate); os.IsNotExist(err) {
		return candidate
	}
	for n := 2; n < 10000; n++ {
		candidate = filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, n, ext))
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			return candidate
		}
	}
	return filepath.Join(dir, stem+ext)
}
