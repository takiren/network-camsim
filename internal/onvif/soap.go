package onvif

import (
	"encoding/xml"
	"errors"
	"io"
	"strings"
)

// XML namespaces.
const (
	nsSOAP12  = "http://www.w3.org/2003/05/soap-envelope"
	nsSOAP11  = "http://schemas.xmlsoap.org/soap/envelope/"
	nsDevice  = "http://www.onvif.org/ver10/device/wsdl"
	nsMedia   = "http://www.onvif.org/ver10/media/wsdl"
	nsSchema  = "http://www.onvif.org/ver10/schema"
	nsError   = "http://www.onvif.org/ver10/error"
	nsWSSE    = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd"
	nsWSU     = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd"
	wssPwText = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordText"
	wssPwDig  = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest"
)

// soapVersion is the SOAP version of a request; responses use the same one.
type soapVersion int

const (
	soap12 soapVersion = iota
	soap11
)

func (v soapVersion) namespace() string {
	if v == soap11 {
		return nsSOAP11
	}
	return nsSOAP12
}

func (v soapVersion) contentType() string {
	if v == soap11 {
		return "text/xml; charset=utf-8"
	}
	return "application/soap+xml; charset=utf-8"
}

// node is a generic XML element used for action parameters.
type node struct {
	XMLName xml.Name
	Attrs   []xml.Attr `xml:",any,attr"`
	Text    string     `xml:",chardata"`
	Nodes   []node     `xml:",any"`
}

// child returns the first child with the given local name, or nil.
// Namespaces are ignored on purpose: clients are sloppy about them.
func (n *node) child(local string) *node {
	if n == nil {
		return nil
	}
	for i := range n.Nodes {
		if n.Nodes[i].XMLName.Local == local {
			return &n.Nodes[i]
		}
	}
	return nil
}

// children returns all children with the given local name.
func (n *node) children(local string) []*node {
	if n == nil {
		return nil
	}
	var out []*node
	for i := range n.Nodes {
		if n.Nodes[i].XMLName.Local == local {
			out = append(out, &n.Nodes[i])
		}
	}
	return out
}

// value returns the trimmed text of the descendant at path, or "".
func (n *node) value(path ...string) string {
	cur := n
	for _, p := range path {
		cur = cur.child(p)
	}
	if cur == nil {
		return ""
	}
	return strings.TrimSpace(cur.Text)
}

// usernameToken is a WS-Security UsernameToken. Child elements are matched by
// local name only.
type usernameToken struct {
	Username string `xml:"Username"`
	Password struct {
		Type  string `xml:"Type,attr"`
		Value string `xml:",chardata"`
	} `xml:"Password"`
	Nonce struct {
		EncodingType string `xml:"EncodingType,attr"`
		Value        string `xml:",chardata"`
	} `xml:"Nonce"`
	Created string `xml:"Created"`
}

// request is a parsed SOAP request.
type request struct {
	version soapVersion
	token   *usernameToken // nil when no UsernameToken was sent
	action  xml.Name
	body    *node // the first element under Body
}

// parseRequest reads a SOAP 1.1 or 1.2 envelope. Errors are returned as
// *Fault; version is meaningful even on error (for rendering the fault).
func parseRequest(r io.Reader) (*request, *Fault) {
	dec := xml.NewDecoder(r)
	req := &request{}

	root, err := nextStart(dec)
	if err != nil {
		return req, errWellFormed("malformed XML: " + err.Error())
	}
	if root.Name.Local != "Envelope" {
		return req, errWellFormed("root element is not a SOAP Envelope")
	}
	switch root.Name.Space {
	case nsSOAP12:
		req.version = soap12
	case nsSOAP11:
		req.version = soap11
	default:
		return req, errVersionMismatch()
	}

	for {
		tok, err := dec.Token()
		if err != nil {
			return req, errWellFormed("malformed XML: " + err.Error())
		}
		var se xml.StartElement
		switch t := tok.(type) {
		case xml.StartElement:
			se = t
		case xml.EndElement:
			// End of Envelope without a Body.
			return req, errWellFormed("SOAP Body is missing")
		default:
			continue
		}
		if se.Name.Space != req.version.namespace() {
			return req, errWellFormed("unexpected element " + se.Name.Local + " in Envelope")
		}
		switch se.Name.Local {
		case "Header":
			if err := parseHeader(dec, req); err != nil {
				return req, errWellFormed("malformed SOAP Header: " + err.Error())
			}
		case "Body":
			first, err := nextStart(dec)
			if err != nil {
				return req, errWellFormed("SOAP Body has no action element")
			}
			var n node
			if err := dec.DecodeElement(&n, &first); err != nil {
				return req, errWellFormed("malformed action element: " + err.Error())
			}
			req.action = first.Name
			req.body = &n
			return req, nil
		default:
			return req, errWellFormed("unexpected element " + se.Name.Local + " in Envelope")
		}
	}
}

// parseHeader consumes the Header element and extracts a UsernameToken.
// Other header blocks are ignored; mustUnderstand is not enforced.
func parseHeader(dec *xml.Decoder, req *request) error {
	for {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return nil
		case xml.StartElement:
			if t.Name.Local != "Security" {
				if err := dec.Skip(); err != nil {
					return err
				}
				continue
			}
			if err := parseSecurity(dec, req); err != nil {
				return err
			}
		}
	}
}

func parseSecurity(dec *xml.Decoder, req *request) error {
	for {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return nil
		case xml.StartElement:
			if t.Name.Local != "UsernameToken" || req.token != nil {
				if err := dec.Skip(); err != nil {
					return err
				}
				continue
			}
			var ut usernameToken
			if err := dec.DecodeElement(&ut, &t); err != nil {
				return err
			}
			req.token = &ut
		}
	}
}

var errNoElement = errors.New("no element")

// nextStart returns the next start element, skipping chardata, comments and
// processing instructions. It fails on an end element.
func nextStart(dec *xml.Decoder) (xml.StartElement, error) {
	for {
		tok, err := dec.Token()
		if err != nil {
			return xml.StartElement{}, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			return t, nil
		case xml.EndElement:
			return xml.StartElement{}, errNoElement
		}
	}
}
