package redact

import (
	"fmt"
	"math/rand"
	"reflect"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"testing"
	"unicode"
)

// unfiltered is s with every regexp run on every row: the reference the
// required-literal filter is compared with.
func unfiltered(s *Set) *Set {
	out := &Set{rules: slices.Clone(s.rules)}
	for i, c := range out.rules {
		out.rules[i].matchers = slices.Clone(c.matchers)
		for k := range c.matchers {
			out.rules[i].matchers[k].need = func() []clause { return nil }
		}
	}
	return out
}

func compile(t testing.TB, rules ...Rule) *Set {
	t.Helper()
	s, err := Compile(rules)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// sameFind fails when the filter changes the result for text; it returns the
// number of spans.
func sameFind(t testing.TB, name string, set, ref *Set, text string) int {
	t.Helper()
	want, wantCounts := ref.Find(text)
	got, gotCounts := set.Find(text)
	if !reflect.DeepEqual(got, want) || !slices.Equal(gotCounts, wantCounts) {
		t.Fatalf("%s: filtered result differs on %q:\n got %v %v\nwant %v %v", name, text, got, gotCounts, want, wantCounts)
	}
	return len(want)
}

// writer builds texts a regexp matches (assertions aside) from its syntax
// tree, so every matcher gets matches without a hand-written example.
type writer struct {
	*rand.Rand
	strings.Builder
}

func (w *writer) text(expr string) string {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		panic(err)
	}
	w.Reset()
	w.write(re)
	return w.String()
}

func (w *writer) write(re *syntax.Regexp) {
	repeat := func(lo, hi int) {
		for range lo + w.Intn(hi-lo+1) {
			w.write(re.Sub[0])
		}
	}
	switch re.Op {
	case syntax.OpLiteral:
		for _, r := range re.Rune {
			if re.Flags&syntax.FoldCase != 0 {
				for range w.Intn(4) {
					r = unicode.SimpleFold(r)
				}
			}
			w.WriteRune(r)
		}
	case syntax.OpCharClass:
		if len(re.Rune) > 0 { // [^\x00-\x{10FFFF}] matches nothing
			w.WriteRune(w.class(re.Rune))
		}
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		w.WriteRune(w.class([]rune{' ', unicode.MaxRune}))
	case syntax.OpCapture:
		w.write(re.Sub[0])
	case syntax.OpConcat:
		for _, sub := range re.Sub {
			w.write(sub)
		}
	case syntax.OpAlternate:
		w.write(re.Sub[w.Intn(len(re.Sub))])
	case syntax.OpStar:
		repeat(0, 3)
	case syntax.OpPlus:
		repeat(1, 3)
	case syntax.OpQuest:
		repeat(0, 1)
	case syntax.OpRepeat:
		hi := re.Min + 6
		if re.Max >= 0 {
			hi = min(hi, re.Max)
		}
		repeat(re.Min, hi)
	}
}

// class picks a rune of a class, mostly a printable ASCII one if it has any.
func (w *writer) class(pairs []rune) rune {
	var ascii []rune
	for r := ' '; r <= '~'; r++ {
		for i := 0; i < len(pairs); i += 2 {
			if pairs[i] <= r && r <= pairs[i+1] {
				ascii = append(ascii, r)
			}
		}
	}
	if len(ascii) > 0 && w.Intn(40) > 0 {
		return ascii[w.Intn(len(ascii))]
	}
	i := 2 * w.Intn(len(pairs)/2)
	return pairs[i] + rune(w.Intn(int(min(pairs[i+1]-pairs[i], 0x3000))+1))
}

// variants are rows around one match: alone (at both row edges), inside other
// text, next to Unicode and invalid UTF-8, in other cases, damaged by one
// character, and wrapped over two rows.
func (w *writer) variants(s string) []string {
	r := []rune(s)
	out := []string{s, "x " + s + " y", " " + s, s + " ", "│" + s + "│", "é " + s + " 漢", "\xe2\x84" + s + "\xff",
		strings.ToUpper(s), strings.ToLower(s), strings.NewReplacer("k", "\u212a", "s", "\u017f").Replace(s)}
	if len(r) == 0 {
		return out
	}
	i := w.Intn(len(r))
	out = append(out, string(r[:i]), string(r[i:]), string(r[:i])+string(r[i+1:]), string(r[:i])+"\x00"+string(r[i:]))
	swapped := slices.Clone(r)
	swapped[i] = rune(' ' + w.Intn('~'-' '))
	return append(out, string(swapped))
}

