package dailyfood

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

const (
	flightRefPrefix      = "$"
	flightLiteralPrefix  = "$$"
	flightUndefined      = "$undefined"
	flightLazyPrefix     = "$L"
	flightPromisePrefix  = "$@"
	flightPathSeparator  = ":"
	flightElementMarker  = "$"
	flightElementLen     = 4
	flightElementTypeIdx = 1
	flightElementPropIdx = 3
	flightPropsSegment   = "props"
	flightRedirectPrefix = "NEXT_REDIRECT;"
	flightDigestSep      = ";"
)

type Flight struct {
	rows     map[string]any
	imports  map[string]string
	redirect string
}

func ParseFlight(data []byte) (*Flight, error) {
	flight := &Flight{rows: map[string]any{}, imports: map[string]string{}}

	pos := 0
	for pos < len(data) {
		colon := bytes.IndexByte(data[pos:], ':')
		if colon < 0 {
			break
		}

		id := string(data[pos : pos+colon])
		pos += colon + 1
		if pos >= len(data) {
			break
		}

		// A T row is exactly that many bytes with no newline after it, so it
		// cannot be split on newlines like the other rows.
		if data[pos] == 'T' {
			comma := bytes.IndexByte(data[pos:], ',')
			if comma < 0 {
				return nil, fmt.Errorf("row %s: text row without length", id)
			}

			length, err := strconv.ParseInt(string(data[pos+1:pos+comma]), 16, 64)
			if err != nil {
				return nil, fmt.Errorf("row %s: parse text length: %w", id, err)
			}

			start := pos + comma + 1
			end := start + int(length)
			if end > len(data) {
				return nil, fmt.Errorf("row %s: text row overruns the payload", id)
			}

			flight.rows[id] = string(data[start:end])
			pos = end

			continue
		}

		end := len(data)
		newline := bytes.IndexByte(data[pos:], '\n')
		if newline >= 0 {
			end = pos + newline
		}

		line := data[pos:end]
		pos = min(end+1, len(data))

		if len(line) == 0 {
			continue
		}

		switch line[0] {
		case 'I':
			var module []any
			err := json.Unmarshal(line[1:], &module)
			if err != nil {
				return nil, fmt.Errorf("row %s: parse import: %w", id, err)
			}

			if len(module) > 2 {
				name, _ := module[2].(string)
				flight.imports[id] = name
			}
		case 'E':
			var rowErr struct {
				Digest string `json:"digest"`
			}
			err := json.Unmarshal(line[1:], &rowErr)
			if err != nil {
				return nil, fmt.Errorf("row %s: parse error: %w", id, err)
			}

			// The digest is NEXT_REDIRECT;<replace|push>;<path>;<status>;
			target, ok := strings.CutPrefix(rowErr.Digest, flightRedirectPrefix)
			if ok {
				_, target, _ = strings.Cut(target, flightDigestSep)
				flight.redirect, _, _ = strings.Cut(target, flightDigestSep)
			}
		case '[', '{', '"':
			var value any
			err := json.Unmarshal(line, &value)
			if err != nil {
				return nil, fmt.Errorf("row %s: parse json: %w", id, err)
			}

			flight.rows[id] = value
		}
	}

	return flight, nil
}

// Redirect returns the path a server component redirected to, or "".
func (f *Flight) Redirect() string {
	return f.redirect
}

// Result returns the value row 0 points to, which is where a server action
// puts its answer.
func (f *Flight) Result() (any, error) {
	root, ok := f.Resolve(f.rows["0"]).(map[string]any)
	if !ok {
		return nil, fmt.Errorf("flight has no root row")
	}

	return root["a"], nil
}

// Props returns the resolved props of the first element rendering the client
// component exported under name.
func (f *Flight) Props(name string) (map[string]any, bool) {
	var props map[string]any

	f.walk(func(array []any) bool {
		if f.componentName(array) != name {
			return true
		}

		props, _ = f.Resolve(array[flightElementPropIdx]).(map[string]any)

		return false
	})

	return props, props != nil
}

// Notice returns the text of the first <b> after the DayStrip element among its
// siblings, which is where the page explains why a day can't be ordered.
func (f *Flight) Notice() string {
	var notice string

	f.walk(func(array []any) bool {
		for i, child := range array {
			element, ok := child.([]any)
			if !ok || f.componentName(element) != componentDayStrip {
				continue
			}

			for _, sibling := range array[i+1:] {
				bold, found := f.firstElement(sibling, "b")
				if found {
					notice = f.text(bold[flightElementPropIdx])
					return false
				}
			}
		}

		return true
	})

	return notice
}

