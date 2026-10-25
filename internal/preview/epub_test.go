package preview

import (
	"archive/zip"
	"bytes"
	"testing"
)

func createTestEPUB(t *testing.T, containerXML, opfXML string) []byte {
	t.Helper()
	buf := new(bytes.Buffer)
	zw := zip.NewWriter(buf)

	if err := zw.SetComment("test epub"); err != nil {
		t.Fatalf("set comment: %v", err)
	}

	w, err := zw.Create("mimetype")
	if err != nil {
		t.Fatalf("create mimetype: %v", err)
	}
	if _, err := w.Write([]byte("application/epub+zip")); err != nil {
		t.Fatalf("write mimetype: %v", err)
	}

	if containerXML != "" {
		w, err = zw.Create("META-INF/container.xml")
		if err != nil {
			t.Fatalf("create container.xml: %v", err)
		}
		if _, err := w.Write([]byte(containerXML)); err != nil {
			t.Fatalf("write container.xml: %v", err)
		}
	}

	if opfXML != "" {
		w, err = zw.Create("OEBPS/content.opf")
		if err != nil {
			t.Fatalf("create content.opf: %v", err)
		}
		if _, err := w.Write([]byte(opfXML)); err != nil {
			t.Fatalf("write content.opf: %v", err)
		}
	}

	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func TestParseEPUBBytes(t *testing.T) {
	container := `<?xml version="1.0" encoding="UTF-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`

	opf := `<?xml version="1.0" encoding="UTF-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:title>Test EPUB Title</dc:title>
    <dc:creator>Test Author 1</dc:creator>
    <dc:creator>Test Author 2</dc:creator>
    <dc:publisher>Test Publisher</dc:publisher>
    <dc:identifier>urn:isbn:1234567890</dc:identifier>
    <dc:date>2026-10-25</dc:date>
    <dc:language>zh-CN</dc:language>
    <dc:description>A book for unit testing.</dc:description>
    <dc:subject>Go</dc:subject>
    <dc:subject>Programming</dc:subject>
  </metadata>
</package>`

	data := createTestEPUB(t, container, opf)
	meta, err := ParseEPUBBytes(data)
	if err != nil {
		t.Fatalf("ParseEPUBBytes failed: %v", err)
	}

	if meta.Title != "Test EPUB Title" {
		t.Errorf("Title = %q, want %q", meta.Title, "Test EPUB Title")
	}
	if meta.Author != "Test Author 1, Test Author 2" {
		t.Errorf("Author = %q, want %q", meta.Author, "Test Author 1, Test Author 2")
	}
	if meta.Publisher != "Test Publisher" {
		t.Errorf("Publisher = %q, want %q", meta.Publisher, "Test Publisher")
	}
	if meta.Identifier != "urn:isbn:1234567890" {
		t.Errorf("Identifier = %q, want %q", meta.Identifier, "urn:isbn:1234567890")
	}
	if meta.PublishingDate != "2026-10-25" {
		t.Errorf("PublishingDate = %q, want %q", meta.PublishingDate, "2026-10-25")
	}
	if meta.Language != "zh-CN" {
		t.Errorf("Language = %q, want %q", meta.Language, "zh-CN")
	}
	if meta.Description != "A book for unit testing." {
		t.Errorf("Description = %q, want %q", meta.Description, "A book for unit testing.")
	}
	if meta.Subject != "Go, Programming" {
		t.Errorf("Subject = %q, want %q", meta.Subject, "Go, Programming")
	}
}

func TestParseEPUBBytesErrors(t *testing.T) {
	t.Run("invalid zip", func(t *testing.T) {
		_, err := ParseEPUBBytes([]byte("not a zip"))
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})

	t.Run("missing container", func(t *testing.T) {
		data := createTestEPUB(t, "", "")
		_, err := ParseEPUBBytes(data)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})

	t.Run("missing opf", func(t *testing.T) {
		container := `<container><rootfiles><rootfile full-path="OEBPS/content.opf"/></rootfiles></container>`
		data := createTestEPUB(t, container, "")
		_, err := ParseEPUBBytes(data)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})

	t.Run("windows style path and url encoded path", func(t *testing.T) {
		container := `<container><rootfiles><rootfile full-path="OEBPS%20Dir\content.opf"/></rootfiles></container>`
		opf := `<package xmlns="http://www.idpf.org/2007/opf"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>Windows Path Title</dc:title></metadata></package>`
		buf := new(bytes.Buffer)
		zw := zip.NewWriter(buf)
		w, _ := zw.Create("mimetype")
		w.Write([]byte("application/epub+zip"))
		w, _ = zw.Create("META-INF/container.xml")
		w.Write([]byte(container))
		w, _ = zw.Create("OEBPS Dir/content.opf")
		w.Write([]byte(opf))
		zw.Close()

		meta, err := ParseEPUBBytes(buf.Bytes())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if meta.Title != "Windows Path Title" {
			t.Errorf("Title = %q, want %q", meta.Title, "Windows Path Title")
		}
	})
}
