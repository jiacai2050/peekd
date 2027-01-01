package internal

import (
	"archive/zip"
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jiacai2050/peekd/internal/middleware"
	"github.com/jiacai2050/peekd/internal/preview"
)

// Root represents a mount point mapping an index to a local filesystem directory.
type Root struct {
	Index     int
	Name      string
	Path      string
	IsDefault bool
}

type Config struct {
	Roots              []string
	Addr               string
	MaxTextPreviewSize int64
	ServeIndex         bool
	Version            string
	ProjectURL         string
	EmbeddedFiles      fs.FS
	AuthUsername       string
	AuthPassword       string
}

func resolveRoots(rawDirs []string) ([]Root, error) {
	if len(rawDirs) == 0 {
		rawDirs = []string{"."}
	}

	roots := make([]Root, len(rawDirs))
	for i, rawDir := range rawDirs {
		absPath, err := filepath.Abs(rawDir)
		if err != nil {
			return nil, fmt.Errorf("invalid path %q: %w", rawDir, err)
		}
		info, err := os.Stat(absPath)
		if err != nil {
			return nil, fmt.Errorf("invalid path %q: %w", rawDir, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("path %q is not a directory", rawDir)
		}
		roots[i] = Root{
			Index:     i,
			Name:      filepath.Base(absPath),
			Path:      absPath,
			IsDefault: i == 0,
		}
	}

	return roots, nil
}

type directoryEntry struct {
	Name         string
	URL          string
	Icon         string
	FileModeBits string
	Size         string
	Modified     string
	IsDir        bool
	ModTime      time.Time
}

type directoryData struct {
	HasParent      bool
	Entries        []directoryEntry
	Breadcrumbs    []preview.Breadcrumb
	LocalPath      string
	ProjectURL     string
	Version        string
	AvailableRoots []Root
	CurrentRoot    int
}

func serveRawFile(w http.ResponseWriter, r *http.Request, fullPath string, info os.FileInfo) {
	file, err := os.Open(fullPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.NotFound(w, r)
		} else if errors.Is(err, fs.ErrPermission) {
			http.Error(w, "forbidden", http.StatusForbidden)
		} else {
			http.Error(w, "internal server error", http.StatusInternalServerError)
		}
		return
	}
	defer file.Close()

	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
}

func detectContentType(filePath string) (string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer file.Close()

	buffer := make([]byte, 512)
	n, err := file.Read(buffer)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if n == 0 {
		return "", nil
	}
	return http.DetectContentType(buffer[:n]), nil
}

func isDocumentRequest(r *http.Request) bool {
	dest := r.Header.Get("Sec-Fetch-Dest")
	if dest == "document" {
		return true
	}
	if dest == "" {
		// Some browsers omit Sec-Fetch-Dest for LAN navigations. This header
		// usually appears only on top-level navigations, not subresources.
		return r.Header.Get("Upgrade-Insecure-Requests") == "1"
	}
	return false
}

func ParseByteSize(value string) (int64, error) {
	value = strings.TrimSpace(value)
	numberEnd := 0
	for numberEnd < len(value) && (value[numberEnd] == '.' || value[numberEnd] >= '0' && value[numberEnd] <= '9') {
		numberEnd++
	}
	if numberEnd == 0 {
		return 0, fmt.Errorf("invalid size %q", value)
	}

	number, err := strconv.ParseFloat(value[:numberEnd], 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
		return 0, fmt.Errorf("invalid size %q", value)
	}

	multiplier := int64(1)
	switch strings.ToUpper(strings.TrimSpace(value[numberEnd:])) {
	case "":
	case "B":
	case "K", "KB", "KIB":
		multiplier = 1 << 10
	case "M", "MB", "MIB":
		multiplier = 1 << 20
	case "G", "GB", "GIB":
		multiplier = 1 << 30
	case "T", "TB", "TIB":
		multiplier = 1 << 40
	default:
		return 0, fmt.Errorf("invalid size suffix in %q", value)
	}

	size := number * float64(multiplier)
	if size <= 0 || size >= float64(1<<63) || math.Trunc(size) != size {
		return 0, fmt.Errorf("size out of range %q", value)
	}
	return int64(size), nil
}

