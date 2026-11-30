package rudderstackai

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
	"golang.org/x/text/unicode/norm"
)

func TestMaskTextCodePointBoundary(t *testing.T) {
	const sensitive = " ann@example.com"
	prefix := strings.Repeat("😀", 32_000-utf8.RuneCountInString(sensitive))
	if got, ok := MaskText(prefix + sensitive); !ok || got != prefix+" [email]" {
		t.Errorf("32,000 code points: ok=%t, masked correctly=%t", ok, got == prefix+" [email]")
	}
	if got, ok := MaskText(prefix + sensitive + "😀"); ok || got != "" {
		t.Errorf("32,001 code points: ok=%t, empty=%t", ok, got == "")
	}
}

func TestMaskTextIgnoresSettings(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "redaction_off"
		if enabled {
			name = "redaction_on"
		}
		t.Run(name, func(t *testing.T) {
			setupAI(t, WithRedaction(enabled), WithRedactHook(func(string) (string, error) {
				t.Error("MaskText called the configured redact hook")
				return "hook result", nil
			}))
			if got, ok := MaskText("mail ann@example.com"); !ok || got != "mail [email]" {
				t.Errorf("MaskText = %q, %t", got, ok)
			}
		})
	}
}

// Masking never loses what the text's own view masks, wherever invisible or fullwidth characters
// land (mirrors --guarantee in the SDK-7219 reference): over every fixture input and its variants,
// the own view's spans reproduce the plain engine and sit inside the final merged spans.
func TestMaskingGuaranteeOverVariants(t *testing.T) {
	inserts := []string{"\u200b", "\u00ad", "\ufeff", "\U000e0020"}
	cases := loadRedactionFixture(t).Cases
	var inputs []string
	for _, c := range cases {
		if c.Repeat == 0 {
			inputs = append(inputs, c.Input)
		}
	}
	covered := func(spans []span) map[int]bool {
		m := map[int]bool{}
		for _, s := range spans {
			for p := s.s; p < s.e; p++ {
				m[p] = true
			}
		}
		return m
	}
	compiled := compileRules()
	check := func(v string) string {
		own, ok := ownView(v).spans(redactRules, compiled)
		folded, ok2 := foldedView(v).spans(redactRules, compiled)
		if !ok || !ok2 {
			return "timed out"
		}
		if got, want := applySpans(v, own), maskPlain(redactRules, compiled, v); got != want {
			return fmt.Sprintf("own spans give %q, the plain engine %q", got, want)
		}
		merged := covered(mergeSpans(own, folded))
		for p := range covered(own) {
			if !merged[p] {
				return fmt.Sprintf("byte %d masked on the text itself is left unmasked", p)
			}
		}
		return ""
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []string
	var count int
	work := make(chan string)
	for range runtime.GOMAXPROCS(0) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for in := range work {
				var variants []string
				variants = append(variants, in)
				cps := []rune(in)
				for i := 0; i <= len(cps); i++ {
					head, tail := string(cps[:i]), string(cps[i:])
					for _, ins := range inserts {
						variants = append(variants, head+ins+tail)
					}
					if i < len(cps) {
						switch c := cps[i]; {
						case c >= 0x21 && c <= 0x7e:
							variants = append(variants, head+string(c+0xFEE0)+string(cps[i+1:]))
						case c == ' ':
							variants = append(variants, head+"\u3000"+string(cps[i+1:]))
						}
					}
				}
				for _, v := range variants {
					msg := check(v)
					mu.Lock()
					count++
					if msg != "" && len(failures) < 10 {
						failures = append(failures, fmt.Sprintf("%q: %s", v, msg))
					}
					mu.Unlock()
				}
			}
		}()
	}
	for _, in := range inputs {
		work <- in
	}
	close(work)
	wg.Wait()
	for _, f := range failures {
		t.Error(f)
	}
	t.Logf("%d variants", count)
}

// The folded view of one code point is its own NFKC form, or nothing for a format character.
func TestFoldedViewIsNFKCPerCodePoint(t *testing.T) {
	for c := rune(0); c <= unicode.MaxRune; c++ {
		if c >= 0xD800 && c <= 0xDFFF {
			continue
		}
		want := norm.NFKC.String(string(c))
		if unicode.Is(formatCharacters, c) {
			want = ""
		}
		if got := string(foldedView(string(c)).chars); got != want {
			t.Fatalf("U+%04X folds to %q, want %q", c, got, want)
		}
	}
}

// Text that is not NFKC as a whole but folds to itself per code point ("é" written as "e" plus an
// accent composes) takes the plain path: one pass, so a rule's check runs once per match.
func TestMaskPlainPathWhenFoldedViewEqualsText(t *testing.T) {
	calls := 0
	rules := []redactRule{{name: "email", pattern: `\S+@example\.com`, token: "email", check: func(string) bool { calls++; return true }, starts: anywhere}}
	compiled := []*regexp2.Regexp{regexp2.MustCompile(`\G(?:`+rules[0].pattern+`)`, regexp2.None)}
	text := "Mail josé@example.com today"
	if string(foldedView(text).chars) != text || norm.NFKC.IsNormalString(text) {
		t.Fatal("fixture text must be non-NFKC as a whole yet fold to itself")
	}
	if got := maskWith(rules, compiled, text); got != "Mail josé[email] today" && got != "Mail [email] today" {
		t.Fatalf("got %q", got)
	}
	if calls != 1 {
		t.Fatalf("check ran %d times, want 1 (plain path)", calls)
	}
}

// Compiled rules outlive garbage collections: compiling them takes about 4,000 allocations, which
// the content benchmarks' allocation budgets would catch on every collection.
func TestMaskKeepsCompiledRulesAcrossGC(t *testing.T) {
	for range 4 * runtime.GOMAXPROCS(0) {
		maskBuiltIn("warm up")
	}
	runtime.GC()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	maskBuiltIn("Thanks, see you tomorrow.")
	runtime.ReadMemStats(&after)
	if n := after.Mallocs - before.Mallocs; n > 100 {
		t.Fatalf("masking a short text after two collections took %d allocations", n)
	}
}

// Masking 4 KB of prose or of digit-dense text, alone and from every CPU at once.
func BenchmarkMaskBuiltIn(b *testing.B) {
	for _, tc := range []struct{ name, text string }{
		{"prose", strings.Repeat("Where is my order? Reach me at jane.doe@example.com or +1 415 555 0100. ", 57)},
		{"digits", strings.Repeat("1 22 333 4444 55555 +1 (2) 3-4 5.6 7:8 ", 105)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				maskBuiltIn(tc.text)
			}
		})
		b.Run(tc.name+"/parallel", func(b *testing.B) {
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					maskBuiltIn(tc.text)
				}
			})
		})
	}
}
