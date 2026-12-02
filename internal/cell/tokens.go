package cell

import (
	"cmp"
	"maps"
	"math"
	"regexp/syntax"
	"slices"
	"strings"
	"sync"

	ahocorasick "github.com/BobuSumisu/aho-corasick"
	"github.com/spf13/viper"
	"github.com/zricethezav/gitleaks/v8/config"
)

// Tokens are secrets told by their form, whatever name they are under
// (ghp_..., xoxb-..., AKIA..., a JWT, a random value under FOO_KEY):
// gitleaks' default rules (MIT), reached only here (guardrail 9). The match
// follows gitleaks' detector: a keyword prefilter, the rule's pattern, its
// secret group, an entropy floor and the allowlists (E-202).
// ponytail: no decode pass, so a base64-encoded token stays; add gitleaks'
// codec when one turns up.
var tokens = sync.OnceValue(func() *tokenRules {
	// A viper of our own: gitleaks' loader sets the global one.
	v := viper.New()
	v.SetConfigType("toml")
	var vc config.ViperConfig
	if err := v.ReadConfig(strings.NewReader(config.DefaultConfig)); err != nil {
		panic("token rules: " + err.Error())
	}
	if err := v.Unmarshal(&vc); err != nil {
		panic("token rules: " + err.Error())
	}
	cfg, err := vc.Translate()
	if err != nil {
		panic("token rules: " + err.Error())
	}
	keywords := slices.Sorted(maps.Keys(cfg.Keywords))
	t := &tokenRules{
		allow:    cfg.Allowlists,
		keywords: len(keywords),
		trie:     ahocorasick.NewTrieBuilder().AddStrings(keywords).Build(),
	}
	for _, id := range cfg.OrderedRules {
		// A rule on file paths alone has no pattern for text; a Secret's
		// data goes by its object (secretDocs), where gitleaks' pattern
		// reaches into the objects beside it.
		r := cfg.Rules[id]
		if r.Regex == nil || id == "kubernetes-secret-yaml" {
			continue
		}
		var kws []int
		for _, k := range r.Keywords {
			if i, ok := slices.BinarySearch(keywords, k); ok {
				kws = append(kws, i)
			}
		}
		// gitleaks runs a rule on the whole text once a keyword is in it. A
		// window near the keyword is enough only when every match holds
		// one: airtable's PAT has it in no part of the token, Sourcegraph's
		// has a bare form beside sgp_.
		re, err := syntax.Parse(r.Regex.String(), syntax.Perl)
		if err != nil {
			panic("token rules: " + err.Error())
		}
		keyed := hasKeyword(r.Regex.String(), r.Keywords)
		t.rules = append(t.rules, tokenRule{r, kws, keyed && !bareBranch(re, r.Keywords), keyed})
	}
	return t
})

type tokenRules struct {
	rules    []tokenRule
	allow    []*config.Allowlist
	keywords int
	trie     *ahocorasick.Trie
}

// tokenRule is a rule with its keywords as numbers of the trie's patterns;
// keyed when a keyword is in its pattern, near when in every match.
type tokenRule struct {
	config.Rule
	keywords    []int
	near, keyed bool
}

