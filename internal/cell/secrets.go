package cell

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// secretWords is what in a name tells it names a secret, after gitleaks'
// and detect-secrets' keyword lists (E-204). A word pass stands alone or
// after _ . - or a lower case letter (DB_PASS, smtpPass), not in bypass.
const secretWords = `(?:secret|credential|creds|passw|passphrase|pwd|token|salt|authorization|header[-_]?value|` +
	`(?:api|access|auth|priv(?:ate)?|client|service|account|db|database|app|master|encryption|signing|session|jwt|hmac)[-_]?key|` +
	`(?:\b|[_.-])pass\b|(?-i:[a-z]Pass)\b)`

// What reaches the cell's model provider loses the values of names of
// secrets (E-103).
var (
	// secretValue is a value set under a name that names a secret, in YAML,
	// JSON, INI, TOML, env or shell style; urlSecret is a URL's password.
	secretValue = regexp.MustCompile(`(?im)^([ \t]*(?:-[ \t]*)?(?:export[ \t]+)?["']?[\w.-]*` + secretWords + `[\w.-]*["']?[ \t]*[:=][ \t]*)\S.*$`)
	urlSecret   = regexp.MustCompile(`(://[^:/@\s]*:)[^@\s/]+@`)
	// secretKey is a YAML key that names a secret and has its value on the
	// lines below; yamlKey is a line that starts a mapping entry or list
	// item, not a value.
	secretKey = regexp.MustCompile(`(?i)^[ \t]*(?:-[ \t]*)?["']?[\w.-]*` + secretWords + `[\w.-]*["']?[ \t]*:[ \t\r]*(?:#.*)?$`)
	yamlKey   = regexp.MustCompile(`^(?:-(?:\s|$)|[^"'#][^#]*?:(?:\s|$))`)
	// entryName names a secret in a name/value entry; entryBlock is the
	// line below it that starts its value as a YAML block (value: |-).
	entryName  = regexp.MustCompile(`(?i)^[ \t]*(?:-[ \t]*)?["']?name["']?[ \t]*:[ \t]*["']?[\w.-]*` + secretWords + `[\w.-]*["']?[ \t\r]*(?:#.*)?$`)
	entryBlock = regexp.MustCompile(`(?i)^[ \t]*["']?value["']?[ \t]*:[ \t]*[|>]`)
	// secretNames is Compose's list of the secrets a service reads, by name.
	secretNames = regexp.MustCompile(`^[ \t]*(?:-[ \t]*)?["']?secrets["']?[ \t]*:`)
	// xmlSecret is the text of an XML element that names a secret, as in
	// Maven's settings.xml, CDATA too.
	xmlSecret = regexp.MustCompile(`(?is)(<[\w.:-]*` + secretWords + `[\w.:-]*(?:\s[^>]*)?>)(?:<!\[CDATA\[.*?\]\]>|[^<])+(</)`)
	// jsonSecret is a value in double quotes anywhere on a line, as in
	// compact JSON or a YAML flow mapping; flowSecret is one plain or in
	// single quotes in a flow mapping ({user: a, password: b}).
	jsonSecret = regexp.MustCompile(`(?i)\b(["']?[\w.-]*` + secretWords + `[\w.-]*["']?\s*:\s*)"(?:[^"\\]|\\.)*"`)
	flowSecret = regexp.MustCompile(`(?i)([{,]\s*["']?[\w.-]*` + secretWords + `[\w.-]*["']?\s*:\s*)(?:'(?:[^']|'')*'|[^,}\s"][^,}]*)`)
	// entrySecret is the value of a name/value entry whose name names a
	// secret, as in a Kubernetes container's env, in YAML or a flow mapping.
	entrySecret = regexp.MustCompile(`(?i)(\bname["']?[ \t]*:[ \t]*["']?[\w.-]*` + secretWords + `[\w.-]*["']?[ \t\r]*(?:,|(?:#[^\n]*)?\n)\s*["']?value["']?[ \t]*:[ \t]*)(?:"(?:[^"\\\n]|\\.)*"|'(?:[^'\n]|'')*'|[^,}\s][^,}\n]*)`)
	// dockerSecret is a Dockerfile ENV or ARG that names a secret, in its
	// space form too (ENV API_KEY abc); inlineSecret is name=value anywhere
	// on a line (ENV PORT=80 API_KEY=abc, --password=abc).
	dockerSecret = regexp.MustCompile(`(?im)^([ \t]*(?:ENV|ARG)[ \t]+[\w.-]*` + secretWords + `[\w.-]*[ \t=])[ \t]*\S.*$`)
	// quotedSecret is name=value in quotes, as a Compose environment item
	// ("AUTHORIZATION=Bearer abc"): the value runs to the quote.
	quotedSecret = regexp.MustCompile(`(?i)("[\w.-]*` + secretWords + `[\w.-]*=)(?:[^"\\\n]|\\.)*|('[\w.-]*` + secretWords + `[\w.-]*=)[^'\n]*`)
	inlineSecret = regexp.MustCompile(`(?i)(\b[\w.-]*` + secretWords + `[\w.-]*=)(?:"(?:[^"\\\n]|\\.)*"|'[^'\n]*'|[^\s"'<]\S*)`)
	// connSecret is a connection string's password.
	connSecret = regexp.MustCompile(`(?i)\b((?:password|pwd)\s*=\s*)(?:"(?:[^"]|"")*"|'(?:[^']|'')*'|[^;"'\s]+)`)
	// A key the read cut has no end: the rest goes, but for one a logger
	// clipped in a JSON string (an escaped line break, then body), which
	// takes that string and keeps its closing quote in $1.
	privateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY(?: BLOCK)?-----(?:.*?-----END [A-Z ]*PRIVATE KEY(?: BLOCK)?-----|\\n(?:[^"\\\n]|\\.)+(")|.*)`)
)

// WithholdSecrets takes the values set under names of secrets, URL and
// connection string passwords, private keys and tokens out of text;
// whether it took any.
func WithholdSecrets(text string) (string, bool) {
	// Private keys go first: a key in a quoted value over lines, or logged
	// one JSON record per line, keeps its markers only until a line goes.
	out := jsonLines(privateKey.ReplaceAllString(text, "<withheld private key>$1"))
	// Tokens before URL passwords: a rule may need the whole URL (Sidekiq's
	// user and password are one credential). Keywords come from text, as a
	// withheld value may have been one (secretName: sourcegraph).
	out = urlSecret.ReplaceAllString(scanTokens(withholdNamed(out), text, false), "${1}<withheld>@")
	return out, out != text
}

// jsonLines withholds what a structured log's lines hide from the passes on
// the raw line, as WithholdJSON does: a rule sees the quotes and line breaks
// JSON escapes (curl's header in a message), a line that starts in a string
// (password: x) and a value's key. Only a line with an escape or a word of a
// secret's name is decoded; a line nothing is withheld from stays as it was.
// ponytail: such a line costs about four times a plain one (300 KB of them
// in about 0.3 s); the token scan of a log with a keyword on every line
// costs more (E-204).
func jsonLines(text string) string {
	if !strings.Contains(text, "{") {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "{") || !strings.Contains(t, `\`) && !hintsSecret(strings.ToLower(t)) || !json.Valid([]byte(t)) {
			continue
		}
		doc, err := decodeJSON([]byte(t))
		if err != nil {
			continue
		}
		before, err := encodeJSON(doc)
		if err != nil {
			continue
		}
		if after, err := encodeJSON(withhold(doc, "", "")); err == nil && !bytes.Equal(before, after) {
			lines[i] = strings.Replace(line, t, string(after), 1) // keeps the indent YAML reads
		}
	}
	return strings.Join(lines, "\n")
}

// withholdNamed takes the values set under names of secrets out of text.
func withholdNamed(text string) string {
	// Most text names no secret, and most lines of the rest none: a look
	// for the words a name of one holds spares the patterns.
	lower := strings.ToLower(text)
	if !hintsSecret(lower) {
		return text
	}
	low := strings.Split(lower, "\n")
	// A YAML block value (key: |) under a name of a secret goes with the
	// lines indented under it, a TOML multi-line string with its lines up
	// to the closing quotes.
	lines := strings.Split(text, "\n")
	kept, under, closer, named, items := lines[:0], -1, "", false, -1
	hints, done := make([]bool, 0, len(lines)), make([]bool, 0, len(lines))
	// A Secret's data and stringData lose every value, whatever its key.
	// ponytail: a Secret in JSON keeps its data; withhold and restore need
	// the kind beside the key for that.
	docs, data, flow := secretDocs(lines), -1, false
	for i, line := range lines {
		if closer != "" {
			if strings.Contains(line, closer) {
				closer = ""
			}
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		if trimmed := strings.TrimSpace(line); items >= 0 && trimmed != "" {
			if indent > items || indent == items && strings.HasPrefix(trimmed, "-") {
				continue
			}
			items = -1
		}
		if under >= 0 && strings.TrimSpace(line) != "" {
			if indent > under {
				continue
			}
			under = -1
		}
		kept = append(kept, line)
		hint := hintsSecret(low[i])
		hints, done = append(hints, hint), append(done, false)
		if trimmed := strings.TrimSpace(line); data >= 0 && trimmed != "" && trimmed[0] != '#' {
			if indent <= data {
				data = -1
			} else {
				// A value runs on the lines indented under its key, a block
				// or a wrapped scalar; a line that is no entry belongs to one.
				// The line is done: the passes keep off its flow delimiters.
				done[len(done)-1] = true
				if m := dataEntry.FindStringSubmatch(line); m != nil {
					kept[len(kept)-1] = m[1] + "<withheld>" + flowEnd(m[2], flow)
					under = indent
				} else if end := flowEnd(line[indent:], flow); end != "" {
					kept[len(kept)-1] = line[:indent] + end
				} else {
					kept, hints, done = kept[:len(kept)-1], hints[:len(hints)-1], done[:len(done)-1]
				}
				continue
			}
		}
		if docs != nil && docs[i] {
			// A flow mapping open past its line goes on like a block of
			// data: entries to the lines indented under its key.
			if m := lastApplied.FindStringSubmatch(line); m != nil {
				kept[len(kept)-1] = m[1] + " <withheld>"
				under = indent
			} else if m := dataFlow.FindStringSubmatch(line); m != nil {
				kept[len(kept)-1] = m[1] + flowValue.ReplaceAllString(m[2], "${1}<withheld>")
				if bare := quoted.ReplaceAllString(m[2], ""); strings.Count(bare, "{") > strings.Count(bare, "}") {
					data, flow = keyColumn(line), true
				}
			} else if dataKey.MatchString(line) {
				data, flow = keyColumn(line), false
			}
		}
		if named && entryBlock.MatchString(line) {
			under = strings.IndexFunc(line, func(r rune) bool { return r != ' ' && r != '\t' })
		}
		named = hint && entryName.MatchString(line)
		if !hint {
			continue
		}
		if secretKey.MatchString(line) {
			// A value on the lines below, indented: a scalar goes, a
			// mapping or list stays.
			j := i + 1
			for j < len(lines) && (strings.TrimSpace(lines[j]) == "" || strings.HasPrefix(strings.TrimSpace(lines[j]), "#")) {
				j++
			}
			col := strings.IndexFunc(line, func(r rune) bool { return r != ' ' && r != '\t' && r != '-' })
			if j < len(lines) && len(lines[j])-len(strings.TrimLeft(lines[j], " \t")) > col && !yamlKey.MatchString(strings.TrimSpace(lines[j])) {
				kept[len(kept)-1] += " <withheld>"
				under = col
			}
			// A list of values goes too; one of entries (- name: x) stays.
			if next := strings.TrimSpace(lines[min(j, len(lines)-1)]); j < len(lines) && under < 0 && !secretNames.MatchString(line) &&
				(next == "-" || strings.HasPrefix(next, "- ")) && !yamlKey.MatchString(strings.TrimSpace(next[1:])) &&
				len(lines[j])-len(strings.TrimLeft(lines[j], " \t")) >= indent {
				kept[len(kept)-1] += " <withheld>"
				items = len(lines[j]) - len(strings.TrimLeft(lines[j], " \t"))
			}
			continue
		}
		m := secretValue.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		switch v := line[len(m[1]):]; {
		case strings.ContainsAny(v[:1], "|>"):
			// The key's column, past a list item's dash: its siblings stay.
			under = strings.IndexFunc(line, func(r rune) bool { return r != ' ' && r != '\t' && r != '-' })
		case len(v) >= 3 && (v[:3] == `"""` || v[:3] == "'''") && !strings.Contains(v[3:], v[:3]):
			closer = v[:3]
		}
	}
	// The passes run on the lines near a name of a secret: from the line
	// above (a flow mapping's brace) to three below (a value after its name).
	// ponytail: a quoted value running on past three lines below its name
	// stays; widen the reach if one turns up. An element's text goes by the
	// whole text, as its tags mark where it ends.
	near := func(i int) bool { return slices.Contains(hints[max(i-3, 0):min(i+2, len(hints))], true) }
	pieces := make([]string, 0, len(kept))
	for i := 0; i < len(kept); {
		j := i
		for j < len(kept) && near(j) && !done[j] {
			j++
		}
		if j == i {
			pieces = append(pieces, kept[i])
			i++
			continue
		}
		pieces = append(pieces, namedPasses(strings.Join(kept[i:j], "\n")))
		i = j
	}
	return xmlSecret.ReplaceAllString(strings.Join(pieces, "\n"), "${1}<withheld>${2}")
}

var (
	// secretKind is a line that declares a Kubernetes Secret; dataKey one
	// that starts its data, and dataEntry a value set in it.
	secretKind = regexp.MustCompile(`^[ \t]*(?:-[ \t]+)?["']?kind["']?[ \t]*:[ \t]*["']?Secret["']?[ \t\r]*(?:#.*)?$`)
	dataKey    = regexp.MustCompile(`^[ \t]*(?:-[ \t]+)?["']?(?:data|stringData)["']?[ \t]*:(?:[ \t]+&\S+)?[ \t\r]*(?:#.*)?$`)
	dataEntry  = regexp.MustCompile(`^([ \t]*[^\s#][^:]*:[ \t]+)(\S.*)$`)
	// dataFlow is data in one line's flow mapping, flowValue a value in it.
	dataFlow  = regexp.MustCompile(`^([ \t]*(?:-[ \t]+)?["']?(?:data|stringData)["']?[ \t]*:[ \t]*(?:&\S+[ \t]+)?)(\{.*)$`)
	flowValue = regexp.MustCompile(`([{,][ \t]*[^,{}:]+:[ \t]*)("(?:[^"\\]|\\.)*"|'(?:[^']|'')*'|[^,}]+)`)
	quoted    = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|'(?:[^']|'')*'`)
	// lastApplied is kubectl's copy of what it applied, a Secret's data too;
	// its value may start on the line below.
	lastApplied = regexp.MustCompile(`^([ \t]*["']?kubectl\.kubernetes\.io/last-applied-configuration["']?[ \t]*:)`)
)

// secretDocs marks the lines of the YAML objects that declare a Secret, a
// document or a list's item (kubectl's List); nil when none does.
func secretDocs(lines []string) []bool {
	var marks []bool
	for k, line := range lines {
		if !strings.Contains(line, "Secret") || !secretKind.MatchString(line) {
			continue
		}
		if marks == nil {
			marks = make([]bool, len(lines))
		}
		// The object's keys stand in the kind's column: it runs up to its
		// item's dash or its document's start, and down while lines stay
		// indented to that column.
		col := keyColumn(line)
		inside := func(l string) bool {
			t := strings.TrimLeft(l, " \t")
			return t == "" || t[0] == '#' || len(l)-len(t) >= col
		}
		s := k
		for s > 0 && inside(lines[s]) && !strings.HasPrefix(lines[s-1], "---") && (inside(lines[s-1]) || keyColumn(lines[s-1]) == col) {
			s--
		}
		e := k + 1
		for e < len(lines) && inside(lines[e]) && !strings.HasPrefix(lines[e], "---") {
			e++
		}
		for j := s; j < e; j++ {
			marks[j] = true
		}
	}
	return marks
}

// keyColumn is where a YAML line's key starts, past a list item's dash.
func keyColumn(line string) int {
	return strings.IndexFunc(line, func(r rune) bool { return r != ' ' && r != '\t' && r != '-' })
}

// flowEnd is what a line of a flow mapping open past its line ends with
// after its value, the commas and braces that keep the mapping whole.
func flowEnd(value string, flow bool) string {
	if !flow {
		return ""
	}
	v := quoted.ReplaceAllString(value, "")
	return v[len(strings.TrimRight(v, ",} \t\r")):]
}

// secretHints are words one of which each name of a secret holds
// (secretWords), in lower case.
var secretHints = []string{"secret", "cred", "pass", "pwd", "token", "salt", "authorization", "header", "key"}

func hintsSecret(lower string) bool {
	return slices.ContainsFunc(secretHints, func(w string) bool { return strings.Contains(lower, w) })
}

// namedPasses takes the values under names of secrets out of lines of text.
func namedPasses(text string) string {
	out := secretValue.ReplaceAllString(text, "${1}<withheld>")
	out = jsonSecret.ReplaceAllString(out, `${1}"<withheld>"`)
	out = flowSecret.ReplaceAllString(out, "${1}<withheld>")
	out = connSecret.ReplaceAllString(out, "${1}<withheld>")
	out = entrySecret.ReplaceAllString(out, "${1}<withheld>")
	out = dockerSecret.ReplaceAllString(out, "${1}<withheld>")
	out = quotedSecret.ReplaceAllString(out, "${1}${2}<withheld>")
	return inlineSecret.ReplaceAllString(out, "${1}<withheld>")
}

// secretName is a name that names a secret.
var secretName = regexp.MustCompile(`(?i)` + secretWords)

// WithholdJSON is a JSON document as a model may read it (E-103): a string
// under a name of a secret, or the value of a name/value entry whose name
// names one (a container's env), is withheld; any other string loses what
// WithholdSecrets takes out of text. A document that is not JSON goes
// through WithholdSecrets whole.
func WithholdJSON(raw []byte) []byte {
	if doc, err := decodeJSON(raw); err == nil {
		if out, err := encodeJSON(withhold(doc, "", "")); err == nil {
			return out
		}
	}
	s, _ := WithholdSecrets(string(raw))
	return []byte(s)
}

// WithholdText is WithholdSecrets for a pasted file: a JSON one goes by
// its keys, as a list of tokens spans lines the text patterns read one at
// a time.
func WithholdText(text string) string {
	if json.Valid([]byte(text)) {
		return string(WithholdJSON([]byte(text)))
	}
	s, _ := WithholdSecrets(text)
	return s
}

// RestoreWithheld puts back into doc what WithholdJSON took out of old at
// the same place: a key in a mapping, an entry of a list by its name or
// path (or its index if it has neither). A value withheld that matches nothing in old
// is an error, so "<withheld>" never installs as a value.
func RestoreWithheld(doc, old []byte) ([]byte, error) {
	// JSON may spell < as \u003c: the decoded strings tell.
	if !bytes.Contains(doc, []byte("withheld")) {
		return doc, nil
	}
	n, err := decodeJSON(doc)
	if err != nil {
		return nil, err
	}
	var o any
	if len(old) > 0 {
		if o, err = decodeJSON(old); err != nil {
			return nil, err
		}
	}
	if n, err = restore(n, o, "", ""); err != nil {
		return nil, err
	}
	return encodeJSON(n)
}

// encodeJSON keeps < and > as they are: "<withheld>" stays readable.
func encodeJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), err
}

func decodeJSON(raw []byte) (any, error) {
	var doc any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return doc, dec.Decode(&doc)
}

// withheldValue is s, set under key in a mapping whose name is name, as a
// model may read it.
func withheldValue(key, name, s string) string {
	if namesSecret(key, name) {
		return "<withheld>"
	}
	// A random value under a name like FOO_KEY: gitleaks' generic rule
	// tells it with the name beside it, as in text.
	if key == "value" && name != "" {
		key = name
	}
	if key != "" && !strings.Contains(strings.TrimRight(s, "\n"), "\n") {
		v, ok := strings.CutPrefix(valueTokens(key+"="+s), key+"=")
		if !ok {
			return "<withheld>"
		}
		s = v
	}
	s, _ = WithholdSecrets(s)
	return s
}

// SecretName tells whether name, of a setting or a variable, names a
// secret: its value belongs in a credential, not in a manifest (E-257).
func SecretName(name string) bool { return secretName.MatchString(name) }

// namesSecret is whether key, in a mapping whose name is name, holds a
// secret's value.
func namesSecret(key, name string) bool {
	return secretName.MatchString(key) || key == "value" && secretName.MatchString(name)
}

func withhold(v any, key, name string) any {
	switch v := v.(type) {
	case string:
		return withheldValue(key, name, v)
	case json.Number:
		// A PIN or password of digits, unquoted in YAML.
		if namesSecret(key, name) {
			return "<withheld>"
		}
	case []any:
		// A list's strings are under its key (allowedTokens: [..]).
		for i := range v {
			v[i] = withhold(v[i], key, "")
		}
	case map[string]any:
		nm, _ := v["name"].(string)
		for k := range v {
			v[k] = withhold(v[k], childKey(key, k), nm)
		}
	}
	return v
}

// childKey is the key withhold reads k of a mapping under key by: an App's
// needs.secrets lists the names of secrets the platform makes, not values.
func childKey(key, k string) string {
	if key == "needs" && k == "secrets" {
		return ""
	}
	return k
}

func restore(n, o any, key, name string) (any, error) {
	switch n := n.(type) {
	case string:
		if !strings.Contains(n, "<withheld") {
			return n, nil
		}
		if s, ok := o.(string); ok && withheldValue(key, name, s) == n {
			return s, nil
		}
		if num, ok := o.(json.Number); ok && n == "<withheld>" && namesSecret(key, name) {
			return num, nil
		}
		return nil, fmt.Errorf("%s is withheld from you and the installed manifest has no such value there: declare it under needs.credentials", strings.TrimSuffix(key+" of "+name, " of "))
	case []any:
		olds, _ := o.([]any)
		for i := range n {
			var oi any
			if nm := nameOf(n[i]); nm != "" {
				for _, e := range olds {
					if nameOf(e) == nm {
						oi = e
					}
				}
			} else if i < len(olds) {
				oi = olds[i]
			}
			v, err := restore(n[i], oi, key, "")
			if err != nil {
				return nil, err
			}
			n[i] = v
		}
	case map[string]any:
		om, _ := o.(map[string]any)
		nm, _ := n["name"].(string)
		for k := range n {
			v, err := restore(n[k], om[k], childKey(key, k), nm)
			if err != nil {
				return nil, err
			}
			n[k] = v
		}
	}
	return n, nil
}

// nameOf is what tells an entry of a list: its name, or a file's path.
func nameOf(v any) string {
	m, _ := v.(map[string]any)
	if s, _ := m["name"].(string); s != "" {
		return s
	}
	s, _ := m["path"].(string)
	return s
}
