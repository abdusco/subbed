package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"subbed/internal/logger"
	"subbed/internal/subtitle"
	"subbed/internal/youtube"
)

const retryClaimAfter = 5 * time.Second

// progressFunc reports how much of some work is done (0 to 1) and what it is doing. An empty stage keeps the last one.
type progressFunc = func(fraction float64, stage string)

type DownloadAudioParams struct {
	VideoURL    string
	Directory   string
	CookiesFile string
	Progress    progressFunc
}

type TranscribeParams struct {
	Model    string
	Path     string
	Language string
	Progress progressFunc
}

type TranslateParams struct {
	Model    string
	Cues     []subtitle.Cue
	Language string
	Progress progressFunc
}

// jobTools are the outside services a job uses. They report their own progress as a fraction of what they do.
type jobTools interface {
	// Ready reports why jobs cannot run, e.g. a missing API key
	Ready() error
	DownloadAudio(ctx context.Context, p DownloadAudioParams) (string, error)
	Transcribe(ctx context.Context, p TranscribeParams) (subtitle.Transcript, error)
	Translate(ctx context.Context, p TranslateParams) (subtitle.TranslateResult, error)
	TranslateTitle(ctx context.Context, p subtitle.TranslateTitleParams) (subtitle.TranslateTitleResult, error)
}

// aiTools downloads with yt-dlp and calls OpenRouter models.
type aiTools struct {
	ytdlp  *youtube.YtDlp
	apiKey string
}

func (t aiTools) Ready() error {
	if t.apiKey == "" {
		return errors.New("OPENROUTER_API_KEY is not set")
	}
	return nil
}

func (t aiTools) DownloadAudio(ctx context.Context, p DownloadAudioParams) (string, error) {
	return t.ytdlp.DownloadAudio(ctx, youtube.DownloadAudioParams{VideoURL: p.VideoURL, Directory: p.Directory, CookiesFile: p.CookiesFile, Progress: func(fraction float64) { p.Progress(fraction, "") }})
}

func (t aiTools) Transcribe(ctx context.Context, p TranscribeParams) (subtitle.Transcript, error) {
	transcriber := subtitle.NewTranscriber(subtitle.NewClient(t.apiKey, ""), p.Model)
	transcriber.Language = p.Language
	transcriber.Progress = p.Progress
	return transcriber.Transcribe(ctx, p.Path)
}

func (t aiTools) Translate(ctx context.Context, p TranslateParams) (subtitle.TranslateResult, error) {
	translator := subtitle.NewTranslator(subtitle.NewClient(t.apiKey, ""), p.Model)
	translator.Progress = func(fraction float64) { p.Progress(fraction, "") }
	return translator.Translate(ctx, p.Cues, p.Language)
}

func (t aiTools) TranslateTitle(ctx context.Context, p subtitle.TranslateTitleParams) (subtitle.TranslateTitleResult, error) {
	return subtitle.NewClient(t.apiKey, "").TranslateTitle(ctx, p)
}

// logCost logs what a step cost; nothing is logged when the model didn't report a cost.
func logCost(log *slog.Logger, step string, costUSD float64) {
	if costUSD > 0 {
		log.Info(fmt.Sprintf("%s cost $%.4f", step, costUSD))
	}
}

// jobProgress stores one job's progress. The tools report in fractions of what they do; span places that on the
// part of the whole job it covers. Only a change of the whole percent or of the stage is written.
type jobProgress struct {
	repo   *Repository
	logger *slog.Logger
	jobID  int64

	mutex   sync.Mutex
	percent int
	stage   string
}

