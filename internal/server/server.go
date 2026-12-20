// Package server is the launchpad's HTTPS API: pairing, and the
// authenticated relay to home media servers.
//
//	POST /api/pair        {code, name} → {token, device}; the only open endpoint
//	GET  /api/info        launchpad name, version, addresses (direct and relay), and the media servers
//	POST /api/refresh     scan the LAN now
//	GET  /api/rooms       speaker switches linked to players, with their rooms (rooms.go)
//	PUT  /api/rooms/<serial>  {on: [zone numbers]}: play through those rooms
//	*    /api/devices, /api/invitations: inviting others, for devices allowed to (sharing.go)
//	*    /u/<ip:port>/... relay to a media server, with URLs rewritten
//
// Requests without a token get a bare 404, so scanners learn nothing.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/imush/minstrel-launchpad/internal/audioflow"
	"github.com/imush/minstrel-launchpad/internal/auth"
	"github.com/imush/minstrel-launchpad/internal/bridge"
	"github.com/imush/minstrel-launchpad/internal/discovery"
	"github.com/imush/minstrel-launchpad/internal/rewrite"
	"github.com/imush/minstrel-launchpad/internal/transcode"
)

// Bodies larger than this pass through unrewritten.
const maxRewrite = 32 << 20

// Error kinds in the X-Launchpad-Error header, so the app can say which
// link failed: the launchpad answered, but the server behind it did not.
const (
	errUnknownServer = "unknown-server"
	errUnreachable   = "server-unreachable"
	// errWriteNotAllowed: the device may only read from media servers.
	errWriteNotAllowed = "write-not-allowed"
)

// Registry is the view of discovery the handler needs.
type Registry interface {
	Servers() []discovery.Server
	Allowed(hostport string) bool
	Learn(hostport, from string) bool
	Refresh()
}

// Handler serves the public HTTPS API.
type Handler struct {
	Version   string
	Pairing   *Pairing
	Registry  Registry
	Store     *auth.Store
	Limiter   *auth.Limiter
	Log       *slog.Logger
	Transport http.RoundTripper
	// Transcoder, when there is ffmpeg, converts lossless audio for apps
	// that ask (the X-Minstrel-Transcode header).
	Transcoder *transcode.Transcoder
	// Bridge, when set, serves Subsonic accounts as UPnP servers. Its
	// origin is relayed like any server's, for devices allowed the account.
	Bridge *bridge.Bridge
	// Rooms, when set, lets the app switch speaker switches' rooms.
	Rooms *audioflow.Service
}

// allowed reports whether a host:port may be relayed to: a server
// discovery knows of, or the Subsonic bridge.
func (h *Handler) allowed(hp string) bool {
	return h.Registry.Allowed(hp) || h.isBridge(hp)
}

func (h *Handler) isBridge(hp string) bool {
	return h.Bridge != nil && hp != "" && hp == h.Bridge.Origin()
}

// NewTransport is the client side of the relay: LAN only, no proxies, no
// compression (bodies are rewritten as plain text).
func NewTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		DisableCompression:    true,
	}
}

