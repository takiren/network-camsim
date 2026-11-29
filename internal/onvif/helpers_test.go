package onvif_test

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/use-go/onvif/sdk"
)

func init() {
	// The use-go/onvif SDK logs every RPC at debug level to stderr.
	sdk.Logger = sdk.Logger.Output(io.Discard)
}

const (
	nsSOAP12 = "http://www.w3.org/2003/05/soap-envelope"
	nsSOAP11 = "http://schemas.xmlsoap.org/soap/envelope/"
	nsTDS    = "http://www.onvif.org/ver10/device/wsdl"
	nsTRT    = "http://www.onvif.org/ver10/media/wsdl"
	nsTT     = "http://www.onvif.org/ver10/schema"
	nsTER    = "http://www.onvif.org/ver10/error"
)

var prefixes = map[string]string{
	"s12": nsSOAP12, "s11": nsSOAP11, "tds": nsTDS, "trt": nsTRT, "tt": nsTT, "ter": nsTER,
}

// envelope12 builds a SOAP 1.2 request the way ONVIF clients do.
func envelope12(header, body string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>` +
		`<s:Envelope xmlns:s="` + nsSOAP12 + `" xmlns:tds="` + nsTDS + `" xmlns:trt="` + nsTRT + `" xmlns:tt="` + nsTT + `">` +
		`<s:Header>` + header + `</s:Header><s:Body>` + body + `</s:Body></s:Envelope>`
}

func envelope11(body string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>` +
		`<soapenv:Envelope xmlns:soapenv="` + nsSOAP11 + `" xmlns:tds="` + nsTDS + `" xmlns:trt="` + nsTRT + `">` +
		`<soapenv:Body>` + body + `</soapenv:Body></soapenv:Envelope>`
}

// wsse builds a WS-Security header like ONVIF Device Manager does.
func wsse(user, pass string, digest bool, created time.Time, nonce []byte) string {
	if nonce == nil {
		nonce = make([]byte, 16)
		_, _ = rand.Read(nonce)
	}
	return wsseNonceText(user, pass, digest, created, nonce, base64.StdEncoding.EncodeToString(nonce))
}

// wsseNonceText is wsse with the Nonce element text given verbatim (it is
// inserted into the XML unescaped).
func wsseNonceText(user, pass string, digest bool, created time.Time, nonce []byte, nonceText string) string {
	c := created.UTC().Format("2006-01-02T15:04:05.000Z")
	pwType := "PasswordText"
	pw := pass
	if digest {
		pwType = "PasswordDigest"
		h := sha1.New()
		h.Write(nonce)
		h.Write([]byte(c))
		h.Write([]byte(pass))
		pw = base64.StdEncoding.EncodeToString(h.Sum(nil))
	}
	return `<Security s:mustUnderstand="1" xmlns="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd">` +
		`<UsernameToken><Username>` + user + `</Username>` +
		`<Password Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#` + pwType + `">` + pw + `</Password>` +
		`<Nonce EncodingType="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-soap-message-security-1.0#Base64Binary">` + nonceText + `</Nonce>` +
		`<Created xmlns="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd">` + c + `</Created>` +
		`</UsernameToken></Security>`
}

// xnode is a namespace aware generic XML tree.
type xnode struct {
	XMLName xml.Name
	Attrs   []xml.Attr `xml:",any,attr"`
	Text    string     `xml:",chardata"`
	Nodes   []xnode    `xml:",any"`
}

// find returns the first descendant matching the path of "prefix:Local"
// steps, or nil.
func (n *xnode) find(path ...string) *xnode {
	if n == nil || len(path) == 0 {
		return n
	}
	p, local, _ := strings.Cut(path[0], ":")
	ns := prefixes[p]
	for i := range n.Nodes {
		c := &n.Nodes[i]
		if c.XMLName.Space == ns && c.XMLName.Local == local {
			if r := c.find(path[1:]...); r != nil {
				return r
			}
		}
	}
	return nil
}

func (n *xnode) all(step string) []*xnode {
	p, local, _ := strings.Cut(step, ":")
	var out []*xnode
	for i := range n.Nodes {
		c := &n.Nodes[i]
		if c.XMLName.Space == prefixes[p] && c.XMLName.Local == local {
			out = append(out, c)
		}
	}
	return out
}

