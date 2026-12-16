package hostkit

import (
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

// StaticFSConfig configures EmbedStaticFS startup indexing and request filtering.
type StaticFSConfig struct {
	// SkipPaths are exact URL paths that bypass static serving.
	// When nil, defaults to []string{"/", "/index.html"}.
	// Pass an explicit empty slice []string{} to disable default skips.
	SkipPaths []string
	// SkipPrefixes are URL path prefixes that bypass static serving on segment
	// boundaries (e.g. "/api", "/auth", "/billing").
	SkipPrefixes []string
	// SkipFunc is an optional predicate; when it returns true the request falls through.
	SkipFunc func(urlPath string) bool
	// CacheControl computes the Cache-Control header value once per file at startup.
	// Receives the clean path with a leading slash (e.g. "/assets/app.js").
	CacheControl func(cleanPath string) string
	// ContentTypes overrides or extends default extension-to-Content-Type mappings.
	// Keys should include a leading dot (e.g. ".webmanifest").
	ContentTypes map[string]string
}

type staticEntry struct {
	contentType  string
	cacheControl string
	hasBr        bool
	hasGz        bool

	brPath string
	gzPath string

	size   int64
	brSize int64
	gzSize int64

	// Precomputed cap-1 header slices for zero-alloc header writes.
	contentTypeVal   []string
	cacheControlVal  []string
	contentLengthVal []string
	brLengthVal      []string
	gzLengthVal      []string
}

// StaticFS indexes an immutable fs.FS (such as embed.FS) once at startup and
// serves files with precompressed .br/.gz negotiation and zero per-request fs.Stat.
type StaticFS struct {
	fsys         fs.FS
	entries      map[string]staticEntry
	skipPaths    map[string]struct{}
	skipPrefixes []string
	skipFunc     func(string) bool
}

var (
	hdrVaryAcceptEncoding = cap1("Accept-Encoding")
	hdrContentEncodingBr  = cap1("br")
	hdrContentEncodingGz  = cap1("gzip")

	staticCopyBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 32*1024)
			return &b
		},
	}

	// defaultStaticContentTypes pins deterministic Content-Type values for
	// common web asset extensions so responses do not depend on /etc/mime.types.
	defaultStaticContentTypes = map[string]string{
		".js":          "text/javascript; charset=utf-8",
		".mjs":         "text/javascript; charset=utf-8",
		".css":         "text/css; charset=utf-8",
		".svg":         "image/svg+xml",
		".json":        "application/json",
		".webmanifest": "application/manifest+json",
		".html":        "text/html; charset=utf-8",
		".htm":         "text/html; charset=utf-8",
		".xml":         "application/xml; charset=utf-8",
		".txt":         "text/plain; charset=utf-8",
		".wasm":        "application/wasm",
		".png":         "image/png",
		".jpg":         "image/jpeg",
		".jpeg":        "image/jpeg",
		".gif":         "image/gif",
		".webp":        "image/webp",
		".avif":        "image/avif",
		".ico":         "image/x-icon",
		".woff":        "font/woff",
		".woff2":       "font/woff2",
	}
)

