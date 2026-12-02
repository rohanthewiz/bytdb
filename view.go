package bytdb

// view.go: view objects. A view is a name bound to stored SELECT
// text; the engine stores, lists, and namespaces them (they share the
// relation namespace with tables and sequences), while parsing and
// materializing the query belongs to the SQL layer.

import (
	"encoding/json"

	"github.com/rohanthewiz/btypedb"
	"github.com/rohanthewiz/bytdb/tuple"
	"github.com/rohanthewiz/serr"
)

// ViewDesc is one stored view: its name and query text.
type ViewDesc struct {
	Name  string `json:"name"`
	Query string `json:"query"`
}

// viewKey is a view's key in the system views table.
func viewKey(name string) string {
	return string(mustEncode(int64(sysViewTableID), int64(primaryIndexID), name))
}

// CreateView stores a view. The name must be free across the relation
// namespace (tables, sequences, views); orReplace permits overwriting
// an existing view — never a table or sequence.
func (e *Engine) CreateView(name, query string, orReplace bool) error {
	if name == "" {
		return serr.New("view name is required")
	}
	if query == "" {
		return serr.New("view query is required", "view", name)
	}
	replaced := false // reset on every run: updateDDL may retry the closure
	err := e.updateDDL(func(tx *btypedb.Tx[string, []byte]) error {
		// A relation stored under a longer name before N-063 answers to
		// this one: a legacy table or sequence makes it taken, and OR
		// REPLACE of a legacy view replaces that view, under its stored
		// name, rather than adding one that would shadow it.
		name := storedRelName(tx, name)
		if tx.Contains(descKey(name)) || tx.Contains(sqlSeqKey(name)) {
			return errRelationExists(name)
		}
		replaced = tx.Contains(viewKey(name))
		if !orReplace && replaced {
			return errRelationExists(name)
		}
		blob, err := json.Marshal(ViewDesc{Name: name, Query: query})
		if err != nil {
			return serr.Wrap(err, "op", "encode view")
		}
		return tx.Set(viewKey(name), blob)
	})
	if err != nil {
		return serr.Wrap(err, "op", "create view", "view", name)
	}
	if !replaced {
		e.viewCount.Add(1)
	}
	return nil
}

// HasViews reports whether any view exists. The SQL layer asks before
// looking a FROM name up as a view, so the common database with no
// views pays one atomic load per statement instead of a catalog
// snapshot per referenced name (deep-look D-40 step 1).
func (e *Engine) HasViews() bool { return e.viewCount.Load() > 0 }

// DropView removes a view, reporting whether it existed. Views that
// read it are not consulted: the engine cannot read their SQL text.
// DropViewWith is the full form (view dependencies, CASCADE).
func (e *Engine) DropView(name string) (bool, error) {
	existed, _, err := e.DropViewWith(name, DropOptions{})
	return existed, err
}

// View returns the named view, or nil — from the committed state at
// the call (views cannot change under a statement: DDL is excluded
// from transaction blocks).
func (e *Engine) View(name string) *ViewDesc {
	var vd *ViewDesc
	e.kv.View(func(tx *btypedb.Tx[string, []byte]) error {
		blob, ok := tx.Get(viewKey(name))
		if !ok {
			// A legacy view under a longer name answers to its
			// truncation (N-063).
			if s := storedRelName(tx, name); s != name {
				blob, ok = tx.Get(viewKey(s))
			}
			if !ok {
				return nil
			}
		}
		v := &ViewDesc{}
		if json.Unmarshal(blob, v) == nil {
			vd = v
		}
		return nil
	})
	return vd
}

// Views returns all views, sorted by name (key order is name order).
func (e *Engine) Views() []ViewDesc {
	var out []ViewDesc
	e.kv.View(func(tx *btypedb.Tx[string, []byte]) error {
		prefix := mustEncode(int64(sysViewTableID), int64(primaryIndexID))
		end := string(tuple.PrefixEnd(prefix))
		for k, blob := range tx.Ascend(string(prefix)) {
			if k >= end {
				break
			}
			v := ViewDesc{}
			if json.Unmarshal(blob, &v) == nil {
				out = append(out, v)
			}
		}
		return nil
	})
	return out
}
