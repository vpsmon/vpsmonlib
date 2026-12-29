package apps

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Docker's answers include every label of every container, at any size. A picker
// reads them as a stream and builds only the wanted fields, so neither a secret nor a
// huge label is ever held in memory. Names must match exactly: encoding/json alone
// would let a label called "exitcode" replace Docker's "exitCode".

// fields names what to keep of an object. A nil entry is a plain value. Fields of
// objects inside an array are named as if the array were not there.
type fields map[string]fields

const (
	maxStringBytes = 1 << 10
	maxDepth       = 64
	maxInnerItems  = 100   // Such as the ports of one container.
	maxItems       = 20000 // In one answer, at any depth.
)

var errTooDeep = errors.New("response is nested too deeply")

type picker struct {
	decoder *json.Decoder
	items   int // Kept so far in the current value.
}

func newPicker(source io.Reader) *picker {
	decoder := json.NewDecoder(&stringLimiter{source: source})
	decoder.UseNumber() // Nanosecond times do not fit a float.
	return &picker{decoder: decoder}
}

// next decodes the next value of the stream into out.
func (p *picker) next(want fields, out any) error {
	p.items = 0
	value, err := p.value(want, 0)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (p *picker) value(want fields, depth int) (any, error) {
	token, err := p.decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, nested := token.(json.Delim)
	if !nested {
		return token, nil
	}
	if want == nil { // A plain value was expected.
		return nil, p.skip(1)
	}
	if depth > maxDepth {
		return nil, errTooDeep
	}
	if delimiter == '[' {
		list := []any{}
		for p.decoder.More() {
			// Leave out what exceeds the limits. One odd container must not hide the rest.
			if p.items >= maxItems || depth > 0 && len(list) >= maxInnerItems {
				if err := p.skip(0); err != nil {
					return nil, err
				}
				continue
			}
			p.items++
			value, err := p.value(want, depth+1)
			if err != nil {
				return nil, err
			}
			list = append(list, value)
		}
		_, err := p.decoder.Token()
		return list, err
	}
	object := map[string]any{}
	for p.decoder.More() {
		name, err := p.decoder.Token()
		if err != nil {
			return nil, err
		}
		inner, wanted := want[fmt.Sprint(name)]
		if !wanted {
			if err := p.skip(0); err != nil {
				return nil, err
			}
			continue
		}
		value, err := p.value(inner, depth+1)
		if err != nil {
			return nil, err
		}
		object[fmt.Sprint(name)] = value
	}
	_, err = p.decoder.Token()
	return object, err
}

// skip reads past one value, or past the rest of one that is already open.
func (p *picker) skip(open int) error {
	for {
		token, err := p.decoder.Token()
		if err != nil {
			return err
		}
		switch token {
		case json.Delim('{'), json.Delim('['):
			open++
		case json.Delim('}'), json.Delim(']'):
			open--
		}
		if open <= 0 {
			return nil
		}
	}
}

// stringLimiter shortens every JSON string to maxStringBytes while reading.
type stringLimiter struct {
	source   io.Reader
	inString bool
	escape   int // Bytes left of an escape sequence.
	length   int
}

func (l *stringLimiter) Read(p []byte) (int, error) {
	for {
		n, err := l.source.Read(p)
		kept := 0
		for _, b := range p[:n] {
			if l.keep(b) {
				p[kept] = b
				kept++
			}
		}
		if kept > 0 || err != nil || n == 0 {
			return kept, err
		}
	}
}

func (l *stringLimiter) keep(b byte) bool {
	if !l.inString {
		if b == '"' {
			l.inString, l.length, l.escape = true, 0, 0
		}
		return true
	}
	// An escape sequence is kept or dropped as a whole.
	fits := l.length < maxStringBytes
	switch {
	case l.escape > 0:
		l.escape--
		if l.escape == 5 && b != 'u' { // Only \u has four more digits.
			l.escape = 0
		}
		if l.escape == 5 {
			l.escape = 4
		}
		if l.escape == 0 {
			l.length++
		}
	case b == '"':
		l.inString = false
		return true
	case b == '\\':
		l.escape = 6
	default:
		l.length++
	}
	return fits
}
