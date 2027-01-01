package internal

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jiacai2050/peekd/internal/preview"
)

var testEmbeddedFiles = fstest.MapFS{
	"assets/preview-common.html": {Data: []byte(`{{define "preview-header"}}<head><title>{{.FileName}}</title></head>{{end}}{{define "preview-footer"}}<footer>{{.Version}} {{.ProjectURL}}</footer>{{end}}`)},
	"assets/text.html":           {Data: []byte("<!doctype html><body>{{range .Lines}}{{.}}\n{{end}}</body>")},
	"assets/code.html":           {Data: []byte("<!doctype html><body>code {{.Content}}</body>")},
	"assets/directory.html":      {Data: []byte("<!doctype html><body><a href=\"/\">Peekd</a>{{if .HasParent}}<a href=\"../\">Parent directory</a>{{end}}{{range .Entries}}<div class=\"entry\">{{.Name}}|{{.URL}}|{{.FileModeBits}}|{{.Modified}}</div>{{end}}</body>")},
	"assets/image.html":          {Data: []byte("<!doctype html><body>image {{.FileName}}</body>")},
	"assets/media.html":          {Data: []byte("<!doctype html><body>media {{.FileName}}</body>")},
	"assets/json.html":           {Data: []byte("<!doctype html><body>json {{.FileName}}<pre>{{.Content}}</pre></body>")},
	"assets/xml.html":            {Data: []byte("<!doctype html><body>xml {{.FileName}}<pre>{{.Content}}</pre></body>")},
	"assets/csv.html":            {Data: []byte("<!doctype html><body>csv {{.FileName}} {{range $row := .Rows}}{{range $row}}{{.}}|{{end}}{{end}}</body>")},
	"assets/pdf.html":            {Data: []byte("<!doctype html><body>pdf {{.FileName}} {{.RawURL}}</body>")},
	"assets/archive.html":        {Data: []byte("<!doctype html><body>archive {{.FileName}} {{range .Entries}}{{.Name}}|{{.UncompressedSize}}{{end}}</body>")},
	"assets/markdown.html":       {Data: []byte("<!doctype html><body>{{.HTML}}</body>")},
	"assets/org.html":            {Data: []byte("<!doctype html><body>{{.HTML}}</body>")},
	"assets/mobi.html":           {Data: []byte("<!doctype html><body>mobi {{.FileName}} {{.Title}} {{.Author}} {{.PublishingDate}}</body>")},
	"assets/epub.html":           {Data: []byte("<!doctype html><body>epub {{.FileName}} {{.Title}} {{.Author}} {{.Publisher}} {{.Identifier}} {{.PublishingDate}} {{.Language}} {{.Subject}} {{.Description}}</body>")},
	"assets/preview.css":         {Data: []byte("body{}")},
}

func mustNewHandler(t *testing.T, rootDir string, maxPreviewSize int64) http.Handler {
	t.Helper()

	handler, err := NewHandler(Config{
		Roots:              []string{rootDir},
		Addr:               ":0",
		MaxTextPreviewSize: maxPreviewSize,
		Version:            "test",
		ProjectURL:         "https://example.com",
		EmbeddedFiles:      testEmbeddedFiles,
	})
	if err != nil {
		t.Fatalf("new handler: %v", err)
	}
	return handler
}

func TestParseByteSize(t *testing.T) {
	tests := []struct {
		input string
		want  int64
	}{
		{input: "4M", want: 4 << 20},
		{input: "512K", want: 512 << 10},
		{input: "4MiB", want: 4 << 20},
		{input: "4194304", want: 4194304},
	}

	for _, test := range tests {
		t.Run(test.input, func(t *testing.T) {
			got, err := ParseByteSize(test.input)
			if err != nil {
				t.Fatalf("ParseByteSize(%q): %v", test.input, err)
			}
			if got != test.want {
				t.Fatalf("ParseByteSize(%q) = %d, want %d", test.input, got, test.want)
			}
		})
	}
}

func TestPreviewBreadcrumbs(t *testing.T) {
	directory := preview.Breadcrumbs("/docs/guide", true)
	if len(directory) != 3 {
		t.Fatalf("directory breadcrumb count = %d, want 3", len(directory))
	}
	if directory[0].Name != "Peekd" || directory[0].URL != "/" || directory[0].Current {
		t.Fatalf("unexpected root breadcrumb: %+v", directory[0])
	}
	if directory[1].Name != "docs" || directory[1].URL != "/docs/" || directory[1].Current {
		t.Fatalf("unexpected parent breadcrumb: %+v", directory[1])
	}
	if directory[2].Name != "guide" || directory[2].URL != "/docs/guide/" || !directory[2].Current {
		t.Fatalf("unexpected current breadcrumb: %+v", directory[2])
	}

	file := preview.Breadcrumbs("/docs/my guide.txt", false)
	if file[2].URL != "/docs/my%20guide.txt" || !file[2].Current {
		t.Fatalf("unexpected file breadcrumb: %+v", file[2])
	}
}

