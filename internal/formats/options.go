package formats

import (
	"fmt"
	"slices"
)

// Options holds what a person may change. A nil field means the default.
type Options struct {
	// video
	Quality     *string  `json:"quality,omitempty"` // small, balanced, high
	Height      *int     `json:"height,omitempty"`  // upper limit for the shorter edge
	TrimStart   *float64 `json:"trimStart,omitempty"`
	TrimEnd     *float64 `json:"trimEnd,omitempty"`
	RemoveAudio *bool    `json:"removeAudio,omitempty"`
	// audio
	Bitrate    *int `json:"bitrate,omitempty"` // kbit/s
	SampleRate *int `json:"sampleRate,omitempty"`
	Channels   *int `json:"channels,omitempty"`
	// image
	ImageQuality   *int  `json:"imageQuality,omitempty"`
	MaxEdge        *int  `json:"maxEdge,omitempty"`
	RemoveMetadata *bool `json:"removeMetadata,omitempty"`
	// pdf to images
	DPI      *int `json:"dpi,omitempty"`
	PageFrom *int `json:"pageFrom,omitempty"`
	PageTo   *int `json:"pageTo,omitempty"`
}

// Validate rejects options that do not belong to the set or are out of range.
func (o Options) Validate(set OptionSet) error {
	var err error
	check := func(field string, isSet bool, belongs OptionSet, valid func() bool) {
		switch {
		case err != nil || !isSet:
		case belongs != set:
			err = fmt.Errorf("%s does not apply to this conversion", field)
		case !valid():
			err = fmt.Errorf("%s is out of range", field)
		}
	}
	oneOf := func(v *int, allowed ...int) func() bool {
		return func() bool { return slices.Contains(allowed, *v) }
	}
	between := func(v *int, lo, hi int) func() bool {
		return func() bool { return *v >= lo && *v <= hi }
	}
	always := func() bool { return true }

	check("quality", o.Quality != nil, VideoOptions, func() bool {
		return slices.Contains([]string{"small", "balanced", "high"}, *o.Quality)
	})
	check("height", o.Height != nil, VideoOptions, oneOf(o.Height, 2160, 1440, 1080, 720, 480, 360))
	const day = 24 * 3600
	check("trimStart", o.TrimStart != nil, VideoOptions, func() bool { return *o.TrimStart >= 0 && *o.TrimStart <= day })
	check("trimEnd", o.TrimEnd != nil, VideoOptions, func() bool {
		start := 0.0
		if o.TrimStart != nil {
			start = *o.TrimStart
		}
		return *o.TrimEnd > start && *o.TrimEnd <= day
	})
	check("removeAudio", o.RemoveAudio != nil, VideoOptions, always)
	check("bitrate", o.Bitrate != nil, AudioOptions, oneOf(o.Bitrate, 96, 128, 160, 192, 256, 320))
	check("sampleRate", o.SampleRate != nil, AudioOptions, oneOf(o.SampleRate, 22050, 44100, 48000))
	check("channels", o.Channels != nil, AudioOptions, oneOf(o.Channels, 1, 2))
	check("imageQuality", o.ImageQuality != nil, ImageOptions, between(o.ImageQuality, 1, 100))
	check("maxEdge", o.MaxEdge != nil, ImageOptions, between(o.MaxEdge, 16, 16384))
	check("removeMetadata", o.RemoveMetadata != nil, ImageOptions, always)
	check("dpi", o.DPI != nil, PDFImageOptions, between(o.DPI, 36, 600))
	check("pageFrom", o.PageFrom != nil, PDFImageOptions, between(o.PageFrom, 1, 100000))
	check("pageTo", o.PageTo != nil, PDFImageOptions, func() bool {
		return *o.PageTo <= 100000 && *o.PageTo >= deref(o.PageFrom, 1)
	})
	return err
}

func deref[T any](p *T, def T) T {
	if p == nil {
		return def
	}
	return *p
}
