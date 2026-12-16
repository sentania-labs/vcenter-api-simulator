package querylog

import (
	"bytes"
	"encoding/xml"
	"strings"
)

var attrEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

// maskHeader keeps the structure of a SOAP Header and removes its values.
// Each direct child of the Header keeps its element name, prefix and
// namespace declarations; everything inside it (text, nested elements and
// any other attribute) becomes one [scrubbed:<name> len=n] placeholder. A
// client puts a session id in the Header, and a log that shows which
// elements arrived but never what they held is enough to tell a missing
// element from a wrong value. Anything in the Header that is not a child
// element is dropped. If the body cannot be read to the end of its Header,
// the rest of it is replaced by a placeholder. A body with no Header is
// returned as it is.
func maskHeader(data []byte) []byte {
	if !bytes.Contains(data, []byte("Header")) {
		return data
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Strict = false
	var stack []string
	for {
		tok, err := d.RawToken()
		if err != nil {
			return data // no Header found before the end or a syntax error
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case xml.StartElement:
			if len(stack) == 1 && stack[0] == "Envelope" && t.Name.Local == "Header" {
				return maskHeaderAt(d, data)
			}
			stack = append(stack, t.Name.Local)
		}
	}
}

// maskHeaderAt rewrites the Header whose start tag d has just read.
func maskHeaderAt(d *xml.Decoder, data []byte) []byte {
	end := int(d.InputOffset()) // the end of the Header start tag
	var out bytes.Buffer
	out.Write(data[:end])
	fail := func() []byte {
		out.WriteString(placeholder("unparsed", len(data)-end))
		return out.Bytes()
	}
	if bytes.HasSuffix(data[:end], []byte("/>")) {
		return data
	}
	for {
		before := d.InputOffset()
		tok, err := d.RawToken()
		if err != nil {
			return fail()
		}
		switch t := tok.(type) {
		case xml.EndElement:
			// the end of the Header
			out.Write(data[before:d.InputOffset()])
			out.Write(data[d.InputOffset():])
			return out.Bytes()
		case xml.StartElement:
			tagEnd := d.InputOffset()
			empty := bytes.HasSuffix(data[before:tagEnd], []byte("/>"))
			out.WriteString(maskedTag(t, empty))
			if empty {
				if _, err := d.RawToken(); err != nil {
					return fail()
				}
				continue
			}
			depth := 1
			for depth > 0 {
				b := d.InputOffset()
				inner, err := d.RawToken()
				if err != nil {
					return fail()
				}
				switch inner.(type) {
				case xml.StartElement:
					depth++
				case xml.EndElement:
					depth--
					if depth == 0 {
						if int(b) > int(tagEnd) {
							out.WriteString(placeholder(t.Name.Local, int(b)-int(tagEnd)))
						}
						out.WriteString("</" + qname(t.Name) + ">")
					}
				}
			}
		}
	}
}

func qname(n xml.Name) string {
	if n.Space != "" {
		return n.Space + ":" + n.Local
	}
	return n.Local
}

// maskedTag writes a start tag with its name and namespace declarations only.
func maskedTag(t xml.StartElement, empty bool) string {
	var b strings.Builder
	b.WriteString("<" + qname(t.Name))
	for _, a := range t.Attr {
		if a.Name.Local == "xmlns" || a.Name.Space == "xmlns" {
			b.WriteString(" " + qname(a.Name) + `="` + attrEscaper.Replace(a.Value) + `"`)
		}
	}
	if empty {
		b.WriteString("/")
	}
	b.WriteString(">")
	return b.String()
}