// EmbedStaticFS walks fsys once at startup and builds an immutable index of
// servable files, their Content-Type, Cache-Control, byte sizes, and
// precompressed .br/.gz sibling availability.
//
// Precompressed siblings (.br/.gz) that pair with an uncompressed file are not
// directly servable as standalone URLs; standalone .br/.gz files without an
// uncompressed sibling remain directly servable.
func EmbedStaticFS(fsys fs.FS, cfg StaticFSConfig) (*StaticFS, error) {
	if fsys == nil {
		return nil, errors.New("hostkit: EmbedStaticFS requires a non-nil fs.FS")
	}

	rawFiles := make(map[string]int64)
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || p == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		rawFiles[p] = info.Size()
		return nil
	})
	if err != nil {
		return nil, err
	}

	customCT := make(map[string]string, len(cfg.ContentTypes))
	for ext, ct := range cfg.ContentTypes {
		ext = strings.ToLower(strings.TrimSpace(ext))
		if ext != "" && ct != "" {
			if !strings.HasPrefix(ext, ".") {
				ext = "." + ext
			}
			customCT[ext] = ct
		}
	}

	entries := make(map[string]staticEntry, len(rawFiles))
	for p, size := range rawFiles {
		// Hide .br/.gz siblings whose uncompressed file exists.
		if strings.HasSuffix(p, ".br") {
			if _, ok := rawFiles[p[:len(p)-3]]; ok {
				continue
			}
		} else if strings.HasSuffix(p, ".gz") {
			if _, ok := rawFiles[p[:len(p)-3]]; ok {
				continue
			}
		}

		ct := resolveStaticContentType(p, customCT)
		cc := ""
		if cfg.CacheControl != nil {
			cc = strings.TrimSpace(cfg.CacheControl("/" + p))
		}
		brSize, hasBr := rawFiles[p+".br"]
		gzSize, hasGz := rawFiles[p+".gz"]

		entry := staticEntry{
			contentType:      ct,
			cacheControl:     cc,
			hasBr:            hasBr,
			hasGz:            hasGz,
			size:             size,
			brSize:           brSize,
			gzSize:           gzSize,
			contentTypeVal:   cap1(ct),
			contentLengthVal: cap1(strconv.FormatInt(size, 10)),
		}
		if cc != "" {
			entry.cacheControlVal = cap1(cc)
		}
		if hasBr {
			entry.brPath = p + ".br"
			entry.brLengthVal = cap1(strconv.FormatInt(brSize, 10))
		}
		if hasGz {
			entry.gzPath = p + ".gz"
			entry.gzLengthVal = cap1(strconv.FormatInt(gzSize, 10))
		}
		entries[p] = entry
	}

	skipList := cfg.SkipPaths
	if skipList == nil {
		skipList = []string{"/", "/index.html"}
	}
	skipPaths := make(map[string]struct{}, len(skipList))
	for _, p := range skipList {
		if p != "" {
			skipPaths[p] = struct{}{}
		}
	}

	return &StaticFS{
		fsys:         fsys,
		entries:      entries,
		skipPaths:    skipPaths,
		skipPrefixes: normalizePathPrefixes(cfg.SkipPrefixes),
		skipFunc:     cfg.SkipFunc,
	}, nil
}

func resolveStaticContentType(fPath string, custom map[string]string) string {
	ext := strings.ToLower(path.Ext(fPath))
	if ext != "" {
		if ct, ok := custom[ext]; ok {
			return ct
		}
		if ct, ok := defaultStaticContentTypes[ext]; ok {
			return ct
		}
		if ct := mime.TypeByExtension(ext); ct != "" {
			return ct
		}
	}
	return "application/octet-stream"
}

// Len returns the number of servable static entries indexed at startup.
func (s *StaticFS) Len() int {
	if s == nil {
		return 0
	}
	return len(s.entries)
}

// Has reports whether urlPath maps to an indexed static file (excluding
// skipped paths and hidden .br/.gz siblings). Zero allocations on clean paths.
func (s *StaticFS) Has(urlPath string) bool {
	_, _, ok := s.lookup(urlPath)
	return ok
}

// Serve attempts to serve the static file matching r.URL.Path for GET/HEAD
// requests. It returns true if the response was written, or false if the
// request should fall through to the next handler. Zero per-request fs.Stat.
func (s *StaticFS) Serve(w http.ResponseWriter, r *http.Request) bool {
	if s == nil || r == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}

	relPath, entry, ok := s.lookup(r.URL.Path)
	if !ok {
		return false
	}

	h := w.Header()
	if entry.cacheControlVal != nil {
		h["Cache-Control"] = entry.cacheControlVal
	}

	servePath := relPath
	lengthVal := entry.contentLengthVal
	if entry.hasBr || entry.hasGz {
		h["Vary"] = hdrVaryAcceptEncoding
		if vals := r.Header["Accept-Encoding"]; len(vals) > 0 {
			switch negotiateEncodingHeaders(vals, entry.hasBr, entry.hasGz) {
			case "br":
				servePath = entry.brPath
				lengthVal = entry.brLengthVal
				h["Content-Encoding"] = hdrContentEncodingBr
			case "gzip":
				servePath = entry.gzPath
				lengthVal = entry.gzLengthVal
				h["Content-Encoding"] = hdrContentEncodingGz
			}
		}
	}

	h["Content-Type"] = entry.contentTypeVal
	h["Content-Length"] = lengthVal

	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return true
	}

	f, err := s.fsys.Open(servePath)
	if err != nil {
		// Fall back to identity if precompressed read fails unexpectedly.
		if servePath != relPath {
			delete(h, "Content-Encoding")
			h["Content-Length"] = entry.contentLengthVal
			f, err = s.fsys.Open(relPath)
		}
		if err != nil {
			return false
		}
	}
	defer func() { _ = f.Close() }()

	w.WriteHeader(http.StatusOK)
	bufPtr := staticCopyBufPool.Get().(*[]byte)
	_, _ = io.CopyBuffer(w, f, *bufPtr)
	staticCopyBufPool.Put(bufPtr)
	return true
}

