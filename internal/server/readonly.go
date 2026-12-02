package server

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// A device without write access may only read from media servers through
// the relay: fetch descriptions, art and media, subscribe to events, and
// call SOAP actions that only ask. Anything else, playlist changes in
// particular, needs the device's write tick on the console. Media servers
// have no access control of their own, and to them every remote device
// looks like the launchpad.

// readActions are the SOAP actions that only ask, beyond those whose names
// say so (Get..., X_Get...).
var readActions = map[string]bool{
	"Browse": true,
	"Search": true,
}

func readOnlyAction(name string) bool {
	return readActions[name] || strings.HasPrefix(name, "Get") || strings.HasPrefix(name, "X_Get")
}

// maxSOAPCheck bounds the request body read to find a SOAP action.
const maxSOAPCheck = 256 << 10

// readOnlyRefusal reports whether a request would change something, with a
// reason for the log. It may read the body; it puts back what it read.
func readOnlyRefusal(r *http.Request) (bool, string) {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, "SUBSCRIBE", "UNSUBSCRIBE":
		return false, ""
	case http.MethodPost:
	default:
		return true, "method " + r.Method
	}
	// SOAP: the action named in the header and the one in the body must
	// both only ask. Servers differ in which they go by.
	header := ""
	if sa := strings.Trim(r.Header.Get("SOAPACTION"), `" `); sa != "" {
		_, header, _ = strings.Cut(sa, "#")
		if header == "" {
			return true, "SOAPACTION without an action"
		}
	}
	var body []byte
	if r.Body != nil {
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, maxSOAPCheck+1))
		if err != nil {
			return true, "unreadable body"
		}
		if len(body) > maxSOAPCheck {
			return true, "body too large to check"
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
	}
	inBody, err := soapBodyAction(body)
	if err != nil {
		return true, err.Error()
	}
	if header == "" && inBody == "" {
		return true, "POST that isn't a SOAP action"
	}
	for _, a := range []string{header, inBody} {
		if a != "" && !readOnlyAction(a) {
			return true, "action " + a
		}
	}
	return false, ""
}

// soapBodyAction names the first element in a SOAP Body: the action. An
// empty body gives "".
func soapBodyAction(body []byte) (string, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return "", nil
	}
	dec := xml.NewDecoder(bytes.NewReader(body))
	inBody := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return "", errors.New("SOAP body without an action")
		}
		if err != nil {
			return "", errors.New("body isn't SOAP")
		}
		if t, ok := tok.(xml.StartElement); ok {
			if inBody {
				return t.Name.Local, nil
			}
			inBody = t.Name.Local == "Body"
		}
	}
}

// refuseWrite answers as a UPnP control point expects: a SOAP fault with
// error 606, "Action not authorized", so the app can say why.
func refuseWrite(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Launchpad-Error", errWriteNotAllowed)
	if r.Method != http.MethodPost {
		http.Error(w, "this device may not change things on media servers", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusInternalServerError)
	fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>606</errorCode><errorDescription>Not allowed: the launchpad owner has not let this device change things on media servers</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`)
}