// set records that the job is fraction (0 to 1) done. An empty stage keeps the current one.
func (p *jobProgress) set(ctx context.Context, fraction float64, stage string) {
	percent := int(math.Round(min(max(fraction, 0), 1) * 100))
	p.mutex.Lock()
	defer p.mutex.Unlock()
	// the job never goes backwards, and a stage that reports nothing new leaves the old text
	percent = max(percent, p.percent)
	if stage == "" {
		stage = p.stage
	}
	if percent == p.percent && stage == p.stage {
		return
	}
	p.percent, p.stage = percent, stage
	// a canceled job can't write anymore, which is no cause for a warning
	if err := p.repo.SetJobProgress(ctx, SetJobProgressParams{ID: p.jobID, Percent: percent, Stage: stage}); err != nil && ctx.Err() == nil {
		p.logger.Warn("Couldn't save job progress", "job", p.jobID, "error", err)
	}
}

type spanParams struct {
	From         float64
	To           float64
	DefaultStage string
}

// span returns a progressFunc for work that covers the part of the job from `from` to `to` (both 0 to 1).
// While the work gives no stage of its own, the job shows defaultStage.
func (p *jobProgress) span(ctx context.Context, span spanParams) progressFunc {
	return func(fraction float64, stage string) {
		if stage == "" {
			stage = span.DefaultStage
		}
		p.set(ctx, span.From+(span.To-span.From)*min(max(fraction, 0), 1), stage)
	}
}

// JobRunner works through the queued jobs one at a time.
type JobRunner struct {
	repo   *Repository
	tools  jobTools
	logger *slog.Logger
	wake   chan struct{}
	wg     sync.WaitGroup

	// running is the job being worked on, if any
	mutex   sync.Mutex
	running *runningJob
}

// runningJob lets another goroutine stop the job that is being worked on and wait for it to end.
type runningJob struct {
	id     int64
	cancel context.CancelFunc
	done   chan struct{}
}

func NewJobRunner(repo *Repository, tools jobTools, logger *slog.Logger) *JobRunner {
	return &JobRunner{repo: repo, tools: tools, logger: logger, wake: make(chan struct{}, 1)}
}

// Start fails the jobs a previous run left unfinished, then processes jobs in the background until ctx is done.
func (j *JobRunner) Start(ctx context.Context) {
	j.wg.Go(func() {
		if err := j.repo.RecoverInterruptedJobs(ctx); err != nil {
			j.logger.Error("Couldn't recover jobs", "error", err)
		}
		for ctx.Err() == nil {
			if err := j.drain(ctx); err != nil {
				j.logger.Error("Job queue failed", "error", err)
				select {
				case <-time.After(retryClaimAfter):
				case <-ctx.Done():
				}
				continue
			}
			select {
			case <-j.wake:
			case <-ctx.Done():
			}
		}
	})
}

// Wait returns once the background work has stopped.
func (j *JobRunner) Wait() { j.wg.Wait() }

// Notify tells the runner that a job was queued.
func (j *JobRunner) Notify() {
	select {
	case j.wake <- struct{}{}:
	default:
	}
}

// drain runs queued jobs until none is left or ctx is done.
func (j *JobRunner) drain(ctx context.Context) error {
	for ctx.Err() == nil {
		job, err := j.repo.ClaimNextJob(ctx)
		if err != nil || job == nil {
			return err
		}
		j.run(ctx, job)
	}
	return nil
}

// Cancel stops the job with this id if it is the one being worked on, and waits until it has ended. It reports
// whether there was such a job. A job that is only queued is canceled with Repository.CancelQueuedJob.
func (j *JobRunner) Cancel(ctx context.Context, id int64) bool {
	j.mutex.Lock()
	running := j.running
	j.mutex.Unlock()
	if running == nil || running.id != id {
		return false
	}
	running.cancel()
	select {
	case <-running.done:
	case <-ctx.Done():
	}
	return true
}

