package bridge

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	cdsType = "urn:schemas-upnp-org:service:ContentDirectory:1"
	cmsType = "urn:schemas-upnp-org:service:ConnectionManager:1"
)

// serveDevice answers an account's UPnP device paths: the description,
// the service descriptions, and SOAP control.
func (b *Bridge) serveDevice(w http.ResponseWriter, r *http.Request, a *account, sub, device string) {
	switch sub {
	case "description.xml":
		writeXML(w, description(a))
	case "cds.xml":
		if b.mayWrite(a, device) {
			writeXML(w, cdsWriteSCPD)
		} else {
			writeXML(w, cdsSCPD)
		}
	case "cms.xml":
		writeXML(w, cmsSCPD)
	case "ctl/cds", "ctl/cms":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		b.serveSOAP(w, r, a, sub == "ctl/cds", device)
	case "evt/cds", "evt/cms":
		// Eventing isn't offered: the library only changes when the
		// server rescans, and apps re-browse anyway.
		http.Error(w, "no eventing", http.StatusPreconditionFailed)
	default:
		http.NotFound(w, r)
	}
}

func writeXML(w http.ResponseWriter, s string) {
	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	_, _ = io.WriteString(w, s)
}

func description(a *account) string {
	return `<?xml version="1.0" encoding="utf-8"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
<specVersion><major>1</major><minor>0</minor></specVersion>
<device>
<deviceType>urn:schemas-upnp-org:device:MediaServer:1</deviceType>
<friendlyName>` + esc(a.name()) + `</friendlyName>
<manufacturer>Minstrel</manufacturer>
<manufacturerURL>https://github.com/imush/minstrel</manufacturerURL>
<modelName>Subsonic bridge</modelName>
<modelDescription>` + esc(a.server.Name) + ` via minstrel-launchpad</modelDescription>
<UDN>` + a.udn + `</UDN>
<serviceList>
<service><serviceType>` + cdsType + `</serviceType><serviceId>urn:upnp-org:serviceId:ContentDirectory</serviceId><SCPDURL>/d/` + a.id + `/cds.xml</SCPDURL><controlURL>/d/` + a.id + `/ctl/cds</controlURL><eventSubURL>/d/` + a.id + `/evt/cds</eventSubURL></service>
<service><serviceType>` + cmsType + `</serviceType><serviceId>urn:upnp-org:serviceId:ConnectionManager</serviceId><SCPDURL>/d/` + a.id + `/cms.xml</SCPDURL><controlURL>/d/` + a.id + `/ctl/cms</controlURL><eventSubURL>/d/` + a.id + `/evt/cms</eventSubURL></service>
</serviceList>
</device>
</root>`
}

// soapCall is a parsed SOAP request: the action and its arguments.
type soapCall struct {
	action string
	args   map[string]string
}

func parseSOAP(r *http.Request) (soapCall, error) {
	c := soapCall{args: map[string]string{}}
	sa := strings.Trim(r.Header.Get("SOAPACTION"), `" `)
	if _, action, ok := strings.Cut(sa, "#"); ok {
		c.action = action
	}
	dec := xml.NewDecoder(io.LimitReader(r.Body, 1<<20))
	depth, inBody, actionDepth := 0, false, 0
	var name string
	var text strings.Builder
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return c, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			switch {
			case t.Name.Local == "Body" && !inBody:
				inBody = true
			case inBody && actionDepth == 0:
				actionDepth = depth
				if c.action == "" {
					c.action = t.Name.Local
				}
			case inBody && depth == actionDepth+1:
				name = t.Name.Local
				text.Reset()
			}
		case xml.CharData:
			if name != "" {
				text.Write(t)
			}
		case xml.EndElement:
			if name != "" && depth == actionDepth+1 {
				c.args[name] = text.String()
				name = ""
			}
			depth--
		}
	}
	if c.action == "" {
		return c, errors.New("no SOAP action")
	}
	return c, nil
}

