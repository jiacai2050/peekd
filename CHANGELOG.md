# Changelog

## v1.3.1 (2026-12-27)

### Added

- **EPUB preview**: Preview `.epub` ebook metadata in both the HTTP server and the browser WASM previewer.
- **Browser WASM previewer**: Preview local files, directories, and remote URLs directly in the browser without installing the binary, with persistent recent history.

### Changed

- **Direct HTML serving**: `.html` and `.htm` files now open directly as native pages instead of inside a sandboxed `iframe`, so scripts, styles, and relative assets work as expected.
- **Faster ZIP downloads**: Already-compressed files (media, PDFs, archives, ebooks) are stored without re-compression.

## v1.3.0 (2026-10-06)

### Added

- **Multi-root serving**: Serve multiple directories at once and switch between them from the header or via `?root=<index>`.
- **Org mode preview**: Render `.org` files as formatted HTML.

## v1.2.1 (2026-09-23)

### Fixed

- Avoid stale browser caches across restarts and upgrades by including the path hash and build version in `ETag`.

## v1.2.0 (2026-09-22)

### Breaking Changes

- Removed the `-root` flag; pass the directory as a positional argument instead (e.g. `peekd ~/Downloads`).

### Added

- **Directory ZIP download**: Download any folder as a `.zip` archive via the **↓ ZIP** button or `?download=zip`.
- **More file previews**: Code syntax highlighting, MOBI metadata, formatted XML, CSV/TSV tables, HTML preview, and Mermaid diagrams in Markdown.
- **Directory UX**: Instant client-side file filtering, breadcrumb navigation, and a **Copy local path** button.
- **Basic Auth & HTTP caching**: Optional HTTP Basic Authentication (`PEEKD_AUTH_USER` / `PEEKD_AUTH_PASSWORD`) and `ETag` caching.

## v1.1.0 (2026-09-14)

### Added

- **Rich previews**: Markdown, PDF, JSON, ZIP, TAR, and TAR.GZ previews.
- **Automatic port fallback & size limit**: Automatically picks the next available port when occupied, and adds `-max-preview-size`.
- **Smart raw vs. preview**: Automatically serves raw files for subresources (like images inside Markdown) and supports `?raw=1`.

### Fixed

- Fixed top-level document previews on LAN browsers that omit `Sec-Fetch-Dest`.

## v1.0.0 (2026-09-13)

### Added

- Initial release of `peekd`, a single-binary web file server for browsing and previewing local files.
