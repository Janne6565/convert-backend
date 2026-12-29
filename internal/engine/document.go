package engine

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

func (r *run) document() error {
	if err := r.checkContainer(); err != nil {
		return err
	}
	from, target := r.From.ID, r.Target.ID
	// LibreOffice knows layout, pandoc knows structure. Each gets what it is good at.
	office := []string{"docx", "odt", "rtf", "txt"}
	markup := []string{"html", "md", "epub"}
	switch {
	case slices.Contains([]string{"xlsx", "ods", "csv", "pptx", "odp"}, from):
		return r.soffice(r.Source, from, target, r.out)
	case slices.Contains(markup, from) && target == "pdf":
		odt := filepath.Join(r.WorkDir, "source.odt")
		if err := r.pandoc(r.Source, from, "odt", odt); err != nil {
			return err
		}
		return r.soffice(odt, "odt", "pdf", r.out)
	case from == "txt" && slices.Contains(markup, target):
		// Read as Markdown, a plain text would lose its line breaks and stars.
		if err := r.soffice(r.Source, from, "docx", r.WorkDir); err != nil {
			return err
		}
		return r.pandoc(filepath.Join(r.WorkDir, "source.docx"), "docx", target, r.target())
	case slices.Contains(office, from) && slices.Contains([]string{"pdf", "docx", "odt", "rtf", "txt"}, target):
		return r.soffice(r.Source, from, target, r.out)
	default:
		return r.pandoc(r.Source, from, target, r.target())
	}
}

// checkContainer finds locked and broken files up front, because LibreOffice only says that it
// could not load something.
func (r *run) checkContainer() error {
	if !slices.Contains([]string{"docx", "xlsx", "pptx", "odt", "ods", "odp", "epub"}, r.From.ID) {
		return nil
	}
	f, err := os.Open(r.Source)
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, 8)
	io.ReadFull(f, head)
	if bytes.Equal(head, []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1")) {
		return fail(Password, "encrypted office container")
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	z, err := zip.NewReader(f, info.Size())
	if err != nil {
		return fail(Damaged, "%v", err)
	}
	manifest, err := z.Open("META-INF/manifest.xml")
	if err != nil {
		return nil // Office Open XML has none
	}
	defer manifest.Close()
	content, _ := io.ReadAll(io.LimitReader(manifest, 4<<20))
	if bytes.Contains(content, []byte("encryption-data")) {
		return fail(Password, "encrypted OpenDocument")
	}
	return nil
}

func (r *run) soffice(source, from, target, outDir string) error {
	filter := map[string]string{
		"docx": "docx:MS Word 2007 XML",
		"txt":  "txt:Text (encoded):UTF8",
		// Comma, double quote, UTF-8, as shown, and -1 for one file per sheet.
		"csv": "csv:Text - txt - csv (StarCalc):44,34,76,1,,0,false,true,false,false,false,-1",
	}[target]
	if filter == "" {
		filter = target
	}
	args := []string{
		"-env:UserInstallation=file://" + filepath.Join(r.WorkDir, "profile"),
		"--headless", "--norestore", "--nolockcheck", "--convert-to", filter, "--outdir", outDir,
	}
	switch from {
	case "txt":
		utf, _, err := sniff(source)
		if err != nil {
			return err
		}
		if utf {
			args = append(args, "--infilter=Text (encoded):UTF8")
		} else {
			args = append(args, "--infilter=Text (encoded):MS_1252")
		}
	case "csv":
		utf, separator, err := sniff(source)
		if err != nil {
			return err
		}
		charset := 76 // UTF-8
		if !utf {
			charset = 1 // Windows-1252
		}
		args = append(args, fmt.Sprintf("--infilter=CSV:%d,34,%d,1", separator, charset))
	}
	out, err := r.command(nil, "soffice", append(args, source)...)
	if err != nil {
		return err
	}
	// It exits with 0 even if it could not read the file.
	if made, _ := filepath.Glob(filepath.Join(outDir, "source*."+target)); len(made) == 0 {
		return classify(fmt.Errorf("soffice wrote nothing"), out)
	}
	return nil
}

// sniff looks at the start of a text: is it UTF-8, and which separator does its first line use?
func sniff(path string) (utf bool, separator int, err error) {
	f, err := os.Open(path)
	if err != nil {
		return false, 0, err
	}
	defer f.Close()
	head, err := io.ReadAll(io.LimitReader(f, 256<<10))
	if err != nil {
		return false, 0, err
	}
	line, _, _ := bytes.Cut(head, []byte("\n"))
	best := byte(',')
	for _, c := range []byte{';', '\t'} {
		if bytes.Count(line, []byte{c}) > bytes.Count(line, []byte{best}) {
			best = c
		}
	}
	// The limit may have cut the last character in half.
	for i := 0; i < utf8.UTFMax && len(head) == 256<<10 && !utf8.Valid(head); i++ {
		head = head[:len(head)-1]
	}
	return utf8.Valid(head), int(best), nil
}

func (r *run) pandoc(source, from, target, out string) error {
	names := map[string]string{"md": "gfm", "txt": "plain"}
	name := func(id string) string {
		if n, ok := names[id]; ok {
			return n
		}
		return id
	}
	args := []string{"-f", name(from), "-t", name(target), "-s", "-o", out, "--wrap=none"}
	switch target {
	case "html":
		args = append(args, "--embed-resources", "--metadata=pagetitle="+r.Name)
	case "epub":
		args = append(args, "--metadata=title="+r.Name)
	case "md":
		args = append(args, "--extract-media=media")
	}
	if _, err := r.command(nil, "pandoc", append(args, source)...); err != nil {
		return err
	}
	// Markdown only links to its images, so they come along, in a ZIP.
	if media := filepath.Join(r.WorkDir, "media"); target == "md" {
		if _, err := os.Stat(media); err == nil {
			return os.Rename(media, filepath.Join(r.out, "media"))
		}
	}
	return nil
}

var pageCount = regexp.MustCompile(`(?m)^Pages:\s+(\d+)`)

func (r *run) pdf() error {
	info, err := r.command(nil, "pdfinfo", r.Source)
	if err != nil {
		return err
	}
	if r.Target.ID == "txt" {
		if _, err := r.command(nil, "pdftotext", "-enc", "UTF-8", "-nopgbrk", r.Source, r.target()); err != nil {
			return err
		}
		text, err := os.ReadFile(r.target())
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(text)) == "" {
			return fail(NoText, "the pages are images")
		}
		return nil
	}
	m := pageCount.FindStringSubmatch(info)
	if m == nil {
		return fail(Damaged, "no page count")
	}
	pages, _ := strconv.Atoi(m[1])
	from := or(r.Options.PageFrom, 1)
	if from > pages {
		return fail(NoSuchPage, "page %d of %d", from, pages)
	}
	to := min(or(r.Options.PageTo, pages), pages)
	args := []string{"-r", fmt.Sprint(or(r.Options.DPI, 150)), "-f", fmt.Sprint(from), "-l", fmt.Sprint(to)}
	switch r.Target.ID {
	case "png":
		args = append(args, "-png")
	case "jpg":
		args = append(args, "-jpeg", "-jpegopt", "quality=90")
	case "tiff":
		args = append(args, "-tiff", "-tiffcompression", "lzw")
	}
	_, err = r.command(nil, "pdftoppm", append(args, r.Source, filepath.Join(r.out, "source"))...)
	return err
}
