package main

// np35_test.go: NP-35 (neon-relia-perf Phase 4) regression tests for
// bytdbd: an empty auth file on reload, and the replication health
// rules that read ConsecutiveErrors and LastProgressTime.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rohanthewiz/bytdb"
	"github.com/rohanthewiz/bytdb/pgwire"
	"github.com/rohanthewiz/bytdb/replicate"
	bsql "github.com/rohanthewiz/bytdb/sql"
)

// TestReloadRefusesEmptyAuthFile: a reload of a file that parses but
// lists no users keeps the running users. Installing it would refuse
// every new login.
func TestReloadRefusesEmptyAuthFile(t *testing.T) {
	dir := t.TempDir()
	e, err := bytdb.Open(filepath.Join(dir, "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	authFile := filepath.Join(dir, "auth")
	os.WriteFile(authFile, []byte("ada:pw\n"), 0o600)
	creds, err := loadAuthFile(authFile)
	if err != nil {
		t.Fatal(err)
	}
	rc := reloadConfig{authFile: authFile, creds: creds, srv: pgwire.NewServer(bsql.New(e))}
	for _, body := range []string{"", "# all commented out\n\n"} {
		os.WriteFile(authFile, []byte(body), 0o600)
		got := strings.Join(rc.reload(), "; ")
		if !strings.Contains(got, "lists no users") {
			t.Errorf("reload of %q = %q", body, got)
		}
		if creds.Len() != 1 {
			t.Fatalf("reload of %q left %d users, want the 1 running", body, creds.Len())
		}
	}
}

// TestFailingRules: the error rule trips on three consecutive failures
// or three intervals without success. The progress rule trips when
// bytes wait and nothing has moved for longer than both three intervals
// and stallFloor, even with no error recorded.
func TestFailingRules(t *testing.T) {
	now := time.Now()
	rp := replication{interval: time.Second, started: now.Add(-time.Hour)}
	for _, tc := range []struct {
		name string
		st   replicate.Status
		want bool
	}{
		{"healthy", replicate.Status{LastShipTime: now, LastProgressTime: now}, false},
		{"one recent failure", replicate.Status{LastError: errFake, ConsecutiveErrors: 1,
			LastShipTime: now.Add(-time.Second), LastProgressTime: now}, false},
		{"three failures in a row", replicate.Status{LastError: errFake, ConsecutiveErrors: 3,
			LastShipTime: now.Add(-time.Second), LastProgressTime: now}, true},
		{"failing past three intervals", replicate.Status{LastError: errFake, ConsecutiveErrors: 1,
			LastShipTime: now.Add(-5 * time.Second)}, true},
		{"behind, no progress, no error", replicate.Status{LagBytes: 100, LastShipTime: now,
			LastProgressTime: now.Add(-stallFloor - time.Minute)}, true},
		{"behind but moving", replicate.Status{LagBytes: 100, LastShipTime: now,
			LastProgressTime: now.Add(-time.Minute)}, false},
		{"idle and caught up", replicate.Status{LastShipTime: now,
			LastProgressTime: now.Add(-time.Hour)}, false},
	} {
		if got, why := rp.failing(tc.st, now); got != tc.want {
			t.Errorf("%s: failing = %v (%s), want %v", tc.name, got, why, tc.want)
		}
	}
}

var errFake = errString("injected")

type errString string

func (e errString) Error() string { return string(e) }
