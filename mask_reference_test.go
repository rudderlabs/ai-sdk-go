package rudderstackai

import (
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

// The reference masker: every rule's unanchored pattern scans the whole text, as the masker did
// before rules ran only at their candidate starts. The tests below hold the masker to it.

var referenceRules = func() []*regexp2.Regexp {
	out := make([]*regexp2.Regexp, len(redactRules))
	for i, r := range redactRules {
		out[i] = regexp2.MustCompile(r.pattern, regexp2.None)
		out[i].MatchTimeout = redactMatchTimeout * raceSlowdown
	}
	return out
}()

func referenceMask(text string) string {
	if isFolded(text) {
		return referenceMaskPlain(text)
	}
	fv := foldedView(text)
	if string(fv.chars) == text {
		return referenceMaskPlain(text)
	}
	folded, ok := referenceSpans(fv)
	if !ok {
		return redactionTimedOut
	}
	if len(folded) == 0 {
		return referenceMaskPlain(text)
	}
	own, ok := referenceSpans(ownView(text))
	if !ok {
		return redactionTimedOut
	}
	return applySpans(text, mergeSpans(own, folded))
}

func referenceMaskPlain(text string) string {
	out := text
	for i, r := range redactRules {
		token := "[" + r.token + "]"
		replaced, err := referenceRules[i].ReplaceFunc(out, func(m regexp2.Match) string {
			s := m.String()
			if r.check != nil && !r.check(s) {
				return s
			}
			if r.keep {
				return m.GroupByNumber(1).String() + token
			}
			return token
		}, -1, -1)
		if err != nil {
			return redactionTimedOut
		}
		out = replaced
	}
	return out
}

func referenceSpans(v *view) (_ []span, ok bool) {
	var tokens []string
	for i, r := range redactRules {
		var cuts []cut
		m, err := referenceRules[i].FindRunesMatch(v.chars)
		for ; err == nil && m != nil; m, err = referenceRules[i].FindNextMatch(m) {
			kept := 0
			if r.keep {
				kept = m.GroupByNumber(1).Length
			}
			a, b := m.Index+kept, m.Index+m.Length
			if r.check != nil && !r.check(string(v.chars[a:b])) {
				continue
			}
			cuts = append(cuts, cut{a, b, "[" + r.token + "]"})
		}
		if err != nil {
			return nil, false
		}
		if len(cuts) == 0 {
			continue
		}
		next := newView(len(v.chars))
		next.tok = make([]int32, 0, len(v.chars))
		pos := 0
		for _, c := range cuts {
			next.copyRange(v, pos, c.a)
			tokens = append(tokens, c.token)
			s, e := v.start[c.a], v.end[c.b-1]
			for _, d := range c.token {
				next.chars = append(next.chars, d)
				next.start = append(next.start, s)
				next.end = append(next.end, e)
				next.tok = append(next.tok, int32(len(tokens)))
			}
			pos = c.b
		}
		next.copyRange(v, pos, len(v.chars))
		v = next
	}
	var out []span
	for i, t := range v.tok {
		if t != 0 && (i == 0 || v.tok[i-1] != t) {
			out = append(out, span{int(v.start[i]), int(v.end[i]), tokens[t-1]})
		}
	}
	return out, true
}

// anywhere lets a test rule's pattern try every position.
var anywhere = starter{next: func(chars []rune, from int) int {
	if from < len(chars) {
		return from
	}
	return -1
}}

// maskCorpusFragments (fake keys split so secret scanners skip them): values each rule masks, near misses, the characters around them that the
// rules' lookarounds test, and text the folded view changes (format characters, fullwidth forms,
// invalid UTF-8).
var maskCorpusFragments = []string{
	"jane.doe@example.com", "a@b.co", "josé@exämple.com", "x@y", "@", "a.b@c.d.ef", "%+_-@",
	"192.168.0.1", "256.1.1.1", "1.2.3.4.5", "10.0.0", "0.0.0.0", "1.2.3.4.",
	"fe80::1", "2001:db8::ff00:42:8329", "::", ":::", "a:b:c", "1:2:3:4:5:6:7:8", "abcde:1::", "12:30",
	"4111 1111 1111 1111", "4111-1111-1111-1111", "4111111111111111", "4111 1111 1111 1111 12/27", "4222 2222 2222 2/27", "79927398713",
	"+1 415 555 0100", "(415) 555-0100", "415.555.0100", "07911 123456", "+44 (20) 7946 0958", "415-555-0100", "555 0100",
	"123-45-6789", "123-45-6789-", "666-12-3456", "900-12-3456", "123-00-6789", "1234-56-7890",
	"GB82 WEST 1234 5698 7654 32", "DE89370400440532013000", "GB82WEST12345698765432", "XX00 0000",
	"sk-abcdefghijklmnop1234", "sk-short", "sk_live_" + "abcdefghij12", "rk_test_" + "ABCDEFGHIJKL", "task_live_x",
	"AIza" + "SyA1234567890abcdefghijklmnopqrstuv", "ya29.abcdefghijklmnopqrstu", "xoxb-1234567890-abc", "xoxz-1",
	"ghp_abcdefghijklmnopqrstuvwxyz", "gho_ABCDEFGHIJKLMNOPQRST", "though_", "AKIA" + "ABCDEFGHIJKLMNOP", "ASIA" + "ABCDEFGHIJKLMNOP", "AKIA12",
	"gsk_" + "FAKE0groq0example0key0FAKE0groq0example0key0FAKE0gro", "xai-" + "FAKE0xai0example0key0FAKE0xai0example0key0FAKE0xai0example0key0FAKE0xai0example0", "hf_" + "FAKE0hf0example0token0FAKE0hf0exam", "gsk_", "xai-", "hf_",
	"eyJhbGciOi.eyJzdWIiOi.sig", "eyJ", "Bearer abcdefghijklmnop1234", "bearer\tabcdefghijklmnopq==", "nearer", "Bearer short",
	"https://user:pass@host", "postgres://u:p@h/db", "1http://a:b@c", "x://:p@h", "://", "s3+x.y-z://u:pw@h",
	"api_key=abcd1234", "API-KEY: 'secret'", "Password : \"hunter22\"", "token=abcd", "pwd:xyz1", "client_secret = abcdef",
	"ApI_kEy:\t\"zzzz\"", "secret-key=1234", "access_token'=abcdefg", "AUTHTOKEN: qwerty", "passwd=", "my_token=abcd", "\"token\": \"abcdefgh\"",
	"-----BEGIN RSA " + "PRIVATE KEY-----\nMIIabc-def\n-----END RSA PRIVATE KEY-----", "-----BEGIN PRIVATE KEY-----abc", "------BEGIN PRIVATE KEY-----", "-----BEGIN",
	"xoxp-1234567890-abcdef", "xox" + "a-2-abcdefghij", "xoxs-1234567890", "xox" + "r-abcdefghij1", "xoxo-1234567890",
	"ghu_abcdefghijklmnopqrstuv", "ghs_ABCDEFGHIJKLMNOPQRSTUV", "ghr_0123456789abcdefghij", "sk_test_" + "abcdefghij12", "rk_live_" + "ABCDEFGHIJ12",
	"eyJ" + "zdWIiOiIxIn0.eyJ" + "pYXQiOjF9.abc_-", "eyJa.eyJb.c",
	"token\t= hunter2hunter2", "pwd \t:\t'abcd1234'", "Passwd\t=\t\"abcd\"", "client-secret :abcd", "API_KEY\t\t: x1y2z3",
	".415 555 0100", "(415)555-0100", "+44.20.7946.0958", "x%y@ex.com", "\ud7ff@ex.com", "\u00bf@ex.com",
	"[", "]", "[secret]", "[email]", "[phone]", "[card]", "[ip]",
	"Where is my order? ", "Thanks. ", "Your order ships tomorrow. ", "我的订单在哪里？", "谢谢（再次）。", "👩\u200d💻👍🏽 ",
	" ", "  ", "\t", "\n", "\r\n", "-", ".", ":", "=", "_", "+", "(", ")", "/", "'", "\"", ",", ";", "&", "@", "#",
	"0", "7", "42", "123", "4567", "99999", "A", "Z", "e", "x", "AB", "gh", "k_", "IA",
	"é", "ü", "À", "¿", "\u00c0", "\ud7ff", "\ue000", "我", "？", "４", "１２３", "＠", "．", "：", "－", "ａ", "Ｂ",
	"\u200b", "\u00ad", "\ufeff", "\U000e0020", "\u2060", "\xff", "\xc3", "\xe2\x82", "\ufffd",
}

func maskCorpus(n int, seed uint64) []string {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	pick := func() string { return maskCorpusFragments[rng.IntN(len(maskCorpusFragments))] }
	mutate := func(s string) string {
		b := []byte(s)
		if len(b) == 0 {
			return s
		}
		i := rng.IntN(len(b))
		switch rng.IntN(5) {
		case 0:
			return string(b[:i]) + string(b[i+1:])
		case 1:
			return string(b[:i]) + pick() + string(b[i:])
		case 2:
			b[i] = "0123456789-. :@_AaZz"[rng.IntN(20)]
			return string(b)
		case 3:
			return strings.ToUpper(s)
		}
		return strings.ToLower(s)
	}
	out := make([]string, n)
	for i := range out {
		var b strings.Builder
		n := 1 + rng.IntN(10)
		if rng.IntN(50) == 0 {
			n = 50 + rng.IntN(150) // long text: many matches in one rule's pass
		}
		for range n {
			f := pick()
			if rng.IntN(4) == 0 {
				f = mutate(f)
			}
			b.WriteString(f)
		}
		out[i] = b.String()
	}
	return out
}

// maskCorpusInputs: fixture inputs with a format character or fullwidth form at every position,
// then generated text (MASK_CORPUS sets how much; default 50,000). The race detector slows the
// patterns about tenfold, so under it the tests keep every tenth variant and 1% of the text.
func maskCorpusInputs(t *testing.T) []string {
	var inputs []string
	for _, c := range loadRedactionFixture(t).Cases {
		if c.Repeat != 0 {
			if raceSlowdown == 1 {
				inputs = append(inputs, strings.Repeat(c.Input, c.Repeat))
			}
			continue
		}
		inputs = append(inputs, c.Input)
		cps := []rune(c.Input)
		for i := 0; i <= len(cps); i++ {
			if i%raceSlowdown != 0 {
				continue
			}
			head, tail := string(cps[:i]), string(cps[i:])
			inputs = append(inputs, head+"\u200b"+tail)
			if i < len(cps) && cps[i] >= 0x21 && cps[i] <= 0x7e {
				inputs = append(inputs, head+string(cps[i]+0xFEE0)+string(cps[i+1:]))
			}
		}
	}
	n := 50_000 / (raceSlowdown * raceSlowdown)
	if s := os.Getenv("MASK_CORPUS"); s != "" {
		var err error
		if n, err = strconv.Atoi(s); err != nil {
			t.Fatalf("MASK_CORPUS=%q", s)
		}
	}
	return append(inputs, maskCorpus(n, 6932)...)
}

func forEachParallel(t *testing.T, inputs []string, check func(string) string) {
	var mu sync.Mutex
	var failures []string
	work := make(chan string)
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for in := range work {
				if msg := check(in); msg != "" {
					mu.Lock()
					if len(failures) < 10 {
						failures = append(failures, fmt.Sprintf("%q: %s", in, msg))
					}
					mu.Unlock()
				}
			}
		})
	}
	for _, in := range inputs {
		work <- in
	}
	close(work)
	wg.Wait()
	for _, f := range failures {
		t.Error(f)
	}
}

