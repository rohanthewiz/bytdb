package sql

// like_escape.go: LIKE's ESCAPE clause (N-136).
//
// Postgres's grammar rewrites `a LIKE b ESCAPE e` to `a ~~ like_escape(b,
// e)`: like_escape re-spells the pattern so that backslash is its escape,
// and the matcher only ever knows backslash. bytdb now does the same
// (parser.go likeTail), where it used to refuse any escape but the
// default. A pattern and escape that are both literals fold at parse
// time, so the matcher caches and the planner's constant-pattern paths
// see a literal as before.

import (
	"unicode/utf8"

	"github.com/rohanthewiz/serr"
)

// likeEscape ports Postgres's do_like_escape (like_match.c):
//
//	''    no escape: every backslash is doubled, so it matches itself
//	'\'   the pattern as written
//	'c'   each c not itself escaped becomes '\', and each backslash is
//	      doubled unless c escapes it (then it is the literal it names)
//
// An escape of more than one character is Postgres's 22025 "invalid
// escape string". The pattern can end in the escape: the rewritten
// pattern then ends in a lone backslash, which the matcher refuses with
// Postgres's own message, as Postgres does for 'a#' ESCAPE '#'.
func likeEscape(pat, esc string) (string, error) {
	if esc == `\` {
		return pat, nil
	}
	b := make([]byte, 0, len(pat)+4)
	if esc == "" {
		for i := 0; i < len(pat); i++ {
			if pat[i] == '\\' {
				b = append(b, '\\')
			}
			b = append(b, pat[i])
		}
		return string(b), nil
	}
	e, n := utf8.DecodeRuneInString(esc)
	if n != len(esc) {
		return "", serr.New("invalid escape string", "hint", "Escape string must be empty or one character.")
	}
	after := false // the previous character was the escape
	for _, r := range pat {
		switch {
		case r == e && !after:
			b = append(b, '\\')
			after = true
			continue
		case r == '\\':
			b = append(b, '\\')
			if !after {
				b = append(b, '\\')
			}
		default:
			b = utf8.AppendRune(b, r)
		}
		after = false
	}
	return string(b), nil
}

// likeEscapeExpr applies an ESCAPE clause to a LIKE pattern expression:
// unchanged for the default backslash, folded when both are literals,
// else a like_escape call evaluated per row.
func likeEscapeExpr(pat, esc Expr) (Expr, error) {
	el, ok := esc.(*ExLit)
	if !ok || el.Bound {
		return &ExFunc{Name: "like_escape", Args: []Expr{pat, esc}}, nil
	}
	es, ok := el.Val.(string)
	if !ok || el.Typ != "" {
		return &ExFunc{Name: "like_escape", Args: []Expr{pat, esc}}, nil
	}
	if es == `\` {
		return pat, nil
	}
	if pl, ok := pat.(*ExLit); ok && !pl.Bound && pl.Typ == "" {
		if ps, ok := pl.Val.(string); ok {
			v, err := likeEscape(ps, es)
			if err != nil {
				return nil, err
			}
			return &ExLit{Val: v}, nil
		}
	}
	return &ExFunc{Name: "like_escape", Args: []Expr{pat, esc}}, nil
}
