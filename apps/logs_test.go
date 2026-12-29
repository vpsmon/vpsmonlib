package apps

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestLogsHideSecrets(t *testing.T) {
	const secret = "hunter2Secret0123456789"
	for _, line := range []string{
		`password=¤`, `PASSWORD: ¤`, `{"db_password":"¤","ok":true}`, `{\"apiKey\":\"¤\"}`, `STRIPE_SECRET_KEY='¤ with spaces ¤'`, `token => ¤`,
		`DB_PASS=¤`, `MYSQL_PASS: ¤`, `smtp_pass=¤`, `pass: ¤`, `APP_KEY=base64:¤`, `JWT_KEY=¤`, `SIGNING_KEY=¤`, `MASTER_KEY=¤`, `AWS_SECRET_ACCESS_KEY=¤`, `api.key=¤`,
		`"password":"ab\"¤"`, `{\"password\":\"ab ¤\"}`, `password=abc,¤`, `password=ab&¤`, `password=ab;¤`, `"secrets":["a","¤"]`, `"credentials":{"user":"a","x":"¤"}`, `GET /?access_token=¤&page=2`,
		`--password ¤`, `mysqldump --password=¤ db`, `cli --token ¤ --verbose`, `-api-key "¤"`,
		"ALTER USER app WITH PASSWORD '¤'", "CREATE USER a IDENTIFIED BY '¤'", `{"name":"DB_PASSWORD","value":"¤"}`, `{\"name\":\"API_TOKEN\",\"value\":\"¤\"}`,
		`<password>¤</password>`, `<db:Password type="text">¤</db:Password>`, `<add key="Password" value="¤" />`, `dbPass=¤`, `dbpass: ¤`, `SharedAccessKey=¤`, `awsAccessKey=¤`,
		`jwtSigningKey: ¤`, `myPrivateKey=¤`, `secret key: ¤`, `api key: ¤`, `curl -u user:¤ https://x`, `curl --user user:¤ https://x`, `requirepass ¤`, `redis-cli -h x -a ¤ ping`,
		`dckr_pat_¤`, `hvs.¤`, `GOCSPX-¤`, `https://acme.webhook.office.com/webhookb2/¤`, `blob?sv=2024&sig=¤`, `X-Amz-Signature=¤`, `postgres://u:pa/¤@host/db`,
		`Authorization: Bearer ¤`, `"authorization": "Basic ¤"`, `\"authorization\": \"Token ¤\"`, `Authorization: Digest username="x", response="¤"`, `Proxy-Authorization: Basic ¤`, `sent bearer ¤`,
		`Cookie: _ga=x; session=¤; connect.sid=¤`, `Set-Cookie: sid=¤; Path=/`, `cookie => a=¤`,
		`connect postgres://app:¤@db:5432/x`, `redis://:hunter2-p@ss¤@cache/0`, `root:¤@tcp(127.0.0.1:3306)/db`, `amqp://u:¤@mq`,
		`https://hooks.slack.com/services/T000/B000/¤`, `https://discord.com/api/webhooks/123/¤`, `https://api.telegram.org/bot123456789:AAE` + secret + `abcdef/sendMessage`,
		`jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.¤`, `using sk-¤`, `sk_live_¤`, `whsec_¤`, `glpat-¤`, `npm_¤`, `SG.¤.¤`, `AIzaSy¤¤`, `ghp_¤`, `github_pat_¤`, `xoxb-1234-¤`, `hf_¤`,
	} {
		line = strings.ReplaceAll(line, "¤", secret)
		got := cleanLog("before\n" + line + "\nafter")
		if strings.Contains(got, secret) || strings.Contains(got, "hunter2") || !strings.HasPrefix(got, "before\n") || !strings.HasSuffix(got, "\nafter") {
			t.Errorf("%s\n became %q", line, got)
		}
	}
	key := "-----BEGIN RSA PRIVATE KEY-----\nMIIEabcdef0123456789\nhunter2==\n-----END RSA PRIVATE KEY-----"
	for name, text := range map[string]string{"whole": "a\n" + key + "\nz", "end cut": "a\n" + key[:60], "start cut": key[40:] + "\nz"} {
		if got := cleanLog(text); strings.Contains(got, "MIIE") || strings.Contains(got, "hunter2") {
			t.Errorf("%s key: %q", name, got)
		}
	}
}