func TestListenWithFallbackUsesNextPortWhenOccupied(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy port: %v", err)
	}
	defer occupied.Close()

	_, occupiedPort, err := net.SplitHostPort(occupied.Addr().String())
	if err != nil {
		t.Fatalf("split occupied address: %v", err)
	}
	port, err := strconv.Atoi(occupiedPort)
	if err != nil {
		t.Fatalf("parse occupied port: %v", err)
	}
	if port == 65535 {
		t.Skip("no port available after occupied port")
	}

	fallback, err := listenWithFallback(occupied.Addr().String())
	if err != nil {
		t.Fatalf("listen with fallback: %v", err)
	}
	defer fallback.Close()

	_, fallbackPort, err := net.SplitHostPort(fallback.Addr().String())
	if err != nil {
		t.Fatalf("split fallback address: %v", err)
	}
	if fallbackPort != strconv.Itoa(port+1) {
		t.Fatalf("fallback port = %s, want %d", fallbackPort, port+1)
	}
}

func TestReadTextPreviewEnforcesLimit(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "large.txt")
	if err := os.WriteFile(filePath, []byte("12345"), 0o600); err != nil {
		t.Fatalf("write test file: %v", err)
	}

	content, previewable, err := preview.ReadTextPreview(filePath, 4)
	if err != nil {
		t.Fatalf("read text preview: %v", err)
	}
	if previewable {
		t.Fatal("expected oversized text file to be unavailable for preview")
	}
	if content != nil {
		t.Fatalf("oversized preview content = %q, want nil", content)
	}
}

func TestPreviewUsesConditionalCache(t *testing.T) {
	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "notes.txt"), []byte("cached content"), 0o600); err != nil {
		t.Fatalf("write test file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/notes.txt", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}
	etag := response.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected ETag")
	}
	if response.Header().Get("Last-Modified") == "" {
		t.Fatal("expected Last-Modified")
	}
	if response.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("Cache-Control = %q, want no-cache", response.Header().Get("Cache-Control"))
	}

	cachedRequest := httptest.NewRequest(http.MethodGet, "/notes.txt", nil)
	cachedRequest.Header.Set("Sec-Fetch-Dest", "document")
	cachedRequest.Header.Set("If-None-Match", etag)
	cachedResponse := httptest.NewRecorder()
	handler.ServeHTTP(cachedResponse, cachedRequest)

	if cachedResponse.Code != http.StatusNotModified {
		t.Fatalf("conditional status code = %d, want %d", cachedResponse.Code, http.StatusNotModified)
	}
	if cachedResponse.Body.Len() != 0 {
		t.Fatalf("conditional response body = %q, want empty", cachedResponse.Body.String())
	}
}

func TestContentDetectedTextFileIsPreviewed(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "notes")
	if err := os.WriteFile(filePath, []byte("content without an extension"), 0o600); err != nil {
		t.Fatalf("write text file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/notes", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}
	if !strings.Contains(response.Body.String(), "content without an extension") {
		t.Fatalf("expected extensionless text file preview, got %q", response.Body.String())
	}
}

func TestEmptyFetchDestWithoutUpgradeRequestServesRawFile(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "notes.txt")
	if err := os.WriteFile(filePath, []byte("raw response"), 0o600); err != nil {
		t.Fatalf("write text file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/notes.txt", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Body.String() != "raw response" {
		t.Fatalf("expected raw file response, got %q", response.Body.String())
	}
}

func TestHTMLFileIsServedDirectly(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "page.html")
	content := []byte("<!doctype html><script>console.log('ok')</script><p>direct html</p>")
	if err := os.WriteFile(filePath, content, 0o600); err != nil {
		t.Fatalf("write HTML file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/page.html", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}
	if !strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("content type = %q, want text/html", response.Header().Get("Content-Type"))
	}
	if response.Body.String() != string(content) {
		t.Fatalf("expected original HTML directly, got %q", response.Body.String())
	}
}

func TestIndexHTMLIsServedDirectlyWithoutRedirect(t *testing.T) {
	rootDir := t.TempDir()
	rootContent := []byte("<!doctype html><h1>root index</h1>")
	if err := os.WriteFile(filepath.Join(rootDir, "index.html"), rootContent, 0o600); err != nil {
		t.Fatalf("write root index.html: %v", err)
	}
	subDir := filepath.Join(rootDir, "sub")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	subContent := []byte("<!doctype html><h1>sub index</h1>")
	if err := os.WriteFile(filepath.Join(subDir, "index.html"), subContent, 0o600); err != nil {
		t.Fatalf("write sub index.html: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	tests := []struct {
		name     string
		target   string
		document bool
		wantBody string
	}{
		{name: "root document", target: "/index.html", document: true, wantBody: string(rootContent)},
		{name: "root raw", target: "/index.html?raw=1", document: true, wantBody: string(rootContent)},
		{name: "root non-document", target: "/index.html", document: false, wantBody: string(rootContent)},
		{name: "subdir document", target: "/sub/index.html", document: true, wantBody: string(subContent)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, tc.target, nil)
			if tc.document {
				request.Header.Set("Sec-Fetch-Dest", "document")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)

			if response.Code != http.StatusOK {
				t.Fatalf("status code = %d, want %d (Location=%q)", response.Code, http.StatusOK, response.Header().Get("Location"))
			}
			if !strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") {
				t.Fatalf("content type = %q, want text/html", response.Header().Get("Content-Type"))
			}
			if response.Body.String() != tc.wantBody {
				t.Fatalf("body = %q, want %q", response.Body.String(), tc.wantBody)
			}
		})
	}
}

