package tz

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// goZone reads a zone's TZif bytes from Go's own zoneinfo.zip, which
// every Go installation carries.
func goZone(t *testing.T, name string) []byte {
	t.Helper()
	//lint:ignore SA1019 the test reads the same zip the time package does
	zr, err := zip.OpenReader(filepath.Join(runtime.GOROOT(), "lib", "time", "zoneinfo.zip"))
	if err != nil {
		t.Skip("no GOROOT zoneinfo.zip:", err)
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name == name {
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()
			b, err := io.ReadAll(rc)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
	}
	t.Fatalf("%s not in zoneinfo.zip", name)
	return nil
}

// TestN151FoldedZoneNames: a tzdata name in another case resolves to the
// file's own spelling, from a directory source one component at a time
// and from a zip source, as Postgres's scan_directory_ci finds it. The
// sources are the test's own, so the case-sensitive (Linux) path runs on
// every platform: names Go's LoadLocation cannot open go through it.
func TestN151FoldedZoneNames(t *testing.T) {
	ny := goZone(t, "America/New_York")
	paris := goZone(t, "Europe/Paris")

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "Testland", "North_Pole"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Testland", "North_Pole", "Igloo_N151"), ny, 0o644); err != nil {
		t.Fatal(err)
	}
	zpath := filepath.Join(t.TempDir(), "tz.zip")
	zf, err := os.Create(zpath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	w, err := zw.Create("Zipland/Atoll_N151")
	if err != nil {
		t.Fatal(err)
	}
	w.Write(paris)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zf.Close()

	prev := zoneSources
	zoneSources = func() []string { return []string{filepath.Join(dir, "missing"), dir, zpath} }
	defer func() { zoneSources = prev }()

	for _, c := range []struct{ in, want string }{
		{"testland/north_pole/igloo_n151", "Testland/North_Pole/Igloo_N151"},
		{"TESTLAND/North_pole/IGLOO_N151", "Testland/North_Pole/Igloo_N151"},
		{"zipland/atoll_n151", "Zipland/Atoll_N151"},
	} {
		got, _, ok := foldZone(c.in)
		if !ok || got != c.want {
			t.Errorf("foldZone(%q) = %q, %v; want %q", c.in, got, ok, c.want)
		}
	}
	for _, bad := range []string{"", "testland", "testland/north_pole", "testland/north_pole/igloo",
		"../testland/north_pole/igloo_n151", "/testland/north_pole/igloo_n151",
		"testland//north_pole/igloo_n151", `testland\north_pole\igloo_n151`, "testland/./north_pole/igloo_n151"} {
		if got, _, ok := foldZone(bad); ok {
			t.Errorf("foldZone(%q) = %q, want a miss", bad, got)
		}
	}

	// Load falls back to it: the zones carry their files' rules.
	summer := time.Date(2024, 7, 1, 12, 0, 0, 0, time.UTC).Unix()
	for _, c := range []struct {
		name string
		off  int
	}{
		{"testland/north_pole/igloo_n151", -4 * 3600},
		{"ZIPLAND/ATOLL_N151", 2 * 3600},
		{":testland/north_pole/igloo_n151", -4 * 3600}, // ':' names a file only
	} {
		z, err := Load(c.name)
		if err != nil {
			t.Fatalf("Load(%q): %v", c.name, err)
		}
		if got := z.OffsetAt(summer); got != c.off {
			t.Errorf("Load(%q).OffsetAt = %d, want %d", c.name, got, c.off)
		}
	}
	// A name no source has is refused. (Without the ':' it would parse
	// as a POSIX string, "testland" an abbreviation and the rest an
	// offset, as it does in Postgres.)
	if _, err := Load(":testland/no_such_n151"); err == nil {
		t.Error("a name no source has still loads")
	}
}

// TestN151RealSources: with the real sources, a lower-case name resolves
// wherever Go's own tzdata is (on any file system).
func TestN151RealSources(t *testing.T) {
	got, _, ok := foldZone("america/new_york")
	if !ok {
		t.Skip("no tzdata source on this machine")
	}
	if got != "America/New_York" {
		t.Errorf("foldZone = %q", got)
	}
}