func directoryEntryURL(requestPath, name string, isDir bool, rootParam string) string {
	entryPath := path.Join(requestPath, name)
	if isDir {
		entryPath += "/"
	}
	u := &url.URL{Path: entryPath}
	if rootParam != "" {
		u.RawQuery = url.Values{"root": []string{rootParam}}.Encode()
	}
	return u.String()
}

func setCacheHeaders(w http.ResponseWriter, info os.FileInfo, path, version string) {
	w.Header().Set("Cache-Control", "no-cache")
	if info.ModTime().IsZero() {
		return
	}

	modified := info.ModTime().UTC()
	w.Header().Set("Last-Modified", modified.Format(http.TimeFormat))
	pathHash := sha256.Sum256([]byte(path))
	w.Header().Set("ETag", fmt.Sprintf("W/\"%s-%x-%x\"", version, pathHash[:8], modified.UnixNano()))
}

func etagMatches(header, etag string) bool {
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == strings.TrimPrefix(etag, "W/") {
			return true
		}
	}
	return false
}

func validateETag(w http.ResponseWriter, r *http.Request, etag string) bool {
	w.Header().Set("ETag", etag)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	return false
}

func validateCache(w http.ResponseWriter, r *http.Request, info os.FileInfo, version string) bool {
	setCacheHeaders(w, info, r.URL.Path, version)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}

	etag := w.Header().Get("ETag")
	if etag != "" && validateETag(w, r, etag) {
		return true
	}

	// Only use If-Modified-Since when the client does not send an ETag.
	// When both are present, ETag alone decides — If-Modified-Since can
	// incorrectly return 304 for a different resource that has an older
	// modification time (e.g. serving a different directory after restart).
	if r.Header.Get("If-None-Match") == "" {
		if modifiedSince, err := http.ParseTime(r.Header.Get("If-Modified-Since")); err == nil &&
			!info.ModTime().After(modifiedSince.Add(time.Second)) {
			w.WriteHeader(http.StatusNotModified)
			return true
		}
	}
	return false
}

// storedExtensions lists file extensions whose contents are already
// compressed. Re-compressing them with Deflate wastes CPU for little or no
// size reduction, so they are stored verbatim inside the archive.
var storedExtensions = map[string]bool{
	".7z": true, ".aac": true, ".apng": true, ".avif": true, ".br": true,
	".bz2": true, ".docx": true, ".epub": true, ".flac": true, ".gif": true,
	".gz": true, ".jar": true, ".jpeg": true, ".jpg": true, ".lz": true,
	".m4a": true, ".m4v": true, ".mkv": true, ".mov": true, ".mp3": true,
	".mp4": true, ".odp": true, ".ods": true, ".odt": true, ".oga": true,
	".ogg": true, ".ogv": true, ".opus": true, ".pdf": true, ".png": true,
	".pptx": true, ".rar": true, ".tar": true, ".tgz": true, ".webm": true,
	".webp": true, ".xlsx": true, ".xz": true, ".zst": true, ".zip": true,
}

func compressionMethodFor(name string) uint16 {
	if storedExtensions[filepath.Ext(name)] {
		return zip.Store
	}
	return zip.Deflate
}

