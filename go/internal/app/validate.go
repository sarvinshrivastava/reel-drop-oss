package app

// Pre-flight validation with ffprobe. Validating
// locally turns Meta's terse transcode rejections into an instant, readable
// error before anything hits the API.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type VideoSpec struct {
	Format          string
	DurationSec     float64
	VideoDurationMs int64
	Width           int64
	Height          int64
	VideoCodec      string
	Fps             float64
	HasAudio        bool
	AudioCodec      string
	AudioChannels   int64
	AudioSampleRate int64
}

type ValidationReport struct {
	Errors   []string
	Warnings []string
	Spec     *VideoSpec
}

func parseFraction(value string) float64 {
	if value == "" {
		return 0
	}
	parts := strings.SplitN(value, "/", 2)
	n, err := strconv.ParseFloat(parts[0], 64)
	if err != nil {
		return 0
	}
	d := 1.0
	if len(parts) == 2 {
		d, err = strconv.ParseFloat(parts[1], 64)
		if err != nil || d == 0 {
			return 0
		}
	}
	return n / d
}

// ffprobeBin / ffmpegBin: the executables (package vars so tests can substitute them).
var (
	ffprobeBin = "ffprobe"
	ffmpegBin  = "ffmpeg"
)

var ffprobeArgv = func(filePath string) []string {
	return []string{"-v", "error", "-print_format", "json", "-show_format", "-show_streams", filePath}
}

func probeFailed(stderr string) error {
	s := stderr
	if len(s) > 300 {
		s = s[:300]
	}
	return fmt.Errorf("ffprobe could not read the file (is it a valid video?): %s", s)
}

// frameTimeout bounds request-path ffprobe/ffmpeg runs (10 s);
// a package var so tests can shorten it.
var frameTimeout = 10_000 * time.Millisecond

// probeVideo: ffprobe the file. The upload path runs it unbounded (synchronous);
// request paths (frame preview, cover change) use probeVideoTimeout (X13).
func probeVideo(filePath string) (*VideoSpec, error) {
	return probeVideoCtx(context.Background(), filePath)
}

// probeVideoTimeout: the bounded variant — killed after frameTimeout.
func probeVideoTimeout(filePath string) (*VideoSpec, error) {
	ctx, cancel := context.WithTimeout(context.Background(), frameTimeout)
	defer cancel()
	return probeVideoCtx(ctx, filePath)
}

func probeVideoCtx(ctx context.Context, filePath string) (*VideoSpec, error) {
	args := append([]string{}, ffprobeArgv(filePath)...)
	cmd := exec.CommandContext(ctx, ffprobeBin, args...) //nolint:gosec // fixed argv; the path is a server-generated stored name
	// After a timeout kill, stop waiting for children that still hold the pipes.
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil || stdout.Len() == 0 {
		return nil, probeFailed(stderr.String())
	}
	return parseProbe(stdout.Bytes())
}

