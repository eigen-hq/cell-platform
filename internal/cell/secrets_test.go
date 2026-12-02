package cell

import (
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
