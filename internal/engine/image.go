package engine

import (
	"fmt"
	"path/filepath"
	"slices"
)

// magickNames are ImageMagick's format prefixes. They keep it from guessing by content.
var magickNames = map[string]string{"jpg": "jpeg", "tiff": "tiff"}

func magickPath(format, path string) string {
	if n, ok := magickNames[format]; ok {
		format = n
	}
	return format + ":" + path
}

func (r *run) image() error {
	o, target := r.Options, r.Target.ID
	source, from := r.Source, r.From.ID

	if from == "svg" {
		if target == "pdf" {
			_, err := r.command(nil, "rsvg-convert", "-f", "pdf", "-o", r.target(), source)
			return err
		}
		// Drawings have no pixels, so they are drawn at the wanted size instead of scaled.
		edge := fmt.Sprint(or(o.MaxEdge, 2048))
		raster := filepath.Join(r.WorkDir, "raster.png")
		if _, err := r.command(nil, "rsvg-convert", "-w", edge, "-h", edge, "--keep-aspect-ratio", "-o", raster, source); err != nil {
			return err
		}
		source, from = raster, "png"
	}

	in := magickPath(from, source)
	keepsAll := (from == "tiff" && target != "ico") || (from == "gif" && target == "webp")
	if !keepsAll {
		in += "[0]"
	}
	args := []string{in, "-auto-orient"}
	if keepsAll && from == "gif" {
		args = append(args, "-coalesce")
	}
	if o.MaxEdge != nil {
		args = append(args, "-resize", fmt.Sprintf("%[1]dx%[1]d>", *o.MaxEdge))
	}
	if or(o.RemoveMetadata, false) {
		// The colour profile stays. Without it, photos from newer phones look dull.
		args = append(args, "+profile", "!icc,*", "+set", "comment",
			"-define", "png:exclude-chunks=eXIf,tEXt,zTXt,iTXt,tIME,date")
	}
	if slices.Contains([]string{"jpg", "pdf"}, target) {
		args = append(args, "-background", "white", "-alpha", "remove", "-alpha", "off")
	}
	quality := map[string]int{"jpg": 90, "webp": 85, "avif": 60, "heic": 60, "pdf": 90}[target]
	if q := or(o.ImageQuality, quality); q > 0 && quality > 0 {
		args = append(args, "-quality", fmt.Sprint(q))
	}
	switch target {
	case "pdf":
		args = append(args, "-units", "PixelsPerInch", "-density", "150", "-compress", "JPEG")
	case "tiff":
		args = append(args, "-compress", "LZW")
	case "ico":
		args = append(args, "-background", "none", "-resize", "256x256>", "-gravity", "center", "-extent", "%[fx:max(w,h)]x%[fx:max(w,h)]",
			"-define", "icon:auto-resize=256,128,64,48,32,16")
	}
	_, err := r.command(nil, "magick", append(args, magickPath(target, r.target()))...)
	return err
}

func (r *run) archive() error {
	args := map[string][]string{
		"zip":    {"--format", "zip"},
		"7z":     {"--format", "7zip"},
		"tar.gz": {"--format", "pax", "-z"},
	}[r.Target.ID]
	// Entries go straight from one archive to the other and never touch the disk.
	_, err := r.command(nil, "bsdtar", append(args, "-cf", r.target(), "@"+r.Source)...)
	return err
}
