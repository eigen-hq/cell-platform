package cell

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestWithholdSecrets(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"db: {user: a, password: hunter2, port: 5}", "db: {user: a, password: <withheld>, port: 5}"},
		{"db: {password: 'a,b', port: 5}", "db: {password: <withheld>, port: 5}"},
		{`db: {"password": hunter2, port: 5}`, `db: {"password": <withheld>, port: 5}`},
		{`db: {password: "a,b", port: 5}`, `db: {password: "<withheld>", port: 5}`},
		{"- clientSecret: |\n    hunter2\n  url: http://x\n", "- clientSecret: <withheld>\n  url: http://x\n"},
		{"api_token = \"\"\"\nhunter2\n\"\"\"\nport = 5", "api_token = <withheld>\nport = 5"},
		{"x\n-----BEGIN RSA PRIVATE KEY" + "-----\nAAAA", "x\n<withheld private key>"},
		{"db:\n  password:\n    # pw\n    hunter2\n    hunter3\n  port: 5", "db:\n  password: <withheld>\n  port: 5"},
		{"secrets:\n  db:\n    file: ./db.txt", "secrets:\n  db:\n    file: ./db.txt"},
		{"env:\n  - name: DB_PASSWORD\n    value: hunter2\n  - name: PORT\n    value: \"5\"", "env:\n  - name: DB_PASSWORD\n    value: <withheld>\n  - name: PORT\n    value: \"5\""},
		{`env: [{"name": "API_TOKEN", "value": "a,b"}, {name: X, value: y}]`, `env: [{"name": "API_TOKEN", "value": <withheld>}, {name: X, value: y}]`},
		{"- name: DB_PASSWORD\n  valueFrom:\n    configMapKeyRef: {name: db}", "- name: DB_PASSWORD\n  valueFrom:\n    configMapKeyRef: {name: db}"},
		{"secureJsonData:\n  httpHeaderValue1: 'Bearer abc'\njsonData:\n  httpHeaderName1: Authorization", "secureJsonData:\n  httpHeaderValue1: <withheld>\njsonData:\n  httpHeaderName1: Authorization"},
		{"env:\n- name: DB_PASSWORD\n  value: |-\n    hunter2\n- name: PORT\n  value: \"80\"", "env:\n- name: DB_PASSWORD\n  value: <withheld>\n- name: PORT\n  value: \"80\""},
		{"env:\n  - name: API_KEY # mail service\n    value: hunter2\n", "env:\n  - name: API_KEY # mail service\n    value: <withheld>\n"},
		{"- name: API_KEY # mail\n  value: |-\n    hunter2\n- name: PORT\n  value: \"80\"", "- name: API_KEY # mail\n  value: <withheld>\n- name: PORT\n  value: \"80\""},
		{"api_keys:\n  - abc\n  - def\nport: 80", "api_keys: <withheld>\nport: 80"},
		{"tokens:\n- abc\n- def\nport: 80", "tokens: <withheld>\nport: 80"},
		{"services:\n  web:\n    secrets:\n      - db_password\n    image: x", "services:\n  web:\n    secrets:\n      - db_password\n    image: x"},
		{"credentials:\n  - name: API_KEY\n    description: x", "credentials:\n  - name: API_KEY\n    description: x"},
		{`environment: ["AUTHORIZATION=Bearer abc", 'API_TOKEN=x y', "PORT=80"]`, `environment: ["AUTHORIZATION=<withheld>", 'API_TOKEN=<withheld>', "PORT=80"]`},
		{"<server><password>hunter2</password></server>", "<server><password><withheld></password></server>"},
		{"<password><![CDATA[a<b]]></password>", "<password><withheld></password>"},
		{"export DB_PASSWORD=hunter2\nexec app", "export DB_PASSWORD=<withheld>\nexec app"},
		{"FROM x\nENV API_KEY abc123\nARG GH_TOKEN=abc\nARG NPM_TOKEN\nENV PORT=80 STRIPE_SECRET=\"s k\"", "FROM x\nENV API_KEY <withheld>\nARG GH_TOKEN=<withheld>\nARG NPM_TOKEN\nENV PORT=80 STRIPE_SECRET=<withheld>"},
		{"command: [app, --db-password=hunter2, --port=5]", "command: [app, --db-password=<withheld> --port=5]"},
		{"tls:\n  key: \"-----BEGIN PRIVATE KEY" + "-----\n  AAAA\n  -----END PRIVATE KEY" + "-----\"\nport: 5", "tls:\n  key: \"<withheld private key>\"\nport: 5"},
	} {
		if got, _ := WithholdSecrets(c.in); got != c.want {
			t.Errorf("WithholdSecrets(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestWithholdText(t *testing.T) {
	if got := WithholdText("{\"allowedTokens\": [\n \"tok-one\"\n], \"port\": 80}"); strings.Contains(got, "tok-") || !strings.Contains(got, "80") {
		t.Errorf("JSON: %s", got)
	}
	if got := WithholdText("password: hunter2\n"); strings.Contains(got, "hunter2") {
		t.Errorf("text: %s", got)
	}
}

func TestWithholdJSON(t *testing.T) {
	old := `{"containers":[{"name":"web","env":[{"name":"DB_PASSWORD","value":"hunter2"},{"name":"DB_URL","value":"postgres://u:pw@db/x"},{"name":"PORT","value":"80"}]}],"needs":{"secrets":["db"]},"secrets":["s3cr3t-one"],"values":{"auth":{"password":"pw2","token":123456}},"files":[{"path":"/a","content":"token: t1"},{"path":"/b","content":"token: t2"}],"allowedTokens":["tok-one","tok-two"],"replicas":2}`
	got := string(WithholdJSON([]byte(old)))
	for _, leak := range []string{"hunter2", ":pw@", "pw2", "123456", "tok-", "s3cr3t"} {
		if strings.Contains(got, leak) {
			t.Fatalf("WithholdJSON leaks %q: %s", leak, got)
		}
	}
	for _, keep := range []string{`"PORT"`, `"80"`, `["db"]`, `"replicas":2`} {
		if !strings.Contains(got, keep) {
			t.Fatalf("WithholdJSON lost %s: %s", keep, got)
		}
	}
	// The packer sends it back with a new entry before the others and a
	// changed port: the withheld values come back from old.
	back := strings.Replace(got, `"env":[`, `"env":[{"name":"NEW","value":"1"},`, 1)
	back = strings.Replace(back, `"80"`, `"81"`, 1)
	// A file put before the others: files match by path, not place.
	back = strings.Replace(back, `"files":[`, `"files":[{"path":"/new","content":"x"},`, 1)
	out, err := RestoreWithheld([]byte(back), []byte(old))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"hunter2", "postgres://u:pw@db/x", "pw2", `"token":123456`, `"81"`, `"NEW"`, `{"content":"token: t1","path":"/a"}`, `{"content":"token: t2","path":"/b"}`, `["tok-one","tok-two"]`, `"secrets":["s3cr3t-one"]`} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("RestoreWithheld lost %s: %s", want, out)
		}
	}
	// A withheld value with nothing behind it, or a changed one, is refused.
	for _, doc := range []string{
		`{"containers":[{"name":"web","env":[{"name":"API_TOKEN","value":"<withheld>"}]}]}`,
		`{"containers":[{"name":"web","env":[{"name":"API_TOKEN","value":"\u003cwithheld\u003e"}]}]}`,
		strings.Replace(got, "@db/x", "@db2/x", 1),
	} {
		if _, err := RestoreWithheld([]byte(doc), []byte(old)); err == nil {
			t.Fatalf("RestoreWithheld took %s", doc)
		}
	}
}

