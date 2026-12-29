package engine

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Janne6565/convert-backend/internal/formats"
)

func TestMain(m *testing.M) {
	// The engine starts its own binary as the sandbox, which here is the test binary.
	if len(os.Args) > 1 && os.Args[1] == SandboxCommand {
		fmt.Fprintln(os.Stderr, Sandbox(os.Args[2:]))
		os.Exit(126)
	}
	os.Exit(m.Run())
}

// needTools skips on a machine without the tools. The image sets CONVERT_REQUIRE_TOOLS.
func needTools(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := exec.LookPath(n); err != nil {
			if os.Getenv("CONVERT_REQUIRE_TOOLS") != "" {
				t.Fatal(err)
			}
			t.Skip(err)
		}
	}
}

func tool(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func convertTo(t *testing.T, source, target string, o formats.Options) (Result, error) {
	t.Helper()
	from, _, ok := formats.ByName(source)
	if !ok {
		t.Fatalf("unknown format: %s", source)
	}
	to, ok := from.Target(target)
	if !ok {
		t.Fatalf("%s cannot become %s", from.ID, target)
	}
	if err := o.Validate(to.Options); err != nil {
		t.Fatal(err)
	}
	return Convert(t.Context(), Job{Source: source, From: from, Target: to, Options: o, WorkDir: t.TempDir(), Name: "Straße 🎤"})
}

func mustConvert(t *testing.T, source, target string, o formats.Options) Result {
	t.Helper()
	res, err := convertTo(t, source, target, o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Size == 0 {
		t.Fatal("empty result")
	}
	return res
}

func ptr[T any](v T) *T { return &v }

const markdown = "# Überschrift\n\nEin *Satz* mit Umlauten: äöüß.\n\n- eins\n- zwei\n"

// TestEveryPair converts one sample of every format into each of its targets, then converts most
// results on. That proves they really are what they claim to be.
func TestEveryPair(t *testing.T) {
	needTools(t, "ffmpeg", "magick", "rsvg-convert", "pandoc", "soffice", "pdftoppm", "bsdtar")
	dir := t.TempDir()
	at := func(id string) string { return filepath.Join(dir, "source."+id) }

	tool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=s=321x181:d=1:r=10", "-f", "lavfi", "-i", "sine=d=1", "-c:v", "mpeg4", "-c:a", "aac", at("mp4"))
	// The odd size is on purpose, most encoders refuse it.
	for _, id := range []string{"mkv", "mov", "avi"} {
		tool(t, "ffmpeg", "-v", "error", "-i", at("mp4"), "-c:v", "mpeg4", at(id))
	}
	tool(t, "ffmpeg", "-v", "error", "-i", at("mp4"), at("webm"))
	for _, id := range []string{"mp3", "wav", "flac", "m4a", "aac", "ogg", "opus"} {
		tool(t, "ffmpeg", "-v", "error", "-i", at("mp4"), "-vn", at(id))
	}
	tool(t, "ffmpeg", "-v", "error", "-i", at("mp4"), "-an", at("gif"))
	write(t, at("svg"), `<svg xmlns="http://www.w3.org/2000/svg" width="40" height="20"><circle cx="10" cy="10" r="8" fill="red"/></svg>`)
	for _, id := range []string{"png", "jpg", "webp", "avif", "heic", "tiff", "ico"} {
		tool(t, "magick", "-size", "120x80", "gradient:red-blue", magickPath(id, at(id)))
	}
	write(t, at("md"), markdown)
	write(t, at("txt"), "Zeile eins äöü\nZeile *zwei*\n")
	for _, id := range []string{"docx", "odt", "rtf", "html", "epub"} {
		tool(t, "pandoc", "-s", "--metadata=title=Test", at("md"), "-o", at(id))
	}
	write(t, at("csv"), "Name;Alter\nJürgen;42\n")
	office := func(source, target string) {
		tool(t, "soffice", "-env:UserInstallation=file://"+t.TempDir(), "--headless", "--convert-to", target, "--outdir", dir, source)
	}
	office(at("docx"), "pdf")
	for _, id := range []string{"xlsx", "ods"} {
		office(at("csv"), id)
	}
	tool(t, "pandoc", at("md"), "-o", at("pptx"))
	office(at("pptx"), "odp")
	for id, args := range map[string][]string{"zip": {"--format", "zip"}, "7z": {"--format", "7zip"}, "tar.gz": {"-z"}} {
		tool(t, "bsdtar", append(args, "-cf", at(id), "-C", dir, "source.md", "source.txt")...)
	}

	for _, from := range formats.All() {
		for _, target := range from.Targets {
			t.Run(from.ID+" to "+target.ID, func(t *testing.T) {
				t.Parallel()
				res := mustConvert(t, at(from.ID), target.ID, formats.Options{})
				if res.Ext != target.ID {
					t.Fatalf("extension %s", res.Ext)
				}
				check(t, res.Path, target.ID, from.ID)
			})
		}
	}
}

// check reads the result back with a tool that did not write it where there is one.
func check(t *testing.T, path, target, from string) {
	t.Helper()
	f, _ := formats.Get(target)
	contains := func(text, want string) {
		t.Helper()
		if !strings.Contains(text, want) {
			t.Fatalf("%q not in %.500q", want, text)
		}
	}
	src, _ := formats.Get(from)
	word := map[string]string{"txt": "Zeile", "csv": "Jürgen", "xlsx": "Jürgen", "ods": "Jürgen"}[from]
	if word == "" {
		word = "berschrift"
	}
	switch {
	case demuxers[target] != "":
		contains(tool(t, "ffprobe", "-v", "error", "-show_format", "-f", demuxers[target], path), "duration=")
	case target == "pdf":
		contains(tool(t, "pdfinfo", path), "Pages:")
		if src.Kind == formats.Document {
			contains(tool(t, "pdftotext", path, "-"), word)
		}
	case f.Kind == formats.Image:
		tool(t, "magick", "identify", magickPath(target, path))
	case f.Kind == formats.Archive:
		contains(tool(t, "bsdtar", "-xOf", path, "source.md"), "äöüß")
	case target == "txt" || target == "md" || target == "csv" || target == "html" || target == "rtf":
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if target != "rtf" {
			contains(string(data), word)
		}
	default:
		if _, err := zip.OpenReader(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestVideoOptions(t *testing.T) {
	needTools(t, "ffmpeg", "ffprobe")
	t.Parallel()
	source := filepath.Join(t.TempDir(), "source.mkv")
	tool(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=s=720x1280:d=4:r=10", "-f", "lavfi", "-i", "sine=d=4",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", source)
	streams := func(path string) string {
		return tool(t, "ffprobe", "-v", "error", "-show_entries", "stream=codec_name,width,height:format=duration", "-of", "compact", path)
	}

	out := streams(mustConvert(t, source, "mp4", formats.Options{Height: ptr(480), TrimStart: ptr(1.0), TrimEnd: ptr(3.0), RemoveAudio: ptr(true)}).Path)
	for _, want := range []string{"width=480|height=854", "duration=2.0"} {
		if !strings.Contains(out, want) {
			t.Errorf("%s not in %s", want, out)
		}
	}
	if strings.Contains(out, "aac") {
		t.Errorf("audio is still there: %s", out)
	}

	var seen []float64
	from, _ := formats.Get("mkv")
	to, _ := from.Target("webm")
	if _, err := Convert(t.Context(), Job{Source: source, From: from, Target: to, WorkDir: t.TempDir(), Progress: func(v float64) { seen = append(seen, v) }}); err != nil {
		t.Fatal(err)
	}
	if len(seen) == 0 || seen[len(seen)-1] < 0.9 {
		t.Errorf("progress %v", seen)
	}

	_, err := convertTo(t, source, "mp4", formats.Options{TrimStart: ptr(9.0)})
	wantCode(t, err, TrimBeyond)
}

func wantCode(t *testing.T, err error, code Code) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != code {
		t.Errorf("got %v, want %s", err, code)
	}
}

func TestRemoveMetadata(t *testing.T) {
	needTools(t, "magick")
	t.Parallel()
	source := filepath.Join(t.TempDir(), "source.jpg")
	tool(t, "magick", "-size", "300x200", "xc:red", source)
	// A minimal EXIF block with a GPS latitude reference and an artist.
	exif := "Exif\x00\x00II*\x00\x08\x00\x00\x00\x02\x00" +
		"\x3b\x01\x02\x00\x0a\x00\x00\x00\x26\x00\x00\x00" + "\x25\x88\x04\x00\x01\x00\x00\x00\x30\x00\x00\x00" + "\x00\x00\x00\x00" +
		"GeheimABC\x00" + "\x01\x00\x01\x00\x02\x00\x02\x00\x00\x00N\x00\x00\x00\x00\x00\x00\x00"
	data, _ := os.ReadFile(source)
	segment := append([]byte{0xff, 0xe1, byte((len(exif) + 2) >> 8), byte(len(exif) + 2)}, exif...)
	os.WriteFile(source, append(append(append([]byte{}, data[:2]...), segment...), data[2:]...), 0o600)

	for _, target := range []string{"png", "webp", "tiff", "avif"} {
		kept, _ := os.ReadFile(mustConvert(t, source, target, formats.Options{}).Path)
		if target != "tiff" && !strings.Contains(string(kept), "GeheimABC") {
			t.Errorf("%s: the test is void, metadata was not kept in the first place", target)
		}
		res := mustConvert(t, source, target, formats.Options{RemoveMetadata: ptr(true), MaxEdge: ptr(150)})
		data, _ := os.ReadFile(res.Path)
		if strings.Contains(string(data), "GeheimABC") {
			t.Errorf("%s still has the artist", target)
		}
		if out := tool(t, "magick", "identify", "-verbose", magickPath(target, res.Path)); strings.Contains(out, "GPS") || !strings.Contains(out, "150x100") {
			t.Errorf("%s: %.3000s", target, out)
		}
	}
}

func TestPDFPages(t *testing.T) {
	needTools(t, "magick", "pdftoppm")
	t.Parallel()
	source := filepath.Join(t.TempDir(), "source.pdf")
	tool(t, "magick", "-size", "100x100", "xc:red", "xc:green", "xc:blue", source)
	res := mustConvert(t, source, "png", formats.Options{DPI: ptr(72), PageFrom: ptr(2)})
	if res.Count != 2 || res.Ext != "zip" {
		t.Fatalf("%+v", res)
	}
	z, err := zip.OpenReader(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	if z.File[0].Name != "Straße 🎤-2.png" {
		t.Error(z.File[0].Name)
	}
	_, err = convertTo(t, source, "png", formats.Options{PageFrom: ptr(4)})
	wantCode(t, err, NoSuchPage)
	_, err = convertTo(t, source, "txt", formats.Options{})
	wantCode(t, err, NoText)
}

func TestBadInput(t *testing.T) {
	needTools(t, "ffmpeg", "magick", "soffice", "pandoc", "pdfinfo", "bsdtar")
	for _, name := range []string{"mp4", "mp3", "jpg", "heic", "svg", "docx", "xlsx", "epub", "pdf", "zip", "7z", "tar.gz"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			source := filepath.Join(t.TempDir(), "source."+name)
			write(t, source, "this is no such file at all, only text")
			from, _ := formats.Get(name)
			_, err := convertTo(t, source, from.Targets[0].ID, formats.Options{})
			wantCode(t, err, Damaged)
		})
	}
	t.Run("password", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		write(t, filepath.Join(dir, "a.txt"), "secret")
		locked := filepath.Join(dir, "source.zip")
		tool(t, "bsdtar", "--format", "zip", "--options", "zip:encryption=aes256", "--passphrase", "x", "-cf", locked, "-C", dir, "a.txt")
		_, err := convertTo(t, locked, "7z", formats.Options{})
		wantCode(t, err, Password)

		write(t, filepath.Join(dir, "source.docx"), "\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1 rest")
		_, err = convertTo(t, filepath.Join(dir, "source.docx"), "pdf", formats.Options{})
		wantCode(t, err, Password)
	})
	t.Run("playlist", func(t *testing.T) {
		t.Parallel()
		source := filepath.Join(t.TempDir(), "source.mp4")
		write(t, source, "#EXTM3U\n#EXTINF:1,\nfile:///etc/passwd\n")
		_, err := convertTo(t, source, "mp3", formats.Options{})
		wantCode(t, err, Damaged)
	})
}

// TestSandbox includes a file from outside, the way a hostile document would.
func TestSandbox(t *testing.T) {
	if os.Getenv("CONVERT_REQUIRE_TOOLS") == "" {
		t.Skip("the sandbox only exists on Linux")
	}
	// Not in /tmp, which the tools may use. In production all of this is in /data.
	outside := func() string {
		dir, err := os.MkdirTemp("/var/tmp", "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		return dir
	}
	secret := filepath.Join(outside(), "secret.txt")
	write(t, secret, "topsecret")
	r := &run{Job: Job{Source: filepath.Join(outside(), "source.txt"), WorkDir: outside()}, ctx: context.Background()}
	write(t, r.Source, "allowed")
	if out, err := r.command(nil, "cat", r.Source); err != nil || out != "allowed" {
		t.Fatalf("source: %q %v", out, err)
	}
	if out, err := r.command(nil, "cat", secret); err == nil {
		t.Fatalf("read %q", out)
	}
	if _, err := r.command(nil, "cp", "/etc/hostname", r.Source); err == nil {
		t.Fatal("changed the source")
	}
	if _, err := r.command(nil, "touch", filepath.Join(r.WorkDir, "x")); err != nil {
		t.Fatal(err)
	}
}