// Middleware returns standard net/http middleware serving indexed static files
// and delegating misses to next.
func (s *StaticFS) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if s.Serve(w, r) {
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// GinMiddleware returns Gin middleware serving indexed static files and
// calling c.Abort() on hits or c.Next() on misses.
func (s *StaticFS) GinMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.Serve(c.Writer, c.Request) {
			c.Abort()
			return
		}
		c.Next()
	}
}

func (s *StaticFS) lookup(urlPath string) (string, staticEntry, bool) {
	if s == nil || len(s.entries) == 0 || urlPath == "" {
		return "", staticEntry{}, false
	}
	if _, skip := s.skipPaths[urlPath]; skip {
		return "", staticEntry{}, false
	}
	for _, prefix := range s.skipPrefixes {
		if matchSegmentPrefix(urlPath, prefix) {
			return "", staticEntry{}, false
		}
	}
	if s.skipFunc != nil && s.skipFunc(urlPath) {
		return "", staticEntry{}, false
	}

	rel := cleanRelPathFast(urlPath)
	if rel == "" {
		return "", staticEntry{}, false
	}
	entry, ok := s.entries[rel]
	return rel, entry, ok
}

// cleanRelPathFast converts a URL path to a clean fs.FS relative path with
// zero allocations for already-clean paths (the 99.9% case).
func cleanRelPathFast(urlPath string) string {
	if needsPathClean(urlPath) {
		cleaned := path.Clean("/" + urlPath)
		if cleaned == "/" {
			return ""
		}
		return cleaned[1:]
	}
	if urlPath[0] == '/' {
		return urlPath[1:]
	}
	return urlPath
}

func needsPathClean(p string) bool {
	if p == "" || p == "/" {
		return true
	}
	// Check for trailing slash, "//", "/.", or ".." segments.
	if p[len(p)-1] == '/' {
		return true
	}
	for i := 0; i < len(p); i++ {
		if p[i] == '/' && i+1 < len(p) {
			next := p[i+1]
			if next == '/' || next == '.' {
				return true
			}
		}
	}
	return p[0] == '.'
}

// negotiateEncodingHeaders parses one or more Accept-Encoding header values in
// a single zero-allocation pass and returns "br", "gzip", or "" (identity).
// Handles q-values, explicit q=0 rejections overriding "*", and prefers "br"
// over "gzip" on equal q-values.
func negotiateEncodingHeaders(headers []string, hasBr, hasGz bool) string {
	brQ := -1.0
	gzQ := -1.0
	wildQ := -1.0

	for _, header := range headers {
		rest := header
		for len(rest) > 0 {
			var part string
			if comma := strings.IndexByte(rest, ','); comma >= 0 {
				part = rest[:comma]
				rest = rest[comma+1:]
			} else {
				part = rest
				rest = ""
			}

			part = trimASCII(part)
			if part == "" {
				continue
			}

			coding := part
			q := 1.0
			if semi := strings.IndexByte(part, ';'); semi >= 0 {
				coding = trimASCII(part[:semi])
				q = parseQParam(part[semi+1:])
			}

			switch {
			case len(coding) == 2 && (coding[0] == 'b' || coding[0] == 'B') && (coding[1] == 'r' || coding[1] == 'R'):
				brQ = q
			case len(coding) == 4 && strings.EqualFold(coding, "gzip"):
				gzQ = q
			case coding == "*":
				wildQ = q
			}
		}
	}

	effBr := brQ
	if effBr < 0 {
		effBr = wildQ
	}
	effGz := gzQ
	if effGz < 0 {
		effGz = wildQ
	}

	if !hasBr {
		effBr = 0
	}
	if !hasGz {
		effGz = 0
	}

	if effBr > 0 && effBr >= effGz {
		return "br"
	}
	if effGz > 0 {
		return "gzip"
	}
	return ""
}
