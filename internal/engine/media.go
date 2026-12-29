package engine

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/Janne6565/convert-backend/internal/formats"
)

// demuxers pins how ffmpeg reads a file. Left to guess, it would accept a playlist called .mp4
// that points at other files.
var demuxers = map[string]string{
	"mp4": "mov", "mov": "mov", "m4a": "mov", "mkv": "matroska", "webm": "matroska", "avi": "avi", "gif": "gif",
	"mp3": "mp3", "wav": "wav", "flac": "flac", "aac": "aac", "ogg": "ogg", "opus": "ogg",
}

type stream struct {
	Type        string `json:"codec_type"`
	Codec       string `json:"codec_name"`
	PixFmt      string `json:"pix_fmt"`
	Disposition struct {
		AttachedPic int `json:"attached_pic"`
	} `json:"disposition"`
}

type probe struct {
	video, audio, cover *stream
	duration            float64 // seconds, 0 if unknown
}

func (r *run) input() []string {
	return []string{"-protocol_whitelist", "file", "-f", demuxers[r.From.ID], "-i", r.Source}
}

func (r *run) probe() (probe, error) {
	args := append([]string{"-v", "error", "-of", "json", "-show_streams", "-show_format"}, r.input()...)
	out, err := r.command(nil, "ffprobe", args...)
	if err != nil {
		return probe{}, err
	}
	var data struct {
		Streams []stream `json:"streams"`
		Format  struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		return probe{}, fail(Damaged, "ffprobe: %v", err)
	}
	var p probe
	for i := range data.Streams {
		s := &data.Streams[i]
		switch {
		case s.Type == "video" && s.Disposition.AttachedPic == 1:
			p.cover = s
		case s.Type == "video" && p.video == nil:
			p.video = s
		case s.Type == "audio" && p.audio == nil:
			p.audio = s
		}
	}
	p.duration, _ = strconv.ParseFloat(data.Format.Duration, 64)
	return p, nil
}

// ffmpeg runs an encode and reports progress against the expected length.
func (r *run) ffmpeg(seconds float64, before, after []string) error {
	args := []string{"-hide_banner", "-nostdin", "-v", "error", "-nostats", "-progress", "pipe:1"}
	args = append(append(append(args, before...), r.input()...), after...)
	args = append(args, r.target())
	_, err := r.command(func(line string) {
		us, ok := strings.CutPrefix(line, "out_time_us=")
		if !ok || seconds <= 0 || r.Progress == nil {
			return
		}
		if v, err := strconv.ParseFloat(us, 64); err == nil && v >= 0 {
			r.Progress(math.Min(v/1e6/seconds, 1))
		}
	}, "ffmpeg", args...)
	return err
}

