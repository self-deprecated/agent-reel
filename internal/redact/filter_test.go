package redact

import (
	"fmt"
	"maps"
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
// filter is compared with.
func unfiltered(s *Set) *Set {
	out := &Set{rules: slices.Clone(s.rules)}
	for i, c := range out.rules {
		out.rules[i].matchers = slices.Clone(c.matchers)
		for k := range c.matchers {
			out.rules[i].matchers[k].need = nil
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

// The tests below go through Presets(), while Compile accepts whatever
// presetMatchers holds. The two must name the same presets, or one could be
// used without being tested.
func TestPresetsListsEveryPreset(t *testing.T) {
	listed := slices.Sorted(slices.Values(Presets()))
	defined := slices.Sorted(maps.Keys(presetMatchers))
	if !slices.Equal(listed, defined) {
		t.Errorf("Presets() lists %q, presetMatchers defines %q", listed, defined)
	}
	for _, preset := range defined {
		if len(presetMatchers[preset]) == 0 {
			t.Errorf("preset %q has no matchers", preset)
		}
	}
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

// Pattern rules are never filtered: only the preset regexps, whose lists are
// proven, are.
func TestPatternRulesAlwaysRun(t *testing.T) {
	set := compile(t, Rule{Pattern: `(?i)ticket-[0-9]+`}, Rule{Preset: PresetEmails}, Rule{Pattern: "token=[a-z]+"})
	for _, i := range []int{0, 2} {
		if need := set.rules[i].matchers[0].need; need != nil {
			t.Errorf("pattern rule %d is filtered by %q", i, need)
		}
	}
}

// The filter and the regexps must read the same text. These rows hold a
// secret only after some clean-up (dropped format characters or escapes,
// normalised or wide characters, other spaces); if Find ever cleans its input
// for the regexps alone, the filter hides the match and this fails.
func TestFilterReadsWhatTheRegexpsRead(t *testing.T) {
	set := compile(t, Rule{Preset: PresetSecrets}, Rule{Preset: PresetEmails}, Rule{Preset: PresetHomepaths})
	ref := unfiltered(set)
	whole := []string{"password=Tr0ub4dor&3", "API_KEY=q9Zr2Lx7Vt4Nw8Kp3Hs6", "x@example.com", "/home/jane/src"}
	for _, s := range whole {
		if sameFind(t, "clean", set, ref, s) == 0 {
			t.Fatalf("%q does not match", s)
		}
		for _, sep := range []string{"\u200b", "\u200d", "\u00ad", "\ufeff", "\u0301", "\x1b[0m", "\x00", "\b", "\r", "\n", "\t", " ", "\u00a0", "\xff", "\\", "│"} {
			var b strings.Builder
			for _, r := range s {
				b.WriteRune(r)
				b.WriteString(sep)
			}
			sameFind(t, "separated", set, ref, b.String())
		}
		wide := strings.Map(func(r rune) rune {
			if r > ' ' && r <= '~' {
				return r + 0xfee0
			}
			return r
		}, s)
		reversed := []rune(s)
		slices.Reverse(reversed)
		for _, v := range []string{wide, string(reversed), strings.ReplaceAll(s, "o", "%6f"), strings.ReplaceAll(s, "o", "&#111;")} {
			sameFind(t, "encoded", set, ref, v)
		}
	}
}

// FuzzFilteredFind puts a generated match of one matcher between two
// arbitrary texts. Its seeds hold every matcher.
func FuzzFilteredFind(f *testing.F) {
	set := compile(f, Rule{Preset: PresetSecrets}, Rule{Preset: PresetEmails}, Rule{Preset: PresetHomepaths})
	ref := unfiltered(set)
	var all []matcher
	for _, c := range set.rules {
		all = append(all, c.matchers...)
	}
	for i := range all {
		f.Add(uint8(i), int64(i), "", "")
		f.Add(uint8(i), int64(i), "│ to\u212aen: ", " \xe2\x84")
	}
	f.Fuzz(func(t *testing.T, i uint8, seed int64, before, after string) {
		w := &writer{Rand: rand.New(rand.NewSource(seed))}
		sameFind(t, "presets", set, ref, before+w.text(all[int(i)%len(all)].re.String())+after)
		sameFind(t, "presets", set, ref, before+after)
	})
}

// What TestNeedIsProven assumes of fold: it works rune by rune, whatever the
// neighbours, and a rune that folds to ASCII takes everything (?i) matches it
// with to the same byte.
func TestFold(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		f := fold(string(r))
		if (r < 0x80 && len(f) != 1) || (r > lastFolding && len(f) == 1) {
			t.Fatalf("%q folds to %q", r, f)
		}
		for o := unicode.SimpleFold(r); o != r; o = unicode.SimpleFold(o) {
			if g := fold(string(o)); (len(f) == 1 || len(g) == 1) && f != g {
				t.Fatalf("%q folds to %q but %q to %q", r, f, o, g)
			}
		}
	}
	rng := rand.New(rand.NewSource(3))
	parts := []string{"k", "K", "\u212a", "S", "\u017f", "\xc5", "\xbf", "\xe2\x84", "\xaa", "\xff", "\u0130", "\u03a3", "\u1e9e", "é", "漢", "\ufffd", "=", " "}
	for range 20000 {
		var text, want strings.Builder
		for range rng.Intn(8) {
			text.WriteString(parts[rng.Intn(len(parts))])
		}
		for _, r := range text.String() { // decoded as regexp does
			want.WriteString(fold(string(r)))
		}
		if got := fold(text.String()); got != want.String() {
			t.Fatalf("%q folds to %q, its runes to %q", text.String(), got, want.String())
		}
	}
}

// avoids searches every text expr matches for one that holds none of lits
// once folded, and returns it. It walks the regexp's own program together with
// the progress towards a literal, so finding none is a proof, not a sample.
// Assertions such as \b count as satisfied, which only allows more texts.
// Literals it cannot reason about (see provable) count as absent, so a list
// that relies on one is refused.
func avoids(t testing.TB, expr string, lits []string) (string, bool) {
	t.Helper()
	lits = slices.DeleteFunc(slices.Clone(lits), func(lit string) bool { return !provable(lit) })
	re, err := syntax.Parse(expr, syntax.Perl) // as regexp.Compile does
	if err != nil {
		t.Fatal(err)
	}
	prog, err := syntax.Compile(re.Simplify())
	if err != nil {
		t.Fatal(err)
	}
	type state struct {
		pc uint32
		// tail is the longest end of the folded text that starts a literal.
		tail string
	}
	seen := map[state]bool{}
	type step struct {
		state
		text string
	}
	todo := []step{{state{uint32(prog.Start), ""}, ""}}
	for len(todo) > 0 {
		s := todo[0]
		todo = todo[1:]
		if seen[s.state] {
			continue
		}
		seen[s.state] = true
		switch inst := prog.Inst[s.pc]; inst.Op {
		case syntax.InstMatch:
			return s.text, true
		case syntax.InstFail:
		case syntax.InstAlt, syntax.InstAltMatch:
			todo = append(todo, step{state{inst.Out, s.tail}, s.text}, step{state{inst.Arg, s.tail}, s.text})
		case syntax.InstCapture, syntax.InstEmptyWidth, syntax.InstNop:
			todo = append(todo, step{state{inst.Out, s.tail}, s.text})
		default: // one rune (accepts)
			for folded, r := range foldedRunes(&inst) {
				tail := s.tail + folded
				if slices.ContainsFunc(lits, func(lit string) bool { return strings.HasSuffix(tail, lit) }) {
					continue
				}
				for tail != "" && !slices.ContainsFunc(lits, func(lit string) bool { return strings.HasPrefix(lit, tail) }) {
					tail = tail[1:]
				}
				todo = append(todo, step{state{inst.Out, tail}, s.text + string(r)})
			}
		}
	}
	return "", false
}

// provable reports whether lit is something avoids can follow: folded,
// non-empty ASCII. Other runes are all "\xff" to it, and "" is in every text.
func provable(lit string) bool {
	return lit != "" && lit == fold(lit) && !strings.ContainsFunc(lit, func(r rune) bool { return r >= 0x80 })
}

// accepts reports whether inst, one that consumes a rune, takes r, as the
// regexp package decides it: MatchRune is for InstRune only.
func accepts(inst *syntax.Inst, r rune) bool {
	switch inst.Op {
	case syntax.InstRune:
		return inst.MatchRune(r)
	case syntax.InstRune1:
		return r == inst.Rune[0]
	case syntax.InstRuneAny:
		return true
	case syntax.InstRuneAnyNotNL:
		return r != '\n'
	}
	panic("not a rune instruction: " + inst.String())
}

// lastFolding is the last rune that folds to ASCII (checked by TestFold).
const lastFolding = '\u212a'

// foldedRunes lists what the runes inst accepts fold to, each with one such
// rune. Those that do not fold to ASCII are one entry, "\xff", which no
// literal holds. Runes past lastFolding all belong there, and a class that
// accepts any of them accepts the end of its range.
func foldedRunes(inst *syntax.Inst) map[string]rune {
	key := fmt.Sprint(inst.Op, inst.Arg, inst.Rune)
	if out, ok := foldedRunesOf[key]; ok {
		return out
	}
	out := map[string]rune{}
	foldedRunesOf[key] = out
	add := func(r rune) {
		f := fold(string(r))
		if len(f) > 1 {
			f = "\xff"
		}
		if _, ok := out[f]; !ok && accepts(inst, r) {
			out[f] = r
		}
	}
	for r := rune(0); r <= lastFolding; r++ {
		add(r)
	}
	for _, r := range inst.Rune {
		add(r)
	}
	return out
}

var foldedRunesOf = map[string]map[string]rune{}

// The proof behind the filter: no text a preset regexp matches lacks all of
// its literals. No literal can be dropped either, so the lists say exactly
// what a changed regexp has to be checked against.
func TestNeedIsProven(t *testing.T) {
	unfilteredMatchers := 0
	for _, preset := range Presets() {
		for i, m := range presetMatchers[preset] {
			if len(m.need) == 0 {
				unfilteredMatchers++
				continue
			}
			if text, ok := avoids(t, m.re.String(), m.need); ok {
				t.Errorf("%s matcher %d (%s) matches %q, which has none of %q", preset, i, m.re, text, m.need)
			}
			for k, lit := range m.need {
				if _, ok := avoids(t, m.re.String(), slices.Delete(slices.Clone(m.need), k, k+1)); !ok {
					t.Errorf("%s matcher %d (%s) does not need %q", preset, i, m.re, lit)
				}
			}
		}
	}
	if unfilteredMatchers != 1 { // the PEM body has no literal
		t.Errorf("%d preset regexps are unfiltered, want 1", unfilteredMatchers)
	}
}

// The proof itself must refuse literals a match can do without.
func TestAvoidsFindsCounterexamples(t *testing.T) {
	for _, tc := range []struct {
		expr   string
		lits   []string
		proven bool
	}{
		{`(?i)kiosk`, []string{"kiosk"}, true},
		{`(?i)kiosk`, []string{"KIOSK"}, false}, // not folded
		{`[Kk\x{212A}]ey`, []string{"key"}, true},
		{`[Kkq]ey`, []string{"key"}, false},
		{`foo|bar`, []string{"foo", "bar"}, true},
		{`foo|ba.`, []string{"foo", "bar"}, false},
		{`(?:foo)?x`, []string{"foo"}, false},
		{`(?:foo)*x`, []string{"foo"}, false},
		{`(?:foo)+x`, []string{"foox"}, true},
		{`(?:ab){2,3}c`, []string{"ababc"}, true},
		{`(?:ab){1,3}c`, []string{"ababc"}, false},
		{`a+b`, []string{"ab"}, true},
		{`aab|ab`, []string{"aab"}, false},
		{`a.*b`, []string{"ab"}, false},
		{`\bfoo\b`, []string{"foo"}, true},
		{`caf\x{e9}`, []string{"caf"}, true},
		{`[^a]`, []string{"b"}, false},
		{`a.b`, []string{"a\nb"}, false},
		// Not folded, non-empty ASCII: never proven.
		{`漢`, []string{"\xff"}, false},
		{`\x{e9}`, []string{"\u00e9"}, false},
		{`foo`, []string{""}, false},
		{`foo|漢`, []string{"foo", "\xff"}, false},
	} {
		if text, ok := avoids(t, tc.expr, tc.lits); ok == tc.proven {
			t.Errorf("%s with %q: proven %v, want %v (%q)", tc.expr, tc.lits, !ok, tc.proven, text)
		} else if ok && !regexp.MustCompile(tc.expr).MatchString(text) {
			t.Errorf("%s: counterexample %q does not match", tc.expr, text)
		}
	}
}

// accepts must agree with the regexp package for each kind of instruction that
// consumes a rune.
func TestAcceptsAgreesWithRegexp(t *testing.T) {
	seen := map[syntax.InstOp]bool{}
	for _, expr := range []string{`a`, `(?i)k`, `(?i)s`, `(?i)\x{e9}`, `[a-cx]`, `[^a]`, `\s`, `.`, `(?s).`} {
		parsed, err := syntax.Parse(expr, syntax.Perl)
		if err != nil {
			t.Fatal(err)
		}
		prog, err := syntax.Compile(parsed.Simplify())
		if err != nil {
			t.Fatal(err)
		}
		inst := &prog.Inst[prog.Start]
		seen[inst.Op] = true
		re := regexp.MustCompile(`\A(?:` + expr + `)\z`)
		for r := rune(0); r <= lastFolding; r++ {
			if got, want := accepts(inst, r), re.MatchString(string(r)); got != want {
				t.Errorf("%s (%s): accepts %q is %v, want %v", expr, inst, r, got, want)
			}
		}
	}
	if len(seen) != 4 {
		t.Errorf("tested %d kinds of rune instruction, want 4", len(seen))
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
// next to no regexps. Each is swapped for one that matches any row it runs on.
func TestOrdinaryRowsRunFewRegexps(t *testing.T) {
	for _, preset := range Presets() {
		for _, text := range ordinaryRows {
			r := &row{text: text}
			var run []string
			for _, m := range presetMatchers[preset] {
				expr := m.re.String()
				m.re = regexp.MustCompile("")
				if m.find(r) != nil {
					run = append(run, expr)
				}
			}
			// The PEM body always runs, and "pass" starts three password
			// regexps.
			if len(run) > 4 {
				t.Errorf("%s runs %d of %d regexps on %q: %v", preset, len(run), len(presetMatchers[preset]), text, run)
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