// run works on a job. ctx ends when the server stops; the job's own context also ends when it is canceled, which
// stops yt-dlp and ffmpeg and abandons the API calls. How the job ended is recorded with ctx, which still works then.
func (j *JobRunner) run(ctx context.Context, job *Job) {
	ctx = withJobLog(ctx, j.repo, j.logger, job.ID)
	jobCtx, cancel := context.WithCancel(ctx)
	running := &runningJob{id: job.ID, cancel: cancel, done: make(chan struct{})}
	j.mutex.Lock()
	j.running = running
	j.mutex.Unlock()
	defer func() {
		cancel()
		j.mutex.Lock()
		j.running = nil
		j.mutex.Unlock()
		close(running.done)
	}()

	log := logger.FromCtx(ctx)
	log.Info("Started: " + job.VideoTitle)
	var err error
	switch job.Kind {
	case jobTranscribe:
		err = j.transcribe(jobCtx, job)
	case jobTranslate:
		err = j.translateExisting(jobCtx, job)
	default:
		err = fmt.Errorf("unknown job kind %q", job.Kind)
	}
	if ctx.Err() != nil {
		// the server is stopping; the job is failed as interrupted when it starts again
		return
	}
	status, message := jobDone, ""
	switch {
	case jobCtx.Err() != nil && err != nil:
		status = jobCanceled
		log.Info("Canceled")
	case err != nil:
		status, message = jobFailed, err.Error()
		log.Error("Failed: " + message)
	default:
		log.Info("Done")
	}
	if err := j.repo.FinishJob(ctx, FinishJobParams{ID: job.ID, Status: status, ErrorMessage: message}); err != nil {
		j.logger.Error("Couldn't finish job", "job", job.ID, "error", err)
	}
}

// transcribe downloads the video's audio, transcribes it and stores the subtitle in the spoken language.
func (j *JobRunner) transcribe(ctx context.Context, job *Job) error {
	log := logger.FromCtx(ctx)
	video, err := j.repo.GetVideoByID(ctx, job.VideoID)
	if err != nil {
		return fmt.Errorf("couldn't load the video: %w", err)
	}
	videoID, ok := youtubeVideoIDFromURL(video.OriginalURL)
	if !ok {
		return fmt.Errorf("%q is not a YouTube URL", video.OriginalURL)
	}

	directory, err := os.MkdirTemp("", "subbed-job-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)

	cookiesFile, cleanup, err := writeCookieFile(ctx, j.repo)
	if err != nil {
		return fmt.Errorf("couldn't prepare the cookies: %w", err)
	}
	defer cleanup()
	if cookiesFile == "" {
		log.Info("No cookies stored; downloading as a signed-out visitor")
	}

	// downloading takes the first third of the job, transcribing the rest
	const downloadShare = 0.35
	progress := &jobProgress{repo: j.repo, logger: j.logger, jobID: job.ID}
	progress.set(ctx, 0, "Downloading audio")
	log.Info("Downloading the audio")
	audio, err := j.tools.DownloadAudio(ctx, DownloadAudioParams{VideoURL: "https://www.youtube.com/watch?v=" + videoID, Directory: directory, CookiesFile: cookiesFile,
		Progress: progress.span(ctx, spanParams{From: 0, To: downloadShare, DefaultStage: "Downloading audio"})})
	if err != nil {
		return err
	}
	log.Info("Downloaded " + audio[strings.LastIndex(audio, "/")+1:])

	model, err := j.repo.transcribeModel(ctx)
	if err != nil {
		return err
	}
	log.Info("Transcribing with " + model)
	progress.set(ctx, downloadShare, "Transcribing")
	transcript, err := j.tools.Transcribe(ctx, TranscribeParams{Model: model, Path: audio, Language: job.SourceLanguage,
		Progress: progress.span(ctx, spanParams{From: downloadShare, To: 1, DefaultStage: "Transcribing"})})
	if err != nil {
		return fmt.Errorf("transcription failed: %w", err)
	}
	logCost(log, "Transcription", transcript.CostUSD)

	source := job.SourceLanguage
	if source == "" {
		source = strings.ToLower(strings.TrimSpace(transcript.Language))
		log.Info(fmt.Sprintf("The model detected the language %q", source))
	}
	if !languageCodePattern.MatchString(source) {
		return fmt.Errorf("couldn't tell the spoken language (the model said %q); set the source language and try again", source)
	}
	if err := j.repo.SaveSubtitle(ctx, SaveSubtitleParams{VideoID: video.ID, Language: source, Type: "srt", Content: transcript.SRT}); err != nil {
		return err
	}
	log.Info(fmt.Sprintf("Saved the %s subtitle (%d cues)", source, transcript.Cues))
	return nil
}

// translateExisting translates one of the video's subtitles into each target language. A failed translation does
// not stop the others; the job then fails at the end.
func (j *JobRunner) translateExisting(ctx context.Context, job *Job) error {
	log := logger.FromCtx(ctx)
	source, err := j.repo.GetSubtitle(ctx, job.VideoID, job.SourceLanguage)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("the video has no %s subtitle to translate", job.SourceLanguage)
	}
	if err != nil {
		return err
	}
	log.Info(fmt.Sprintf("Translating the %s subtitle", source.Language))

	// each language takes an equal part of the job
	progress := &jobProgress{repo: j.repo, logger: j.logger, jobID: job.ID}
	targets := uniqueLanguages(job.Languages, source.Language)
	var failed []string
	for position, target := range targets {
		part := progress.span(ctx, spanParams{From: float64(position) / float64(len(targets)), To: float64(position+1) / float64(len(targets)),
			DefaultStage: fmt.Sprintf("Translating to %s", languageName(target))})
		part(0, "")
		if err := j.translate(ctx, translateParams{VideoID: job.VideoID, SRT: source.Content, Target: target, Progress: part}); err != nil {
			log.Error(fmt.Sprintf("Translating to %s failed: %v", target, err))
			failed = append(failed, target)
		}
		part(1, "")
	}
	if len(failed) > 0 {
		return fmt.Errorf("translation failed for: %s", strings.Join(failed, ", "))
	}
	return nil
}