func (r *run) video() error {
	p, err := r.probe()
	if err != nil {
		return err
	}
	if p.video == nil {
		return fail(Damaged, "no video stream")
	}
	o, target := r.Options, r.Target.ID
	start, length := or(o.TrimStart, 0), p.duration
	if p.duration > 0 && start >= p.duration {
		return fail(TrimBeyond, "starts at %g of %g seconds", start, p.duration)
	}
	var before []string
	if start > 0 {
		before = append(before, "-ss", fmt.Sprint(start))
		length -= start
	}
	after := []string{"-map", "0:V:0", "-sn", "-dn", "-threads", "4"}
	if o.TrimEnd != nil {
		if d := *o.TrimEnd - start; length <= 0 || d < length {
			length = d
		}
		after = append(after, "-t", fmt.Sprint(length))
	}
	quality := map[string]int{"small": 0, "balanced": 1, "high": 2}[or(o.Quality, "balanced")]
	pick := func(values ...string) string { return values[quality] }

	if target == "gif" {
		// One palette per frame. A shared one would need the whole clip in memory.
		filter := "fps=" + pick("8", "12", "20") + "," + scale(or(o.Height, 480)) +
			":flags=lanczos,split[a][b];[a]palettegen=stats_mode=single[p];[b][p]paletteuse=new=1"
		return r.ffmpeg(length, before, append(after, "-an", "-vf", filter))
	}

	keepAudio := p.audio != nil && !or(o.RemoveAudio, false)
	if !keepAudio {
		after = append(after, "-an")
	} else if target == "mkv" {
		after = append(after, "-map", "0:a")
	} else {
		after = append(after, "-map", "0:a:0")
	}

	isH264 := target == "mp4" || target == "mov" || target == "mkv"
	untouched := o.Height == nil && o.TrimStart == nil && o.TrimEnd == nil && quality > 0
	if isH264 && untouched && p.video.Codec == "h264" && p.video.PixFmt == "yuv420p" {
		// Only the container differs. Copying is lossless and takes seconds.
		after = append(after, "-c:v", "copy")
	} else {
		filter := scale(or(o.Height, 0))
		switch {
		case isH264:
			after = append(after, "-c:v", "libx264", "-preset", "medium", "-crf", pick("28", "23", "18"))
		case target == "webm":
			after = append(after, "-c:v", "libvpx-vp9", "-b:v", "0", "-crf", pick("38", "32", "24"), "-row-mt", "1", "-cpu-used", "4")
		case target == "avi":
			after = append(after, "-c:v", "mpeg4", "-q:v", pick("7", "4", "2"))
		}
		after = append(after, "-vf", filter, "-pix_fmt", "yuv420p")
	}
	if keepAudio {
		switch {
		case isH264 && p.audio.Codec == "aac" && untouched && target != "mkv":
			after = append(after, "-c:a", "copy")
		case isH264:
			after = append(after, "-c:a", "aac", "-b:a", pick("96k", "160k", "256k"))
		case target == "webm":
			after = append(after, "-c:a", "libopus", "-b:a", pick("64k", "128k", "192k"), "-ac", "2")
		case target == "avi":
			after = append(after, "-c:a", "libmp3lame", "-b:a", pick("96k", "160k", "256k"), "-ac", "2")
		}
	}
	if target == "mp4" || target == "mov" {
		after = append(after, "-movflags", "+faststart")
	}
	return r.ffmpeg(length, before, after)
}

// scale limits the shorter edge, so 1080 means the same for a portrait clip. Encoders need even
// sizes. A limit of 0 only rounds.
func scale(limit int) string {
	if limit == 0 {
		return "scale=trunc(iw/2)*2:trunc(ih/2)*2"
	}
	return fmt.Sprintf("scale='if(gt(iw,ih),-2,trunc(min(iw,%[1]d)/2)*2)':'if(gt(iw,ih),trunc(min(ih,%[1]d)/2)*2,-2)'", limit)
}

func (r *run) audio() error {
	p, err := r.probe()
	if err != nil {
		return err
	}
	if p.audio == nil {
		return fail(NoAudio, "no audio stream")
	}
	o, target := r.Options, r.Target.ID
	after := []string{"-map", "0:a:0", "-sn", "-dn"}
	if r.From.Kind == formats.Audio && p.cover != nil && slices.Contains([]string{"mjpeg", "png"}, p.cover.Codec) &&
		slices.Contains([]string{"mp3", "flac", "m4a"}, target) {
		after = append(after, "-map", "0:v:0", "-c:v", "copy", "-disposition:v:0", "attached_pic")
	} else {
		after = append(after, "-vn")
	}
	rate := fmt.Sprintf("%dk", or(o.Bitrate, 192))
	switch target {
	case "mp3":
		after = append(after, "-c:a", "libmp3lame", "-b:a", rate)
	case "m4a":
		after = append(after, "-c:a", "aac", "-b:a", rate, "-movflags", "+faststart")
	case "opus":
		after = append(after, "-c:a", "libopus", "-b:a", fmt.Sprintf("%dk", min(or(o.Bitrate, 128), 256)))
	case "ogg":
		// Vorbis refuses bitrates that do not suit the sample rate, its quality scale always works.
		q := map[int]string{96: "2", 128: "4", 160: "5", 192: "6", 256: "8", 320: "9"}[or(o.Bitrate, 192)]
		after = append(after, "-c:a", "libvorbis", "-q:a", q)
	case "wav":
		after = append(after, "-c:a", "pcm_s16le", "-rf64", "auto")
	case "flac":
		after = append(after, "-c:a", "flac")
	}
	if o.SampleRate != nil && target != "opus" { // Opus always is 48 kHz inside
		after = append(after, "-ar", fmt.Sprint(*o.SampleRate))
	}
	if o.Channels != nil {
		after = append(after, "-ac", fmt.Sprint(*o.Channels))
	} else if target == "mp3" || target == "opus" || target == "ogg" {
		after = append(after, "-ac", "2")
	}
	return r.ffmpeg(p.duration, nil, after)
}
