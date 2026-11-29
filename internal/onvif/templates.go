package onvif

import (
	"bytes"
	"embed"
	"encoding/xml"
	"fmt"
	"strconv"
	"strings"
	"text/template"
)

//go:embed templates/*.tmpl
var templateFS embed.FS

var templates = template.Must(template.New("").Funcs(template.FuncMap{
	"x":   xmlEscape,
	"num": func(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) },
	"tail": func(s []string) []string {
		if len(s) == 0 {
			return nil
		}
		return s[1:]
	},
	"wrap": func(name string, t any) any {
		return struct {
			Name string
			T    any
		}{name, t}
	},
}).ParseFS(templateFS, "templates/*.tmpl"))

// xmlEscape formats v with fmt.Sprint and escapes the result for use in XML
// text and attribute values. Characters that are not allowed in XML 1.0 are
// replaced with U+FFFD by encoding/xml.
func xmlEscape(v any) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(fmt.Sprint(v))) // strings.Builder never fails.
	return b.String()
}

// render executes the named template into a new buffer.
func render(name string, data any) ([]byte, error) {
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, name, data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// renderEnvelope wraps an already rendered body in a SOAP envelope.
func renderEnvelope(v soapVersion, body []byte) ([]byte, error) {
	return render("envelope", struct {
		SOAPNS string
		Body   string
	}{v.namespace(), string(body)})
}

// renderFault renders a complete fault envelope. Rendering a fault cannot
// fail for valid templates; a failure is a programming error.
func renderFault(v soapVersion, f *Fault) []byte {
	name := "fault12"
	if v == soap11 {
		name = "fault11"
	}
	code11 := "Server"
	switch f.Code {
	case CodeSender:
		code11 = "Client"
	case CodeVersionMismatch, CodeMustUnderstand:
		code11 = string(f.Code)
	}
	body, err := render(name, struct {
		*Fault
		Code11 string
	}{f, code11})
	if err != nil {
		panic("onvif: fault template: " + err.Error())
	}
	out, err := renderEnvelope(v, body)
	if err != nil {
		panic("onvif: envelope template: " + err.Error())
	}
	return out
}
