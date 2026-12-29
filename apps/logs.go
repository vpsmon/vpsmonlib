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

// secretName matches names whose value is hidden: whole words such as "password",
// "pass" only as its own word, and "key" only after a word that makes it secret.
const secretName = `(?:[a-z0-9_.-]*(?:password|passwd|passphrase|pwd|secret|token|credential|cookie|signature|session[_-]?id|\bsid|\bsig)[a-z0-9_.-]*` +
	`|[a-z0-9_.-]*(?:api|access|private|secret|signing|encryption)[ _.-]?key[a-z0-9_.-]*` +
	`|(?:[a-z0-9_.-]*(?:[_.-]|db|sql|user|admin|root|mail|smtp|redis|mongo|ftp|ldap))?pass` +
	`|(?:[a-z0-9_.-]*[_.-])?(?:app|jwt|sign|master|encrypt|license|ssh|hmac|aes|auth|service|webhook|client|shared|session|storage|account)[_.-]?key(?:[_.-][a-z0-9_.-]*)?)`

// secretValue matches a quoted text with escapes, a list or object on one line, or
// everything up to the next space. It can take in too much, which is the safe side.
const secretValue = `(?:\\"(?:[^"\\\r\n]|\\[^"\r\n])*(?:\\")?|"(?:[^"\\\r\n]|\\.)*"?|'(?:[^'\\\r\n]|\\.)*'?|\[[^\]\r\n]*\]?|\{[^}\r\n]*\}?|[^\s"']+)`

var redactions = []struct {
	pattern *regexp.Regexp
	replace string
}{
	// A key can be cut off at either end of the excerpt.
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|$)`), redacted},
	{regexp.MustCompile(`^(?:[A-Za-z0-9+/= \t]+\n)+[^\n]*-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`), redacted},
	// These headers can hold several secrets in many forms.
	{regexp.MustCompile(`(?i)((?:proxy-)?authorization|(?:set-)?cookie)((?:\\?["'])?[ \t]*(?:=>|[:=])[ \t]*)[^\r\n]+`), "${1}${2}" + redacted},
	{regexp.MustCompile(`(?i)\b(bearer|basic)[ \t]+(?:[A-Za-z0-9._~+/-]{16,}=*|[A-Za-z0-9+/]{4,}=+)`), "${1} " + redacted},
	// Addresses with a password, and Go's form for MySQL.
	{regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)(?:[^\s/"']*|[^\s/@:"']*:[^\s"']*)@`), "${1}" + redacted + "@"},
	{regexp.MustCompile(`[^\s:@/"'=]+:[^\s"']*@((?:tcp|udp|unix)\()`), redacted + "@${1}"},
	// Addresses that are secrets themselves.
	{regexp.MustCompile(`(hooks\.slack(?:-gov)?\.com/(?:services|workflows|triggers)/)[^\s"']+`), "${1}" + redacted},
	{regexp.MustCompile(`(discord(?:app)?\.com/api/(?:v\d+/)?webhooks/)[^\s"']+`), "${1}" + redacted},
	{regexp.MustCompile(`(webhook\.office\.com/)[^\s"']+`), "${1}" + redacted},
	// Statements, configuration and commands that take a password without a sign.
	{regexp.MustCompile(`(?i)\b(password|identified[ \t]+by(?:[ \t]+password)?)([ \t]+)(?:'(?:[^'\\\r\n]|\\.|'')*'?|"(?:[^"\\\r\n]|\\.)*"?)`), "${1}${2}" + redacted},
	{regexp.MustCompile(`(?i)\b(requirepass|masterauth)([ \t]+)[^\s"']+`), "${1}${2}" + redacted},
	{regexp.MustCompile(`(\s(?:-u|--user)[ =]?["']?[^\s:"']+:)[^\s"']+`), "${1}" + redacted},
	{regexp.MustCompile(`(redis-cli\b[^\r\n]*?\s-a[ \t]+)[^\s]+`), "${1}" + redacted},
	{regexp.MustCompile(`\b(bot)?\d{6,12}:[A-Za-z0-9_-]{30,}`), "${1}" + redacted},
	// Well-known token formats.
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.?[A-Za-z0-9_-]*`), redacted},
	{regexp.MustCompile(`\b(?:(?:sk|rk)[-_][A-Za-z0-9_-]{16,}|whsec_[A-Za-z0-9+/=_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|gl[a-z]{2,6}-[A-Za-z0-9_-]{16,}|npm_[A-Za-z0-9]{20,}|pypi-[A-Za-z0-9_-]{20,}|xox[a-z]-[A-Za-z0-9-]{10,}|xapp-[A-Za-z0-9-]{10,}|SG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,}|AIza[A-Za-z0-9_-]{30,}|A(?:KIA|SIA)[A-Z0-9]{16}|shp[a-z]{2}_[a-fA-F0-9]{20,}|do[a-z]_v1_[a-f0-9]{20,}|hf_[A-Za-z0-9]{20,}|dckr_pat_[A-Za-z0-9_-]{16,}|hv[sbr]\.[A-Za-z0-9_-]{16,}|GOCSPX-[A-Za-z0-9_-]{16,}|re_[A-Za-z0-9_]{20,})|AGE-SECRET-KEY-[A-Z0-9]+`), redacted},
}

var (
	namedSecret = regexp.MustCompile(`(?i)(\b` + secretName + `(?:\\?["'])?[ \t]*(?:=>|[:=])[ \t]*)(` + secretValue + `)`)
	// Lists of variables and settings: "name":"DB_PASSWORD","value":"…".
	pairSecret = regexp.MustCompile(`(?i)(\b(?:name|key)\\?["']?[ \t]*[:=][ \t]*\\?["']` + secretName + `\\?["'][ \t]*,?[ \t]*\\?["']?value\\?["']?[ \t]*[:=][ \t]*)(` + secretValue + `)`)
	tagSecret  = regexp.MustCompile(`(?i)(<(?:[a-z0-9_.-]+:)?` + secretName + `(?:[ \t][^>\r\n]*)?>)([^<\r\n]+)`)
	flagSecret = regexp.MustCompile(`(?i)((?:^|\s)--?` + secretName + `[ \t]+)(` + secretValue + `)`)
	// plainValue is what programs print about a secret, instead of the secret.
	plainValue = regexp.MustCompile(`(?i)^(?:expired|valid|invalid|missing|required|revoked|rejected|unauthorized|incorrect|wrong|not|no|none|null|nil|undefined|empty|unset|true|false|yes|is|was|must|has|cannot|failed)[.,;:!)]*$`)
	counter    = regexp.MustCompile(`(?i)tokens?(?:_count|_limit|_usage|s)?["'\\]*[ \t]*[:=][ \t]*$`)
	number     = regexp.MustCompile(`^\d{1,7}[.,;)}\]]*$`)
)

// harmless matches values without any letter or digit, such as '}' in a syntax error.
var harmless = regexp.MustCompile(`^[^A-Za-z0-9]*$`)

func hideNamed(text string, pattern *regexp.Regexp) string {
	return pattern.ReplaceAllStringFunc(text, func(match string) string {
		parts := pattern.FindStringSubmatch(match)
		name, value := parts[1], parts[2]
		if plainValue.MatchString(value) || harmless.MatchString(value) || strings.Contains(strings.ToLower(name), "tokeniz") || value == redacted || counter.MatchString(name) && number.MatchString(value) {
			return match
		}
		return name + redacted
	})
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
	for _, pattern := range []*regexp.Regexp{pairSecret, tagSecret, namedSecret, flagSecret} {
		text = hideNamed(text, pattern)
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