func TestServeIndexOption(t *testing.T) {
	rootDir := t.TempDir()
	rootIndex := []byte("<!doctype html><h1>root site</h1>")
	if err := os.WriteFile(filepath.Join(rootDir, "index.html"), rootIndex, 0o600); err != nil {
		t.Fatalf("write root index.html: %v", err)
	}
	subDir := filepath.Join(rootDir, "v2ex")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatalf("mkdir v2ex: %v", err)
	}
	subIndex := []byte("<!doctype html><h1>v2ex page</h1>")
	if err := os.WriteFile(filepath.Join(subDir, "index.html"), subIndex, 0o600); err != nil {
		t.Fatalf("write v2ex index.html: %v", err)
	}
	plainDir := filepath.Join(rootDir, "plain")
	if err := os.Mkdir(plainDir, 0o700); err != nil {
		t.Fatalf("mkdir plain: %v", err)
	}
	if err := os.WriteFile(filepath.Join(plainDir, "notes.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}

	// Default (ServeIndex: false) still renders directory listing.
	defaultHandler := mustNewHandler(t, rootDir, 4<<20)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	res := httptest.NewRecorder()
	defaultHandler.ServeHTTP(res, req)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "index.html") {
		t.Fatalf("default root expected directory listing, got status=%d body=%q", res.Code, res.Body.String())
	}

	// With ServeIndex enabled.
	siteHandler, err := NewHandler(Config{
		Roots:              []string{rootDir},
		Addr:               ":0",
		MaxTextPreviewSize: 4 << 20,
		ServeIndex:         true,
		Version:            "test",
		ProjectURL:         "https://example.com",
		EmbeddedFiles:      testEmbeddedFiles,
	})
	if err != nil {
		t.Fatalf("new site handler: %v", err)
	}

	t.Run("root serves index.html", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		res := httptest.NewRecorder()
		siteHandler.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", res.Code, http.StatusOK)
		}
		if res.Body.String() != string(rootIndex) {
			t.Fatalf("body = %q, want %q", res.Body.String(), string(rootIndex))
		}
	})

	t.Run("subdir without trailing slash redirects", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v2ex?foo=bar", nil)
		res := httptest.NewRecorder()
		siteHandler.ServeHTTP(res, req)
		if res.Code != http.StatusFound {
			t.Fatalf("status = %d, want %d", res.Code, http.StatusFound)
		}
		if got := res.Header().Get("Location"); got != "/v2ex/?foo=bar" {
			t.Fatalf("Location = %q, want %q", got, "/v2ex/?foo=bar")
		}
	})

	t.Run("subdir with trailing slash serves index.html", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v2ex/", nil)
		res := httptest.NewRecorder()
		siteHandler.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", res.Code, http.StatusOK)
		}
		if res.Body.String() != string(subIndex) {
			t.Fatalf("body = %q, want %q", res.Body.String(), string(subIndex))
		}
	})

	t.Run("dir without index.html falls back to directory listing", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/plain/", nil)
		res := httptest.NewRecorder()
		siteHandler.ServeHTTP(res, req)
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "notes.txt") {
			t.Fatalf("expected directory listing for /plain/, got status=%d body=%q", res.Code, res.Body.String())
		}
	})

	t.Run("download zip still works on dir with index.html", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v2ex/?download=zip", nil)
		res := httptest.NewRecorder()
		siteHandler.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", res.Code, http.StatusOK)
		}
		if res.Header().Get("Content-Type") != "application/zip" {
			t.Fatalf("Content-Type = %q, want application/zip", res.Header().Get("Content-Type"))
		}
	})
}

func TestXMLFileIsFormatted(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "data.xml")
	if err := os.WriteFile(filePath, []byte("<root><item>value</item></root>"), 0o600); err != nil {
		t.Fatalf("write XML file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/data.xml", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}
	body := response.Body.String()
	if !strings.Contains(body, "&lt;root&gt;") || !strings.Contains(body, "  &lt;item&gt;value&lt;/item&gt;") {
		t.Fatalf("expected formatted XML preview, got %q", body)
	}
}

func TestEmptyFetchDestWithUpgradeRequestPreviewsFile(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "notes.txt")
	if err := os.WriteFile(filePath, []byte("top-level navigation"), 0o600); err != nil {
		t.Fatalf("write text file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/notes.txt", nil)
	request.Header.Set("Upgrade-Insecure-Requests", "1")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if !strings.Contains(response.Body.String(), "top-level navigation") {
		t.Fatalf("expected navigation request to preview file, got %q", response.Body.String())
	}
	if response.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("expected HTML preview response, got %q", response.Header().Get("Content-Type"))
	}
}

func TestContentDetectedImageFileIsPreviewed(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "image")
	pngSignature := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	if err := os.WriteFile(filePath, pngSignature, 0o600); err != nil {
		t.Fatalf("write image file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/image", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}
	if !strings.Contains(response.Body.String(), "image image") {
		t.Fatalf("expected extensionless image preview, got %q", response.Body.String())
	}
}