func (b *Bridge) serveSOAP(w http.ResponseWriter, r *http.Request, a *account, cds bool, device string) {
	call, err := parseSOAP(r)
	if err != nil {
		soapFault(w, errInvalidAction, "bad SOAP request")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), soapTimeout)
	defer cancel()
	service := cmsType
	if cds {
		service = cdsType
	}
	out, err := b.act(ctx, a, cds, call, device)
	if err != nil {
		var ue *upnpError
		if errors.As(err, &ue) {
			soapFault(w, ue.code, ue.msg)
			return
		}
		if errors.Is(err, errNoAction) {
			soapFault(w, errInvalidAction, "invalid action")
			return
		}
		a.health.failed(err)
		b.Log.Info("subsonic bridge action failed", "account", a.id, "action", call.action, "err", err)
		soapFault(w, errActionFailed, "the Subsonic server did not answer: "+err.Error())
		return
	}
	if call.action == "Browse" || call.action == "Search" {
		a.health.worked()
	}
	var body strings.Builder
	fmt.Fprintf(&body, `<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:%sResponse xmlns:u="%s">`, call.action, service)
	for _, kv := range out {
		fmt.Fprintf(&body, "<%s>%s</%s>", kv[0], esc(kv[1]), kv[0])
	}
	fmt.Fprintf(&body, `</u:%sResponse></s:Body></s:Envelope>`, call.action)
	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	w.Header().Set("EXT", "")
	_, _ = io.WriteString(w, body.String())
}

// act runs one action, returning its output arguments in order.
func (b *Bridge) act(ctx context.Context, a *account, cds bool, c soapCall, device string) ([][2]string, error) {
	l := links{base: "http://" + b.Origin(), token: b.token(a.id, device, time.Now().Add(tokenTTL)), write: b.mayWrite(a, device)}
	if !cds {
		switch c.action {
		case "GetProtocolInfo":
			return [][2]string{{"Source", protocolInfo}, {"Sink", ""}}, nil
		case "GetCurrentConnectionIDs":
			return [][2]string{{"ConnectionIDs", "0"}}, nil
		case "GetCurrentConnectionInfo":
			return [][2]string{{"RcsID", "-1"}, {"AVTransportID", "-1"}, {"ProtocolInfo", ""},
				{"PeerConnectionManager", ""}, {"PeerConnectionID", "-1"}, {"Direction", "Output"}, {"Status", "OK"}}, nil
		}
		return nil, errNoAction
	}
	if isWrite(c.action) {
		if !l.write {
			return nil, errNoAction // not offered to this device
		}
		return a.write(ctx, c, l)
	}
	switch c.action {
	case "GetSearchCapabilities":
		return [][2]string{{"SearchCaps", searchCaps}}, nil
	case "GetSortCapabilities":
		return [][2]string{{"SortCaps", ""}}, nil
	case "GetSystemUpdateID":
		return [][2]string{{"Id", "1"}}, nil
	case "Browse":
		start, err1 := atoi(c.args["StartingIndex"])
		count, err2 := atoi(c.args["RequestedCount"])
		if err1 != nil || err2 != nil {
			return nil, &upnpError{errInvalidArgs, "bad StartingIndex or RequestedCount"}
		}
		id := c.args["ObjectID"]
		var res browseResult
		var err error
		switch c.args["BrowseFlag"] {
		case "BrowseMetadata":
			res, err = a.browseMetadata(ctx, id, l)
		case "BrowseDirectChildren":
			res, err = a.browseChildren(ctx, id, page{start, count}, l)
		default:
			return nil, &upnpError{errInvalidArgs, "bad BrowseFlag"}
		}
		if err != nil {
			return nil, err
		}
		return resultArgs(res), nil
	case "Search":
		start, err1 := atoi(c.args["StartingIndex"])
		count, err2 := atoi(c.args["RequestedCount"])
		if err1 != nil || err2 != nil {
			return nil, &upnpError{errInvalidArgs, "bad StartingIndex or RequestedCount"}
		}
		res, err := a.search(ctx, c.args["ContainerID"], c.args["SearchCriteria"], page{start, count}, l)
		if err != nil {
			return nil, err
		}
		return resultArgs(res), nil
	}
	return nil, errNoAction
}

func resultArgs(res browseResult) [][2]string {
	return [][2]string{
		{"Result", res.didl.String()},
		{"NumberReturned", fmt.Sprint(res.returned)},
		{"TotalMatches", fmt.Sprint(res.total)},
		{"UpdateID", "1"},
	}
}

// searchCaps are the properties Search understands. All of them go to the
// same search3 query; see account.search.
const searchCaps = `upnp:class,dc:title,upnp:artist,upnp:artist[@role="Composer"],dc:creator,upnp:album`

