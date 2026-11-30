// Package xmlrpc is a minimal XML-RPC client for the CCU interface processes (rfd, HMIPServer). It encodes strings,
// integers, booleans and arrays and decodes the value types the CCU answers with. Only read methods are used by
// the connector; the client itself has no notion of writing.
package xmlrpc

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Fault is an XML-RPC fault answer.
type Fault struct {
	Code   int
	String string
}

func (f *Fault) Error() string { return fmt.Sprintf("xml-rpc fault %d: %s", f.Code, f.String) }

// Client calls one XML-RPC endpoint, e.g. http://127.0.0.1:2010/.
type Client struct {
	URL  string
	HTTP *http.Client
	// MaxResponseBytes bounds a single answer (listDevices of a large installation is a few MB)
	MaxResponseBytes int64
}

// New returns a client with a timeout suitable for a busy CCU.
func New(url string) *Client {
	return &Client{URL: url, HTTP: &http.Client{Timeout: 60 * time.Second}, MaxResponseBytes: 32 << 20}
}

// Call invokes method with params (string, int, bool, []any, map[string]any) and returns the decoded result:
// string, int, bool, float64, []any or map[string]any.
func (c *Client) Call(ctx context.Context, method string, params ...any) (any, error) {
	var body bytes.Buffer
	body.WriteString(`<?xml version="1.0"?><methodCall><methodName>`)
	xml.EscapeText(&body, []byte(method))
	body.WriteString(`</methodName><params>`)
	for _, p := range params {
		body.WriteString("<param>")
		if err := encode(&body, p); err != nil {
			return nil, err
		}
		body.WriteString("</param>")
	}
	body.WriteString(`</params></methodCall>`)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "text/xml")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("xml-rpc %s: HTTP %d", method, resp.StatusCode)
	}
	return Decode(io.LimitReader(resp.Body, c.MaxResponseBytes))
}

func encode(w *bytes.Buffer, v any) error {
	w.WriteString("<value>")
	switch x := v.(type) {
	case string:
		// Untyped: a valid XML-RPC string, and the only form HMIPServer accepts inside system.multicall
		xml.EscapeText(w, []byte(x))
	case int:
		fmt.Fprintf(w, "<i4>%d</i4>", x)
	case bool:
		if x {
			w.WriteString("<boolean>1</boolean>")
		} else {
			w.WriteString("<boolean>0</boolean>")
		}
	case []any:
		w.WriteString("<array><data>")
		for _, e := range x {
			if err := encode(w, e); err != nil {
				return err
			}
		}
		w.WriteString("</data></array>")
	case map[string]any:
		w.WriteString("<struct>")
		// Sorted: HMIPServer reads system.multicall entries only with methodName before params
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			e := x[k]
			w.WriteString("<member><name>")
			xml.EscapeText(w, []byte(k))
			w.WriteString("</name>")
			if err := encode(w, e); err != nil {
				return err
			}
			w.WriteString("</member>")
		}
		w.WriteString("</struct>")
	default:
		return fmt.Errorf("xmlrpc: cannot encode %T", v)
	}
	w.WriteString("</value>")
	return nil
}

// Decode reads a methodResponse. The CCU answers in ISO-8859-1; non-ASCII bytes are mapped to the same code points.
func Decode(r io.Reader) (any, error) {
	d := xml.NewDecoder(r)
	d.CharsetReader = func(charset string, input io.Reader) (io.Reader, error) {
		if strings.EqualFold(charset, "iso-8859-1") || strings.EqualFold(charset, "latin1") {
			return &latin1Reader{r: input}, nil
		}
		return nil, fmt.Errorf("xmlrpc: unsupported charset %s", charset)
	}
	for {
		tok, err := d.Token()
		if err != nil {
			return nil, fmt.Errorf("xmlrpc: no response value: %w", err)
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch start.Name.Local {
		case "fault":
			v, err := nextValue(d)
			if err != nil {
				return nil, err
			}
			m, _ := v.(map[string]any)
			code, _ := m["faultCode"].(int)
			msg, _ := m["faultString"].(string)
			return nil, &Fault{Code: code, String: msg}
		case "param":
			return nextValue(d)
		}
	}
}

// nextValue skips to the next <value> element and decodes it.
func nextValue(d *xml.Decoder) (any, error) {
	for {
		tok, err := d.Token()
		if err != nil {
			return nil, err
		}
		if s, ok := tok.(xml.StartElement); ok && s.Name.Local == "value" {
			return value(d)
		}
	}
}

// value decodes the content of a <value> element up to its end tag. Text without a type element is a string.
func value(d *xml.Decoder) (any, error) {
	var text strings.Builder
	var result any
	typed := false
	for {
		tok, err := d.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.CharData:
			text.Write(t)
		case xml.StartElement:
			typed = true
			switch t.Name.Local {
			case "array":
				result, err = array(d)
			case "struct":
				result, err = structure(d)
			default:
				result, err = scalar(d, t.Name.Local)
			}
			if err != nil {
				return nil, err
			}
		case xml.EndElement:
			if !typed {
				return text.String(), nil
			}
			return result, nil
		}
	}
}

func scalar(d *xml.Decoder, kind string) (any, error) {
	var s string
	if err := d.DecodeElement(&s, &xml.StartElement{Name: xml.Name{Local: kind}}); err != nil {
		return nil, err
	}
	s = strings.TrimSpace(s)
	switch kind {
	case "i4", "int", "i8":
		return strconv.Atoi(s)
	case "boolean":
		return s == "1" || strings.EqualFold(s, "true"), nil
	case "double":
		return strconv.ParseFloat(s, 64)
	case "string", "dateTime.iso8601", "base64":
		return s, nil
	case "nil":
		return nil, nil
	}
	return nil, fmt.Errorf("xmlrpc: unknown type %s", kind)
}

func array(d *xml.Decoder) ([]any, error) {
	out := []any{}
	for {
		tok, err := d.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "value" {
				v, err := value(d)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
		case xml.EndElement:
			if t.Name.Local == "array" {
				return out, nil
			}
		}
	}
}

func structure(d *xml.Decoder) (map[string]any, error) {
	out := map[string]any{}
	var name string
	for {
		tok, err := d.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "name":
				if err := d.DecodeElement(&name, &t); err != nil {
					return nil, err
				}
			case "value":
				v, err := value(d)
				if err != nil {
					return nil, err
				}
				out[name] = v
			}
		case xml.EndElement:
			if t.Name.Local == "struct" {
				return out, nil
			}
		}
	}
}

type latin1Reader struct {
	r   io.Reader
	buf []byte
}

func (l *latin1Reader) Read(p []byte) (int, error) {
	if len(l.buf) == 0 {
		raw := make([]byte, len(p)/2+1)
		n, err := l.r.Read(raw)
		for _, b := range raw[:n] {
			if b < 0x80 {
				l.buf = append(l.buf, b)
			} else {
				l.buf = append(l.buf, 0xC0|b>>6, 0x80|b&0x3F)
			}
		}
		if n == 0 && err != nil {
			return 0, err
		}
	}
	n := copy(p, l.buf)
	l.buf = l.buf[n:]
	return n, nil
}

// ErrUnexpected marks an answer of the wrong shape.
var ErrUnexpected = errors.New("xmlrpc: unexpected answer")
