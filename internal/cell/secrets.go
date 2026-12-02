package cell

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// What reaches the cell's model provider loses the values of names of
// secrets (E-103).
var (
	// secretValue is a value set under a name that names a secret, in YAML,
	// JSON, INI, TOML, env or shell style; urlSecret is a URL's password.
	secretValue = regexp.MustCompile(`(?im)^([ \t]*(?:-[ \t]*)?(?:export[ \t]+)?["']?[\w.-]*(?:secret|credential|passw|pwd|token|api[-_]?key|private[-_]?key|access[-_]?key|header[-_]?value|authorization)[\w.-]*["']?[ \t]*[:=][ \t]*)\S.*$`)
	urlSecret   = regexp.MustCompile(`(://[^:/@\s]*:)[^@\s/]+@`)
	// secretKey is a YAML key that names a secret and has its value on the
	// lines below; yamlKey is a line that starts a mapping entry or list
	// item, not a value.
	secretKey = regexp.MustCompile(`(?i)^[ \t]*(?:-[ \t]*)?["']?[\w.-]*(?:secret|credential|passw|pwd|token|api[-_]?key|private[-_]?key|access[-_]?key|header[-_]?value|authorization)[\w.-]*["']?[ \t]*:[ \t]*(?:#.*)?$`)
	yamlKey   = regexp.MustCompile(`^(?:-(?:\s|$)|[^"'#][^#]*?:(?:\s|$))`)
	// entryName names a secret in a name/value entry; entryBlock is the
	// line below it that starts its value as a YAML block (value: |-).
	entryName  = regexp.MustCompile(`(?i)^[ \t]*(?:-[ \t]*)?["']?name["']?[ \t]*:[ \t]*["']?[\w.-]*(?:secret|credential|passw|pwd|token|api[-_]?key|private[-_]?key|access[-_]?key|header[-_]?value|authorization)[\w.-]*["']?[ \t]*(?:#.*)?$`)
	entryBlock = regexp.MustCompile(`(?i)^[ \t]*["']?value["']?[ \t]*:[ \t]*[|>]`)
	// secretNames is Compose's list of the secrets a service reads, by name.
	secretNames = regexp.MustCompile(`^[ \t]*(?:-[ \t]*)?["']?secrets["']?[ \t]*:`)
	// xmlSecret is the text of an XML element that names a secret, as in
	// Maven's settings.xml, CDATA too.
	xmlSecret = regexp.MustCompile(`(?is)(<[\w.:-]*(?:secret|credential|passw|pwd|token|api[-_]?key|private[-_]?key|access[-_]?key|header[-_]?value|authorization)[\w.:-]*(?:\s[^>]*)?>)(?:<!\[CDATA\[.*?\]\]>|[^<])+(</)`)
	// jsonSecret is a value in double quotes anywhere on a line, as in
	// compact JSON or a YAML flow mapping; flowSecret is one plain or in
	// single quotes in a flow mapping ({user: a, password: b}).
	jsonSecret = regexp.MustCompile(`(?i)(["']?[\w.-]*(?:secret|credential|passw|pwd|token|api[-_]?key|private[-_]?key|access[-_]?key|header[-_]?value|authorization)[\w.-]*["']?\s*:\s*)"(?:[^"\\]|\\.)*"`)
	flowSecret = regexp.MustCompile(`(?i)([{,]\s*["']?[\w.-]*(?:secret|credential|passw|pwd|token|api[-_]?key|private[-_]?key|access[-_]?key|header[-_]?value|authorization)[\w.-]*["']?\s*:\s*)(?:'(?:[^']|'')*'|[^,}\s"][^,}]*)`)
	// entrySecret is the value of a name/value entry whose name names a
	// secret, as in a Kubernetes container's env, in YAML or a flow mapping.
	entrySecret = regexp.MustCompile(`(?i)(\bname["']?[ \t]*:[ \t]*["']?[\w.-]*(?:secret|credential|passw|pwd|token|api[-_]?key|private[-_]?key|access[-_]?key|header[-_]?value|authorization)[\w.-]*["']?[ \t]*(?:,|(?:#[^\n]*)?\n)\s*["']?value["']?[ \t]*:[ \t]*)(?:"(?:[^"\\\n]|\\.)*"|'(?:[^'\n]|'')*'|[^,}\s][^,}\n]*)`)
	// dockerSecret is a Dockerfile ENV or ARG that names a secret, in its
	// space form too (ENV API_KEY abc); inlineSecret is name=value anywhere
	// on a line (ENV PORT=80 API_KEY=abc, --password=abc).
	dockerSecret = regexp.MustCompile(`(?im)^([ \t]*(?:ENV|ARG)[ \t]+[\w.-]*(?:secret|credential|passw|pwd|token|api[-_]?key|private[-_]?key|access[-_]?key|header[-_]?value|authorization)[\w.-]*[ \t=])[ \t]*\S.*$`)
	// quotedSecret is name=value in quotes, as a Compose environment item
	// ("AUTHORIZATION=Bearer abc"): the value runs to the quote.
	quotedSecret = regexp.MustCompile(`(?i)("[\w.-]*(?:secret|credential|passw|pwd|token|api[-_]?key|private[-_]?key|access[-_]?key|header[-_]?value|authorization)[\w.-]*=)(?:[^"\\\n]|\\.)*|('[\w.-]*(?:secret|credential|passw|pwd|token|api[-_]?key|private[-_]?key|access[-_]?key|header[-_]?value|authorization)[\w.-]*=)[^'\n]*`)
	inlineSecret = regexp.MustCompile(`(?i)(\b[\w.-]*(?:secret|credential|passw|pwd|token|api[-_]?key|private[-_]?key|access[-_]?key|header[-_]?value|authorization)[\w.-]*=)(?:"(?:[^"\\\n]|\\.)*"|'[^'\n]*'|[^\s"'<]\S*)`)
	// connSecret is a connection string's password.
	connSecret = regexp.MustCompile(`(?i)\b((?:password|pwd)\s*=\s*)(?:"(?:[^"]|"")*"|'(?:[^']|'')*'|[^;"'\s]+)`)
	// A key the read cut has no end: the rest goes.
	privateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----(?:.*?-----END [A-Z ]*PRIVATE KEY-----|.*)`)
)

// WithholdSecrets takes the values set under names of secrets, URL and
// connection string passwords and private keys out of text; whether it
// took any.
func WithholdSecrets(text string) (string, bool) {
	// A YAML block value (key: |) under a name of a secret goes with the
	// lines indented under it, a TOML multi-line string with its lines up
	// to the closing quotes.
	// Private keys go first: a key in a quoted value over lines keeps its
	// markers only until a line goes.
	lines := strings.Split(privateKey.ReplaceAllString(text, "<withheld private key>"), "\n")
	kept, under, closer, named, items := lines[:0], -1, "", false, -1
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
		if named && entryBlock.MatchString(line) {
			under = strings.IndexFunc(line, func(r rune) bool { return r != ' ' && r != '\t' })
		}
		named = entryName.MatchString(line)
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
	out := secretValue.ReplaceAllString(strings.Join(kept, "\n"), "${1}<withheld>")
	out = urlSecret.ReplaceAllString(out, "${1}<withheld>@")
	out = jsonSecret.ReplaceAllString(out, `${1}"<withheld>"`)
	out = flowSecret.ReplaceAllString(out, "${1}<withheld>")
	out = connSecret.ReplaceAllString(out, "${1}<withheld>")
	out = entrySecret.ReplaceAllString(out, "${1}<withheld>")
	out = dockerSecret.ReplaceAllString(out, "${1}<withheld>")
	out = quotedSecret.ReplaceAllString(out, "${1}${2}<withheld>")
	out = inlineSecret.ReplaceAllString(out, "${1}<withheld>")
	out = xmlSecret.ReplaceAllString(out, "${1}<withheld>${2}")
	return out, out != text
}

// secretName is a name that names a secret.
var secretName = regexp.MustCompile(`(?i)secret|credential|passw|pwd|token|api[-_]?key|private[-_]?key|access[-_]?key|header[-_]?value|authorization`)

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
	s, _ = WithholdSecrets(s)
	return s
}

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
