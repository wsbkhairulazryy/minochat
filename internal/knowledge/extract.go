// Package knowledge holds what the AI assistant knows: documents and FAQs,
// split into chunks with embeddings for search.
package knowledge

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/ledongthuc/pdf"

	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// Limits on what can be added.
const (
	MaxUploadBytes = 10 << 20 // 10 MB file
	MaxCharacters  = 200_000  // per document, after extracting text
)

// ErrUnsupported means the file type can't be read.
var ErrUnsupported = errors.New("knowledge: only PDF, Word (.docx), .txt and .md files can be added")

// Extract reads the text out of an uploaded file.
func Extract(filename string, data []byte) (string, store.KbSource, error) {
	switch strings.ToLower(path.Ext(filename)) {
	case ".txt", ".md", ".markdown":
		if !utf8.Valid(data) {
			return "", "", errors.New("knowledge: the text file isn't UTF-8; save it as UTF-8 and try again")
		}
		return clean(string(data)), store.KbSourceText, nil
	case ".pdf":
		text, err := pdfText(data)
		return clean(text), store.KbSourcePdf, err
	case ".docx":
		text, err := docxText(data)
		return clean(text), store.KbSourceDocx, err
	}
	return "", "", ErrUnsupported
}

func pdfText(data []byte) (text string, err error) {
	defer func() {
		if r := recover(); r != nil { // the PDF reader panics on some broken files
			err = fmt.Errorf("knowledge: couldn't read this PDF (%v)", r)
		}
	}()
	r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("knowledge: couldn't read this PDF: %w", err)
	}
	var b strings.Builder
	for i := 1; i <= r.NumPage(); i++ {
		p := r.Page(i)
		if p.V.IsNull() {
			continue
		}
		rows, err := p.GetTextByRow()
		if err != nil {
			continue
		}
		for _, row := range rows {
			for _, w := range row.Content {
				b.WriteString(w.S)
			}
			b.WriteByte('\n')
		}
		b.WriteString("\n")
	}
	if strings.TrimSpace(b.String()) == "" {
		return "", errors.New("knowledge: this PDF has no text to read (it may be scanned images)")
	}
	return b.String(), nil
}

// docxText reads paragraphs from word/document.xml.
func docxText(data []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", errors.New("knowledge: this isn't a valid .docx file")
	}
	for _, f := range zr.File {
		if f.Name != "word/document.xml" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		defer rc.Close()
		dec := xml.NewDecoder(io.LimitReader(rc, 50<<20))
		var b strings.Builder
		inText := false // only <w:t> holds document text
		for {
			tok, err := dec.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", errors.New("knowledge: couldn't read this .docx file")
			}
			switch t := tok.(type) {
			case xml.StartElement:
				if t.Name.Local == "t" {
					inText = true
				}
				if t.Name.Local == "tab" {
					b.WriteByte('\t')
				}
				if t.Name.Local == "br" {
					b.WriteByte('\n')
				}
			case xml.EndElement:
				if t.Name.Local == "t" {
					inText = false
				}
				if t.Name.Local == "p" {
					b.WriteString("\n\n")
				}
			case xml.CharData:
				if inText {
					b.Write(t)
				}
			}
		}
		return b.String(), nil
	}
	return "", errors.New("knowledge: this .docx file has no document text")
}

// clean normalises line endings and trims trailing spaces and extra blank lines.
func clean(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(s, "\n")
	var out []string
	blank := 0
	for _, l := range lines {
		l = strings.TrimRight(l, " \t")
		if l == "" {
			blank++
			if blank > 1 {
				continue
			}
		} else {
			blank = 0
		}
		out = append(out, l)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// Chunk splits text into pieces of about 900 characters, keeping paragraphs
// together where possible and repeating the end of one piece at the start
// of the next, so an answer split across a boundary is still found.
func Chunk(text string) []string {
	const target, overlap = 900, 150
	paras := strings.Split(text, "\n\n")
	var units []string
	for _, p := range paras {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		for len([]rune(p)) > target {
			r := []rune(p)
			cut := target
			for i := target; i > target/2; i-- { // break at a sentence or space
				if r[i] == '.' || r[i] == '\n' || r[i] == '?' || r[i] == '!' {
					cut = i + 1
					break
				}
			}
			units = append(units, strings.TrimSpace(string(r[:cut])))
			p = strings.TrimSpace(string(r[cut:]))
		}
		units = append(units, p)
	}
	var chunks []string
	var cur strings.Builder
	for _, u := range units {
		if cur.Len() > 0 && len([]rune(cur.String()))+len([]rune(u)) > target {
			chunks = append(chunks, cur.String())
			tail := []rune(cur.String())
			cur.Reset()
			if len(tail) > overlap {
				cur.WriteString("…" + string(tail[len(tail)-overlap:]) + "\n\n")
			}
		}
		if cur.Len() > 0 && !strings.HasSuffix(cur.String(), "\n\n") {
			cur.WriteString("\n\n")
		}
		cur.WriteString(u)
	}
	if strings.TrimSpace(cur.String()) != "" {
		chunks = append(chunks, cur.String())
	}
	return chunks
}