func serveDirectoryZip(w http.ResponseWriter, r *http.Request, dirPath string) {
	dirName := filepath.Base(dirPath)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.zip"`, dirName))

	zipWriter := zip.NewWriter(w)
	defer func() {
		if err := zipWriter.Close(); err != nil {
			log.Printf("zip close for %s: %v", dirPath, err)
		}
	}()

	walkErr := filepath.Walk(dirPath, func(filePath string, info os.FileInfo, err error) error {
		if err != nil {
			log.Printf("zip skip entry %s: %v", filePath, err)
			return nil // skip inaccessible entries, keep the rest of the archive
		}
		relPath, err := filepath.Rel(dirPath, filePath)
		if err != nil {
			log.Printf("zip skip entry %s: %v", filePath, err)
			return nil
		}
		if relPath == "." {
			return nil
		}
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			log.Printf("zip skip entry %s: %v", filePath, err)
			return nil
		}
		header.Name = filepath.ToSlash(relPath)
		if info.IsDir() {
			header.Name += "/"
		}
		header.Method = compressionMethodFor(relPath)
		writer, err := zipWriter.CreateHeader(header)
		if err != nil {
			// The zip writer itself is broken (typically the client
			// disconnected); every further entry would fail too, so stop.
			return err
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			return nil
		}
		file, err := os.Open(filePath)
		if err != nil {
			log.Printf("zip skip file %s: %v", filePath, err)
			return nil
		}
		defer file.Close()
		if _, err := io.Copy(writer, file); err != nil {
			// Stream is compromised (client gone or read error mid-entry);
			// continuing would only write to a broken writer.
			return err
		}
		return nil
	})
	if walkErr != nil {
		log.Printf("zip walk for %s: %v", dirPath, walkErr)
	}
}