// Every preset matcher, one by one: the generator must produce accepted
// matches for each, and none may be lost to the filter.
func TestFilterKeepsEveryPresetMatch(t *testing.T) {
	const matches = 50
	w := &writer{Rand: rand.New(rand.NewSource(1))}
	for _, preset := range Presets() {
		set := compile(t, Rule{Preset: preset})
		ref := unfiltered(set)
		var rows []string
		for i, m := range set.rules[0].matchers {
			name := fmt.Sprintf("%s matcher %d (%s)", preset, i, m.re)
			one := &Set{rules: []compiled{{replace: Mask, matchers: []matcher{m}}}}
			oneRef := unfiltered(one)
			found := 0
			for try := 0; found < matches; try++ {
				if try == 100*matches {
					t.Fatalf("%s: only %d matches in %d generated rows", name, found, try)
				}
				s := w.text(m.re.String())
				if sameFind(t, name, one, oneRef, s) == 0 {
					continue
				}
				if found++; found <= 3 {
					rows = append(rows, s)
					for cut := range s { // wrapped at every column
						sameFind(t, name, one, oneRef, s[:cut])
						sameFind(t, name, one, oneRef, s[cut:])
					}
				}
				for _, v := range w.variants(s) {
					sameFind(t, name, one, oneRef, v)
				}
			}
		}
		// The whole preset, with several matches in a row.
		for _, a := range rows {
			b := rows[w.Intn(len(rows))]
			for _, v := range []string{a, a + " " + b, a + b} {
				sameFind(t, preset, set, ref, v)
			}
		}
	}
}

// User patterns: shapes the derivation must respect, then random ones.
func TestFilterKeepsEveryPatternMatch(t *testing.T) {
	patterns := []string{
		`ticket-[0-9]+`, `(?i)kiosk-\d+`, `(?i)ſecret`, `K`, `(?i)K+x`, `[Kk]ey`, `[kK\x{212A}]s`, `(?i)[k-s]ss`,
		`straße|(?i)STRASSE`, `(?i)éa`, `漢字k`, `\x{FFFD}a`, `a|`, `(?:ab|)c`, `(?:ab)?c`, `(?:ab)*c`, `(?:ab)+c`, `(?:ab){0}c`,
		`(?:ab){0,2}c`, `(?:ab){2,}`, `(?:a|bc)(?:d|e.f)`, `foo|ba[rz]|q.x`, `foo|.`, `foo|[^a]`, `[^\x00-\x{10FFFF}]|ab`,
		`(?s)a.b`, `(?m)^ab$`, `(?m)^ab$\n^cd$`, `\bab\b`, `a\Bb`, `\Aab\z`, `id=(?P<secret>\d+)`, `(?i:AB)C`, `(?-i:a)(?i)b`,
		`(?U)a.*b+`, `\Qa.b\E`, `[[:alpha:]]x`, `\pLx`, `\s\S`, `(((a)b)c)`, `(?:a?b?c?d?e?f?g?h?){2}z`, `[a-h][a-h][a-h]x`,
	}
	w := &writer{Rand: rand.New(rand.NewSource(2))}
	check := func(expr string, tries int) (valid bool, found int) {
		set, err := Compile([]Rule{{Pattern: expr}})
		if err != nil {
			return false, 0 // matches empty text
		}
		ref := unfiltered(set)
		for range tries {
			for _, v := range w.variants(w.text(expr)) {
				found += sameFind(t, expr, set, ref, v)
			}
		}
		return true, found
	}
	for _, expr := range patterns {
		if valid, found := check(expr, 30); valid && found == 0 {
			t.Errorf("%s: no match generated", expr)
		}
	}
	atoms := []string{"a", "b", "ab", "k", "K", "s", "ſ", "K", "é", "sk", "[ab]", "[^a]", "[ks]", "[a-z]", "[é-ü]", `\s`, `\d`, ".", `\b`, "^", "$", ""}
	var random func(depth int) string
	random = func(depth int) string {
		if depth == 0 || w.Intn(4) == 0 {
			return atoms[w.Intn(len(atoms))]
		}
		a, b := random(depth-1), random(depth-1)
		switch w.Intn(6) {
		case 0:
			return "(?:" + a + "|" + b + ")"
		case 1:
			return "(?i:" + a + ")" + b
		case 2:
			return "(?:" + a + ")" + []string{"*", "+", "?", "{2}", "{0,2}", "{2,}", "{0}"}[w.Intn(7)] + b
		case 3:
			return "(" + a + ")" + b
		}
		return a + b
	}
	matching := 0
	for range 1500 {
		if _, found := check(random(4), 3); found > 0 {
			matching++
		}
	}
	if matching < 400 {
		t.Errorf("only %d random patterns matched anything", matching)
	}
}