func TestPDFFileIsPreviewed(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "manual.pdf")
	if err := os.WriteFile(filePath, []byte("%PDF-1.7\n"), 0o600); err != nil {
		t.Fatalf("write PDF file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/manual.pdf", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}
	if !strings.Contains(response.Body.String(), "pdf manual.pdf /manual.pdf?raw=1") {
		t.Fatalf("expected PDF preview, got %q", response.Body.String())
	}
}

func TestJSONFileIsFormatted(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "config.json")
	if err := os.WriteFile(filePath, []byte(`{"name":"peekd","enabled":true}`), 0o600); err != nil {
		t.Fatalf("write JSON file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/config.json", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}
	body := response.Body.String()
	if !strings.Contains(body, "&#34;name&#34;: &#34;peekd&#34;") || !strings.Contains(body, "&#34;enabled&#34;: true") {
		t.Fatalf("expected formatted JSON preview, got %q", body)
	}
}

func TestCSVFileIsRenderedAsTable(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "data.csv")
	if err := os.WriteFile(filePath, []byte("Name,Count\nPeekd,2\n"), 0o600); err != nil {
		t.Fatalf("write CSV file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/data.csv", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}
	body := response.Body.String()
	if !strings.Contains(body, "Name|Count|Peekd|2|") {
		t.Fatalf("expected CSV table preview, got %q", body)
	}
}

