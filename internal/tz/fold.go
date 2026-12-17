package tz

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// Case-insensitive tzdata names (N-151).
//
// Postgres finds a tzdata file whatever the case of its name: pg_tzset
// resolves 'america/new_york' to America/New_York with
// scan_directory_ci, which matches each path component against the
// directory's entries ignoring case. Go's time.LoadLocation opens the
// name as written, so the result depended on the file system: refused
// on Linux, accepted on macOS's case-insensitive APFS.
//
// foldZone is the fallback Load takes when LoadLocation misses. It
// searches the sources Go reads, in Go's order, for the name ignoring
// case, and returns the canonical spelling with the file's bytes, which
// Load turns into a Location itself: the file found is the one used,
// whichever source it came from.
//
//	source                          how it is searched
//	------------------------------  ---------------------------------------
//	$ZONEINFO (a directory or zip)  as the platform directories / the zip
//	/usr/share/zoneinfo/ and the    one path component at a time, each
//	other platform directories      matched against its directory's
//	                                entries (an exact match first), as
//	                                scan_directory_ci does
//	$GOROOT/lib/time/zoneinfo.zip   its member names, lower-cased once
//
// Go's last resort, the copy embedded by importing time/tzdata, has no
// listing to search; a program that relies on it alone (no system tzdata
// and no GOROOT) still needs the exact spelling.
//
// Directory listings and the zip's names are cached for the process:
// tzdata is installed, not edited, and a name that misses is retried on
// every use (Lookup caches only successes), so the fallback must not
// re-read directories each time.

// zoneSources lists where to look, in Go's order. A variable so tests
// can point it at their own files.
var zoneSources = func() []string {
	var srcs []string
	if z := os.Getenv("ZONEINFO"); z != "" {
		srcs = append(srcs, z)
	}
	if runtime.GOOS != "windows" {
		// time/zoneinfo_unix.go's platformZoneSources.
		srcs = append(srcs, "/usr/share/zoneinfo/", "/usr/share/lib/zoneinfo/",
			"/usr/lib/locale/TZ/", "/etc/zoneinfo/")
	}
	//lint:ignore SA1019 GOROOT is where Go's own zoneinfo.zip lives, as time uses it
	if root := runtime.GOROOT(); root != "" {
		srcs = append(srcs, filepath.Join(root, "lib", "time", "zoneinfo.zip"))
	}
	return srcs
}

// foldZone finds name in the tzdata sources ignoring case. ok is false
// when no source has it, or the name could escape a source (an absolute
// path, a ".." component, a backslash), which Go and Postgres refuse
// too.
func foldZone(name string) (canonical string, data []byte, ok bool) {
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsRune(name, '\\') {
		return "", nil, false
	}
	parts := strings.Split(name, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", nil, false
		}
	}
	for _, src := range zoneSources() {
		if strings.HasSuffix(src, ".zip") {
			if c, b, ok := foldInZip(src, name); ok {
				return c, b, true
			}
			continue
		}
		if c, b, ok := foldInDir(src, parts); ok {
			return c, b, true
		}
	}
	return "", nil, false
}

// foldInDir resolves parts under dir one component at a time.
func foldInDir(dir string, parts []string) (string, []byte, bool) {
	path := dir
	canon := make([]string, 0, len(parts))
	for _, want := range parts {
		got, ok := matchEntry(path, want)
		if !ok {
			return "", nil, false
		}
		canon = append(canon, got)
		path = filepath.Join(path, got)
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return "", nil, false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", nil, false
	}
	return strings.Join(canon, "/"), b, true
}

// dirCache holds each directory's entry names, read once.
var dirCache sync.Map // string -> []string

// matchEntry is the entry of dir named want ignoring case: an exact
// match when there is one (a case-sensitive file system may hold two
// spellings), else the first whose name folds to the same.
func matchEntry(dir, want string) (string, bool) {
	v, ok := dirCache.Load(dir)
	if !ok {
		ents, err := os.ReadDir(dir)
		if err != nil {
			return "", false // a missing source; not cached, it may appear
		}
		names := make([]string, len(ents))
		for i, e := range ents {
			names[i] = e.Name()
		}
		v, _ = dirCache.LoadOrStore(dir, names)
	}
	names := v.([]string)
	for _, n := range names {
		if n == want {
			return n, true
		}
	}
	for _, n := range names {
		if strings.EqualFold(n, want) {
			return n, true
		}
	}
	return "", false
}

// zipIndex is a zip source's member names by lower case. (An exact
// spelling never reaches it: LoadLocation finds that in the zip first.)
type zipIndex struct {
	names map[string]string // lower case -> as stored
}

var zipCache sync.Map // zip path -> *zipIndex (nil when unreadable)

// foldInZip finds name among a zip source's members ignoring case and
// reads it.
func foldInZip(path, name string) (string, []byte, bool) {
	v, ok := zipCache.Load(path)
	if !ok {
		var idx *zipIndex
		if zr, err := zip.OpenReader(path); err == nil {
			idx = &zipIndex{names: make(map[string]string, len(zr.File))}
			for _, f := range zr.File {
				idx.names[strings.ToLower(f.Name)] = f.Name
			}
			zr.Close()
		}
		v, _ = zipCache.LoadOrStore(path, idx)
	}
	idx := v.(*zipIndex)
	if idx == nil {
		return "", nil, false
	}
	canon, ok := idx.names[strings.ToLower(name)]
	if !ok {
		return "", nil, false
	}
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", nil, false
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name != canon {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return "", nil, false
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err != nil {
			return "", nil, false
		}
		return canon, b, true
	}
	return "", nil, false
}