// protocolInfo lists what the bridge may serve: whatever the Subsonic
// server holds, commonly these.
const protocolInfo = "http-get:*:audio/flac:*,http-get:*:audio/x-flac:*,http-get:*:audio/mpeg:*," +
	"http-get:*:audio/mp4:*,http-get:*:audio/aac:*,http-get:*:audio/ogg:*,http-get:*:audio/opus:*," +
	"http-get:*:audio/wav:*,http-get:*:audio/x-wav:*,http-get:*:audio/x-aiff:*,http-get:*:audio/dsf:*," +
	"http-get:*:audio/x-ms-wma:*,http-get:*:audio/x-ape:*,http-get:*:audio/x-wavpack:*"

func soapFault(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusInternalServerError)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>%d</errorCode><errorDescription>%s</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`, code, esc(msg))
}

func scpdArg(name, dir, rel string) string {
	return "<argument><name>" + name + "</name><direction>" + dir + "</direction><relatedStateVariable>" + rel + "</relatedStateVariable></argument>"
}

func scpdAction(name string, args ...string) string {
	return "<action><name>" + name + "</name><argumentList>" + strings.Join(args, "") + "</argumentList></action>"
}

func stateVar(name, typ string, events bool, allowed ...string) string {
	ev := "no"
	if events {
		ev = "yes"
	}
	s := `<stateVariable sendEvents="` + ev + `"><name>` + name + `</name><dataType>` + typ + `</dataType>`
	if len(allowed) > 0 {
		s += "<allowedValueList>"
		for _, v := range allowed {
			s += "<allowedValue>" + v + "</allowedValue>"
		}
		s += "</allowedValueList>"
	}
	return s + "</stateVariable>"
}

var cdsSCPD = cdsDescription(false)

// cdsWriteSCPD is what a device that may change playlists is told.
var cdsWriteSCPD = cdsDescription(true)

func cdsDescription(write bool) string {
	writes, writeVars := "", ""
	if write {
		writes = scpdAction("CreateObject",
			scpdArg("ContainerID", "in", "A_ARG_TYPE_ObjectID"),
			scpdArg("Elements", "in", "A_ARG_TYPE_Result"),
			scpdArg("ObjectID", "out", "A_ARG_TYPE_ObjectID"),
			scpdArg("Result", "out", "A_ARG_TYPE_Result")) +
			scpdAction("CreateReference",
				scpdArg("ContainerID", "in", "A_ARG_TYPE_ObjectID"),
				scpdArg("ObjectID", "in", "A_ARG_TYPE_ObjectID"),
				scpdArg("NewID", "out", "A_ARG_TYPE_ObjectID")) +
			scpdAction("DestroyObject", scpdArg("ObjectID", "in", "A_ARG_TYPE_ObjectID")) +
			scpdAction("UpdateObject",
				scpdArg("ObjectID", "in", "A_ARG_TYPE_ObjectID"),
				scpdArg("CurrentTagValue", "in", "A_ARG_TYPE_TagValueList"),
				scpdArg("NewTagValue", "in", "A_ARG_TYPE_TagValueList"))
		writeVars = stateVar("A_ARG_TYPE_TagValueList", "string", false)
	}
	return `<?xml version="1.0" encoding="utf-8"?><scpd xmlns="urn:schemas-upnp-org:service-1-0"><specVersion><major>1</major><minor>0</minor></specVersion><actionList>` +
		scpdAction("GetSearchCapabilities", scpdArg("SearchCaps", "out", "SearchCapabilities")) +
		scpdAction("GetSortCapabilities", scpdArg("SortCaps", "out", "SortCapabilities")) +
		scpdAction("GetSystemUpdateID", scpdArg("Id", "out", "SystemUpdateID")) +
		scpdAction("Browse",
			scpdArg("ObjectID", "in", "A_ARG_TYPE_ObjectID"),
			scpdArg("BrowseFlag", "in", "A_ARG_TYPE_BrowseFlag"),
			scpdArg("Filter", "in", "A_ARG_TYPE_Filter"),
			scpdArg("StartingIndex", "in", "A_ARG_TYPE_Index"),
			scpdArg("RequestedCount", "in", "A_ARG_TYPE_Count"),
			scpdArg("SortCriteria", "in", "A_ARG_TYPE_SortCriteria"),
			scpdArg("Result", "out", "A_ARG_TYPE_Result"),
			scpdArg("NumberReturned", "out", "A_ARG_TYPE_Count"),
			scpdArg("TotalMatches", "out", "A_ARG_TYPE_Count"),
			scpdArg("UpdateID", "out", "A_ARG_TYPE_UpdateID")) +
		scpdAction("Search",
			scpdArg("ContainerID", "in", "A_ARG_TYPE_ObjectID"),
			scpdArg("SearchCriteria", "in", "A_ARG_TYPE_SearchCriteria"),
			scpdArg("Filter", "in", "A_ARG_TYPE_Filter"),
			scpdArg("StartingIndex", "in", "A_ARG_TYPE_Index"),
			scpdArg("RequestedCount", "in", "A_ARG_TYPE_Count"),
			scpdArg("SortCriteria", "in", "A_ARG_TYPE_SortCriteria"),
			scpdArg("Result", "out", "A_ARG_TYPE_Result"),
			scpdArg("NumberReturned", "out", "A_ARG_TYPE_Count"),
			scpdArg("TotalMatches", "out", "A_ARG_TYPE_Count"),
			scpdArg("UpdateID", "out", "A_ARG_TYPE_UpdateID")) +
		writes +
		`</actionList><serviceStateTable>` +
		writeVars +
		stateVar("SearchCapabilities", "string", false) +
		stateVar("SortCapabilities", "string", false) +
		stateVar("SystemUpdateID", "ui4", true) +
		stateVar("A_ARG_TYPE_ObjectID", "string", false) +
		stateVar("A_ARG_TYPE_Result", "string", false) +
		stateVar("A_ARG_TYPE_SearchCriteria", "string", false) +
		stateVar("A_ARG_TYPE_BrowseFlag", "string", false, "BrowseMetadata", "BrowseDirectChildren") +
		stateVar("A_ARG_TYPE_Filter", "string", false) +
		stateVar("A_ARG_TYPE_SortCriteria", "string", false) +
		stateVar("A_ARG_TYPE_Index", "ui4", false) +
		stateVar("A_ARG_TYPE_Count", "ui4", false) +
		stateVar("A_ARG_TYPE_UpdateID", "ui4", false) +
		`</serviceStateTable></scpd>`
}

var cmsSCPD = `<?xml version="1.0" encoding="utf-8"?><scpd xmlns="urn:schemas-upnp-org:service-1-0"><specVersion><major>1</major><minor>0</minor></specVersion><actionList>` +
	scpdAction("GetProtocolInfo", scpdArg("Source", "out", "SourceProtocolInfo"), scpdArg("Sink", "out", "SinkProtocolInfo")) +
	scpdAction("GetCurrentConnectionIDs", scpdArg("ConnectionIDs", "out", "CurrentConnectionIDs")) +
	scpdAction("GetCurrentConnectionInfo",
		scpdArg("ConnectionID", "in", "A_ARG_TYPE_ConnectionID"),
		scpdArg("RcsID", "out", "A_ARG_TYPE_RcsID"),
		scpdArg("AVTransportID", "out", "A_ARG_TYPE_AVTransportID"),
		scpdArg("ProtocolInfo", "out", "A_ARG_TYPE_ProtocolInfo"),
		scpdArg("PeerConnectionManager", "out", "A_ARG_TYPE_ConnectionManager"),
		scpdArg("PeerConnectionID", "out", "A_ARG_TYPE_ConnectionID"),
		scpdArg("Direction", "out", "A_ARG_TYPE_Direction"),
		scpdArg("Status", "out", "A_ARG_TYPE_ConnectionStatus")) +
	`</actionList><serviceStateTable>` +
	stateVar("SourceProtocolInfo", "string", true) +
	stateVar("SinkProtocolInfo", "string", true) +
	stateVar("CurrentConnectionIDs", "string", true) +
	stateVar("A_ARG_TYPE_ConnectionStatus", "string", false, "OK", "ContentFormatMismatch", "InsufficientBandwidth", "UnreliableChannel", "Unknown") +
	stateVar("A_ARG_TYPE_ConnectionManager", "string", false) +
	stateVar("A_ARG_TYPE_Direction", "string", false, "Input", "Output") +
	stateVar("A_ARG_TYPE_ProtocolInfo", "string", false) +
	stateVar("A_ARG_TYPE_ConnectionID", "i4", false) +
	stateVar("A_ARG_TYPE_AVTransportID", "i4", false) +
	stateVar("A_ARG_TYPE_RcsID", "i4", false) +
	`</serviceStateTable></scpd>`