func TestTSVFileIsRenderedAsTable(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "data.tsv")
	if err := os.WriteFile(filePath, []byte("Name\tCount\nPeekd\t2\n"), 0o600); err != nil {
		t.Fatalf("write TSV file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/data.tsv", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if !strings.Contains(response.Body.String(), "Name|Count|Peekd|2|") {
		t.Fatalf("expected TSV table preview, got %q", response.Body.String())
	}
}

func TestCSVPreviewKeepsAllRowsAndColumns(t *testing.T) {
	row := strings.Repeat("a,", 50) + "a\n"
	content := []byte(strings.Repeat(row, 1001))

	rows, err := preview.ParseCSVPreview(content, ',')
	if err != nil {
		t.Fatalf("parse CSV preview: %v", err)
	}
	if len(rows) != 1001 {
		t.Fatalf("row count = %d, want %d", len(rows), 1001)
	}
	if len(rows[0]) != 51 {
		t.Fatalf("column count = %d, want %d", len(rows[0]), 51)
	}
}

func TestInvalidCSVFallsBackToTextPreview(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "invalid.csv")
	if err := os.WriteFile(filePath, []byte("Name,Count\n\"unterminated\n"), 0o600); err != nil {
		t.Fatalf("write invalid CSV file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/invalid.csv", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if strings.Contains(response.Body.String(), "truncated") || !strings.Contains(response.Body.String(), "unterminated") {
		t.Fatalf("expected invalid CSV text fallback, got %q", response.Body.String())
	}
}

func TestZIPFileListsEntries(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "bundle.zip")
	file, err := os.Create(filePath)
	if err != nil {
		t.Fatalf("create ZIP file: %v", err)
	}
	writer := zip.NewWriter(file)
	entry, err := writer.Create("docs/readme.txt")
	if err != nil {
		t.Fatalf("create ZIP entry: %v", err)
	}
	if _, err := entry.Write([]byte("hello")); err != nil {
		t.Fatalf("write ZIP entry: %v", err)
	}
	if _, err := writer.Create("images/"); err != nil {
		t.Fatalf("create ZIP directory: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close ZIP writer: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close ZIP file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/bundle.zip", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}
	body := response.Body.String()
	if !strings.Contains(body, "docs/readme.txt") || !strings.Contains(body, "images/") {
		t.Fatalf("expected ZIP entries in preview, got %q", body)
	}
}

func TestTARFileListsEntries(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "bundle.tar")
	file, err := os.Create(filePath)
	if err != nil {
		t.Fatalf("create TAR file: %v", err)
	}
	writer := tar.NewWriter(file)
	if err := writer.WriteHeader(&tar.Header{Name: "docs/readme.txt", Size: 5, Mode: 0o600}); err != nil {
		t.Fatalf("create TAR entry: %v", err)
	}
	if _, err := writer.Write([]byte("hello")); err != nil {
		t.Fatalf("write TAR entry: %v", err)
	}
	if err := writer.WriteHeader(&tar.Header{Name: "images/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatalf("create TAR directory: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close TAR writer: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close TAR file: %v", err)
	}

	assertArchivePreviewContains(t, rootDir, "/bundle.tar", "docs/readme.txt", "images/")
}

func TestTARGZFileListsEntries(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "bundle.tar.gz")
	file, err := os.Create(filePath)
	if err != nil {
		t.Fatalf("create TAR.GZ file: %v", err)
	}
	gzipWriter := gzip.NewWriter(file)
	tarWriter := tar.NewWriter(gzipWriter)
	if err := tarWriter.WriteHeader(&tar.Header{Name: "docs/readme.txt", Size: 5, Mode: 0o600}); err != nil {
		t.Fatalf("create TAR.GZ entry: %v", err)
	}
	if _, err := tarWriter.Write([]byte("hello")); err != nil {
		t.Fatalf("write TAR.GZ entry: %v", err)
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatalf("close TAR.GZ TAR writer: %v", err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatalf("close TAR.GZ gzip writer: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close TAR.GZ file: %v", err)
	}

	assertArchivePreviewContains(t, rootDir, "/bundle.tar.gz", "docs/readme.txt")
}

func assertArchivePreviewContains(t *testing.T, rootDir, requestPath string, entries ...string) {
	t.Helper()
	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, requestPath, nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}
	body := response.Body.String()
	for _, entry := range entries {
		if !strings.Contains(body, entry) {
			t.Fatalf("expected archive entry %q in preview, got %q", entry, body)
		}
	}
}

func TestMarkdownPreviewForBrowserDisablesRawHTML(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "README.md")
	content := "# Hello\n\n<script>alert('xss')</script>\n\n**world**\n"
	if err := os.WriteFile(filePath, []byte(content), 0o600); err != nil {
		t.Fatalf("write markdown file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/README.md", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}

	body := response.Body.String()
	if !strings.Contains(body, "<h1>Hello</h1>") {
		t.Fatalf("expected markdown heading in response body, got %q", body)
	}
	if !strings.Contains(body, "<strong>world</strong>") {
		t.Fatalf("expected markdown emphasis in response body, got %q", body)
	}
	if strings.Contains(body, "<script>alert('xss')</script>") {
		t.Fatalf("raw HTML was rendered in markdown output: %q", body)
	}
}

func TestOrgPreviewForBrowserDisablesRawHTML(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "README.org")
	content := "#+TITLE: Hello Org\n\n* Header\n\n<script>alert('xss')</script>\n\n*world*\n"
	if err := os.WriteFile(filePath, []byte(content), 0o600); err != nil {
		t.Fatalf("write org file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/README.org", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}

	body := response.Body.String()
	if !strings.Contains(body, "Hello Org") {
		t.Fatalf("expected org title in response body, got %q", body)
	}
	if !strings.Contains(body, "<strong>world</strong>") {
		t.Fatalf("expected org emphasis in response body, got %q", body)
	}
	if strings.Contains(body, "<script>alert('xss')</script>") {
		t.Fatalf("raw HTML was rendered in org output: %q", body)
	}
}

func TestMarkdownPreviewRendersMermaid(t *testing.T) {
	rendered, err := preview.RenderMarkdown([]byte("```mermaid\ngraph LR\n    A --> B\n```\n"))
	if err != nil {
		t.Fatalf("render Mermaid markdown: %v", err)
	}
	body := string(rendered)
	if !strings.Contains(body, `<pre class="mermaid">`) {
		t.Fatalf("expected Mermaid block, got %q", body)
	}
	if !strings.Contains(body, `<script src="https://cdn.jsdelivr.net/npm/mermaid/dist/mermaid.min.js"></script>`) {
		t.Fatalf("expected Mermaid script, got %q", body)
	}
}

func TestMarkdownPreviewRendersExtendedSyntax(t *testing.T) {
	rendered, err := preview.RenderMarkdown([]byte("Term\n: Definition\n\nText[^1]\n\n[^1]: Note\n"))
	if err != nil {
		t.Fatalf("render extended Markdown: %v", err)
	}
	body := string(rendered)
	if !strings.Contains(body, "<dl>") || !strings.Contains(body, "<dt>Term</dt>") {
		t.Fatalf("expected definition list, got %q", body)
	}
	if !strings.Contains(body, "footnote") {
		t.Fatalf("expected footnote output, got %q", body)
	}
}

func TestMarkdownFileDefaultsToRaw(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "README.markdown")
	content := "# plain\n\ncontent\n"
	if err := os.WriteFile(filePath, []byte(content), 0o600); err != nil {
		t.Fatalf("write markdown file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/README.markdown?raw=1", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}
	if got := response.Body.String(); got != content {
		t.Fatalf("non-browser response = %q, want %q", got, content)
	}
}

func TestDirectoryPreviewContainsParentAndRootLinksAndSecondPrecision(t *testing.T) {
	rootDir := t.TempDir()
	subDir := filepath.Join(rootDir, "sub")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatalf("create sub directory: %v", err)
	}

	filePath := filepath.Join(subDir, "entry.txt")
	if err := os.WriteFile(filePath, []byte("entry"), 0o600); err != nil {
		t.Fatalf("write directory entry file: %v", err)
	}
	modTime := time.Date(2025, 1, 2, 3, 4, 5, 123456789, time.UTC)
	if err := os.Chtimes(filePath, modTime, modTime); err != nil {
		t.Fatalf("set modtime: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/sub/", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}

	body := response.Body.String()
	if !strings.Contains(body, "href=\"../\"") {
		t.Fatalf("expected parent link in directory preview, got %q", body)
	}
	if !strings.Contains(body, "href=\"/\"") {
		t.Fatalf("expected root link in directory preview, got %q", body)
	}
	if !strings.Contains(body, "-rw-------") {
		t.Fatalf("expected file mode bits in directory preview, got %q", body)
	}
	if !strings.Contains(body, "/sub/entry.txt") {
		t.Fatalf("expected directory entry URL, got %q", body)
	}

	re := regexp.MustCompile(`\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}`)
	if !re.MatchString(body) {
		t.Fatalf("expected second-precision timestamp in directory preview, got %q", body)
	}
	if strings.Contains(body, ".123") {
		t.Fatalf("timestamp should not contain sub-second precision: %q", body)
	}
}

func TestAssetRouteServesEmbeddedFiles(t *testing.T) {
	rootDir := t.TempDir()
	handler := mustNewHandler(t, rootDir, 4<<20)

	request := httptest.NewRequest(http.MethodGet, "/__peekd_assets/preview.css", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}
	if !strings.Contains(response.Body.String(), "body{}") {
		t.Fatalf("unexpected asset response: %q", response.Body.String())
	}
	etag := response.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected asset ETag")
	}
	if response.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("asset Cache-Control = %q, want no-cache", response.Header().Get("Cache-Control"))
	}

	cachedRequest := httptest.NewRequest(http.MethodGet, "/__peekd_assets/preview.css", nil)
	cachedRequest.Header.Set("If-None-Match", etag)
	cachedResponse := httptest.NewRecorder()
	handler.ServeHTTP(cachedResponse, cachedRequest)
	if cachedResponse.Code != http.StatusNotModified {
		t.Fatalf("conditional asset status code = %d, want %d", cachedResponse.Code, http.StatusNotModified)
	}
}