func FuzzFilteredFind(f *testing.F) {
	f.Add(`(?i)kiosk-\d+`, "a \u212aIO\u017fK-12")
	f.Add(`(?:ab|c.)d`, "xabd")
	f.Fuzz(func(t *testing.T, pattern, text string) {
		rules := []Rule{{Preset: PresetSecrets}, {Preset: PresetEmails}, {Preset: PresetHomepaths}}
		set, err := Compile(append(rules, Rule{Pattern: pattern}))
		if err != nil {
			set = compile(t, rules...)
		}
		sameFind(t, pattern, set, unfiltered(set), text)
	})
}

// A rune that folds to ASCII must take everything a case-insensitive regexp
// matches it with to the same byte.
func TestFoldAgreesWithRegexpCaseFolding(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		f := fold(string(r))
		if r < 0x80 && len(f) != 1 {
			t.Fatalf("%q folds to %q", r, f)
		}
		for o := unicode.SimpleFold(r); o != r; o = unicode.SimpleFold(o) {
			if g := fold(string(o)); (len(f) == 1 || len(g) == 1) && f != g {
				t.Fatalf("%q folds to %q but %q to %q", r, f, o, g)
			}
		}
	}
}

func TestRequiredLiterals(t *testing.T) {
	for _, tc := range []struct {
		expr string
		want []clause
	}{
		{`\b[rs]k_(?:live|test)_[A-Za-z0-9]{16,}`, []clause{{"rk_live_", "rk_test_", "sk_live_", "sk_test_"}}},
		{`(?i)api[_-]?key\s*[:=]`, []clause{{"api-key", "api_key", "apikey"}, {":", "="}}},
		{`(?i)Kiosk`, []clause{{"kiosk"}}},
		{`key|monkey|token`, []clause{{"key", "token"}}},
		{`foo.*bar|x+yz`, []clause{{"foo", "yz"}}},
		{`caf\x{e9}s`, []clause{{"caf"}, {"s"}}},
		{`x{100}y`, []clause{{strings.Repeat("x", 64)}, {strings.Repeat("x", 36)}, {"y"}}},
		// Nothing certain: always run.
		{`foo|[^a]`, nil},
		{`(?:foo)?[0-9]+`, nil},
		{`(?:foo)*`, nil},
		{`(?:foo){0,3}.`, nil},
		{`\x{e9}+`, nil},
		{`(`, nil},
	} {
		if got := required(tc.expr); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.expr, got, tc.want)
		}
	}
}

// A pattern's literals stay few and short however far it expands.
func TestRequiredIsBounded(t *testing.T) {
	for _, expr := range []string{
		"[ab]{6}" + strings.Repeat("x{1000}", 70),
		strings.Repeat("[ab]{6}x{1000}.", 30),
		strings.Repeat("(?:[a-h]b[a-h]|c.)", 28),
		strings.Repeat("ab|", 100) + "c",
	} {
		need := required(expr)
		if len(need) > maxClauses {
			t.Errorf("%.40s: %d clauses", expr, len(need))
		}
		for _, c := range need {
			if len(c) > maxLiterals || longest(c) > maxLiteralBytes {
				t.Errorf("%.40s: %d literals of up to %d bytes", expr, len(c), longest(c))
			}
		}
	}
}

// ordinaryRows are terminal rows without secrets.
var ordinaryRows = []string{
	"2026-12-26 04:39:40 INFO worker 17 finished batch 9912 in 34ms, queue depth 12, next run in 5s, retry 0 of 3",
	"│ drwxr-xr-x  4 build users 4096 internal/reel │ PASS: TestLibraryIndex (0.31s)      │",
	"ok   github.com/example/project/internal/textindex  2.114s",
	"• Updated 3 files, then ran the tests again. All of them pass now.",
	strings.Repeat("─", 160),
}

// The point of the filter, counted rather than timed: an ordinary row runs
// next to no regexps.
func TestOrdinaryRowsRunFewRegexps(t *testing.T) {
	for _, preset := range Presets() {
		for _, row := range ordinaryRows {
			var run []*regexp.Regexp
			for _, m := range presetMatchers[preset] {
				if possible(m.need(), fold(row)) {
					run = append(run, m.re)
				}
			}
			// The PEM body has no literal, and "PASS:" is a password key
			// until its case is looked at.
			if len(run) > 2 {
				t.Errorf("%s runs %d of %d regexps on %q: %v", preset, len(run), len(presetMatchers[preset]), row, run)
			}
		}
	}
}

func BenchmarkFindOrdinaryRows(b *testing.B) {
	set := compile(b, Rule{Preset: PresetSecrets}, Rule{Preset: PresetEmails}, Rule{Preset: PresetHomepaths})
	for b.Loop() {
		for _, row := range ordinaryRows {
			set.Find(row)
		}
	}
}
