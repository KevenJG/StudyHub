package notes

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ledongthuc/pdf"
)

const (
	MaxFileBytes         = 5 << 20 // 5 MB per uploaded file
	MaxFilesPerUpload    = 5
	MaxExtractedChars    = 48000
	MaxPromptSourceChars = 24000
	maxZipXMLBytes       = 5 << 20
)

var textExtensions = map[string]bool{
	".txt": true, ".md": true, ".markdown": true, ".csv": true, ".tsv": true,
	".json": true, ".xml": true, ".yaml": true, ".yml": true, ".tex": true,
	".log": true, ".rst": true, ".py": true, ".go": true, ".js": true,
	".ts": true, ".java": true, ".c": true, ".cpp": true, ".h": true,
	".sql": true, ".ini": true, ".cfg": true,
}

var (
	slideNameRe   = regexp.MustCompile(`^ppt/slides/slide(\d+)\.xml$`)
	scriptStyleRe = regexp.MustCompile(`(?is)<(script|style)[^>]*>.*?</(script|style)>`)
	htmlTagRe     = regexp.MustCompile(`(?s)<[^>]*>`)
	multiBlankRe  = regexp.MustCompile(`\n{3,}`)
)

// ExtractedFile holds the sanitized filename and extracted plain text of an uploaded file.
type ExtractedFile struct {
	Filename string
	Text     string
}

