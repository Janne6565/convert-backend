// Package formats is the catalogue: what can be read, what it can become, and with which options.
package formats

import (
	"slices"
	"strings"
)

type Kind string

const (
	Video    Kind = "video"
	Audio    Kind = "audio"
	Image    Kind = "image"
	Document Kind = "document"
	Archive  Kind = "archive"
)

// OptionSet names the group of options a conversion accepts.
type OptionSet string

const (
	VideoOptions    OptionSet = "video"
	AudioOptions    OptionSet = "audio"
	ImageOptions    OptionSet = "image"
	PDFImageOptions OptionSet = "pdf_images"
	NoOptions       OptionSet = "none"
)

type Target struct {
	ID      string    `json:"id"`
	Options OptionSet `json:"options"`
}

type Format struct {
	ID         string   `json:"id"`
	Label      string   `json:"label"`
	Kind       Kind     `json:"kind"`
	Extensions []string `json:"extensions"`
	Targets    []Target `json:"targets"`
}

var (
	videoIDs = []string{"mp4", "mkv", "mov", "webm", "avi"}
	audioIDs = []string{"mp3", "wav", "flac", "m4a", "ogg", "opus"}
	imageIDs = []string{"jpg", "png", "webp", "avif", "heic", "tiff", "gif", "ico", "pdf"}
	textIDs  = []string{"pdf", "docx", "odt", "rtf", "html", "md", "txt", "epub"}
)

var all = build()

func build() []Format {
	var out []Format
	add := func(id, label string, kind Kind, exts string, targets ...[]Target) {
		f := Format{ID: id, Label: label, Kind: kind, Extensions: strings.Fields(exts)}
		for _, group := range targets {
			for _, t := range group {
				if t.ID != id {
					f.Targets = append(f.Targets, t)
				}
			}
		}
		out = append(out, f)
	}
	with := func(o OptionSet, ids ...string) (ts []Target) {
		for _, id := range ids {
			ts = append(ts, Target{id, o})
		}
		return ts
	}

	fromVideo := [][]Target{with(VideoOptions, videoIDs...), with(VideoOptions, "gif"), with(AudioOptions, audioIDs...)}
	add("mp4", "MP4", Video, "mp4 m4v", fromVideo...)
	add("mkv", "MKV", Video, "mkv", fromVideo...)
	add("mov", "MOV", Video, "mov", fromVideo...)
	add("webm", "WebM", Video, "webm", fromVideo...)
	add("avi", "AVI", Video, "avi", fromVideo...)

	fromAudio := with(AudioOptions, audioIDs...)
	add("mp3", "MP3", Audio, "mp3", fromAudio)
	add("wav", "WAV", Audio, "wav", fromAudio)
	add("flac", "FLAC", Audio, "flac", fromAudio)
	add("m4a", "M4A", Audio, "m4a", fromAudio)
	add("aac", "AAC", Audio, "aac", fromAudio)
	add("ogg", "OGG", Audio, "ogg oga", fromAudio)
	add("opus", "Opus", Audio, "opus", fromAudio)

	fromImage := with(ImageOptions, imageIDs...)
	add("jpg", "JPG", Image, "jpg jpeg", fromImage)
	add("png", "PNG", Image, "png", fromImage)
	add("webp", "WebP", Image, "webp", fromImage)
	add("avif", "AVIF", Image, "avif", fromImage)
	add("heic", "HEIC", Image, "heic heif", fromImage)
	add("tiff", "TIFF", Image, "tiff tif", fromImage)
	add("gif", "GIF", Image, "gif", fromImage, with(VideoOptions, "mp4", "webm"))
	add("svg", "SVG", Image, "svg", fromImage)
	add("ico", "ICO", Image, "ico", fromImage)

	fromText := with(NoOptions, textIDs...)
	add("docx", "DOCX", Document, "docx", fromText)
	add("odt", "ODT", Document, "odt", fromText)
	add("rtf", "RTF", Document, "rtf", fromText)
	add("html", "HTML", Document, "html htm", fromText)
	add("md", "Markdown", Document, "md markdown", fromText)
	add("epub", "EPUB", Document, "epub", fromText)
	// Plain text already is valid Markdown.
	add("txt", "TXT", Document, "txt", with(NoOptions, "pdf", "docx", "odt", "rtf", "html", "epub"))
	add("pdf", "PDF", Document, "pdf", with(PDFImageOptions, "png", "jpg", "tiff"), with(NoOptions, "txt"))

	fromSheet := with(NoOptions, "xlsx", "ods", "csv", "pdf")
	add("xlsx", "XLSX", Document, "xlsx", fromSheet)
	add("ods", "ODS", Document, "ods", fromSheet)
	add("csv", "CSV", Document, "csv", fromSheet)
	fromSlides := with(NoOptions, "pptx", "odp", "pdf")
	add("pptx", "PPTX", Document, "pptx", fromSlides)
	add("odp", "ODP", Document, "odp", fromSlides)

	fromArchive := with(NoOptions, "zip", "7z", "tar.gz")
	add("zip", "ZIP", Archive, "zip", fromArchive)
	add("7z", "7Z", Archive, "7z", fromArchive)
	add("tar.gz", "TAR.GZ", Archive, "tar.gz tgz", fromArchive)
	return out
}

func All() []Format { return all }

func Get(id string) (Format, bool) {
	i := slices.IndexFunc(all, func(f Format) bool { return f.ID == id })
	if i < 0 {
		return Format{}, false
	}
	return all[i], true
}

// ByName finds the format of a file name and returns the name without its extension.
func ByName(name string) (f Format, base string, ok bool) {
	lower := strings.ToLower(name)
	for _, f := range all {
		for _, ext := range f.Extensions {
			if strings.HasSuffix(lower, "."+ext) && len(name) > len(ext)+1 {
				return f, name[:len(name)-len(ext)-1], true
			}
		}
	}
	return Format{}, name, false
}

func (f Format) Target(id string) (Target, bool) {
	i := slices.IndexFunc(f.Targets, func(t Target) bool { return t.ID == id })
	if i < 0 {
		return Target{}, false
	}
	return f.Targets[i], true
}