func TestLogsKeepUsefulText(t *testing.T) {
	for _, line := range []string{
		"panic: runtime error: index out of range [5] with length 3", "Error: connect ECONNREFUSED 127.0.0.1:5432", "listening on http://0.0.0.0:3000/health",
		"expected 3 tokens, got 5", "GET /api/users 500 12ms", "Main process exited, code=exited, status=4/NOPERMISSION", "\tat main (/app/server.js:10:3)",
		"Basic authentication failed for user bob", "max_tokens=4096 temperature=1", "prompt_tokens: 812, completion_tokens: 40", "invalid token: expired", "error: password: required", "token=null",
		"password authentication failed for user \"app\"", "bypass=true compass=north", "primary_key=12 foreign_key=9 keyboard=us", "pulled alpine:3.20@sha256:d9e853", "user@example.com logged in at 10:32:05",
		`duplicate key value violates unique constraint "pk_user_accounts_email_idx"`, "SyntaxError: Unexpected token: '}'", "tokenizer: loading model", "signature: valid", "-u root",
		"author: Jane", "listening on tcp(0.0.0.0:80)",
	} {
		if got := cleanLog("x\n" + line); got != "x\n"+line {
			t.Errorf("%q became %q", line, got)
		}
	}
	if got := cleanLog("\x1b[31mred\x1b[0m \x1b]0;title\x07‮evil\x00\r\nnext"); got != "red evil\nnext" {
		t.Errorf("control characters: %q", got)
	}
}

func TestAPromptDoesNotHideTheNextLine(t *testing.T) {
	const text = "Enter password:\n2026-12-29T10:00:00Z started\nsecret:\n\tindented"
	if got := cleanLog(text); got != text {
		t.Fatalf("%q", got)
	}
}

func TestRedactingHostileTextIsFast(t *testing.T) {
	for _, unit := range []string{"password", "a", "=", "<password>", "redis-cli -a ", " -u a:", `"name":"password",`, "password '", "\"", "\\", "\\\"", "token=\"", "-----BEGIN PRIVATE KEY-----", "a:b@", "://", "eyJ", "_key", "--pass ", "[", "A1+/\n"} {
		started := time.Now()
		cleanLog(strings.Repeat(unit, 2*excerptBytes/len(unit)))
		if took := time.Since(started); took > 5*time.Second { // Generous for the race detector.
			t.Errorf("%q took %s", unit, took)
		}
	}
}

func TestLogsKeepABoundedEnd(t *testing.T) {
	var many strings.Builder
	for range 500 {
		many.WriteString("ordinary line\n")
	}
	if got := cleanLog(many.String() + "last"); strings.Count(got, "\n") != logLines-1 || !strings.HasSuffix(got, "last") {
		t.Fatalf("%d lines", strings.Count(got, "\n")+1)
	}
	// Cutting must not reveal the end of a secret or break a character.
	for _, text := range []string{
		"password=" + strings.Repeat("ą", excerptBytes) + " tail", strings.Repeat("ž", excerptBytes),
		"start\n" + strings.Repeat("long line ", 5000), "secret=" + strings.Repeat("s3cr3t", 20000),
	} {
		got := cleanLog(text)
		if len(got) > logBytes || !utf8.ValidString(got) || strings.Contains(got, "ąą") || strings.Contains(got, "s3cr3t") {
			t.Errorf("%.30q became %d bytes: %.60q", text, len(got), got)
		}
	}
}

func TestReadLogFormats(t *testing.T) {
	frame := func(stream byte, text string) []byte {
		header := []byte{stream, 0, 0, 0, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(header[4:], uint32(len(text)))
		return append(header, text...)
	}
	framed := append(frame(1, "out\n"), frame(2, "err pass")...)
	framed = append(framed, frame(2, "word=hunter2\nend\n")...)
	for name, test := range map[string][2]string{
		"framed":    {string(framed), "out\nerr password=[redacted]\nend"},
		"terminal":  {"plain output\n", "plain output"},
		"short":     {"hi", "hi"},
		"empty":     {"", ""},
		"cut short": {string(framed[:14]), "out"},
	} {
		if got, err := readLog(strings.NewReader(test[0])); err != nil || got != test[1] {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	// The end survives, however much a container printed.
	var big bytes.Buffer
	for range 3000 {
		big.Write(frame(1, strings.Repeat("x", 100)+"\n"))
	}
	big.Write(frame(2, "the cause\n"))
	if got, err := readLog(&big); err != nil || !strings.HasSuffix(got, "the cause") || len(got) > logBytes {
		t.Fatalf("%v %d", err, len(got))
	}
}
