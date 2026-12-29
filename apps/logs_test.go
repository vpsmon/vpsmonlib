package apps

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestLogsHideSecrets(t *testing.T) {
	for _, line := range []string{
		`password=hunter2-secret`, `PASSWORD: hunter2-secret`, `{"db_password":"hunter2-secret","ok":true}`, `{\"apiKey\":\"hunter2-secret\"}`,
		`STRIPE_SECRET_KEY='hunter2-secret with spaces'`, `token => hunter2-secret`, `Authorization: Bearer hunter2-secret`, `"authorization": "Basic hunter2-secret"`,
		`curl -H bearer hunter2-secret`, `connect postgres://app:hunter2-secret@db:5432/x`, `redis://:hunter2-p@ss-secret@cache/0`, `GET /?access_token=hunter2-secret&page=2`,
		`Set-Cookie: sid=hunter2-secret; Path=/`, `jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.hunter2-secret`, `using sk-hunter2-secret-0123456789`, `AWS_SECRET_ACCESS_KEY=hunter2-secret`,
	} {
		if got := cleanLog("before\n" + line + "\nafter"); strings.Contains(got, "hunter2") || strings.Contains(got, "ss-secret") || !strings.HasPrefix(got, "before\n") || !strings.HasSuffix(got, "\nafter") {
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
	} {
		if got := cleanLog("x\n" + line); got != "x\n"+line {
			t.Errorf("%q became %q", line, got)
		}
	}
	if got := cleanLog("\x1b[31mred\x1b[0m \x1b]0;title\x07‮evil\x00\r\nnext"); got != "red evil\nnext" {
		t.Errorf("control characters: %q", got)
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