type translateParams struct {
	VideoID  int
	SRT      string
	Target   string
	Progress progressFunc
}

func (j *JobRunner) translate(ctx context.Context, p translateParams) error {
	log := logger.FromCtx(ctx)
	video, err := j.repo.GetVideoByID(ctx, p.VideoID)
	if err != nil {
		return err
	}
	cues, err := subtitle.ParseSRT(p.SRT)
	if err != nil {
		return err
	}
	log.Info(fmt.Sprintf("Translating %d cues to %s", len(cues), languageName(p.Target)))
	model, err := j.repo.translateModel(ctx)
	if err != nil {
		return err
	}
	log.Info("Translating with " + model)
	titleResult, err := j.tools.TranslateTitle(ctx, subtitle.TranslateTitleParams{Model: model, Title: video.Title, Language: languageName(p.Target)})
	logCost(log, "Title translation", titleResult.CostUSD)
	if err != nil {
		return fmt.Errorf("translate title: %w", err)
	}
	if strings.TrimSpace(titleResult.Title) == "" {
		return errors.New("translation did not include the video title")
	}
	translated, err := j.tools.Translate(ctx, TranslateParams{Model: model, Cues: cues, Language: languageName(p.Target), Progress: p.Progress})
	logCost(log, "Translation", translated.CostUSD) // a failed translation was charged, too
	if err != nil {
		return err
	}
	if len(translated.Cues) != len(cues) {
		return errors.New("translation did not include all subtitle cues")
	}
	if err := j.repo.SaveTranslatedSubtitle(ctx, SaveTranslatedSubtitleParams{VideoID: p.VideoID, Language: p.Target, Content: subtitle.RenderSRT(translated.Cues), Title: titleResult.Title}); err != nil {
		return err
	}
	log.Info("Saved the " + p.Target + " subtitle")
	return nil
}

// uniqueLanguages returns the targets without duplicates and without the source language.
func uniqueLanguages(targets []string, source string) []string {
	var unique []string
	for _, target := range targets {
		if target != source && !slices.Contains(unique, target) {
			unique = append(unique, target)
		}
	}
	return unique
}