func parseProbe(stdout []byte) (*VideoSpec, error) {
	var parsed struct {
		Format struct {
			FormatName string `json:"format_name"`
			Duration   string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType    string `json:"codec_type"`
			CodecName    string `json:"codec_name"`
			Width        int64  `json:"width"`
			Height       int64  `json:"height"`
			RFrameRate   string `json:"r_frame_rate"`
			AvgFrameRate string `json:"avg_frame_rate"`
			Duration     string `json:"duration"`
			Channels     int64  `json:"channels"`
			SampleRate   string `json:"sample_rate"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(stdout, &parsed); err != nil {
		return nil, probeFailed(err.Error())
	}
	var video, audio *struct {
		CodecType    string `json:"codec_type"`
		CodecName    string `json:"codec_name"`
		Width        int64  `json:"width"`
		Height       int64  `json:"height"`
		RFrameRate   string `json:"r_frame_rate"`
		AvgFrameRate string `json:"avg_frame_rate"`
		Duration     string `json:"duration"`
		Channels     int64  `json:"channels"`
		SampleRate   string `json:"sample_rate"`
	}
	for i := range parsed.Streams {
		s := &parsed.Streams[i]
		if s.CodecType == "video" && video == nil {
			video = s
		}
		if s.CodecType == "audio" && audio == nil {
			audio = s
		}
	}
	if video == nil {
		return nil, errors.New("No video stream found in the file.") //nolint:staticcheck,revive // text kept verbatim (R11)
	}
	fps := parseFraction(video.RFrameRate)
	if fps == 0 {
		fps = parseFraction(video.AvgFrameRate)
	}
	durationSec, _ := strconv.ParseFloat(parsed.Format.Duration, 64)
	videoDurationSec, err := strconv.ParseFloat(video.Duration, 64)
	if err != nil || videoDurationSec <= 0 {
		videoDurationSec = durationSec
	}
	spec := &VideoSpec{
		Format:          parsed.Format.FormatName,
		DurationSec:     durationSec,
		VideoDurationMs: int64(videoDurationSec * 1000),
		Width:           video.Width,
		Height:          video.Height,
		VideoCodec:      video.CodecName,
		Fps:             fps,
		HasAudio:        audio != nil,
	}
	if audio != nil {
		spec.AudioCodec = audio.CodecName
		spec.AudioChannels = audio.Channels
		sr, _ := strconv.ParseInt(audio.SampleRate, 10, 64)
		spec.AudioSampleRate = sr
	}
	return spec, nil
}

var mp4MovRe = regexp.MustCompile(`mp4|mov`)

func validateReelSpec(spec *VideoSpec, sizeBytes int64, thumbOffsetMs *int64) ValidationReport {
	var errs, warnings []string
	if thumbOffsetMs != nil && spec.VideoDurationMs > 0 && *thumbOffsetMs >= spec.VideoDurationMs {
		errs = append(errs, fmt.Sprintf("Cover frame at %.3fs is beyond the video's %.3fs duration.", float64(*thumbOffsetMs)/1000, float64(spec.VideoDurationMs)/1000))
	}
	if sizeBytes > config.MAX_UPLOAD_BYTES {
		errs = append(errs, fmt.Sprintf("File is %.1fMB; the upload limit is %dMB.", float64(sizeBytes)/1024/1024, config.MAX_UPLOAD_BYTES/1024/1024))
	}
	if !mp4MovRe.MatchString(spec.Format) {
		errs = append(errs, fmt.Sprintf("Container is %q; Meta requires MP4 or MOV.", spec.Format))
	}
	if spec.DurationSec < 3 {
		errs = append(errs, "Duration must be at least 3 seconds.")
	}
	if spec.DurationSec > 900 {
		errs = append(errs, "Duration must be at most 15 minutes.")
	}
	if spec.DurationSec > 90 {
		warnings = append(warnings, "Duration over 90s — fine for API-published reels, but verify it renders as intended.")
	}
	if spec.VideoCodec != "h264" && spec.VideoCodec != "hevc" {
		errs = append(errs, fmt.Sprintf("Video codec is %q; Meta requires H.264 or HEVC.", spec.VideoCodec))
	}
	if spec.Width > 1920 {
		errs = append(errs, fmt.Sprintf("Width is %dpx; Meta allows at most 1920 columns.", spec.Width))
	}
	aspect := 0.0
	if spec.Height > 0 {
		aspect = float64(spec.Width) / float64(spec.Height)
	}
	if aspect < 0.01 || aspect > 10 {
		errs = append(errs, fmt.Sprintf("Aspect ratio %.3f:1 is outside Meta's 0.01:1–10:1 range.", aspect))
	}
	if aspect-9.0/16.0 > 0.05 || 9.0/16.0-aspect > 0.05 {
		warnings = append(warnings, fmt.Sprintf("Aspect ratio is %.3f:1, not 9:16 — Meta will letterbox/crop. Recommended 1080x1920.", aspect))
	}
	if spec.Fps > 0 && (spec.Fps < 23 || spec.Fps > 60) {
		errs = append(errs, fmt.Sprintf("Frame rate is %.1ffps; Meta requires 23–60fps.", spec.Fps))
	}
	if spec.HasAudio {
		if spec.AudioCodec != "aac" {
			errs = append(errs, fmt.Sprintf("Audio codec is %q; Meta requires AAC.", spec.AudioCodec))
		}
		ch := spec.AudioChannels
		if ch == 0 {
			ch = 2
		}
		if ch > 2 {
			errs = append(errs, "Audio has more than 2 channels; Meta allows mono or stereo.")
		}
		if spec.AudioSampleRate > 48000 {
			errs = append(errs, "Audio sample rate must be at most 48kHz.")
		}
	} else {
		warnings = append(warnings, "No audio stream — the reel will be silent.")
	}
	return ValidationReport{Errors: errs, Warnings: warnings, Spec: spec}
}

// ── cover frame ────────────────────────────────────────────────────────────

var coverSecondsRe = regexp.MustCompile(`^\d+(\.\d+)?$`)
var coverClockRe = regexp.MustCompile(`^(?:(\d+):)?([0-5]?\d):([0-5]\d(?:\.\d+)?)$`)

// parseCoverAt: seconds ("12.5"), "MM:SS(.mmm)" or "HH:MM:SS(.mmm)" → ms.
func parseCoverAt(raw string) *int64 {
	t := strings.TrimSpace(raw)
	if coverSecondsRe.MatchString(t) {
		f, err := strconv.ParseFloat(t, 64)
		if err != nil {
			return nil
		}
		return coverMs(f * 1000)
	}
	m := coverClockRe.FindStringSubmatch(t)
	if m == nil {
		return nil
	}
	hours := int64(0)
	if m[1] != "" {
		hours, _ = strconv.ParseInt(m[1], 10, 64)
	}
	minutes, _ := strconv.ParseInt(m[2], 10, 64)
	seconds, _ := strconv.ParseFloat(m[3], 64)
	return coverMs((float64(hours*60+minutes)*60 + seconds) * 1000)
}

// coverMs: Math.round(ms) as an int64, or nil when it is not finite or beyond
// Number.MAX_SAFE_INTEGER (X22: never an int64 overflow into a negative offset).
func coverMs(ms float64) *int64 {
	r := math.Floor(ms + 0.5)
	if math.IsNaN(r) || math.IsInf(r, 0) || r < 0 || r > 9_007_199_254_740_991 {
		return nil
	}
	v := int64(r)
	return &v
}

// ── probe cache (5 min, keyed by stored file name) ─────────────────────────

const probeCacheMs = 5 * 60_000

var (
	probeCacheMu sync.Mutex
	probeCache   = map[string]struct {
		at   int64
		spec *VideoSpec
	}{}
)

func probeVideoCached(storedName, filePath string) (*VideoSpec, error) {
	now := nowMs()
	probeCacheMu.Lock()
	if hit, ok := probeCache[storedName]; ok && now-hit.at < probeCacheMs {
		probeCacheMu.Unlock()
		return hit.spec, nil
	}
	probeCacheMu.Unlock()
	spec, err := probeVideoTimeout(filePath)
	if err != nil {
		return nil, err
	}
	probeCacheMu.Lock()
	for key, entry := range probeCache {
		if now-entry.at >= probeCacheMs {
			delete(probeCache, key)
		}
	}
	probeCache[storedName] = struct {
		at   int64
		spec *VideoSpec
	}{now, spec}
	probeCacheMu.Unlock()
	return spec, nil
}

func invalidateProbeCache(storedName string) {
	probeCacheMu.Lock()
	defer probeCacheMu.Unlock()
	delete(probeCache, storedName)
}

// extractFrame: one JPEG frame at `atMs` (≤720px wide). The path is only
// ever a stored_name under VIDEOS_DIR — never request input.
func extractFrame(filePath string, atMs int64) ([]byte, error) {
	ss := strconv.FormatFloat(float64(atMs)/1000, 'f', 3, 64)
	ctx, cancel := context.WithTimeout(context.Background(), frameTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegBin, //nolint:gosec // fixed argv; the path is a server-generated stored name
		"-hide_banner", "-loglevel", "error",
		"-ss", ss,
		"-i", filePath,
		"-frames:v", "1",
		"-vf", "scale='min(720,iw)':-2",
		"-f", "image2", "-vcodec", "mjpeg", "-q:v", "4",
		"pipe:1",
	)
	cmd.WaitDelay = time.Second
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("ffmpeg timed out")
		}
		return nil, fmt.Errorf("ffmpeg exited: %w", err)
	}
	return stdout.Bytes(), nil
}
