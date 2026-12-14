package rudderstackai

import (
	"fmt"
	"slices"
	"time"

	"github.com/dlclark/regexp2"
)

// A starter finds where a rule's matches can begin, so the rule's pattern, anchored with \G, runs
// only there. next(chars, from) returns the first position at or after from where a match can
// begin, or -1. It may return positions where none does (the pattern decides) but never skips one
// where one does; TestRuleStartsCoverEveryMatch checks that against the pattern. Several rely on
// the pattern's lookbehind: a match cannot begin inside a run of characters it rejects, only at the
// run's start.
//
// all and any name ASCII characters every match has: all of all, and one of any when set. A text
// without them skips the rule. They are checked once, on the text before any replacement: a
// replacement only adds a bracketed token, which holds none of the any characters and cannot
// complete an all literal.
type starter struct {
	all, any string
	next     func(chars []rune, from int) int
}

const anyDigit = "0123456789"

func (s starter) withAny(chars string) starter { s.any = chars; return s }

// asciiSet records which ASCII characters a text has.
type asciiSet [128]bool

func asciiIn(chars []rune) (set asciiSet) {
	for _, c := range chars {
		if c < 128 {
			set[c] = true
		}
	}
	return set
}

// possible: a text with these characters may hold a match.
func (s starter) possible(set asciiSet) bool {
	for i := 0; i < len(s.all); i++ {
		if !set[s.all[i]] {
			return false
		}
	}
	if s.any == "" {
		return true
	}
	for i := 0; i < len(s.any); i++ {
		if set[s.any[i]] {
			return true
		}
	}
	return false
}

// eachMatch passes rule r's matches in chars to fn in order: the matches a scan of the whole text
// with the rule's pattern finds, those its check rejects included. re is the pattern anchored
// with \G, tried only where r.starts says a match can begin.
//
// Each search for the next match, all the starts it tries together, gets the time one regexp2 scan
// got: re.MatchTimeout plus up to regexp2.DefaultClockPeriod, as regexp2 reads a clock that ticks
// that often. A search past that time fails however it ends, with a match or without. The error
// names the limit only: regexp2's own quotes the whole text, and it goes to the app's onError.
func eachMatch(r *redactRule, re *regexp2.Regexp, chars []rune, fn func(*regexp2.Match)) error {
	searching := time.Now()
	timedOut := func() bool { return time.Since(searching)-regexp2.DefaultClockPeriod > re.MatchTimeout }
	for at := 0; ; {
		p := r.starts.next(chars, at)
		if p < 0 {
			if timedOut() {
				return fmt.Errorf("match timeout after %v", re.MatchTimeout)
			}
			return nil
		}
		m, err := re.FindRunesMatchStartingAt(chars, p)
		if err != nil || timedOut() {
			return fmt.Errorf("match timeout after %v", re.MatchTimeout)
		}
		if m == nil {
			at = p + 1
			continue
		}
		fn(m)
		at = max(m.Index+m.Length, p+1)
		searching = time.Now()
	}
}

func indexRunes(chars []rune, lit []rune, from int) int {
	for q := from; q+len(lit) <= len(chars); q++ {
		if chars[q] == lit[0] && slices.Equal(chars[q:q+len(lit)], lit) {
			return q
		}
	}
	return -1
}

// literalAt: every match has lit off characters after its start.
func literalAt(lit string, off int) starter {
	l := []rune(lit)
	return starter{all: lit, next: func(chars []rune, from int) int {
		if q := indexRunes(chars, l, from+off); q >= 0 {
			return q - off
		}
		return -1
	}}
}

// runBefore: every match begins with a run of in characters, minLen to maxLen long (maxLen < 0:
// no limit), followed by lit, and its lookbehind rejects in characters before the run.
func runBefore(lit string, in func(rune) bool, minLen, maxLen int) starter {
	l := []rune(lit)
	return starter{all: lit, next: func(chars []rune, from int) int {
		for q := from; ; q++ {
			if q = indexRunes(chars, l, q); q < 0 {
				return -1
			}
			s := q
			for s > 0 && in(chars[s-1]) && (maxLen < 0 || q-s <= maxLen) {
				s--
			}
			if n := q - s; s >= from && n >= minLen && (maxLen < 0 || n <= maxLen) {
				return s
			}
		}
	}}
}

// keyValueStarts: a key_value_secret match begins with the word just before a ':' or '=', past
// blanks and one quote.
func keyValueStarts(chars []rune, from int) int {
	for q := from; q < len(chars); q++ {
		if chars[q] != ':' && chars[q] != '=' {
			continue
		}
		e := q
		for e > 0 && (chars[e-1] == ' ' || chars[e-1] == '\t') {
			e--
		}
		if e > 0 && (chars[e-1] == '"' || chars[e-1] == '\'') {
			e--
		}
		s := e
		for s > 0 && isWordChar(chars[s-1]) {
			s--
		}
		if s < e && s >= from {
			return s
		}
	}
	return -1
}

// afterLoneUnderscore: a match begins right after a '_' that follows none of [A-Za-z0-9_-].
func afterLoneUnderscore(chars []rune, from int) int {
	for p := max(from, 1); p < len(chars); p++ {
		if chars[p-1] == '_' && (p == 1 || !isWordChar(chars[p-2])) {
			return p
		}
	}
	return -1
}

// digitRunStarts: a card match begins with a digit after a non-digit.
func digitRunStarts(chars []rune, from int) int {
	for p := from; p < len(chars); p++ {
		if isDigit(chars[p]) && (p == 0 || !isDigit(chars[p-1])) {
			return p
		}
	}
	return -1
}

// phoneStarts: a phone match begins with a digit, '+' or '(' after none of [A-Za-z0-9+].
func phoneStarts(chars []rune, from int) int {
	for p := from; p < len(chars); p++ {
		if c := chars[p]; (isDigit(c) || c == '+' || c == '(') && (p == 0 || !isAlnum(chars[p-1]) && chars[p-1] != '+') {
			return p
		}
	}
	return -1
}

// ibanStarts: an IBAN match begins with two capital letters and two digits.
func ibanStarts(chars []rune, from int) int {
	for d := from + 2; d+1 < len(chars); d++ {
		if isDigit(chars[d]) && isUpper(chars[d-1]) && isUpper(chars[d-2]) && isDigit(chars[d+1]) {
			return d - 2
		}
	}
	return -1
}

func isDigit(c rune) bool { return c >= '0' && c <= '9' }
func isUpper(c rune) bool { return c >= 'A' && c <= 'Z' }
func isAlnum(c rune) bool { return isDigit(c) || isUpper(c) || c >= 'a' && c <= 'z' }
func isHex(c rune) bool   { return isDigit(c) || c >= 'A' && c <= 'F' || c >= 'a' && c <= 'f' }

// [A-Za-z0-9_-]
func isWordChar(c rune) bool { return isAlnum(c) || c == '_' || c == '-' }

// [A-Za-z0-9+.-]
func isSchemeChar(c rune) bool { return isAlnum(c) || c == '+' || c == '.' || c == '-' }

// [A-Za-z0-9._%+\u00C0-\uD7FF-]
func isEmailLocalChar(c rune) bool {
	return isAlnum(c) || c == '.' || c == '_' || c == '%' || c == '+' || c == '-' || c >= 0xC0 && c <= 0xD7FF
}