// SanitizeFilename strips directory paths and control characters from an uploaded filename.
func SanitizeFilename(name string) string {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == "/" || base == `\` {
		return "uploaded-file"
	}
	var b strings.Builder
	for _, r := range base {
		if r >= 32 && r != 127 {
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if len(out) > 120 {
		ext := filepath.Ext(out)
		stem := strings.TrimSuffix(out, ext)
		if len(stem) > 120-len(ext) {
			stem = stem[:120-len(ext)]
		}
		out = stem + ext
	}
	if out == "" {
		return "uploaded-file"
	}
	return out
}

// ExtractTextFromFile extracts readable text from supported uploaded files
// (.txt, .md, .pdf, .docx, .pptx, .html, .csv, .json, .tex, code files, etc.).
func ExtractTextFromFile(filename string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", fmt.Errorf("file %q is empty", filename)
	}
	if len(data) > MaxFileBytes {
		return "", fmt.Errorf("file %q exceeds the 5 MB limit", filename)
	}

	ext := strings.ToLower(filepath.Ext(filename))
	var raw string
	var err error

	switch {
	case ext == ".pdf":
		raw, err = extractPDF(data)
	case ext == ".docx":
		raw, err = extractDOCX(data)
	case ext == ".pptx":
		raw, err = extractPPTX(data)
	case ext == ".html" || ext == ".htm":
		raw, err = extractHTML(data)
	case textExtensions[ext]:
		raw, err = extractPlainText(data)
	default:
		return "", fmt.Errorf("unsupported file type %q (supported: .txt, .md, .pdf, .docx, .pptx, .html, .csv, .json, .tex, code/text files)", ext)
	}
	if err != nil {
		return "", fmt.Errorf("read %q: %w", filename, err)
	}

	cleaned := normalizeExtractedText(raw)
	if cleaned == "" {
		if ext == ".pdf" {
			return "", fmt.Errorf("no readable text found in PDF %q (scanned/image-only PDFs are not supported)", filename)
		}
		return "", fmt.Errorf("no readable text found in %q", filename)
	}
	return truncateRunes(cleaned, MaxExtractedChars), nil
}

func extractPlainText(data []byte) (string, error) {
	if bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("binary file detected; please upload valid UTF-8 text")
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("file must be valid UTF-8 text")
	}
	return string(data), nil
}

func extractHTML(data []byte) (string, error) {
	if bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("invalid HTML file")
	}
	s := scriptStyleRe.ReplaceAllString(string(data), " ")
	s = strings.ReplaceAll(s, "</p>", "\n")
	s = strings.ReplaceAll(s, "</div>", "\n")
	s = strings.ReplaceAll(s, "</li>", "\n")
	s = strings.ReplaceAll(s, "<br>", "\n")
	s = strings.ReplaceAll(s, "<br/>", "\n")
	s = strings.ReplaceAll(s, "<br />", "\n")
	s = htmlTagRe.ReplaceAllString(s, " ")
	return html.UnescapeString(s), nil
}

func extractPDF(data []byte) (text string, err error) {
	defer func() {
		if r := recover(); r != nil {
			text = ""
			err = fmt.Errorf("malformed PDF (%v)", r)
		}
	}()

	reader, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", err
	}

	numPages := reader.NumPage()
	if numPages <= 0 {
		return "", fmt.Errorf("PDF contains no pages")
	}

	var b strings.Builder
	for i := 1; i <= numPages; i++ {
		page := reader.Page(i)
		if page.V.IsNull() {
			continue
		}
		pageText, pErr := page.GetPlainText(nil)
		if pErr != nil {
			continue
		}
		pageText = strings.TrimSpace(pageText)
		if pageText == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(fmt.Sprintf("--- Page %d ---\n", i))
		b.WriteString(pageText)
		if b.Len() >= MaxExtractedChars*2 {
			break
		}
	}
	return b.String(), nil
}

func extractDOCX(data []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("invalid DOCX archive: %w", err)
	}
	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			rc, err := f.Open()
			if err != nil {
				return "", err
			}
			defer rc.Close()
			xmlBytes, err := io.ReadAll(io.LimitReader(rc, maxZipXMLBytes))
			if err != nil {
				return "", err
			}
			return extractXMLParagraphText(xmlBytes, "t", "p", "br", "tab")
		}
	}
	return "", fmt.Errorf("word/document.xml not found in DOCX")
}

func extractPPTX(data []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("invalid PPTX archive: %w", err)
	}

	type slideFile struct {
		num  int
		file *zip.File
	}
	var slides []slideFile
	for _, f := range zr.File {
		m := slideNameRe.FindStringSubmatch(f.Name)
		if len(m) == 2 {
			n, _ := strconv.Atoi(m[1])
			slides = append(slides, slideFile{num: n, file: f})
		}
	}
	if len(slides) == 0 {
		return "", fmt.Errorf("no slides found in PPTX")
	}
	sort.Slice(slides, func(i, j int) bool { return slides[i].num < slides[j].num })

	var out strings.Builder
	for _, s := range slides {
		rc, err := s.file.Open()
		if err != nil {
			continue
		}
		xmlBytes, err := io.ReadAll(io.LimitReader(rc, maxZipXMLBytes))
		_ = rc.Close()
		if err != nil {
			continue
		}
		slideText, err := extractXMLParagraphText(xmlBytes, "t", "p", "br", "tab")
		if err != nil {
			continue
		}
		slideText = strings.TrimSpace(slideText)
		if slideText == "" {
			continue
		}
		if out.Len() > 0 {
			out.WriteString("\n\n")
		}
		out.WriteString(fmt.Sprintf("--- Slide %d ---\n", s.num))
		out.WriteString(slideText)
		if out.Len() >= MaxExtractedChars*2 {
			break
		}
	}
	return out.String(), nil
}

func extractXMLParagraphText(xmlBytes []byte, textTag, paraTag, breakTag, tabTag string) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(xmlBytes))
	var b strings.Builder
	inText := false

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case textTag:
				inText = true
			case breakTag:
				b.WriteByte('\n')
			case tabTag:
				b.WriteByte('\t')
			}
		case xml.EndElement:
			switch t.Name.Local {
			case textTag:
				inText = false
			case paraTag:
				b.WriteByte('\n')
			}
		case xml.CharData:
			if inText {
				b.Write(t)
			}
		}
	}
	return b.String(), nil
}

func normalizeExtractedText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\x00", "")
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	joined := strings.Join(lines, "\n")
	joined = multiBlankRe.ReplaceAllString(joined, "\n\n")
	return strings.TrimSpace(joined)
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "\n\n[Truncated due to length]"
}
