package rudderstackai

import (
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

// Built-in masking of opt-in text (call_reason, capability_detail). The rules are shared with
// the Node.js and Python SDKs through spec/fixtures/redaction-v0.1.json; regexp2 is used because
// the patterns rely on lookbehind, which RE2 lacks. A rule's pattern runs only where a match can
// begin (redact_starts.go), and finds what a scan of the whole text finds. Text that is not plain
// NFKC is also matched in a folded view (format characters dropped, each code point NFKC on its
// own, redact_fold.go): the mask is the union of both views' matches, so nothing the rules mask on
// the text itself is lost.

// maxMaskedCodePoints: longer text is withheld rather than masked.
const maxMaskedCodePoints = 32_000

// redactMatchTimeout bounds each pattern's run over one text; regexp2 backtracks, so a crafted
// text could otherwise hold the caller for seconds.
const redactMatchTimeout = 100 * time.Millisecond

// redactionTimedOut replaces a field whose masking ran out of time: never sent unmasked.
// Identical in Node.js and Python.
const redactionTimedOut = "[redaction timed out]"

type redactRule struct {
	name    string
	pattern string
	token   string
	check   func(string) bool
	keep    bool
	// starts finds where a match can begin (redact_starts.go); the pattern runs only there.
	starts starter
}

var redactRules = []redactRule{
	{name: "pem_private_key", pattern: `-----BEGIN[A-Z0-9 ]*PRIVATE KEY-----(?:[^-]|-(?!----))*(?:-----END[A-Z0-9 ]*PRIVATE KEY-----)?`, token: "secret", starts: literalAt("-----BEGIN", 0)},
	{name: "bearer", pattern: `(?<![A-Za-z0-9_-])[Bb]earer[ \t]+[A-Za-z0-9._~+/-]{16,}=*`, token: "secret", starts: literalAt("earer", 1)},
	{name: "jwt", pattern: `(?<![A-Za-z0-9_-])eyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`, token: "secret", starts: literalAt("eyJ", 0)},
	{name: "openai_anthropic_key", pattern: `(?<![A-Za-z0-9_-])sk-[A-Za-z0-9_-]{16,}`, token: "secret", starts: literalAt("sk-", 0)},
	{name: "stripe_key", pattern: `(?<![A-Za-z0-9_-])(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{10,}`, token: "secret", starts: literalAt("k_", 1)},
	{name: "google_api_key", pattern: `(?<![A-Za-z0-9_-])AIza[0-9A-Za-z_-]{35}(?![0-9A-Za-z_-])`, token: "secret", starts: literalAt("AIza", 0)},
	{name: "google_oauth_token", pattern: `(?<![A-Za-z0-9_-])ya29\.[0-9A-Za-z_-]{20,}`, token: "secret", starts: literalAt("ya29.", 0)},
	{name: "slack_token", pattern: `(?<![A-Za-z0-9_-])xox[abposr]-[A-Za-z0-9-]{10,}`, token: "secret", starts: literalAt("xox", 0)},
	{name: "github_token", pattern: `(?<![A-Za-z0-9_-])gh[pousr]_[A-Za-z0-9]{20,}`, token: "secret", starts: literalAt("gh", 0)},
	{name: "aws_access_key", pattern: `(?<![A-Za-z0-9])(?:AKIA|ASIA)[A-Z0-9]{16}(?![A-Za-z0-9])`, token: "secret", starts: literalAt("IA", 2)},
	{name: "url_password", pattern: `((?<![A-Za-z0-9+.-])[A-Za-z][A-Za-z0-9+.-]*://[^ \t\r\n:/@]*:)[^ \t\r\n/@]+(?=@)`, token: "secret", keep: true, starts: runBefore("://", isSchemeChar, 1, -1)},
	{name: "key_value_secret", pattern: `((?<![A-Za-z0-9_-])(?:[Aa][Pp][Ii][_-]?[Kk][Ee][Yy]|[Aa][Cc][Cc][Ee][Ss][Ss][_-]?[Tt][Oo][Kk][Ee][Nn]|[Aa][Uu][Tt][Hh][_-]?[Tt][Oo][Kk][Ee][Nn]|[Cc][Ll][Ii][Ee][Nn][Tt][_-]?[Ss][Ee][Cc][Rr][Ee][Tt]|[Ss][Ee][Cc][Rr][Ee][Tt][_-]?[Kk][Ee][Yy]|[Tt][Oo][Kk][Ee][Nn]|[Pp][Aa][Ss][Ss][Ww][Oo][Rr][Dd]|[Pp][Aa][Ss][Ss][Ww][Dd]|[Pp][Ww][Dd])["']?[ \t]*[:=][ \t]*["']?)(?:[\uD800-\uDBFF][\uDC00-\uDFFF]|[\uD800-\uDBFF](?![\uDC00-\uDFFF])|(?<![\uD800-\uDBFF])[\uDC00-\uDFFF]|[^ \t\r\n"'&,;\uD800-\uDFFF]){4,}`, token: "secret", keep: true, starts: starter{any: ":=", next: keyValueStarts}},
	{name: "email", pattern: `(?<![A-Za-z0-9._%+\u00C0-\uD7FF-])[A-Za-z0-9._%+\u00C0-\uD7FF-]+@[A-Za-z0-9\u00C0-\uD7FF-]+(?:\.[A-Za-z0-9\u00C0-\uD7FF-]+)*\.[A-Za-z\u00C0-\uD7FF]{2,}`, token: "email", starts: runBefore("@", isEmailLocalChar, 1, -1)},
	{name: "ipv4", pattern: `(?<![A-Za-z0-9.])(?:(?:25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\.){3}(?:25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])(?![0-9]|\.[0-9])`, token: "ip", starts: runBefore(".", isDigit, 1, 3).withAny(anyDigit)},
	{name: "ipv6", pattern: `(?<![A-Za-z0-9:.])(?:[0-9A-Fa-f]{0,4}:){2,7}[0-9A-Fa-f]{0,4}(?![A-Za-z0-9:])`, token: "ip", check: checkIPv6, starts: runBefore(":", isHex, 0, 4)},
	{name: "iban", pattern: `(?<![A-Za-z0-9])[A-Z]{2}[0-9]{2}(?: ?[A-Z0-9]{4}){2,7}(?: ?[A-Z0-9]{1,4})?(?![A-Za-z0-9])`, token: "iban", check: checkIBAN, starts: starter{any: anyDigit, next: ibanStarts}},
	{name: "us_ssn", pattern: `(?<![0-9-])[0-9]{3}-[0-9]{2}-[0-9]{4}(?![0-9-])`, token: "ssn", check: checkSSN, starts: runBefore("-", isDigit, 3, 3).withAny(anyDigit)},
	{name: "card", pattern: `(?<![0-9])[0-9](?:[ -]?[0-9]){12,18}(?![0-9])`, token: "card", check: checkLuhn, starts: starter{any: anyDigit, next: digitRunStarts}},
	{name: "phone", pattern: `(?<![A-Za-z0-9+])(?<![0-9][ .-])(?:\+[0-9]{1,3}(?:[ .-]?(?:\([0-9]{1,4}\)|[0-9]{1,4})){2,6}|(?:\([0-9]{2,4}\)[ .-]?|[0-9]{2,4}[ .-])[0-9]{3,4}[ .-][0-9]{3,4}|[0-9]{4,5}[ .-][0-9]{5,6})(?![0-9A-Za-z]|[ .-][0-9])`, token: "phone", check: checkPhone, starts: starter{any: anyDigit, next: phoneStarts}},
	// Runs after phone and card, so it only takes an SSN with a lone trailing hyphen they did not take.
	{name: "us_ssn_trailing_hyphen", pattern: `(?<![0-9-])[0-9]{3}-[0-9]{2}-[0-9]{4}(?=-(?![0-9]))`, token: "ssn", check: checkSSN, starts: runBefore("-", isDigit, 3, 3).withAny(anyDigit)},
	// Last, so a number the phone rule took keeps [phone]: a card followed by a separated 1-2 digit group (an expiry month).
	{name: "card_trailing_group", pattern: `(?<![0-9])[0-9](?:[ -]?[0-9]){12,18}(?![0-9])`, token: "card", check: checkCardTrailingGroup, starts: starter{any: anyDigit, next: digitRunStarts}},
	// AI provider keys added after the rules above, so nothing those rules mask changes.
	{name: "groq_api_key", pattern: `(?<![A-Za-z0-9_-])gsk_[A-Za-z0-9]{52,}`, token: "secret", starts: literalAt("gsk_", 0)},
	{name: "xai_api_key", pattern: `(?<![A-Za-z0-9_-])xai-[A-Za-z0-9_]{80,}`, token: "secret", starts: literalAt("xai-", 0)},
	{name: "huggingface_token", pattern: `(?<![A-Za-z0-9_-])hf_[A-Za-z0-9]{34,}`, token: "secret", starts: literalAt("hf_", 0)},
	// The key rules above, after one '_' that follows none of [A-Za-z0-9_-] (a key in Markdown emphasis).
	// Last, so nothing the rules above mask changes.
	{name: "key_after_underscore", pattern: `(?<=_)(?<![A-Za-z0-9_-]_)(?:[Bb]earer[ \t]+[A-Za-z0-9._~+/-]{16,}=*|eyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+|sk-[A-Za-z0-9_-]{16,}|(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{10,}|AIza[0-9A-Za-z_-]{35}(?![0-9A-Za-z-]|_[0-9A-Za-z_-])|ya29\.[0-9A-Za-z_-]{20,}|xox[abposr]-[A-Za-z0-9-]{10,}|gh[pousr]_[A-Za-z0-9]{20,}|gsk_[A-Za-z0-9]{52,}|xai-[A-Za-z0-9_]{80,}|hf_[A-Za-z0-9]{34,})`, token: "secret", starts: starter{all: "_", next: afterLoneUnderscore}},
}

func compileRules() []*regexp2.Regexp {
	out := make([]*regexp2.Regexp, len(redactRules))
	for i, r := range redactRules {
		out[i] = regexp2.MustCompile(`\G(?:`+r.pattern+`)`, regexp2.None)
		out[i].MatchTimeout = redactMatchTimeout * raceSlowdown
	}
	return out
}

// ruleCopies holds GOMAXPROCS copies of the compiled rules, each compiled on first use and kept,
// and masking calls take turns over them: regexp2 takes a lock on the Regexp for every match call,
// and goroutines masking at once with one copy queue on it.
var (
	ruleCopies = make([]atomic.Pointer[[]*regexp2.Regexp], runtime.GOMAXPROCS(0))
	ruleTurn   atomic.Uint32
)

func builtInRules() []*regexp2.Regexp {
	c := &ruleCopies[ruleTurn.Add(1)%uint32(len(ruleCopies))]
	if rules := c.Load(); rules != nil {
		return *rules
	}
	rules := compileRules()
	c.CompareAndSwap(nil, &rules)
	return *c.Load()
}

func digits(s string) string {
	var b strings.Builder
	for _, c := range s {
		if c >= '0' && c <= '9' {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func checkLuhn(m string) bool {
	ds := digits(m)
	sum := 0
	for i := 0; i < len(ds); i++ {
		d := int(ds[len(ds)-1-i] - '0')
		if i%2 == 1 {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}

// A separated 1-2 digit group after a Luhn-valid card of at least 13 digits.
func checkCardTrailingGroup(m string) bool {
	n := len(m)
	for _, k := range []int{3, 2} { // leftmost separator wins, as in /[ -][0-9]{1,2}$/
		if n >= k && (m[n-k] == ' ' || m[n-k] == '-') && isDigits(m[n-k+1:]) {
			head := m[:n-k]
			return len(digits(head)) >= 13 && checkLuhn(head)
		}
	}
	return false
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// Exactly 8 groups, or fewer with a single "::".
func checkIPv6(m string) bool {
	if !strings.ContainsAny(m, "0123456789abcdefABCDEF") {
		return false
	}
	halves := strings.Split(m, "::")
	if len(halves) > 2 {
		return false
	}
	var parts []string
	for _, h := range halves {
		if h != "" {
			parts = append(parts, strings.Split(h, ":")...)
		}
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
	}
	if len(halves) == 2 {
		return len(parts) <= 7
	}
	return len(parts) == 8
}

func checkPhone(m string) bool {
	n := len(digits(m))
	if strings.HasPrefix(m, "+") {
		return n >= 9 && n <= 15
	}
	return n >= 10 && n <= 12
}

// Area 000, 666 and 900-999, group 00 and serial 0000 are never issued.
func checkSSN(m string) bool {
	p := strings.Split(m, "-")
	return len(p) == 3 && p[0] != "000" && p[0] != "666" && !strings.HasPrefix(p[0], "9") && p[1] != "00" && p[2] != "0000"
}

// ISO 13616: country and check digits moved to the end, letters as 10..35, mod 97 is 1.
func checkIBAN(m string) bool {
	compact := strings.ReplaceAll(m, " ", "")
	if len(compact) < 15 || len(compact) > 34 {
		return false
	}
	rest := 0
	for _, c := range compact[4:] + compact[:4] {
		if c >= 'A' && c <= 'Z' {
			v := int(c - 55)
			rest = (rest*100 + v) % 97
		} else {
			rest = (rest*10 + int(c-'0')) % 97
		}
	}
	return rest == 1
}

// maskBuiltIn replaces emails, phone numbers, cards, IPs, IDs and keys/tokens with tokens. When a
// pattern runs out of time the whole text becomes redactionTimedOut (reported).
func maskBuiltIn(text string) string { return maskWith(redactRules, builtInRules(), text) }

func maskWith(rules []redactRule, compiled []*regexp2.Regexp, text string) string {
	if isFolded(text) {
		return maskPlain(rules, compiled, text)
	}
	fv := foldedView(text)
	if string(fv.chars) == text { // whole-string NFKC differs, but no code point folds on its own
		return maskPlain(rules, compiled, text)
	}
	folded, ok := fv.spans(rules, compiled)
	if !ok {
		return redactionTimedOut
	}
	if len(folded) == 0 {
		return maskPlain(rules, compiled, text)
	}
	own, ok := ownView(text).spans(rules, compiled)
	if !ok {
		return redactionTimedOut
	}
	return applySpans(text, mergeSpans(own, folded))
}

// maskPlain runs each rule over the previous rule's output, on the text as written. Like
// regexp2's ReplaceFunc, a rule with any match rebuilds the text from its runes, so invalid UTF-8
// becomes U+FFFD once a rule matches.
func maskPlain(rules []redactRule, compiled []*regexp2.Regexp, text string) string {
	chars := []rune(text)
	have := asciiIn(chars)
	var next []rune
	changed := false
	for i := range rules {
		r := &rules[i]
		if !r.starts.possible(have) {
			continue
		}
		next = next[:0]
		prev, matched := 0, false
		err := eachMatch(r, compiled[i], chars, func(m *regexp2.Match) {
			matched = true
			a, b := m.Index, m.Index+m.Length
			next = append(next, chars[prev:a]...)
			prev = b
			if r.check != nil && !r.check(string(chars[a:b])) {
				next = append(next, chars[a:b]...)
				return
			}
			if r.keep {
				g := m.GroupByNumber(1)
				next = append(next, chars[g.Index:g.Index+g.Length]...)
			}
			next = append(next, '[')
			for _, c := range r.token {
				next = append(next, c)
			}
			next = append(next, ']')
		})
		if err != nil {
			report(KindRedactionTimeout, "redaction pattern "+r.name, err)
			return redactionTimedOut
		}
		if matched {
			next = append(next, chars[prev:]...)
			chars, next = next, chars
			changed = true
		}
	}
	if !changed {
		return text
	}
	return string(chars)
}

func hasSensitive(text string) bool { return maskBuiltIn(text) != text }

// MaskText masks text with the built-in patterns, the ones that mask captured text: emails, phone
// numbers, payment cards, IP addresses, IDs and API keys or tokens become [email], [phone], [card],
// [ip], [ssn], [iban] and [secret]. Use it on free text you send yourself, such as what a
// [ToolEventRule]'s Properties returns: the SDK sends those properties as returned. It ignores
// [WithRedaction] and the redact hooks. ok is false when the text is over 32,000 code points: do
// not send it. A text whose masking runs out of time comes back as "[redaction timed out]".
func MaskText(text string) (masked string, ok bool) {
	if utf8.RuneCountInString(text) > maxMaskedCodePoints {
		return "", false
	}
	return maskBuiltIn(text), true
}