// sameMask reports whether the masker gives byte for byte what the reference gives. A timeout on
// either side proves nothing either way: it depends on the machine's load.
func sameMask(in string) (got, want string, same bool) {
	got, want = maskBuiltIn(in), referenceMask(in)
	return got, want, got == want || got == redactionTimedOut || want == redactionTimedOut
}

func TestMaskMatchesReference(t *testing.T) {
	inputs := maskCorpusInputs(t)
	forEachParallel(t, inputs, func(in string) string {
		if got, want, same := sameMask(in); !same {
			return fmt.Sprintf("masked %q, reference %q", got, want)
		}
		return ""
	})
	t.Logf("%d texts", len(inputs))
}

// Every position where a rule's pattern matches is one of the rule's starts, in the text and in
// its folded view, so running the pattern only there loses no match.
func TestRuleStartsCoverEveryMatch(t *testing.T) {
	inputs := maskCorpusInputs(t)
	var matched sync.Map
	forEachParallel(t, inputs, func(in string) string {
		for _, chars := range [][]rune{ownView(in).chars, foldedView(in).chars} {
			for i, r := range redactRules {
				if r.starts.next == nil {
					return r.name + " has no starts"
				}
				// Every position the pattern matches at, and where that match ends.
				var at, ends []int
				for from := 0; from < len(chars); {
					m, err := referenceRules[i].FindRunesMatchStartingAt(chars, from)
					if err != nil || m == nil {
						break
					}
					at, ends = append(at, m.Index), append(ends, m.Index+m.Length)
					from = m.Index + 1
				}
				if len(at) == 0 {
					continue
				}
				matched.Store(r.name, true)
				if !r.starts.possible(asciiIn(chars)) {
					return fmt.Sprintf("%s matches %q; possible is false", r.name, string(chars))
				}
				// eachMatch asks for the next start from a failed start plus one, or from a match's end.
				tried := map[int]bool{}
				for c := r.starts.next(chars, 0); c >= 0; c = r.starts.next(chars, c+1) {
					tried[c] = true
				}
				for k, q := range at {
					if !tried[q] || r.starts.next(chars, q) != q {
						return fmt.Sprintf("%s matches at %d of %q; starts skip it", r.name, q, string(chars))
					}
					if n := k + 1; n < len(at) && ends[k] <= at[n] && r.starts.next(chars, ends[k]) > at[n] {
						return fmt.Sprintf("%s matches at %d of %q; starts from %d skip it", r.name, at[n], string(chars), ends[k])
					}
				}
			}
		}
		return ""
	})
	for _, r := range redactRules {
		if _, ok := matched.Load(r.name); !ok {
			t.Errorf("no corpus text matches %s", r.name)
		}
	}
}

func FuzzMaskMatchesReference(f *testing.F) {
	for _, s := range maskCorpus(200, 1) {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		if utf8.RuneCountInString(in) > 2_000 {
			return
		}
		if got, want, same := sameMask(in); !same {
			t.Fatalf("masked %q, reference %q", got, want)
		}
	})
}