// Resolve replaces every reference string in value with what it points to.
func (f *Flight) Resolve(value any) any {
	switch typed := value.(type) {
	case string:
		target, ok := f.deref(typed)
		if !ok {
			return typed
		}

		if text, isText := target.(string); isText {
			return text
		}

		return f.Resolve(target)
	case []any:
		resolved := make([]any, len(typed))
		for i, item := range typed {
			resolved[i] = f.Resolve(item)
		}

		return resolved
	case map[string]any:
		resolved := make(map[string]any, len(typed))
		for key, item := range typed {
			resolved[key] = f.Resolve(item)
		}

		return resolved
	default:
		return value
	}
}

// deref follows one reference. ok is false when text is not a reference to a
// row that exists.
func (f *Flight) deref(text string) (any, bool) {
	if !strings.HasPrefix(text, flightRefPrefix) {
		return nil, false
	}

	switch {
	case text == flightUndefined:
		return nil, true
	case strings.HasPrefix(text, flightLiteralPrefix):
		return text[1:], true
	}

	ref := text[1:]
	ref = strings.TrimPrefix(ref, flightLazyPrefix[1:])
	ref = strings.TrimPrefix(ref, flightPromisePrefix[1:])

	id, path, _ := strings.Cut(ref, flightPathSeparator)
	value, ok := f.rows[id]
	if !ok {
		return nil, false
	}

	if path == "" {
		return value, true
	}

	for segment := range strings.SplitSeq(path, flightPathSeparator) {
		value = f.step(value, segment)
	}

	return value, true
}

func (f *Flight) step(value any, segment string) any {
	switch typed := value.(type) {
	case map[string]any:
		return typed[segment]
	case []any:
		if segment == flightPropsSegment && len(typed) == flightElementLen {
			return typed[flightElementPropIdx]
		}

		index, err := strconv.Atoi(segment)
		if err != nil || index < 0 || index >= len(typed) {
			return nil
		}

		return typed[index]
	default:
		return nil
	}
}

// walk calls visit for every array in every row until visit returns false.
func (f *Flight) walk(visit func(array []any) bool) {
	var descend func(value any) bool

	descend = func(value any) bool {
		switch typed := value.(type) {
		case []any:
			if !visit(typed) {
				return false
			}

			for _, item := range typed {
				if !descend(item) {
					return false
				}
			}
		case map[string]any:
			for _, item := range typed {
				if !descend(item) {
					return false
				}
			}
		}

		return true
	}

	for _, row := range f.rows {
		if !descend(row) {
			return
		}
	}
}

// componentName returns the export name of the client component the element
// renders, or "" when array is not such an element.
func (f *Flight) componentName(array []any) string {
	if len(array) != flightElementLen || array[0] != flightElementMarker {
		return ""
	}

	typ, _ := array[flightElementTypeIdx].(string)
	if !strings.HasPrefix(typ, flightLazyPrefix) {
		return ""
	}

	return f.imports[strings.TrimPrefix(typ, flightLazyPrefix)]
}

func (f *Flight) firstElement(value any, tag string) ([]any, bool) {
	if text, ok := value.(string); ok {
		target, isRef := f.deref(text)
		if !isRef {
			return nil, false
		}

		value = target
	}

	array, ok := value.([]any)
	if !ok {
		return nil, false
	}

	if len(array) == flightElementLen && array[0] == flightElementMarker {
		if array[flightElementTypeIdx] == tag {
			return array, true
		}

		props, _ := array[flightElementPropIdx].(map[string]any)

		return f.firstElement(props["children"], tag)
	}

	for _, item := range array {
		element, found := f.firstElement(item, tag)
		if found {
			return element, true
		}
	}

	return nil, false
}

func (f *Flight) text(element any) string {
	props, _ := element.(map[string]any)

	return f.childrenText(props["children"])
}

func (f *Flight) childrenText(value any) string {
	if text, ok := value.(string); ok {
		target, isRef := f.deref(text)
		if !isRef {
			return text
		}

		value = target
	}

	switch typed := value.(type) {
	case string:
		return typed
	case []any:
		if len(typed) == flightElementLen && typed[0] == flightElementMarker {
			return f.text(typed[flightElementPropIdx])
		}

		var builder strings.Builder
		for _, item := range typed {
			builder.WriteString(f.childrenText(item))
		}

		return builder.String()
	default:
		return ""
	}
}