func renderDirectory(w http.ResponseWriter, r *http.Request, root Root, requestPath string, tmpl *template.Template, projectURL, version string, availableRoots []Root, currentRoot int) {
	fullPath := filepath.Join(root.Path, filepath.FromSlash(requestPath))
	entries, err := os.ReadDir(fullPath)
	if err != nil {
		http.Error(w, "unable to read directory", http.StatusInternalServerError)
		return
	}

	rootParam := ""
	if currentRoot > 0 {
		rootParam = strconv.Itoa(currentRoot)
	}

	data := directoryData{
		HasParent:      requestPath != "/",
		ProjectURL:     projectURL,
		Version:        version,
		Breadcrumbs:    preview.Breadcrumbs(requestPath, true, rootParam),
		LocalPath:      filepath.Clean(fullPath),
		AvailableRoots: availableRoots,
		CurrentRoot:    currentRoot,
	}

	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			http.Error(w, "unable to read directory entry", http.StatusInternalServerError)
			return
		}

		size := "-"
		if !entry.IsDir() {
			size = preview.FormatFileSize(info.Size())
		}
		data.Entries = append(data.Entries, directoryEntry{
			Name:         entry.Name(),
			URL:          directoryEntryURL(requestPath, entry.Name(), entry.IsDir(), rootParam),
			Icon:         preview.FileIcon(entry.Name(), entry.IsDir()),
			FileModeBits: info.Mode().String(),
			Size:         size,
			Modified:     info.ModTime().Format("2006-01-02 15:04:05"),
			IsDir:        entry.IsDir(),
			ModTime:      info.ModTime(),
		})
	}

	slices.SortFunc(data.Entries, func(a, b directoryEntry) int {
		if c := b.ModTime.Compare(a.ModTime); c != 0 {
			return c // descending by time
		}
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.Execute(w, data); err != nil {
		log.Printf("failed to render directory %s: %v", r.URL.Path, err)
	}
}

func printServerAddresses(addr net.Addr) {
	host, port, err := net.SplitHostPort(addr.String())
	if err != nil {
		log.Printf("local file server started at %s", addr)
		return
	}

	if host != "" && host != "0.0.0.0" && host != "::" {
		log.Printf("open http://%s", net.JoinHostPort(host, port))
		return
	}

	log.Printf("open http://localhost:%s", port)

	interfaceAddrs, err := net.InterfaceAddrs()
	if err != nil {
		log.Printf("unable to enumerate network interfaces: %v", err)
		return
	}

	seen := make(map[string]struct{})
	for _, interfaceAddr := range interfaceAddrs {
		ipNet, ok := interfaceAddr.(*net.IPNet)
		if !ok {
			continue
		}

		ip := ipNet.IP
		if !ip.IsGlobalUnicast() {
			continue
		}

		host := ip.String()
		if _, ok := seen[host]; ok {
			continue
		}
		seen[host] = struct{}{}
		log.Printf("open http://%s", net.JoinHostPort(host, port))
	}
}

func listenWithFallback(addr string) (net.Listener, error) {
	currentAddr := addr
	for {
		listener, err := net.Listen("tcp", currentAddr)
		if err == nil {
			return listener, nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			return nil, err
		}

		host, port, splitErr := net.SplitHostPort(currentAddr)
		if splitErr != nil {
			return nil, err
		}
		portNumber, parseErr := strconv.Atoi(port)
		if parseErr != nil || portNumber >= 65535 {
			return nil, err
		}
		currentAddr = net.JoinHostPort(host, strconv.Itoa(portNumber+1))
	}
}

func NewHandler(config Config) (http.Handler, error) {
	textTemplate, err := template.ParseFS(config.EmbeddedFiles, "assets/text.html", "assets/preview-common.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse embedded template: %w", err)
	}
	codeTemplate, err := template.ParseFS(config.EmbeddedFiles, "assets/code.html", "assets/preview-common.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse code template: %w", err)
	}
	directoryTemplate, err := template.ParseFS(config.EmbeddedFiles, "assets/directory.html", "assets/preview-common.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse directory template: %w", err)
	}
	imageTemplate, err := template.ParseFS(config.EmbeddedFiles, "assets/image.html", "assets/preview-common.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse image template: %w", err)
	}
	mediaTemplate, err := template.ParseFS(config.EmbeddedFiles, "assets/media.html", "assets/preview-common.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse media template: %w", err)
	}
	jsonTemplate, err := template.ParseFS(config.EmbeddedFiles, "assets/json.html", "assets/preview-common.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse JSON template: %w", err)
	}
	xmlTemplate, err := template.ParseFS(config.EmbeddedFiles, "assets/xml.html", "assets/preview-common.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse XML template: %w", err)
	}
	csvTemplate, err := template.ParseFS(config.EmbeddedFiles, "assets/csv.html", "assets/preview-common.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse CSV template: %w", err)
	}
	pdfTemplate, err := template.ParseFS(config.EmbeddedFiles, "assets/pdf.html", "assets/preview-common.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse PDF template: %w", err)
	}
	archiveTemplate, err := template.ParseFS(config.EmbeddedFiles, "assets/archive.html", "assets/preview-common.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse archive template: %w", err)
	}
	markdownTemplate, err := template.ParseFS(config.EmbeddedFiles, "assets/markdown.html", "assets/preview-common.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse markdown template: %w", err)
	}
	orgTemplate, err := template.ParseFS(config.EmbeddedFiles, "assets/org.html", "assets/preview-common.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse org template: %w", err)
	}
	mobiTemplate, err := template.ParseFS(config.EmbeddedFiles, "assets/mobi.html", "assets/preview-common.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse MOBI template: %w", err)
	}
	epubTemplate, err := template.ParseFS(config.EmbeddedFiles, "assets/epub.html", "assets/preview-common.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse EPUB template: %w", err)
	}

	assetsFS, err := fs.Sub(config.EmbeddedFiles, "assets")
	if err != nil {
		return nil, fmt.Errorf("failed to access embedded subdirectory: %w", err)
	}

	roots, err := resolveRoots(config.Roots)
	if err != nil {
		return nil, err
	}

	assetServer := http.StripPrefix("/__peekd_assets/", http.FileServer(http.FS(assetsFS)))
	mux := http.NewServeMux()
	mux.Handle("/__peekd_assets/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		assetETag := fmt.Sprintf("\"asset-%x-%x\"", config.Version, r.URL.Path)
		if validateETag(w, r, assetETag) {
			return
		}
		assetServer.ServeHTTP(w, r)
	}))

	var availableRoots []Root
	if len(roots) > 1 {
		availableRoots = roots
	}

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		targetIndex := 0
		if rootStr := r.URL.Query().Get("root"); rootStr != "" {
			if idx, err := strconv.Atoi(rootStr); err == nil && idx >= 0 && idx < len(roots) {
				targetIndex = idx
			}
		}
		targetRoot := roots[targetIndex]

		cleanedPath := filepath.Clean(r.URL.Path)
		fullPath := filepath.Join(targetRoot.Path, filepath.FromSlash(cleanedPath))

		// Security: prevent path traversal outside the target root directory
		rel, relErr := filepath.Rel(targetRoot.Path, fullPath)
		if relErr != nil || strings.HasPrefix(rel, "..") {
			http.NotFound(w, r)
			return
		}

		info, err := os.Stat(fullPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				http.NotFound(w, r)
			} else {
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
			return
		}

		if info.IsDir() {
			if r.URL.Query().Get("download") == "zip" {
				serveDirectoryZip(w, r, fullPath)
				return
			}
			if config.ServeIndex {
				indexPath := filepath.Join(fullPath, "index.html")
				if indexInfo, indexErr := os.Stat(indexPath); indexErr == nil && !indexInfo.IsDir() {
					if !strings.HasSuffix(r.URL.Path, "/") {
						target := r.URL.Path + "/"
						if r.URL.RawQuery != "" {
							target += "?" + r.URL.RawQuery
						}
						http.Redirect(w, r, target, http.StatusFound)
						return
					}
					if validateCache(w, r, indexInfo, config.Version) {
						return
					}
					serveRawFile(w, r, indexPath, indexInfo)
					return
				}
			}
			if validateCache(w, r, info, config.Version) {
				return
			}
			renderDirectory(w, r, targetRoot, cleanedPath, directoryTemplate, config.ProjectURL, config.Version, availableRoots, targetIndex)
			return
		}

		if validateCache(w, r, info, config.Version) {
			return
		}

		previewConfig := preview.Config{
			ProjectURL:  config.ProjectURL,
			Version:     config.Version,
			CurrentRoot: targetIndex,
		}

		if r.URL.Query().Get("raw") == "1" || !isDocumentRequest(r) {
			serveRawFile(w, r, fullPath, info)
			return
		}

		previewKind := preview.PreviewTypeByExtension(fullPath)
		if previewKind == preview.PreviewTypeNone {
			contentType, detectErr := detectContentType(fullPath)
			if detectErr != nil {
				http.Error(w, "unable to inspect file", http.StatusInternalServerError)
				return
			}
			previewKind = preview.PreviewTypeByContent(contentType)
		}

		if previewKind == preview.PreviewTypeHTML {
			serveRawFile(w, r, fullPath, info)
			return
		}

		prepared, preparedPreviewType, prepareErr := preview.PrepareTextPreview(previewKind, fullPath, info.Size(), config.MaxTextPreviewSize)
		if prepareErr != nil {
			http.Error(w, "unable to read file", http.StatusInternalServerError)
			return
		}
		if preparedPreviewType == preview.PreviewTypeNone {
			serveRawFile(w, r, fullPath, info)
			return
		}
		previewKind = preparedPreviewType

		switch previewKind {
		case preview.PreviewTypeImage:
			if err := preview.RenderImagePreview(w, imageTemplate, r.URL.Path, fullPath, info, previewConfig); err != nil {
				log.Printf("failed to render image preview %s: %v", r.URL.Path, err)
			}

		case preview.PreviewTypeAudio, preview.PreviewTypeVideo:
			if err := preview.RenderMediaPreview(w, mediaTemplate, r.URL.Path, fullPath, info, previewConfig, previewKind); err != nil {
				log.Printf("failed to render media preview %s: %v", r.URL.Path, err)
			}

		case preview.PreviewTypePDF:
			if err := preview.RenderPDFPreview(w, pdfTemplate, r.URL.Path, fullPath, info, previewConfig); err != nil {
				log.Printf("failed to render PDF preview %s: %v", r.URL.Path, err)
			}

		case preview.PreviewTypeZIP, preview.PreviewTypeTAR, preview.PreviewTypeTARGZ:
			if err := preview.RenderArchivePreview(w, archiveTemplate, r.URL.Path, fullPath, info, previewConfig); err != nil {
				serveRawFile(w, r, fullPath, info)
			}

		case preview.PreviewTypeJSON:
			if err := preview.RenderJSONPreview(w, jsonTemplate, r.URL.Path, fullPath, info, previewConfig, prepared.Formatted); err != nil {
				log.Printf("failed to render JSON preview %s: %v", r.URL.Path, err)
			}

		case preview.PreviewTypeXML:
			if err := preview.RenderXMLPreview(w, xmlTemplate, r.URL.Path, fullPath, info, previewConfig, prepared.Formatted); err != nil {
				log.Printf("failed to render XML preview %s: %v", r.URL.Path, err)
			}

		case preview.PreviewTypeMarkdown:
			if err := preview.RenderMarkdownPreview(w, markdownTemplate, r.URL.Path, fullPath, info, previewConfig, prepared.Formatted); err != nil {
				log.Printf("failed to render markdown preview %s: %v", r.URL.Path, err)
			}

		case preview.PreviewTypeOrg:
			if err := preview.RenderOrgPreview(w, orgTemplate, r.URL.Path, fullPath, info, previewConfig, prepared.Formatted); err != nil {
				log.Printf("failed to render org preview %s: %v", r.URL.Path, err)
			}

		case preview.PreviewTypeText:
			if err := preview.RenderTextPreview(w, textTemplate, r.URL.Path, fullPath, info, previewConfig, prepared.Formatted); err != nil {
				log.Printf("failed to render text preview %s: %v", r.URL.Path, err)
			}
		case preview.PreviewTypeCode:
			if err := preview.RenderTextPreview(w, codeTemplate, r.URL.Path, fullPath, info, previewConfig, prepared.Formatted); err != nil {
				log.Printf("failed to render text preview %s: %v", r.URL.Path, err)
			}

		case preview.PreviewTypeCSV, preview.PreviewTypeTSV:
			if err := preview.RenderCSVPreview(w, csvTemplate, r.URL.Path, fullPath, info, previewConfig, prepared.Rows); err != nil {
				log.Printf("failed to render delimited preview %s: %v", r.URL.Path, err)
			}

		case preview.PreviewTypeMOBI:
			if err := preview.RenderMOBIPreview(w, mobiTemplate, r.URL.Path, fullPath, info, previewConfig); err != nil {
				log.Printf("failed to render MOBI preview %s: %v", r.URL.Path, err)
			}

		case preview.PreviewTypeEPUB:
			if err := preview.RenderEPUBPreview(w, epubTemplate, r.URL.Path, fullPath, info, previewConfig); err != nil {
				log.Printf("failed to render EPUB preview %s: %v", r.URL.Path, err)
			}

		default:
			serveRawFile(w, r, fullPath, info)
		}
	})

	authMiddleware, err := middleware.NewBasicAuth(config.AuthUsername, config.AuthPassword)
	if err != nil {
		return nil, err
	}
	// Requests pass through access logging, then Basic Auth, then the mux.
	// Responses return in reverse order, so access logging records the result last.
	return middleware.WithAccessLog(authMiddleware(mux)), nil
}

func Run(config Config) error {
	roots, err := resolveRoots(config.Roots)
	if err != nil {
		return err
	}

	handler, err := NewHandler(config)
	if err != nil {
		return err
	}

	listener, err := listenWithFallback(config.Addr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", config.Addr, err)
	}
	defer listener.Close()

	log.Printf("peekd %s (index=%t, max-preview-size=%s)", config.Version, config.ServeIndex, preview.FormatFileSize(config.MaxTextPreviewSize))
	if len(roots) == 1 {
		log.Printf("serving %s", roots[0].Path)
	} else {
		log.Printf("serving %d roots:", len(roots))
		for _, r := range roots {
			def := ""
			if r.IsDefault {
				def = " [default]"
			}
			log.Printf("  [%d] %s: %s%s", r.Index, r.Name, r.Path, def)
		}
	}
	printServerAddresses(listener.Addr())
	return http.Serve(listener, handler)
}
