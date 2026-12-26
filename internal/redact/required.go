package redact

import (
	"regexp/syntax"
	"slices"
	"strings"
)

// Most rows hold no secret, and proving that with a regexp costs far more
// than looking for a substring. required derives from a regexp's own syntax
// tree the literals no match can do without; Find runs the regexp only on
// rows that have them. Anything the derivation does not understand yields no
// literals, and such a regexp always runs: a filter may be useless, never
// wrong.

// clause is a set of folded literals of which every match contains at least
// one.
type clause []string

// Bounds that keep the derivation and the lookups small. Past them literals
// are dropped, which only makes the filter weaker.
const (
	maxClauses      = 8
	maxLiterals     = 64
	maxLiteralBytes = 64
	maxClassRunes   = 8
)

// fold maps text and literals to one case, rune by rune, so that whatever a
// case-insensitive regexp treats as the same ASCII letter becomes the same
// byte. ToLower takes U+212A (Kelvin sign) to k; U+017F (long s) is already
// lower case and needs a step of its own.
func fold(s string) string {
	return strings.ReplaceAll(strings.ToLower(s), "\u017f", "s")
}

// possible reports whether folded text has a literal of every clause.
func possible(need []clause, folded string) bool {
	for _, c := range need {
		if !slices.ContainsFunc(c, func(lit string) bool { return strings.Contains(folded, lit) }) {
			return false
		}
	}
	return true
}

// required returns the clauses every match of expr satisfies, nil when none
// are known. expr is parsed the way regexp.Compile parses it.
func required(expr string) []clause {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return nil
	}
	l := literalsOf(re.Simplify())
	if l.exact != nil {
		return addClause(nil, l.exact)
	}
	return l.need
}

// literals describes the folded texts a subexpression matches: when exact is
// set, each is one of exact; otherwise each satisfies every clause of need.
// The zero value says nothing.
type literals struct {
	exact []string
	need  []clause
}

func literalsOf(re *syntax.Regexp) literals {
	switch re.Op {
	case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return literals{exact: []string{""}}
	case syntax.OpLiteral:
		runes := make([]literals, len(re.Rune))
		for i, r := range re.Rune {
			runes[i] = oneOf(r, r)
		}
		return concat(runes)
	case syntax.OpCharClass:
		return oneOf(re.Rune...)
	case syntax.OpCapture:
		return literalsOf(re.Sub[0])
	case syntax.OpConcat:
		return concat(each(re.Sub))
	case syntax.OpAlternate:
		return alternate(each(re.Sub))
	case syntax.OpQuest:
		if l := literalsOf(re.Sub[0]); l.exact != nil {
			return alternate([]literals{l, {exact: []string{""}}})
		}
	case syntax.OpPlus:
		l := literalsOf(re.Sub[0])
		if l.exact != nil {
			return literals{need: addClause(nil, l.exact)}
		}
		return l
	}
	return literals{}
}

func each(subs []*syntax.Regexp) []literals {
	out := make([]literals, len(subs))
	for i, sub := range subs {
		out[i] = literalsOf(sub)
	}
	return out
}

// oneOf is one rune out of the given lo, hi pairs. Only runes that fold to
// ASCII become literals: their bytes occur in a row only as themselves,
// whatever surrounds them, invalid UTF-8 included.
func oneOf(pairs ...rune) literals {
	var exact []string
	n := 0
	for i := 0; i+1 < len(pairs); i += 2 {
		for r := pairs[i]; r <= pairs[i+1]; r++ {
			f := fold(string(r))
			if n++; n > maxClassRunes || len(f) != 1 {
				return literals{}
			}
			if !slices.Contains(exact, f) {
				exact = append(exact, f)
			}
		}
	}
	return literals{exact: exact}
}

// concat joins neighbouring exact parts into longer literals; a part that is
// not exact ends the literal before it and starts a new one after it.
func concat(parts []literals) literals {
	run := []string{""}
	var need []clause
	exact := true
	for _, p := range parts {
		if p.exact != nil && len(run)*len(p.exact) <= maxLiterals && longest(run)+longest(p.exact) <= maxLiteralBytes {
			joined := make([]string, 0, len(run)*len(p.exact))
			for _, a := range run {
				for _, b := range p.exact {
					joined = append(joined, a+b)
				}
			}
			run = joined
			continue
		}
		exact = false
		need = addClause(need, run)
		for _, c := range p.need {
			need = addClause(need, c)
		}
		if run = p.exact; run == nil {
			run = []string{""}
		}
	}
	if exact {
		return literals{exact: run}
	}
	return literals{need: addClause(need, run)}
}

// alternate is exact when every branch is; otherwise it needs one of the
// literals of each branch's most telling clause, or nothing when a branch has
// no clause.
func alternate(branches []literals) literals {
	var all []string
	exact := true
	for _, b := range branches {
		if b.exact != nil {
			all = append(all, b.exact...)
			continue
		}
		exact = false
		if len(b.need) == 0 {
			return literals{}
		}
		all = append(all, slices.MaxFunc(b.need, func(x, y clause) int { return shortest(x) - shortest(y) })...)
	}
	if exact && len(all) <= maxLiterals {
		return literals{exact: all}
	}
	return literals{need: addClause(nil, all)}
}

func longest(lits []string) int {
	n := 0
	for _, lit := range lits {
		n = max(n, len(lit))
	}
	return n
}

func shortest(c clause) int {
	n := len(c[0])
	for _, lit := range c {
		n = min(n, len(lit))
	}
	return n
}

// addClause adds "contains one of lits" to need, without the literals that
// contain another one. A set that holds "" (or is too large) says nothing.
func addClause(need []clause, lits []string) []clause {
	if len(need) == maxClauses || len(lits) > maxLiterals {
		return need
	}
	var c clause
	for i, lit := range lits {
		if lit == "" {
			return need
		}
		implied := func(j int, other string) bool {
			return j != i && strings.Contains(lit, other) && (lit != other || j < i)
		}
		keep := true
		for j, other := range lits {
			if implied(j, other) {
				keep = false
				break
			}
		}
		if keep {
			c = append(c, lit)
		}
	}
	if len(c) == 0 || slices.ContainsFunc(need, func(o clause) bool { return slices.Equal(o, c) }) {
		return need
	}
	return append(need, c)
}
