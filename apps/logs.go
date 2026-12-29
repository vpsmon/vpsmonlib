package apps

import (
	"bufio"
	"encoding/binary"
	"io"
	"regexp"
	"strings"
	"unicode"
)

const (
	logLines = 50
	logBytes = 8 << 10
	redacted = "[redacted]"

	maxLogRead = 64 << 20
)

var redactions = []struct {
	pattern *regexp.Regexp
	replace string
}{
	// A key can be cut off at either end of the excerpt.
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`), redacted},
	{regexp.MustCompile(`^(?:[A-Za-z0-9+/= \t]+\n)+[^\n]*-----END [A-Z0-9 ]*PRIVATE KEY-----`), redacted},
	{regexp.MustCompile(`(?i)(authorization["']?\s*[:=]\s*["']?)[^\r\n"']+`), "${1}" + redacted},
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`), "${1} " + redacted},
	{regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^\s/"']*@`), "${1}" + redacted + "@"},
	{regexp.MustCompile(`(?i)([a-z0-9_.-]*(?:passw(?:or)?d|passwd|pwd|passphrase|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|encryption[_-]?key|credential|cookie|session[_-]?id)[a-z0-9_.-]*\\?["']?\s*(?:=>|[:=])\s*)(?:\\?"[^"\r\n]*"?|'[^'\r\n]*'?|[^\s,;&"']+)`), "${1}" + redacted},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.?[A-Za-z0-9_-]*`), redacted},
	{regexp.MustCompile(`\b(?:sk|rk|pk)[-_][A-Za-z0-9_-]{16,}|\bgh[pousr]_[A-Za-z0-9]{20,}|\bgithub_pat_[A-Za-z0-9_]{20,}|\bxox[a-z]-[A-Za-z0-9-]{10,}|\bA(?:KIA|SIA)[A-Z0-9]{16}\b`), redacted},
}

// excerptBytes bounds the work of redacting. It is larger than the result, so that
// a secret is recognized before the text is cut to its final length.
const excerptBytes = 64 << 10

// tail keeps the end of what is written to it.
type tail struct{ data []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.data = append(t.data, p[max(0, len(p)-excerptBytes):]...)
	if len(t.data) > 2*excerptBytes {
		t.data = append(t.data[:0], t.data[len(t.data)-excerptBytes:]...)
	}
	return len(p), nil
}

// readLog reads container output. Docker puts an 8-byte header with the length
// before each piece, except for containers with a terminal.
func readLog(source io.Reader) (string, error) {
	reader := bufio.NewReader(io.LimitReader(source, maxLogRead))
	var out tail
	header, _ := reader.Peek(8)
	if len(header) < 8 || header[0] > 2 || header[1] != 0 || header[2] != 0 || header[3] != 0 {
		if _, err := io.Copy(&out, reader); err != nil {
			return "", err
		}
		return cleanLog(string(out.data)), nil
	}
	for {
		var frame [8]byte
		if _, err := io.ReadFull(reader, frame[:]); err == io.EOF || err == io.ErrUnexpectedEOF {
			return cleanLog(string(out.data)), nil
		} else if err != nil {
			return "", err
		}
		if _, err := io.CopyN(&out, reader, int64(binary.BigEndian.Uint32(frame[4:]))); err != nil && err != io.EOF {
			return "", err
		}
	}
}

var terminalCodes = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-_])`)

// cleanLog removes terminal codes and likely secrets, then keeps the end. It is
// best effort: a program can print a secret in a form nobody can recognize.
func cleanLog(text string) string {
	if len(text) > excerptBytes {
		text = dropPartial(text[len(text)-excerptBytes:])
	}
	text = strings.ToValidUTF8(text, "�")
	text = terminalCodes.ReplaceAllString(text, "")
	text = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, strings.ReplaceAll(text, "\r\n", "\n"))
	for _, rule := range redactions {
		text = rule.pattern.ReplaceAllString(text, rule.replace)
	}
	lines := strings.Split(strings.TrimRight(text, "\n \t"), "\n")
	lines = lines[max(0, len(lines)-logLines):]
	text = strings.Join(lines, "\n")
	if len(text) > logBytes {
		text = dropPartial(text[len(text)-logBytes:])
	}
	return text
}

// dropPartial removes the beginning of a cut excerpt up to a safe boundary, so it
// cannot start with half a secret or half a character.
func dropPartial(text string) string {
	if _, rest, found := strings.Cut(text, "\n"); found && rest != "" {
		return rest
	}
	if i := strings.IndexAny(text, " \t"); i >= 0 {
		return text[i+1:]
	}
	return redacted
}
