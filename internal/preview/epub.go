package preview

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
)

type epubMetadata struct {
	Title          string
	Author         string
	Publisher      string
	Identifier     string
	PublishingDate string
	Language       string
	Description    string
	Subject        string
}

type epubPreviewData struct {
	PreviewCommon
	epubMetadata
}

type containerXML struct {
	XMLName   xml.Name         `xml:"container"`
	Rootfiles []rootfileRecord `xml:"rootfiles>rootfile"`
}

type rootfileRecord struct {
	FullPath  string `xml:"full-path,attr"`
	MediaType string `xml:"media-type,attr"`
}

type opfPackage struct {
	XMLName  xml.Name    `xml:"package"`
	Metadata opfMetadata `xml:"metadata"`
}

type opfMetadata struct {
	Titles       []string `xml:"title"`
	Creators     []string `xml:"creator"`
	Publishers   []string `xml:"publisher"`
	Dates        []string `xml:"date"`
	Descriptions []string `xml:"description"`
	Languages    []string `xml:"language"`
	Subjects     []string `xml:"subject"`
	Identifiers  []string `xml:"identifier"`
}

func cleanZipPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if unescaped, err := url.PathUnescape(p); err == nil {
		p = unescaped
	}
	p = path.Clean("/" + p)
	return strings.TrimPrefix(p, "/")
}

func parseEPUBReader(r *zip.Reader) (epubMetadata, error) {
	// 1. Find META-INF/container.xml
	var containerFile *zip.File
	for _, f := range r.File {
		if strings.EqualFold(cleanZipPath(f.Name), "META-INF/container.xml") {
			containerFile = f
			break
		}
	}
	if containerFile == nil {
		return epubMetadata{}, fmt.Errorf("META-INF/container.xml not found")
	}

	rc, err := containerFile.Open()
	if err != nil {
		return epubMetadata{}, fmt.Errorf("open container.xml: %w", err)
	}
	defer rc.Close()

	var container containerXML
	if err := xml.NewDecoder(rc).Decode(&container); err != nil {
		return epubMetadata{}, fmt.Errorf("decode container.xml: %w", err)
	}

	opfPath := ""
	for _, rf := range container.Rootfiles {
		cleanRF := cleanZipPath(rf.FullPath)
		if rf.MediaType == "application/oebps-package+xml" || strings.HasSuffix(strings.ToLower(cleanRF), ".opf") {
			opfPath = cleanRF
			break
		}
	}
	if opfPath == "" && len(container.Rootfiles) > 0 {
		opfPath = cleanZipPath(container.Rootfiles[0].FullPath)
	}
	if opfPath == "" {
		return epubMetadata{}, fmt.Errorf("OPF rootfile not found in container.xml")
	}

	// 2. Find and read the OPF file
	var opfFile *zip.File
	for _, f := range r.File {
		if strings.EqualFold(cleanZipPath(f.Name), opfPath) {
			opfFile = f
			break
		}
	}
	if opfFile == nil {
		return epubMetadata{}, fmt.Errorf("OPF file %q not found", opfPath)
	}

	opfRC, err := opfFile.Open()
	if err != nil {
		return epubMetadata{}, fmt.Errorf("open OPF: %w", err)
	}
	defer opfRC.Close()

	var pkg opfPackage
	if err := xml.NewDecoder(opfRC).Decode(&pkg); err != nil {
		return epubMetadata{}, fmt.Errorf("decode OPF: %w", err)
	}

	meta := epubMetadata{
		Title:          firstNonEmpty(pkg.Metadata.Titles),
		Author:         joinNonEmpty(pkg.Metadata.Creators, ", "),
		Publisher:      firstNonEmpty(pkg.Metadata.Publishers),
		Identifier:     firstNonEmpty(pkg.Metadata.Identifiers),
		PublishingDate: firstNonEmpty(pkg.Metadata.Dates),
		Language:       firstNonEmpty(pkg.Metadata.Languages),
		Description:    firstNonEmpty(pkg.Metadata.Descriptions),
		Subject:        joinNonEmpty(pkg.Metadata.Subjects, ", "),
	}

	return meta, nil
}

func parseEPUB(filePath string) (epubMetadata, error) {
	r, err := zip.OpenReader(filePath)
	if err != nil {
		return epubMetadata{}, err
	}
	defer r.Close()

	return parseEPUBReader(&r.Reader)
}

// ParseEPUBBytes parses EPUB metadata from raw bytes.
func ParseEPUBBytes(content []byte) (epubMetadata, error) {
	r, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
	if err != nil {
		return epubMetadata{}, err
	}
	return parseEPUBReader(r)
}

func firstNonEmpty(items []string) string {
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func joinNonEmpty(items []string, sep string) string {
	var filtered []string
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed != "" {
			filtered = append(filtered, trimmed)
		}
	}
	return strings.Join(filtered, sep)
}

// RenderEPUBPreview renders the HTML preview for an EPUB file.
func RenderEPUBPreview(w http.ResponseWriter, tmpl *template.Template, requestPath, filePath string, info os.FileInfo, config Config) error {
	meta, _ := parseEPUB(filePath) // ignore errors; show whatever we get
	data := epubPreviewData{
		PreviewCommon: newPreviewCommon(requestPath, filePath, info, config, ""),
		epubMetadata:  meta,
	}
	return executeTemplate(w, tmpl, data)
}
