package knowledge

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"
)

func TestChunk(t *testing.T) {
	short := "Hello.\n\nShipping takes 1 to 3 days."
	if got := Chunk(short); len(got) != 1 || !strings.Contains(got[0], "Shipping") {
		t.Fatalf("short text: %q", got)
	}
	var b strings.Builder
	for i := range 40 {
		b.WriteString(strings.Repeat("word ", 30))
		b.WriteString("End of paragraph " + string(rune('A'+i%26)) + ".\n\n")
	}
	chunks := Chunk(b.String())
	if len(chunks) < 4 {
		t.Fatalf("expected several chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if n := len([]rune(c)); n > 1100 {
			t.Errorf("chunk %d is %d characters", i, n)
		}
	}
	if !strings.HasPrefix(chunks[1], "…") {
		t.Error("chunks should overlap")
	}
	// A single very long paragraph is still split.
	if got := Chunk(strings.Repeat("a", 5000)); len(got) < 5 {
		t.Errorf("long paragraph: %d chunks", len(got))
	}
}

func TestExtractTextAndDocx(t *testing.T) {
	text, src, err := Extract("faq.MD", []byte("Line one\r\n\r\n\r\n\r\nLine two   \n"))
	if err != nil || src != "text" || text != "Line one\n\nLine two" {
		t.Fatalf("text: %q %s %v", text, src, err)
	}
	if _, _, err := Extract("x.txt", []byte{0xff, 0xfe, 0x00}); err == nil {
		t.Error("non-UTF-8 text accepted")
	}
	if _, _, err := Extract("photo.png", []byte("x")); err != ErrUnsupported {
		t.Errorf("png: %v", err)
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("word/document.xml")
	_, _ = w.Write([]byte(`<?xml version="1.0"?><w:document xmlns:w="x"><w:body>
		<w:p><w:r><w:t>Returns policy</w:t></w:r></w:p>
		<w:p><w:r><w:t>Return within </w:t></w:r><w:r><w:t>14 days.</w:t></w:r></w:p>
	</w:body></w:document>`))
	_ = zw.Close()
	text, src, err = Extract("policy.docx", buf.Bytes())
	if err != nil || src != "docx" || text != "Returns policy\n\nReturn within 14 days." {
		t.Fatalf("docx: %q %s %v", text, src, err)
	}
	if _, _, err := Extract("broken.docx", []byte("not a zip")); err == nil {
		t.Error("broken docx accepted")
	}
	if _, _, err := Extract("broken.pdf", []byte("%PDF-1.4 nonsense")); err == nil {
		t.Error("broken pdf accepted")
	}
}

func TestSamplesAreMarkedFictional(t *testing.T) {
	entries, _ := samples.ReadDir("samples")
	if len(entries) != 4 {
		t.Fatalf("%d sample files", len(entries))
	}
	for _, e := range entries {
		data, _ := samples.ReadFile("samples/" + e.Name())
		low := strings.ToLower(string(data))
		if !strings.Contains(low, "fictional") && !strings.Contains(low, "rekaan") {
			t.Errorf("%s doesn't say it's fictional", e.Name())
		}
	}
}