func TestNewHandlerRequiresMarkdownTemplate(t *testing.T) {
	missingMarkdownTemplate := fstest.MapFS{
		"assets/preview-common.html": {Data: []byte("common")},
		"assets/text.html":           {Data: []byte("text")},
		"assets/code.html":           {Data: []byte("code")},
		"assets/directory.html":      {Data: []byte("directory")},
		"assets/image.html":          {Data: []byte("image")},
		"assets/media.html":          {Data: []byte("media")},
		"assets/json.html":           {Data: []byte("json")},
		"assets/xml.html":            {Data: []byte("xml")},
		"assets/csv.html":            {Data: []byte("csv")},
		"assets/pdf.html":            {Data: []byte("pdf")},
		"assets/archive.html":        {Data: []byte("archive")},
	}

	_, err := NewHandler(Config{
		Roots:              []string{"."},
		Addr:               ":0",
		MaxTextPreviewSize: 4 << 20,
		Version:            "test",
		ProjectURL:         "https://example.com",
		EmbeddedFiles:      fs.FS(missingMarkdownTemplate),
	})
	if err == nil {
		t.Fatal("expected markdown template parse error, got nil")
	}
	if !strings.Contains(err.Error(), "markdown template") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNewHandlerRequiresOrgTemplate(t *testing.T) {
	missingOrgTemplate := fstest.MapFS{
		"assets/preview-common.html": {Data: []byte("common")},
		"assets/text.html":           {Data: []byte("text")},
		"assets/code.html":           {Data: []byte("code")},
		"assets/directory.html":      {Data: []byte("directory")},
		"assets/image.html":          {Data: []byte("image")},
		"assets/media.html":          {Data: []byte("media")},
		"assets/json.html":           {Data: []byte("json")},
		"assets/xml.html":            {Data: []byte("xml")},
		"assets/csv.html":            {Data: []byte("csv")},
		"assets/pdf.html":            {Data: []byte("pdf")},
		"assets/archive.html":        {Data: []byte("archive")},
		"assets/markdown.html":       {Data: []byte("markdown")},
	}

	_, err := NewHandler(Config{
		Roots:              []string{"."},
		Addr:               ":0",
		MaxTextPreviewSize: 4 << 20,
		Version:            "test",
		ProjectURL:         "https://example.com",
		EmbeddedFiles:      fs.FS(missingOrgTemplate),
	})
	if err == nil {
		t.Fatal("expected org template parse error, got nil")
	}
	if !strings.Contains(err.Error(), "org template") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNewHandlerRequiresEPUBTemplate(t *testing.T) {
	missingEPUBTemplate := fstest.MapFS{
		"assets/preview-common.html": {Data: []byte("common")},
		"assets/text.html":           {Data: []byte("text")},
		"assets/code.html":           {Data: []byte("code")},
		"assets/directory.html":      {Data: []byte("directory")},
		"assets/image.html":          {Data: []byte("image")},
		"assets/media.html":          {Data: []byte("media")},
		"assets/json.html":           {Data: []byte("json")},
		"assets/xml.html":            {Data: []byte("xml")},
		"assets/csv.html":            {Data: []byte("csv")},
		"assets/pdf.html":            {Data: []byte("pdf")},
		"assets/archive.html":        {Data: []byte("archive")},
		"assets/markdown.html":       {Data: []byte("markdown")},
		"assets/org.html":            {Data: []byte("org")},
		"assets/mobi.html":           {Data: []byte("mobi")},
	}

	_, err := NewHandler(Config{
		Roots:              []string{"."},
		Addr:               ":0",
		MaxTextPreviewSize: 4 << 20,
		Version:            "test",
		ProjectURL:         "https://example.com",
		EmbeddedFiles:      fs.FS(missingEPUBTemplate),
	})
	if err == nil {
		t.Fatal("expected epub template parse error, got nil")
	}
	if !strings.Contains(err.Error(), "EPUB template") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestOrgFileDefaultsToRaw(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "test.org")
	content := "* plain org\ncontent\n"
	if err := os.WriteFile(filePath, []byte(content), 0o600); err != nil {
		t.Fatalf("write org file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/test.org?raw=1", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}
	if got := response.Body.String(); got != content {
		t.Fatalf("non-browser response = %q, want %q", got, content)
	}
}

func TestMultiRootResolutionAndIsolation(t *testing.T) {
	tempDir := t.TempDir()
	dirA := filepath.Join(tempDir, "dirA")
	dirB := filepath.Join(tempDir, "dirB")
	_ = os.Mkdir(dirA, 0o755)
	_ = os.Mkdir(dirB, 0o755)

	_ = os.WriteFile(filepath.Join(dirA, "file.txt"), []byte("content from A"), 0o600)
	_ = os.WriteFile(filepath.Join(dirB, "file.txt"), []byte("content from B"), 0o600)

	handler, err := NewHandler(Config{
		Roots:              []string{dirA, dirB},
		Addr:               ":0",
		MaxTextPreviewSize: 4 << 20,
		Version:            "test",
		ProjectURL:         "https://example.com",
		EmbeddedFiles:      testEmbeddedFiles,
	})
	if err != nil {
		t.Fatalf("NewHandler error: %v", err)
	}

	// 1. Default root is index 0 (dirA)
	req := httptest.NewRequest(http.MethodGet, "/file.txt?raw=1", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Body.String() != "content from A" {
		t.Fatalf("expected content from A (default), got %q", rec.Body.String())
	}

	// 2. QueryString specifies root=1 (dirB)
	req = httptest.NewRequest(http.MethodGet, "/file.txt?raw=1&root=1", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Body.String() != "content from B" {
		t.Fatalf("expected content from B via query string, got %q", rec.Body.String())
	}

	// 3. Invalid QueryString safely falls back to default root 0 (dirA)
	req = httptest.NewRequest(http.MethodGet, "/file.txt?raw=1&root=nonexistent", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Body.String() != "content from A" {
		t.Fatalf("expected content from A when root nonexistent, got %q", rec.Body.String())
	}

	// 4. Multi-tab concurrency: concurrent requests with different roots do not cross-contaminate
	for range 10 {
		recA := httptest.NewRecorder()
		recB := httptest.NewRecorder()
		handler.ServeHTTP(recA, httptest.NewRequest(http.MethodGet, "/file.txt?raw=1&root=0", nil))
		handler.ServeHTTP(recB, httptest.NewRequest(http.MethodGet, "/file.txt?raw=1&root=1", nil))
		if recA.Body.String() != "content from A" {
			t.Fatalf("tab A corrupted: got %q", recA.Body.String())
		}
		if recB.Body.String() != "content from B" {
			t.Fatalf("tab B corrupted: got %q", recB.Body.String())
		}
	}

	// 5. Directory listing: entries for non-default root carry ?root=1
	req = httptest.NewRequest(http.MethodGet, "/?root=1", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "/file.txt?root=1") {
		t.Fatalf("expected entry URL to contain ?root=1, got %q", rec.Body.String())
	}

	// 6. Directory listing: entries for default root do not carry ?root=
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "?root=") {
		t.Fatalf("expected default root entries to not contain ?root=, got %q", rec.Body.String())
	}

	// 7. File preview does not contain root selector even in multi-root mode
	req = httptest.NewRequest(http.MethodGet, "/file.txt", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "switchRoot") {
		t.Fatalf("expected no root selector in file preview under multi-root mode")
	}

	// 8. Directory ZIP download names the archive using the directory basename
	req = httptest.NewRequest(http.MethodGet, "/?download=zip", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if disp := rec.Header().Get("Content-Disposition"); !strings.Contains(disp, `filename="dirA.zip"`) {
		t.Fatalf("expected filename=\"dirA.zip\", got %q", disp)
	}

	req = httptest.NewRequest(http.MethodGet, "/?download=zip&root=1", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if disp := rec.Header().Get("Content-Disposition"); !strings.Contains(disp, `filename="dirB.zip"`) {
		t.Fatalf("expected filename=\"dirB.zip\", got %q", disp)
	}
}

func TestSingleRootModeIsClean(t *testing.T) {
	tempDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(tempDir, "hello.txt"), []byte("hello world"), 0o600)

	handler := mustNewHandler(t, tempDir, 4<<20)

	// 1. Directory page must not contain root selector
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "switchRoot") {
		t.Fatalf("expected no root selector in single-root mode, got it in body")
	}

	// 2. File preview must not contain root selector
	req = httptest.NewRequest(http.MethodGet, "/hello.txt", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	body = rec.Body.String()
	if strings.Contains(body, "switchRoot") {
		t.Fatalf("expected no root selector in file preview under single-root mode")
	}
}

func TestResolveRoots(t *testing.T) {
	tempDir := t.TempDir()
	dirA := filepath.Join(tempDir, "dirA")
	dirB := filepath.Join(tempDir, "dirB")
	fileC := filepath.Join(tempDir, "fileC.txt")

	if err := os.Mkdir(dirA, 0o755); err != nil {
		t.Fatalf("mkdir dirA: %v", err)
	}
	if err := os.Mkdir(dirB, 0o755); err != nil {
		t.Fatalf("mkdir dirB: %v", err)
	}
	if err := os.WriteFile(fileC, []byte("hello"), 0o644); err != nil {
		t.Fatalf("write fileC: %v", err)
	}

	t.Run("default current directory when args is empty", func(t *testing.T) {
		roots, err := resolveRoots(nil)
		if err != nil {
			t.Fatalf("resolveRoots(nil) error: %v", err)
		}
		if len(roots) != 1 {
			t.Fatalf("expected 1 root, got %d", len(roots))
		}
		absCurrent, _ := filepath.Abs(".")
		if roots[0].Path != absCurrent {
			t.Errorf("expected path %s, got %s", absCurrent, roots[0].Path)
		}
		if !roots[0].IsDefault || roots[0].Index != 0 {
			t.Errorf("expected default root index 0")
		}
	})

	t.Run("single directory argument", func(t *testing.T) {
		roots, err := resolveRoots([]string{dirA})
		if err != nil {
			t.Fatalf("resolveRoots error: %v", err)
		}
		if len(roots) != 1 {
			t.Fatalf("expected 1 root, got %d", len(roots))
		}
		if roots[0].Name != "dirA" || roots[0].Path != dirA || !roots[0].IsDefault || roots[0].Index != 0 {
			t.Errorf("unexpected root: %+v", roots[0])
		}
	})

	t.Run("multiple directories: first is default with index 0", func(t *testing.T) {
		roots, err := resolveRoots([]string{dirA, dirB})
		if err != nil {
			t.Fatalf("resolveRoots error: %v", err)
		}
		if len(roots) != 2 {
			t.Fatalf("expected 2 roots, got %d", len(roots))
		}
		if roots[0].Name != "dirA" || roots[0].Path != dirA || !roots[0].IsDefault || roots[0].Index != 0 {
			t.Errorf("unexpected root[0]: %+v", roots[0])
		}
		if roots[1].Name != "dirB" || roots[1].Path != dirB || roots[1].IsDefault || roots[1].Index != 1 {
			t.Errorf("unexpected root[1]: %+v", roots[1])
		}
	})

	t.Run("same directory base name supported via indexing", func(t *testing.T) {
		subDirA := filepath.Join(dirA, "same")
		subDirB := filepath.Join(dirB, "same")
		_ = os.Mkdir(subDirA, 0o755)
		_ = os.Mkdir(subDirB, 0o755)

		roots, err := resolveRoots([]string{subDirA, subDirB})
		if err != nil {
			t.Fatalf("expected success with same base name: %v", err)
		}
		if len(roots) != 2 || roots[0].Index != 0 || roots[1].Index != 1 {
			t.Fatalf("unexpected roots: %+v", roots)
		}
		if roots[0].Name != "same" || roots[1].Name != "same" {
			t.Fatalf("expected basename 'same', got %q and %q", roots[0].Name, roots[1].Name)
		}
	})

	t.Run("non-existent directory error", func(t *testing.T) {
		_, err := resolveRoots([]string{filepath.Join(tempDir, "does-not-exist")})
		if err == nil {
			t.Fatal("expected error on non-existent directory, got nil")
		}
	})

	t.Run("regular file as root error", func(t *testing.T) {
		_, err := resolveRoots([]string{fileC})
		if err == nil {
			t.Fatal("expected error when path is a file, got nil")
		}
		if !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("unexpected error message: %v", err)
		}
	})
}

func TestEPUBPreview(t *testing.T) {
	rootDir := t.TempDir()
	filePath := filepath.Join(rootDir, "book.epub")

	buf := new(bytes.Buffer)
	zw := zip.NewWriter(buf)
	w, err := zw.Create("mimetype")
	if err != nil {
		t.Fatalf("create mimetype: %v", err)
	}
	w.Write([]byte("application/epub+zip"))

	w, err = zw.Create("META-INF/container.xml")
	if err != nil {
		t.Fatalf("create container.xml: %v", err)
	}
	w.Write([]byte(`<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="content.opf"/></rootfiles></container>`))

	w, err = zw.Create("content.opf")
	if err != nil {
		t.Fatalf("create content.opf: %v", err)
	}
	w.Write([]byte(`<package xmlns="http://www.idpf.org/2007/opf" version="3.0"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>EPUB Book Title</dc:title><dc:creator>EPUB Author</dc:creator></metadata></package>`))
	zw.Close()

	if err := os.WriteFile(filePath, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write epub file: %v", err)
	}

	handler := mustNewHandler(t, rootDir, 4<<20)
	request := httptest.NewRequest(http.MethodGet, "/book.epub", nil)
	request.Header.Set("Sec-Fetch-Dest", "document")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("status code = %d, want %d", response.Code, http.StatusOK)
	}
	body := response.Body.String()
	if !strings.Contains(body, "EPUB Book Title") {
		t.Errorf("expected body to contain title 'EPUB Book Title', got %s", body)
	}
	if !strings.Contains(body, "EPUB Author") {
		t.Errorf("expected body to contain author 'EPUB Author', got %s", body)
	}
}
