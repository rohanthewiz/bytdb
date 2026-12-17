package bytdb

// Deep-look D-40: Engine.TableShared memoizes per catalog version. Every
// kind of DDL must make the next lookup see the new catalog.

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/rohanthewiz/btypedb"
)

func TestTableSharedMemoFollowsDDL(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	if e.TableShared("m") != nil {
		t.Fatal("absent table resolved")
	}
	if _, err := e.CreateTable("m", []Column{{Name: "id", Type: TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	d := e.TableShared("m")
	if d == nil || len(d.Columns) != 1 {
		t.Fatalf("after CREATE: %+v", d)
	}
	if e.TableShared("m") != d {
		t.Fatal("second lookup at the same catalog version was not memoized")
	}
	if err := e.AddColumn("m", Column{Name: "x", Type: TString}); err != nil {
		t.Fatal(err)
	}
	if d := e.TableShared("m"); d == nil || len(d.Columns) != 2 {
		t.Fatalf("after ADD COLUMN: %+v", d)
	}
	if err := e.RenameTable("m", "m2"); err != nil {
		t.Fatal(err)
	}
	if e.TableShared("m") != nil || e.TableShared("m2") == nil {
		t.Fatal("rename not visible")
	}
	if err := e.DropTable("m2"); err != nil {
		t.Fatal(err)
	}
	if e.TableShared("m2") != nil {
		t.Fatal("dropped table still resolves")
	}
}

// Lookups racing DDL never see a catalog older than the last DDL that
// returned before the lookup began.
func TestTableSharedMemoRace(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	if _, err := e.CreateTable("r", []Column{{Name: "id", Type: TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					e.TableShared("r")
					e.TableShared("nope")
				}
			}
		}()
	}
	for i := range 30 {
		name := "c" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		if err := e.AddColumn("r", Column{Name: name, Type: TInt}); err != nil {
			t.Fatal(err)
		}
		if d := e.TableShared("r"); d == nil || len(d.Columns) != i+2 {
			t.Fatalf("after ADD COLUMN %d: %d columns", i, len(d.Columns))
		}
	}
	close(stop)
	wg.Wait()
}

// TestN120TableSharedDuringDDL: between a DDL's commit and its version
// bump, TableShared must serve the committed descriptor, not the memo's
// (N-120). The commit is made with runDDL, which commits without the
// bump, inside the in-flight mark updateDDL sets: exactly the window a
// real DDL holds while its WAL sync runs.
func TestN120TableSharedDuringDDL(t *testing.T) {
	e := openEngine(t, filepath.Join(t.TempDir(), "db"))
	defer e.Close()
	if _, err := e.CreateTable("m", []Column{{Name: "id", Type: TInt}}, "id"); err != nil {
		t.Fatal(err)
	}
	old := e.TableShared("m")
	if e.TableShared("m") != old {
		t.Fatal("not memoized")
	}
	e.ddlInFlight.Add(1)
	if err := e.runDDL(func(tx *btypedb.Tx[string, []byte]) error {
		d := old.clone()
		d.Columns = append(d.Columns, Column{Name: "x", Type: TString, ID: d.NextColID})
		d.NextColID++
		return writeDescIn(tx, "m", d)
	}); err != nil {
		t.Fatal(err)
	}
	// Committed, not bumped: the memo still holds the old descriptor
	// under the current version, and must not be served.
	if d := e.TableShared("m"); d == nil || len(d.Columns) != 2 {
		t.Fatalf("during the DDL: %d columns, want the committed 2", len(d.Columns))
	}
	if got := e.TableShared("m"); len(got.Columns) != 2 {
		t.Fatal("a second lookup during the DDL went back to the memo")
	}
	e.catalogVer.Add(1)
	e.ddlInFlight.Add(-1)
	d := e.TableShared("m")
	if d == nil || len(d.Columns) != 2 {
		t.Fatalf("after the bump: %+v", d)
	}
	if e.TableShared("m") != d {
		t.Fatal("not memoized again after the DDL")
	}
}