func (n *xnode) text(path ...string) string {
	if f := n.find(path...); f != nil {
		return f.Text
	}
	return "<missing>"
}

func (n *xnode) attr(name string) string {
	for _, a := range n.Attrs {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return "<missing>"
}

type response struct {
	status int
	header http.Header
	raw    string
	env    *xnode // nil if the body is not XML
}

// body returns the first child of the SOAP 1.2 Body.
func (r *response) body(t *testing.T) *xnode {
	t.Helper()
	b := r.env.find("s12:Body")
	if b == nil || len(b.Nodes) == 0 {
		t.Fatalf("no SOAP 1.2 Body in response:\n%s", r.raw)
	}
	return &b.Nodes[0]
}

// faultCodes returns the fault code chain like "s:Sender ter:InvalidArgVal ter:NoProfile".
func (r *response) faultCodes(t *testing.T) string {
	t.Helper()
	f := r.env.find("s12:Body", "s12:Fault")
	if f == nil {
		t.Fatalf("no SOAP 1.2 Fault in response (status %d):\n%s", r.status, r.raw)
	}
	var codes []string
	cur := f.find("s12:Code")
	for cur != nil {
		codes = append(codes, strings.TrimSpace(cur.text("s12:Value")))
		cur = cur.find("s12:Subcode")
	}
	return strings.Join(codes, " ")
}

func post(t *testing.T, url, contentType, body string, hdr http.Header) *response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	for k, v := range hdr {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	r := &response{status: resp.StatusCode, header: resp.Header, raw: string(raw)}
	var env xnode
	if err := xml.NewDecoder(bytes.NewReader(raw)).Decode(&env); err == nil {
		r.env = &xnode{Nodes: []xnode{env}}
		r.env = &r.env.Nodes[0]
	}
	return r
}

// soap12 posts a SOAP 1.2 request.
func soap12(t *testing.T, url, header, body string) *response {
	t.Helper()
	return post(t, url, "application/soap+xml; charset=utf-8", envelope12(header, body), nil)
}

var digestNonceRE = regexp.MustCompile(`nonce="([^"]+)"`)

// digestAuthorization computes an HTTP Digest Authorization header for a
// challenge, as user admin in realm camsim for a POST to uri.
func digestAuthorization(challenge, pass, uri string) string {
	return digestAuthorizationOpts(challenge, "camsim", pass, uri)
}

// digestAuthorizationOpts is digestAuthorization with a realm, leaving out
// the named parameters (e.g. "nc", "cnonce") from the header and hashing
// them as empty strings.
func digestAuthorizationOpts(challenge, realm, pass, uri string, omit ...string) string {
	return digestAuthorizationMethod(http.MethodPost, challenge, realm, pass, uri, omit...)
}

// digestAuthorizationMethod is digestAuthorizationOpts for a request with
// the given method.
func digestAuthorizationMethod(method, challenge, realm, pass, uri string, omit ...string) string {
	const user = "admin"
	m := digestNonceRE.FindStringSubmatch(challenge)
	nonce := ""
	if m != nil {
		nonce = m[1]
	}
	h := func(s string) string { s2 := md5.Sum([]byte(s)); return hex.EncodeToString(s2[:]) }
	ha1 := h(user + ":" + realm + ":" + pass)
	ha2 := h(method + ":" + uri)
	cnonce := "0a4f113b"
	nc := "00000001"
	// An omitted parameter is hashed as empty, like a server would.
	if slices.Contains(omit, "cnonce") {
		cnonce = ""
	}
	if slices.Contains(omit, "nc") {
		nc = ""
	}
	resp := h(strings.Join([]string{ha1, nonce, nc, cnonce, "auth", ha2}, ":"))
	q := func(v string) string {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v) + `"`
	}
	params := [][2]string{
		{"username", q(user)}, {"realm", q(realm)}, {"nonce", q(nonce)}, {"uri", q(uri)},
		{"qop", "auth"}, {"nc", nc}, {"cnonce", q(cnonce)}, {"response", q(resp)}, {"algorithm", "MD5"},
	}
	var parts []string
	for _, p := range params {
		if !slices.Contains(omit, p[0]) {
			parts = append(parts, p[0]+"="+p[1])
		}
	}
	return "Digest " + strings.Join(parts, ", ")
}