var validHost = regexp.MustCompile(`^[A-Za-z0-9.\-]+(:\d{1,5})?$|^\[[0-9A-Fa-f:.]+\](:\d{1,5})?$`)

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !validHost.MatchString(r.Host) {
		http.Error(w, "bad host", http.StatusBadRequest)
		return
	}
	key := auth.Key(r.RemoteAddr)
	if h.Limiter.Blocked(key) {
		w.Header().Set("Retry-After", "900")
		http.Error(w, "too many failed attempts", http.StatusTooManyRequests)
		return
	}
	if r.URL.Path == "/api/pair" {
		h.pair(w, r, key)
		return
	}

	header := r.Header.Get("Authorization")
	if header == "" {
		http.NotFound(w, r)
		return
	}
	token, ok := strings.CutPrefix(header, "Bearer ")
	dev, valid := h.Store.Authenticate(strings.TrimSpace(token), remoteIP(r))
	if !ok || !valid {
		h.Limiter.Fail(key)
		h.Log.Info("rejected token", "client", key)
		http.Error(w, "not paired", http.StatusUnauthorized)
		return
	}

	if h.sharing(w, r, dev) {
		return
	}
	switch {
	case r.URL.Path == "/api/info" && r.Method == http.MethodGet:
		h.info(w, r, dev)
	case r.URL.Path == "/api/refresh" && r.Method == http.MethodPost:
		h.Registry.Refresh()
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/api/rooms" || strings.HasPrefix(r.URL.Path, "/api/rooms/"):
		h.rooms(w, r, dev)
	case strings.HasPrefix(r.URL.Path, "/u/"):
		h.relay(w, r, dev)
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) pair(w http.ResponseWriter, r *http.Request, key string) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	var req struct {
		Code string `json:"code"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		h.Limiter.Fail(key)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	token, dev, err := h.Store.Pair(req.Code, req.Name)
	if errors.Is(err, auth.ErrBadCode) {
		h.Limiter.Fail(key)
		h.Log.Info("rejected pairing code", "client", key)
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if err != nil {
		h.Log.Error("pairing failed", "err", err)
		http.Error(w, "pairing failed", http.StatusInternalServerError)
		return
	}
	h.Log.Info("paired", "device", dev.Name, "id", dev.ID, "client", key)
	writeJSON(w, map[string]any{
		"token":  token,
		"device": map[string]string{"id": dev.ID, "name": dev.Name},
		"name":   h.Pairing.Name(),
	})
}

func (h *Handler) info(w http.ResponseWriter, r *http.Request, dev auth.Device) {
	base := baseURL(r)
	keep := func(hp string) bool { return h.allowed(hp) }
	type server struct {
		UDN          string `json:"udn"`
		Name         string `json:"name"`
		Manufacturer string `json:"manufacturer,omitempty"`
		Model        string `json:"model,omitempty"`
		Description  string `json:"description"`
		Icon         string `json:"icon,omitempty"`
	}
	servers := []server{}
	for _, s := range h.Registry.Servers() {
		servers = append(servers, server{
			UDN:          s.UDN,
			Name:         s.Name,
			Manufacturer: s.Manufacturer,
			Model:        s.Model,
			Description:  string(rewrite.ToClient([]byte(s.Location), base, keep)),
			Icon:         string(rewrite.ToClient([]byte(s.Icon), base, keep)),
		})
	}
	// Subsonic accounts this device may use from where it is now.
	if h.Bridge != nil {
		route := RouteOf(r)
		for _, s := range h.Bridge.Servers() {
			if !h.Bridge.Allows(dev, route, s.Account) {
				continue
			}
			servers = append(servers, server{
				UDN:          s.UDN,
				Name:         s.Name,
				Manufacturer: "Minstrel",
				Model:        "Subsonic bridge",
				Description:  string(rewrite.ToClient([]byte(s.Location), base, keep)),
			})
		}
	}
	info := map[string]any{
		"name":    h.Pairing.Name(),
		"version": h.Version,
		// "video" lets the app grey out what it would only be refused for,
		// rather than offering a film and failing after the tap.
		"device": map[string]any{
			"id": dev.ID, "name": dev.Name, "share": dev.Share, "video": string(dev.Video),
			// "write": the relay passes changes (playlist edits) to media
			// servers. Subsonic accounts are checked per account instead.
			"write": dev.Write,
			// "rooms": may choose the rooms of players behind speaker switches.
			"rooms": dev.Rooms,
		},
		"servers": servers,
		// The app asks /api/rooms only when there is something to ask.
		"rooms": h.Rooms != nil && dev.Rooms,
		// What the app may ask for in X-Minstrel-Transcode; none without ffmpeg.
		"transcode": []string{},
	}
	if h.Transcoder != nil {
		info["transcode"] = transcode.Profiles
	}
	// So the app follows when the outside address is changed on the console.
	if h.Pairing != nil {
		info["addresses"] = h.Pairing.Addresses()
		info["relays"] = nonNil(h.Pairing.RelayAddresses())
	}
	writeJSON(w, info)
}

func (h *Handler) relay(w http.ResponseWriter, r *http.Request, dev auth.Device) {
	hostport, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/u/"), "/")
	ap, err := netip.ParseAddrPort(hostport)
	if err != nil || !h.allowed(ap.String()) {
		w.Header().Set("X-Launchpad-Error", errUnknownServer)
		http.NotFound(w, r)
		return
	}
	origin := ap.String()
	// The bridge: only accounts this device may use from here. Media
	// paths carry their own signed token, checked by the bridge.
	toBridge := false
	if h.isBridge(origin) {
		account, media, ok := bridge.AccountOf(rest)
		if !ok || (!media && !h.Bridge.Allows(dev, RouteOf(r), account)) {
			w.Header().Set("X-Launchpad-Error", errUnknownServer)
			http.NotFound(w, r)
			return
		}
		toBridge = !media
	}
	// Other servers: only reading gets through unless the device may write.
	if !toBridge && !dev.Write {
		if refused, why := readOnlyRefusal(r); refused {
			h.Log.Info("relay refused a change", "device", dev.ID, "server", origin, "why", why)
			refuseWrite(w, r)
			return
		}
	}
	base := baseURL(r)
	keep := func(hp string) bool { return h.allowed(hp) || h.Registry.Learn(hp, origin) }

	// A compressed version, if asked for, already made, or made now below
	// if the file turns out to be lossless.
	// A DLNA time seek must reach the media server and must never fill
	// the whole-track AAC cache with a partial stream.
	profile, key := "", ""
	if p := r.Header.Get(transcode.Header); p != "" && h.Transcoder != nil &&
		r.Method == http.MethodGet && r.Header.Get("TimeSeekRange.dlna.org") == "" {
		if _, ok := transcode.Bitrate(p); ok {
			profile, key = p, transcode.Key(origin+"/"+rest+"?"+r.URL.RawQuery, p)
			if f, ok := h.Transcoder.Cached(key); ok {
				defer f.Close()
				w.Header().Set("Content-Type", transcode.ContentType)
				w.Header().Set("X-Minstrel-Transcoded", profile)
				http.ServeContent(w, r, "", time.Time{}, f)
				return
			}
			// Still converting for an earlier request that dropped out:
			// follow that one rather than start over.
			if out, ok := h.Transcoder.Running(key); ok {
				defer out.Close()
				w.Header().Set("Content-Type", transcode.ContentType)
				w.Header().Set("X-Minstrel-Transcoded", profile)
				streamTo(w, out)
				return
			}
		}
	}

	// Launchpad URLs the app sends (in SOAP arguments, say) go back to LAN form.
	if r.Body != nil && rewrite.Rewritable(r.Header.Get("Content-Type")) && r.ContentLength <= 1<<20 {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "bad request body", http.StatusBadRequest)
			return
		}
		body = rewrite.ToLAN(body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
	}

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = origin
			pr.Out.URL.RawPath = "/" + rest
			pr.Out.URL.Path, _ = url.PathUnescape(pr.Out.URL.RawPath)
			pr.Out.Host = origin
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Accept-Encoding")
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("X-Minstrel-Base")
			pr.Out.Header.Del(transcode.Header)
			// Only the launchpad vouches for a device to the bridge.
			pr.Out.Header.Del(bridge.HeaderSecret)
			pr.Out.Header.Del(bridge.HeaderDevice)
			if toBridge {
				pr.Out.Header.Set(bridge.HeaderSecret, h.Bridge.Secret())
				pr.Out.Header.Set(bridge.HeaderDevice, dev.ID)
			}
			if profile != "" {
				// The whole file is converted; a range of it is no use.
				pr.Out.Header.Del("Range")
				pr.Out.Header.Del("If-Range")
				// A conversion carries on for the cache when the listener
				// drops out, as phones on mobile data do, so the file is
				// read to the end whatever happens to this request.
				pr.Out = pr.Out.WithContext(context.WithoutCancel(pr.Out.Context()))
			}
			rewrite.Headers(pr.Out.Header, rewrite.ToLAN)
		},
		Transport:     h.Transport,
		FlushInterval: -1, // stream audio as it arrives
		ModifyResponse: func(resp *http.Response) error {
			// Video is refused here rather than earlier because only the
			// media server's answer says what the file is. Nothing has been
			// streamed yet, so this costs the caller one request, not a
			// gigabyte of someone else's bandwidth.
			if route := RouteOf(r); !dev.Video.Allows(route) &&
				strings.HasPrefix(resp.Header.Get("Content-Type"), "video/") {
				h.Log.Info("video refused", "device", dev.ID, "route", route,
					"allows", string(dev.Video), "path", r.URL.Path)
				return videoRefused(resp, route)
			}
			rewrite.Headers(resp.Header, func(v []byte) []byte { return rewrite.ToClient(v, base, keep) })
			resp.Header.Del("Set-Cookie")
			if profile != "" && resp.StatusCode == http.StatusOK && transcode.Lossless(resp.Header.Get("Content-Type")) {
				if out, ok := h.Transcoder.Start(resp.Body, profile, key); ok {
					resp.Body = out
					resp.ContentLength = -1
					for _, k := range []string{"Content-Length", "Content-Range", "Accept-Ranges", "Etag", "Last-Modified", "Content-Features.dlna.org", "TransferMode.dlna.org"} {
						resp.Header.Del(k)
					}
					resp.Header.Set("Content-Type", transcode.ContentType)
					resp.Header.Set("X-Minstrel-Transcoded", profile)
					return nil
				}
			}
			if r.Method == http.MethodHead || !rewrite.Rewritable(resp.Header.Get("Content-Type")) ||
				resp.Header.Get("Content-Encoding") != "" || resp.ContentLength > maxRewrite {
				return nil
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxRewrite+1))
			if err != nil {
				return err
			}
			if len(body) > maxRewrite {
				resp.Body = struct {
					io.Reader
					io.Closer
				}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
				return nil
			}
			resp.Body.Close()
			body = rewrite.Body(body, base, origin, keep)
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
			resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			h.Log.Debug("relay failed", "origin", origin, "err", err)
			w.Header().Set("X-Launchpad-Error", errUnreachable)
			http.Error(w, "media server not responding", http.StatusBadGateway)
		},
		ErrorLog: slog.NewLogLogger(h.Log.Handler(), slog.LevelDebug),
	}
	rp.ServeHTTP(w, r)
}

// The app's local proxy names the base it wants URLs rewritten to, such as
// http://127.0.0.1:47380/h/<home>, so it can pass responses through as is.
var validBase = regexp.MustCompile(`^https?://(127\.0\.0\.1|\[::1\]|localhost)(:\d{1,5})?(/[A-Za-z0-9._~-]+)*$`)

// baseURL is what LAN URLs are rewritten to for this request: the client's
// chosen base, or the address it reached the launchpad at.
func baseURL(r *http.Request) string {
	if b := r.Header.Get("X-Minstrel-Base"); b != "" && validBase.MatchString(b) {
		return b
	}
	return "https://" + r.Host
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func remoteIP(r *http.Request) string {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return ""
	}
	return ap.Addr().Unmap().String()
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// streamTo copies a conversion to the client as it is made. One that fails
// aborts the connection, so the client sees an error and not a short file.
func streamTo(w http.ResponseWriter, r io.Reader) {
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			_ = rc.Flush()
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			panic(http.ErrAbortHandler)
		}
	}
}