// hasKeyword is whether one of keywords is in pattern src.
func hasKeyword(src string, keywords []string) bool {
	src = strings.ToLower(strings.ReplaceAll(src, `\`, ""))
	return slices.ContainsFunc(keywords, func(k string) bool { return strings.Contains(src, k) })
}

// bareBranch is whether re has an alternative with no text of its own
// beside one with a keyword: Sourcegraph's 40 hex digits beside sgp_.
func bareBranch(re *syntax.Regexp, keywords []string) bool {
	if re.Op == syntax.OpAlternate &&
		slices.ContainsFunc(re.Sub, func(s *syntax.Regexp) bool { return hasKeyword(s.String(), keywords) }) &&
		slices.ContainsFunc(re.Sub, func(s *syntax.Regexp) bool { return !hasLiteral(s) }) {
		return true
	}
	return slices.ContainsFunc(re.Sub, func(s *syntax.Regexp) bool { return bareBranch(s, keywords) })
}

func hasLiteral(re *syntax.Regexp) bool {
	return re.Op == syntax.OpLiteral || slices.ContainsFunc(re.Sub, hasLiteral)
}

// keywordReach and keywordLines are how far from a keyword a rule's match
// may reach: every default rule ends its match within 300 characters of its
// keyword (kubernetes-secret-yaml) or five lines below it (curl, however
// long its body). A window is whole lines, so a token on one line is found
// at any length.
const (
	keywordReach = 1024
	keywordLines = 5
)

// withholdTokens replaces the tokens in text with <withheld>.
func withholdTokens(text string) string { return scanTokens(text, text, false) }

// valueTokens is withholdTokens for a value cut from its document: the keys
// around it are gone, so a rule whose keyword lies outside its token
// (airtable's PAT under airtable.pat) runs without the keyword.
func valueTokens(text string) string { return scanTokens(text, text, true) }

// scanTokens is withholdTokens for text cut from source: a rule whose
// keyword lies outside its token runs when source has the keyword, which a
// value withheld by its name may have taken from text (credentials: airtable).
func scanTokens(text, source string, cut bool) string {
	t := tokens()
	at := t.keywordsAt(text)
	far := at
	if source != text {
		far = t.keywordsAt(source)
	}
	var spans [][2]int
	l := lineIndex(text)
	whole := [][2]int{{0, len(text)}}
	for _, r := range t.rules {
		// A rule runs only near its keywords, the bytes a regexp costs.
		windows := whole
		if len(r.keywords) > 0 {
			var pos []int
			for _, k := range r.keywords {
				if r.near {
					pos = append(pos, at[k]...)
				} else {
					pos = append(pos, far[k]...)
				}
			}
			// A value cut from its keys needs no keyword only for a rule that
			// has it in no form of its token (airtable's PAT); Sourcegraph's
			// bare form, without its keyword, reads like a commit hash.
			if len(pos) == 0 && (r.keyed || !cut) {
				continue
			}
			if len(pos) > 0 && r.near {
				slices.Sort(pos)
				windows = around(l, pos, keywordReach)
			}
		}
		for _, w := range windows {
			spans = ruleSpans(t, r, text, l, w, spans)
		}
	}
	if len(spans) == 0 {
		return text
	}
	// Rules overlap: one pass over the spans in order of where they start
	// gives the same text whatever order the rules found them in.
	slices.SortFunc(spans, func(a, b [2]int) int { return cmp.Compare(a[0], b[0]) })
	merged := spans[:1]
	for _, sp := range spans[1:] {
		if last := &merged[len(merged)-1]; sp[0] <= last[1] {
			last[1] = max(last[1], sp[1])
		} else {
			merged = append(merged, sp)
		}
	}
	var b strings.Builder
	pos := 0
	for _, sp := range merged {
		b.WriteString(text[pos:sp[0]])
		b.WriteString("<withheld>")
		pos = sp[1]
	}
	b.WriteString(text[pos:])
	return b.String()
}

// keywordsAt is where each of the trie's keywords starts in text, by its
// number.
func (t *tokenRules) keywordsAt(text string) [][]int {
	// Lower case in place of strings.ToLower, which can change the length of
	// a non-ASCII text and so where its keywords are.
	lower := []byte(text)
	for i, c := range lower {
		if 'A' <= c && c <= 'Z' {
			lower[i] = c + 'a' - 'A'
		}
	}
	at := make([][]int, t.keywords)
	t.trie.Walk(lower, func(end, n, p int64) bool {
		at[p] = append(at[p], int(end-n+1))
		return true
	})
	return at
}

// ruleSpans adds to spans where rule r finds a secret in window w of text.
func ruleSpans(t *tokenRules, r tokenRule, text string, l lines, w [2]int, spans [][2]int) [][2]int {
	for _, m := range r.Regex.FindAllStringSubmatchIndex(text[w[0]:w[1]], -1) {
		off := w[0]
		// A match the window cuts off (a wrapped base64 JWT) runs on past it.
		if m[1] == w[1]-w[0] && w[1] < len(text) {
			if full := r.Regex.FindStringSubmatchIndex(text[w[0]+m[0]:]); full != nil && full[0] == 0 {
				m, off = full, w[0]+m[0]
			}
		}
		for i := range m {
			if m[i] >= 0 {
				m[i] += off
			}
		}
		s, e := secretSpan(m, r.SecretGroup, r.Regex.SubexpNames())
		secret := text[s:e]
		if secret == "" || r.Entropy != 0 && entropy(secret) <= r.Entropy {
			continue
		}
		// The match's own lines, without a newline it ends on.
		line := text[l.start(m[0]):l.end(max(m[1]-1, m[0]))]
		if allowed(t.allow, secret, text[m[0]:m[1]], line) || allowed(r.Allowlists, secret, text[m[0]:m[1]], line) {
			continue
		}
		// A token runs on past a pattern that knows only its start (Bedrock's
		// short-lived key): the span takes the rest of its word.
		for e < len(text) && tokenByte(text[e]) {
			e++
		}
		spans = append(spans, [2]int{s, e})
	}
	return spans
}

func tokenByte(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("+/=_.-", c) >= 0
}

// around is the windows of whole lines of text within reach of the
// positions at (in order), and keywordLines below, joined where they touch.
func around(l lines, at []int, reach int) [][2]int {
	var ws [][2]int
	for _, p := range at {
		s := l.start(max(p-reach, 0))
		e := max(l.end(min(p+reach, l.size)), l.endOf(l.line(p)+keywordLines))
		if n := len(ws); n > 0 && s <= ws[n-1][1]+1 {
			ws[n-1][1] = max(ws[n-1][1], e)
			continue
		}
		ws = append(ws, [2]int{s, e})
	}
	return ws
}

// lines is where a text's newlines are: a search per position in place of
// a scan, which on one long line full of keywords would be quadratic.
type lines struct {
	nl   []int
	size int
}

func lineIndex(text string) lines {
	l := lines{size: len(text)}
	for i := 0; ; {
		j := strings.IndexByte(text[i:], '\n')
		if j < 0 {
			return l
		}
		l.nl = append(l.nl, i+j)
		i += j + 1
	}
}

// line is the number (from 0) of the line that holds position q; start is
// where that line starts, end where it ends.
func (l lines) line(q int) int {
	n, _ := slices.BinarySearch(l.nl, q)
	return n
}

func (l lines) start(q int) int {
	if n := l.line(q); n > 0 {
		return l.nl[n-1] + 1
	}
	return 0
}

func (l lines) end(q int) int { return l.endOf(l.line(q)) }

// endOf is where line n (from 0) ends.
func (l lines) endOf(n int) int {
	if n < len(l.nl) {
		return l.nl[n]
	}
	return l.size
}

// secretSpan is the part of a match (submatch indexes m) that is its
// secret: the rule's secret group, else the first group that matched, else
// all of it.
func secretSpan(m []int, group int, names []string) (int, int) {
	if group > 0 && 2*group+1 < len(m) {
		return max(m[2*group], 0), max(m[2*group+1], 0)
	}
	// A named group marks a kind of token (jwt-base64's header fields),
	// not its secret.
	for i := 2; i+1 < len(m); i += 2 {
		if m[i] >= 0 && m[i+1] > m[i] && names[i/2] == "" {
			return m[i], m[i+1]
		}
	}
	return m[0], m[1]
}

// allowed is whether an allowlist lets a finding go, as gitleaks reads
// them; one that needs a file path or commit never does here.
func allowed(lists []*config.Allowlist, secret, match, line string) bool {
	for _, a := range lists {
		target := secret
		switch a.RegexTarget {
		case "match":
			target = match
		case "line":
			target = line
		}
		re := a.RegexAllowed(target)
		stop, _ := a.ContainsStopWord(secret)
		if a.MatchCondition == config.AllowlistMatchAnd {
			if len(a.Commits) == 0 && len(a.Paths) == 0 && (re || len(a.Regexes) == 0) && (stop || len(a.StopWords) == 0) {
				return true
			}
		} else if re || stop {
			return true
		}
	}
	return false
}

// entropy is the Shannon entropy of s in bits per character, as gitleaks
// counts it.
func entropy(s string) float64 {
	counts := map[rune]int{}
	for _, r := range s {
		counts[r]++
	}
	var h float64
	for _, n := range counts {
		f := float64(n) / float64(len(s))
		h -= f * math.Log2(f)
	}
	return h
}
