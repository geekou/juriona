package httpapi

import (
	"archive/zip"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const maxLegalTextBytes = 16 << 20

const wordNamespace = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"

var legalArticleStart = regexp.MustCompile(`^第[[:space:]　]*([〇零一二三四五六七八九十百千两0-9０-９ \t　]+)条(?:[ \t　]*之([〇零一二三四五六七八九十百千两0-9０-９]+))?`)
var legalSectionStart = regexp.MustCompile(`^第[〇零一二三四五六七八九十百千两0-9０-９ \t　]+[编章节篇部分]`)

type extractedLegalArticle struct {
	number string
	text   string
}

func extractLegalText(ctx context.Context, path, format string) (string, error) {
	var raw string
	var err error
	switch {
	case format == "docx" || (format == "wps" && hasDOCXParts(path)):
		raw, err = readLegalDOCX(path)
	case format == "wps" || format == "doc":
		raw, err = convertLegalWordText(ctx, path)
	case format == "pdf":
		raw, err = readLegalPDF(ctx, path)
	default:
		return "", fmt.Errorf("unsupported original format")
	}
	if err != nil {
		return "", err
	}
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("invalid text encoding")
	}
	raw = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\f", "\n", "\uFEFF", "", "\x00", "").Replace(raw)
	lines := strings.Split(raw, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return strings.TrimSpace(strings.Join(lines, "\n")), nil
}

func readLegalDOCX(path string) (string, error) {
	archive, err := zip.OpenReader(path)
	if err != nil {
		return "", err
	}
	defer archive.Close()
	for _, part := range archive.File {
		if part.Name != "word/document.xml" {
			continue
		}
		if part.UncompressedSize64 > maxLegalTextBytes {
			return "", fmt.Errorf("DOCX XML exceeds size limit")
		}
		file, err := part.Open()
		if err != nil {
			return "", err
		}
		defer file.Close()
		return readWordParagraphs(file)
	}
	return "", fmt.Errorf("missing DOCX document.xml")
}

func readWordParagraphs(input io.Reader) (string, error) {
	reader := &io.LimitedReader{R: input, N: maxLegalTextBytes + 1}
	decoder := xml.NewDecoder(reader)
	var text strings.Builder
	inBody := false
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		switch value := token.(type) {
		case xml.StartElement:
			if value.Name.Space != wordNamespace && value.Name.Space != "http://purl.oclc.org/ooxml/wordprocessingml/main" {
				continue
			}
			switch value.Name.Local {
			case "body":
				inBody = true
			case "t":
				if inBody {
					var run string
					if err := decoder.DecodeElement(&run, &value); err != nil {
						return "", err
					}
					text.WriteString(run)
				}
			case "br", "cr":
				if inBody {
					text.WriteByte('\n')
				}
			case "tab":
				if inBody {
					text.WriteByte('\t')
				}
			}
		case xml.EndElement:
			if value.Name.Space != wordNamespace && value.Name.Space != "http://purl.oclc.org/ooxml/wordprocessingml/main" {
				continue
			}
			if value.Name.Local == "p" && inBody {
				text.WriteByte('\n')
			}
			if value.Name.Local == "body" {
				inBody = false
			}
		}
	}
	if reader.N == 0 {
		return "", fmt.Errorf("DOCX XML exceeds size limit")
	}
	return text.String(), nil
}

func convertLegalWordText(ctx context.Context, path string) (string, error) {
	dir, err := os.MkdirTemp("", "juriona-law-text-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	input, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	// The conversion is only for indexing. The original file is never changed.
	profile := (&url.URL{Scheme: "file", Path: filepath.Join(dir, "profile")}).String()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "soffice", "-env:UserInstallation="+profile, "--headless", "--convert-to", "txt:Text (encoded):UTF8", "--outdir", dir, input)
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return readLegalTextFile(filepath.Join(dir, strings.TrimSuffix(filepath.Base(input), filepath.Ext(input))+".txt"))
}

func readLegalPDF(ctx context.Context, path string) (string, error) {
	file, err := os.CreateTemp("", "juriona-law-pdf-*.txt")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	if err := file.Close(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, "pdftotext", "-enc", "UTF-8", "-nopgbrk", path, file.Name()).Run(); err != nil {
		return "", err
	}
	return readLegalTextFile(file.Name())
}

func readLegalTextFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	b, err := io.ReadAll(io.LimitReader(file, maxLegalTextBytes+1))
	if len(b) > maxLegalTextBytes {
		return "", fmt.Errorf("document text exceeds size limit")
	}
	return string(b), err
}

func splitLegalArticles(text string) []extractedLegalArticle {
	var articles []extractedLegalArticle
	positions := make(map[string]int)
	var number string
	var body strings.Builder
	flush := func() {
		content := strings.TrimSpace(body.String())
		body.Reset()
		if number == "" || content == "" {
			return
		}
		if i, exists := positions[number]; exists {
			// Tables of contents can repeat headings. Prefer the last real body.
			articles[i].text = content
			return
		}
		positions[number] = len(articles)
		articles = append(articles, extractedLegalArticle{number: number, text: content})
	}
	for _, line := range strings.Split(text, "\n") {
		if match := legalArticleStart.FindStringSubmatch(line); match != nil {
			flush()
			number = strings.Join(strings.Fields(match[0]), "")
			line = strings.TrimSpace(line[len(match[0]):])
		} else if legalSectionStart.MatchString(line) {
			flush()
			number = ""
			continue
		}
		if number != "" {
			body.WriteString(line)
			body.WriteByte('\n')
		}
	}
	flush()
	return articles
}

func indexLegalArticles(ctx context.Context, tx pgx.Tx, lawID uuid.UUID, articles []extractedLegalArticle) error {
	if len(articles) == 0 {
		return nil
	}
	numbers, contents := make([]string, 0, len(articles)), make([]string, 0, len(articles))
	for _, article := range articles {
		numbers = append(numbers, article.number)
		contents = append(contents, article.text)
	}
	_, err := tx.Exec(ctx, `INSERT INTO legal_articles(document_id,article_number,content,position)
		SELECT $1,number,content,position::integer FROM unnest($2::text[],$3::text[]) WITH ORDINALITY AS a(number,content,position)
		ON CONFLICT(document_id,article_number) DO NOTHING`, lawID, numbers, contents)
	return err
}