// Sample tokens in their real form, put together at run time so no scanner
// of this repo reads them as leaked.
var (
	samplePAT    = "gh" + "p_" + "Xk9mQ2vL7pR4tW8nZ3bF6hJ1cD5gS0aYeU2i"
	sampleSlack  = "https://hooks.slack.com/services/" + "T0ABCDEFG/B0ABCDEFGHI/" + "Xk9mQ2vL7pR4tW8nZ3bF6hJ1"
	sampleJWT    = "ey" + "JhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9." + "ey" + "JzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4ifQ." + "SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
	sampleStripe = "sk" + "_live_" + "51Hq8Xk9mQ2vL7pR4tW8nZ3b"
	sampleRandom = "9f8Kq2" + "Lm4Zt7Xw" + "Pb3Rv6Yn1Hc5"
	sampleAirPAT = "pat" + sampleRandom[:14] + "." + strings.Repeat("3f9a0c7e1b", 7)[:64]
)

func TestWithholdNamesAndTokens(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		// Names gitleaks' and detect-secrets' keyword lists add.
		{"DB_PASS=Sommer2024!", "DB_PASS=<withheld>"},
		{"SMTP_PASS: hunter2\nport: 25", "SMTP_PASS: <withheld>\nport: 25"},
		{"smtpPass: hunter2", "smtpPass: <withheld>"},
		{"pass: hunter2", "pass: <withheld>"},
		{"passphrase: correct horse battery staple", "passphrase: <withheld>"},
		{"DB_CREDS=admin:hunter2", "DB_CREDS=<withheld>"},
		{"WP_AUTH_SALT=abc", "WP_AUTH_SALT=<withheld>"},
		{"APP_KEY=hunter2\nENCRYPTION_KEY=hunter3\nsigningKey: x", "APP_KEY=<withheld>\nENCRYPTION_KEY=<withheld>\nsigningKey: <withheld>"},
		// Tokens told by their form, under any name or none.
		{"url: " + sampleSlack, "url: <withheld>"},
		{"foo: " + samplePAT + "\nbar: 1", "foo: <withheld>\nbar: 1"},
		{"user ok, session " + sampleJWT + " issued", "user ok, session <withheld> issued"},
		{"STRIPE=" + sampleStripe, "STRIPE=<withheld>"},
		{"FOO_KEY=" + sampleRandom, "FOO_KEY=<withheld>"},
		// What stays.
		{"bypass: true\npassthrough: true\npass_through: x", "bypass: true\npassthrough: true\npass_through: x"},
		{"primary_key: id\nkeyboard: de\nauthor: Jane\nPORT=80", "primary_key: id\nkeyboard: de\nauthor: Jane\nPORT=80"},
		{"image: nginx@sha256:0d17b565c37bcbd895e9d92315a05c1c3c9a29f762b011a10c54a66cd53c9b31", "image: nginx@sha256:0d17b565c37bcbd895e9d92315a05c1c3c9a29f762b011a10c54a66cd53c9b31"},
		{"id: 123e4567-e89b-12d3-a456-426614174000\nhost: auth.example.com", "id: 123e4567-e89b-12d3-a456-426614174000\nhost: auth.example.com"},
	} {
		if got, _ := WithholdSecrets(c.in); got != c.want {
			t.Errorf("WithholdSecrets(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// The same text gives the same result each time, whatever order the
	// rules ran in: RestoreWithheld compares them byte for byte.
	in := "a: " + samplePAT + " " + sampleJWT + "\nfoo_key = " + sampleRandom + "\nhook " + sampleSlack
	first, _ := WithholdSecrets(in)
	for range 20 {
		if got, _ := WithholdSecrets(in); got != first {
			t.Fatalf("WithholdSecrets differs: %q, then %q", first, got)
		}
	}
}

func TestWithholdSecretData(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString([]byte("not a certificate, a test value"))
	for _, c := range []struct{ in, want string }{
		// kubectl's order (data before kind); a ConfigMap beside it keeps
		// its data.
		{
			"apiVersion: v1\ndata:\n  tls.crt: " + b64 + "\n  tls.key: |\n    " + b64 + "\n    " + b64 + "\nkind: Secret\nstringData:\n  note: plain words\n---\nkind: ConfigMap\ndata:\n  mode: fast\n",
			"apiVersion: v1\ndata:\n  tls.crt: <withheld>\n  tls.key: <withheld>\nkind: Secret\nstringData:\n  note: <withheld>\n---\nkind: ConfigMap\ndata:\n  mode: fast\n",
		},
		// A List's item.
		{
			"items:\n- apiVersion: v1\n  data:\n    user: YWRtaW4=\n    host: ZGI=\n  kind: Secret\nkind: List\n",
			"items:\n- apiVersion: v1\n  data:\n    user: <withheld>\n    host: <withheld>\n  kind: Secret\nkind: List\n",
		},
		// kubectl get secret,configmap: the ConfigMap item keeps its data.
		{
			"items:\n- apiVersion: v1\n  data:\n    user: YWRtaW4=\n  kind: Secret\n  metadata:\n    finalizers:\n    - x\n- apiVersion: v1\n  data:\n    mode: production\n  kind: ConfigMap\nkind: List\n",
			"items:\n- apiVersion: v1\n  data:\n    user: <withheld>\n  kind: Secret\n  metadata:\n    finalizers:\n    - x\n- apiVersion: v1\n  data:\n    mode: production\n  kind: ConfigMap\nkind: List\n",
		},
		// Data in a flow mapping.
		{
			"kind: Secret\ndata: {user: YWRtaW4=, \"host\": 'a,b'}\nstringData: {}\n",
			"kind: Secret\ndata: {user: <withheld>, \"host\": <withheld>}\nstringData: {}\n",
		},
		// A wrapped quoted value, under its key and level with it.
		{
			"kind: Secret\nstringData:\n  a: \"first part\n    second part\"\n  b: \"one\n  two\"\n  c: x\n",
			"kind: Secret\nstringData:\n  a: <withheld>\n  b: <withheld>\n  c: <withheld>\n",
		},
		// A flow mapping over several lines.
		{
			"kind: Secret\nstringData: {conf: '{\"a\": \"p}w\"}',\n  user: admin,\n  host: db\n}\ntype: Opaque\n",
			"kind: Secret\nstringData: {conf: <withheld>,\n  user: <withheld>,\n  host: <withheld>\n}\ntype: Opaque\n",
		},
		// Its brace on the last entry's line or a line of its own stays.
		{
			"kind: Secret\nstringData: {\n  user: 'a,}',\n  host: db}\ntype: Opaque\n",
			"kind: Secret\nstringData: {\n  user: <withheld>,\n  host: <withheld>}\ntype: Opaque\n",
		},
		{"kind: Secret\ndata: {\n  user: YWRtaW4=\n  }\n", "kind: Secret\ndata: {\n  user: <withheld>\n  }\n"},
		{
			"kind: Secret\nstringData: {\n  password: a,\n  db_password: b}\n",
			"kind: Secret\nstringData: {\n  password: <withheld>,\n  db_password: <withheld>}\n",
		},
		// Escaped quotes in a flow mapping's values.
		{
			"kind: Secret\nstringData: {a: \"x\\\",y\", b: 'it''s,z'}\n",
			"kind: Secret\nstringData: {a: <withheld>, b: <withheld>}\n",
		},
		// A base64-encoded JWT goes whole.
		{base64.StdEncoding.EncodeToString([]byte(sampleJWT)), "<withheld>"},
		// An anchored mapping.
		{"kind: Secret\nstringData: &creds\n  user: admin\n", "kind: Secret\nstringData: &creds\n  user: <withheld>\n"},
		{"kind: Secret\nstringData: &c {user: admin}\n", "kind: Secret\nstringData: &c {user: <withheld>}\n"},
		// kubectl's copy of what it applied holds the data too.
		{
			"apiVersion: v1\ndata:\n  user: YWRtaW4=\nkind: Secret\nmetadata:\n  annotations:\n    kubectl.kubernetes.io/last-applied-configuration: |\n      {\"apiVersion\":\"v1\",\"data\":{\"user\":\"YWRtaW4=\"},\"kind\":\"Secret\"}\n  name: db\n",
			"apiVersion: v1\ndata:\n  user: <withheld>\nkind: Secret\nmetadata:\n  annotations:\n    kubectl.kubernetes.io/last-applied-configuration: <withheld>\n  name: db\n",
		},
		{
			"kind: Secret\nmetadata:\n  annotations:\n    kubectl.kubernetes.io/last-applied-configuration:\n      '{\"data\":{\"user\":\"YWRtaW4=\"}}'\n  name: db\n",
			"kind: Secret\nmetadata:\n  annotations:\n    kubectl.kubernetes.io/last-applied-configuration: <withheld>\n  name: db\n",
		},
	} {
		if got, _ := WithholdSecrets(c.in); got != c.want {
			t.Errorf("WithholdSecrets(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// A token past a pattern that knows only its start.
	if got := withholdTokens("KEY=bedrock-api-key-" + "YmVkcm9jay5hbWF6b25hd3MuY29t" + "Lz9BY3Rpb249Q2FsbA=="); got != "KEY=<withheld>" {
		t.Errorf("withholdTokens keeps the key's payload: %q", got)
	}
	// A PGP private key longer than any keyword window.
	pgp := "-----BEGIN PGP " + "PRIVATE KEY BLOCK-----\n" + strings.Repeat(sampleRandom+"\n", 60) + "-----END PGP " + "PRIVATE KEY BLOCK-----\nafter"
	if got, _ := WithholdSecrets(pgp); got != "<withheld private key>\nafter" {
		t.Errorf("WithholdSecrets(pgp) = %.120q", got)
	}
	// An allowlisted line below a token's line lets only itself go.
	if got, _ := WithholdSecrets("ARG FOO_KEY=" + sampleRandom + "\nRUN --mount=type=secret,id=x cat /run/secrets/x\n"); strings.Contains(got, sampleRandom) {
		t.Errorf("WithholdSecrets leaks above an allowlisted line: %q", got)
	}
	// A base64 JWT wrapped over more lines than a keyword window holds.
	b64jwt := base64.StdEncoding.EncodeToString([]byte(sampleJWT + strings.Repeat(sampleRandom, 60)))
	var wrapped []string
	for len(b64jwt) > 76 {
		wrapped, b64jwt = append(wrapped, b64jwt[:76]), b64jwt[76:]
	}
	if got := withholdTokens(strings.Join(append(wrapped, b64jwt), "\n")); got != "<withheld>" {
		t.Errorf("withholdTokens keeps a wrapped JWT's tail: %.80q", got)
	}
	// An element's text over more lines than a name's reach.
	if got, _ := WithholdSecrets("<config>\n  <clientSecret><![CDATA[\nl1\nl2\nl3\nl4\n]]></clientSecret>\n</config>"); got != "<config>\n  <clientSecret><withheld></clientSecret>\n</config>" {
		t.Errorf("WithholdSecrets keeps a wrapped element's text: %q", got)
	}
	// A rule that needs the whole URL: Sidekiq's user and password.
	if got, _ := WithholdSecrets("https://" + "cafe1234:beef5678" + "@gems.contribsys.com/"); got != "https://<withheld>@gems.contribsys.com/" {
		t.Errorf("WithholdSecrets keeps half of a Sidekiq credential: %q", got)
	}
	// A token whose rule keyword is in no part of it, far below that keyword.
	far := "airtable:\n" + strings.Repeat("  base: app\n", 200) + "  pat: " + sampleAirPAT + "\n"
	if got := withholdTokens(far); strings.Contains(got, sampleAirPAT[3:]) {
		t.Error("withholdTokens keeps an Airtable PAT far below its keyword")
	}
	// A rule with a form that has no keyword beside one that has (Sourcegraph).
	hex := strings.Repeat("3f9a0c7e1b", 4)
	if got := withholdTokens("sourcegraph:\n" + strings.Repeat("  base: app\n", 200) + "  value: " + hex + "\n"); strings.Contains(got, hex) {
		t.Error("withholdTokens keeps a bare Sourcegraph token far below its keyword")
	}
	// The keyword in a value withheld by its name.
	if got, _ := WithholdSecrets("credentials: airtable\npat: " + sampleAirPAT + "\n"); strings.Contains(got, sampleAirPAT[3:]) {
		t.Errorf("WithholdSecrets keeps an Airtable PAT whose keyword went by name: %q", got)
	}
	// Windows line ends.
	for _, in := range []string{
		"kind: Secret\r\ndata:\r\n  user: YWRtaW4=\r\n",
		"env:\r\n  - name: DB_PASS\r\n    value: YWRtaW4=\r\n",
		"db_password:\r\n  YWRtaW4=\r\n",
	} {
		if got, _ := WithholdSecrets(in); strings.Contains(got, "YWRtaW4=") {
			t.Errorf("WithholdSecrets leaks with CRLF: %q", got)
		}
	}
	// A structured log line: a list under a name of a secret, a URL whose
	// slashes JSON escapes, name/value entries with a field between.
	for _, c := range []struct{ in, secret string }{
		{`{"msg":"a\nb","allowedTokens":["hunter2","hunter3"]}`, "hunter"},
		{`{"dsn":"postgres:\/\/app:hunter2@db:5432\/app"}`, "hunter"},
		{`{"msg":"a\nb","env":[{"name":"FOO_KEY","source":"env","value":"` + sampleRandom + `"}]}`, sampleRandom},
		{`{"msg":"a\nb","env":[{"name":"DB_PASSWORD","source":"env","value":924618}]}`, "924618"},
		{`{"message":"password: hunter2","stack":"a\nb"}`, "hunter"},
		{`{"message":"password: hunter2"}`, "hunter"},
		{`{"key":"9f8Kq2Lm4Z\/t7XwPb3Rv6Yn1Hc5==","stack":"a\nb"}`, "t7XwPb3Rv6"},
		{`{"pat":"` + sampleAirPAT + `","stack":"a\nb"}`, sampleAirPAT[3:]},
		// One in a Secret keeps its place in the YAML.
		{"kind: Secret\nstringData:\n  config.json: |\n    " + `{"password":"hunter2","note":"a\nb"}` + "\n  user: hunter3\n", "hunter"},
		// A key logged one line per record; a keyword in a withheld value.
		{`{"msg":"-----BEGIN PRIVATE KEY` + `-----"}` + "\n" + `{"msg":"` + sampleRandom + `"}` + "\n" + `{"msg":"-----END PRIVATE KEY` + `-----"}`, sampleRandom},
		{`{"secretName":"sourcegraph","value":"` + strings.Repeat("3f9a0c7e1b", 4) + `"}`, "3f9a0c7e1b"},
	} {
		if got, _ := WithholdSecrets(c.in); strings.Contains(got, c.secret) {
			t.Errorf("WithholdSecrets leaks from a JSON line: %q", got)
		}
	}
	// A key a logger clipped inside one field takes only that field.
	clipped := `{"key":"-----BEGIN PRIVATE KEY` + `-----\n` + sampleRandom + `"}` + "\n" + `{"msg":"next"}`
	if got, _ := WithholdSecrets(clipped); got != `{"key":"<withheld private key>"}`+"\n"+`{"msg":"next"}` {
		t.Errorf("WithholdSecrets on a clipped key in a JSON line = %q", got)
	}
	// A curl command's header five lines on, past a long body.
	curl := "curl -X POST https://example.org/v1 \\\n  -d '{\"q\":\"" + strings.Repeat("a", 2000) + "\"}' \\\n  -H \"Authorization: Bearer " + sampleRandom + "\"\n"
	if got, _ := WithholdSecrets(curl); strings.Contains(got, sampleRandom) {
		t.Errorf("WithholdSecrets leaks the curl header: %.80q", got[len(got)-80:])
	}
}

func TestWithholdJSONTokens(t *testing.T) {
	old := `{"env":[{"name":"FOO_KEY","value":"` + sampleRandom + `"},{"name":"BAR_KEY","value":"` + sampleRandom + ` "},{"name":"BAZ_KEY","value":"` + sampleRandom + `\n"},{"name":"HOOK","value":"` + sampleSlack + `"}],"apiUrl":"https://api.example.com/v1","accessModes":["ReadWriteOnce"],"x":"token ` + samplePAT + ` here","airtable":{"pat":"` + sampleAirPAT + `"},"image":"ghcr.io/acme/app:` + strings.Repeat("3f9a0c7e1b", 4) + `"}`
	got := string(WithholdJSON([]byte(old)))
	// A commit-pinned image tag reads like a bare Sourcegraph token; without
	// its keyword it stays.
	if !strings.Contains(got, strings.Repeat("3f9a0c7e1b", 4)) {
		t.Fatalf("WithholdJSON withholds a commit-pinned image tag: %s", got)
	}
	for _, leak := range []string{sampleRandom, sampleSlack, samplePAT, sampleAirPAT[3:]} {
		if strings.Contains(got, leak) {
			t.Fatalf("WithholdJSON leaks %q: %s", leak, got)
		}
	}
	for _, keep := range []string{"https://api.example.com/v1", "ReadWriteOnce", `"token <withheld> here"`} {
		if !strings.Contains(got, keep) {
			t.Fatalf("WithholdJSON lost %s: %s", keep, got)
		}
	}
	out, err := RestoreWithheld([]byte(got), []byte(old))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{sampleRandom + `"`, sampleRandom + ` "`, sampleRandom + `\n"`, sampleSlack, samplePAT, sampleAirPAT} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("RestoreWithheld lost %s: %s", want, out)
		}
	}
}

func BenchmarkWithholdSecrets(b *testing.B) {
	manifest := strings.Repeat("spec:\n  image: nginx:1.27\n  env:\n    - name: PORT\n      value: \"80\"\n    - name: DB_PASSWORD\n      value: hunter2\n  url: https://example.com/x\n", 60)
	log := strings.Repeat("2026-12-02T10:00:00Z info GET /api/items 200 12ms user=42 path=/var/lib/app\n", 4000)
	for name, text := range map[string]string{"manifest": manifest, "log": log} {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(text)))
			for b.Loop() {
				WithholdSecrets(text)
			}
		})
	}
}

// A setting's name tells a secret by the same rule as the console's
// (console/src/lib/deploy.ts, secretName).
func TestSecretName(t *testing.T) {
	for _, n := range []string{"SMTP_PASSWORD", "DB_PASS", "smtpPass", "API_KEY", "GITHUB_TOKEN", "JWT_SECRET"} {
		if !SecretName(n) {
			t.Errorf("%s is no secret", n)
		}
	}
	for _, n := range []string{"TZ", "PASSAGE", "LOG_LEVEL", "DATABASE_URL", "KEYBOARD"} {
		if SecretName(n) {
			t.Errorf("%s is a secret", n)
		}
	}
}
