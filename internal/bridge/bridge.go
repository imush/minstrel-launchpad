// Package bridge presents Subsonic accounts (Navidrome, Gonic, Airsonic,
// ...) as UPnP media servers, so the Minstrel app and renderers can browse
// and play them like any other server at home.
//
// Each configured account is one UPnP device under /d/<account>/ on the
// bridge's own HTTP port. The launchpad's relay is the way in: it decides
// whether a paired device may use an account and says so to the bridge with
// a secret header only the launchpad knows. Requests without it are refused,
// except for accounts the owner chose to announce on the home network,
// which are read-only by rule.
//
// Streams and cover art live under /m/<token>/..., where the token is an
// HMAC naming the account and the device that browsed, with an expiry. That
// lets a renderer, which is never paired, fetch what the app queued on it,
// while a URL copied out of the house stops working once the device loses
// access or the token runs out. Subsonic credentials never appear in any
// URL the bridge hands out.
package bridge

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/imush/minstrel-launchpad/internal/auth"
	"github.com/imush/minstrel-launchpad/internal/lan"
	"github.com/imush/minstrel-launchpad/internal/settings"
	"github.com/imush/minstrel-launchpad/internal/subsonic"
)

// Headers the relay sets on requests it forwards to the bridge. The relay
// removes any copies a client sent.
const (
	HeaderSecret = "X-Launchpad-Bridge"
	HeaderDevice = "X-Launchpad-Device"
)

// tokenTTL is how long a stream or art URL works. Long enough for a queue
// left on a renderer over a weekend; access is checked again on every use.
const tokenTTL = 7 * 24 * time.Hour

// Bridge serves every configured account.
type Bridge struct {
	Log *slog.Logger
	// Device looks up a paired device, so a token stops working when its
	// device is unpaired or loses the account.
	Device func(id string) (auth.Device, bool)
	// HTTP talks to the Subsonic servers; nil for the default.
	HTTP *http.Client

	secret []byte // HMAC key for tokens, and the relay's header value
	header string

	changed chan struct{} // nudges the SSDP announcer after Set
	recheck chan struct{} // nudges the status checks after Set

	mu       sync.RWMutex
	origin   string // host:port the bridge is reached at, for URLs
	accounts map[string]*account
	order    []string
}

// New makes a bridge with a fresh secret; tokens from an earlier run stop
// working, which only matters for renderers mid-queue across a restart.
func New(log *slog.Logger, device func(string) (auth.Device, bool)) *Bridge {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	sum := sha256.Sum256(append([]byte("relay:"), key...))
	return &Bridge{
		Log:      log,
		Device:   device,
		secret:   key,
		header:   hex.EncodeToString(sum[:]),
		accounts: map[string]*account{},
		changed:  make(chan struct{}, 1),
		recheck:  make(chan struct{}, 1),
	}
}

// Secret is the value the relay puts in HeaderSecret.
func (b *Bridge) Secret() string { return b.header }

// SetOrigin says where the bridge listens, as the host:port to put in
// URLs. The host must be an address the relay accepts (a LAN or loopback
// IP), so the app reaches it through the launchpad.
func (b *Bridge) SetOrigin(hostport string) {
	b.mu.Lock()
	b.origin = hostport
	b.mu.Unlock()
	select {
	case b.changed <- struct{}{}:
	default:
	}
}

// Origin is the bridge's host:port, or "" when it isn't listening.
func (b *Bridge) Origin() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.origin
}

// OriginFor picks the address to advertise for a listener: the first home
// network IPv4 address, or loopback where there is none (a VPS, or a
// container without one), with the listener's port.
func OriginFor(l net.Listener) string {
	_, port, _ := net.SplitHostPort(l.Addr().String())
	host := "127.0.0.1"
	if ifs := lan.IPv4(); len(ifs) > 0 {
		host = ifs[0].Addr.String()
	}
	return net.JoinHostPort(host, port)
}

// Set replaces the configured accounts. Accounts whose server and login are
// unchanged keep their caches.
func (b *Bridge) Set(servers []settings.SubsonicServer) {
	next := map[string]*account{}
	var order []string
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range servers {
		for _, a := range s.Accounts {
			if a.ID == "" {
				continue
			}
			if old, ok := b.accounts[a.ID]; ok && old.server.URL == s.URL &&
				old.cfg.User == a.User && old.cfg.Password == a.Password && old.cfg.LegacyAuth == a.LegacyAuth {
				old.server, old.cfg = s, a
				next[a.ID] = old
			} else {
				acc, err := newAccount(s, a, b.HTTP, b.Log)
				if err != nil {
					b.Log.Warn("subsonic account not usable", "server", s.Name, "user", a.User, "err", err)
					continue
				}
				next[a.ID] = acc
			}
			order = append(order, a.ID)
		}
	}
	b.accounts, b.order = next, order
	for _, ch := range []chan struct{}{b.changed, b.recheck} {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Owns reports whether a UPnP UDN is one of the bridge's accounts, so
// discovery doesn't list an announced account a second time as if it were
// some other server on the network.
func (b *Bridge) Owns(udn string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, a := range b.accounts {
		if a.udn == udn {
			return true
		}
	}
	return false
}

func (b *Bridge) account(id string) (*account, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	a, ok := b.accounts[id]
	return a, ok
}

// Server is one account as the launchpad lists it.
type Server struct {
	Account  string // account id
	UDN      string
	Name     string
	Location string // description URL on the bridge
	Default  settings.Access
	Announce bool
}

// Servers lists the accounts as UPnP servers, in configuration order.
func (b *Bridge) Servers() []Server {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.origin == "" {
		return nil
	}
	var out []Server
	for _, id := range b.order {
		a := b.accounts[id]
		out = append(out, Server{
			Account:  id,
			UDN:      a.udn,
			Name:     a.name(),
			Location: "http://" + b.origin + "/d/" + id + "/description.xml",
			Default:  a.cfg.EffectiveDefault(),
			Announce: a.cfg.Announce && a.cfg.ReadOnly,
		})
	}
	return out
}

// Allows reports whether a paired device may use an account over a route:
// it was given the account on the console, or the account is open to
// everyone that far from home.
func (b *Bridge) Allows(dev auth.Device, route auth.Route, accountID string) bool {
	a, ok := b.account(accountID)
	if !ok {
		return false
	}
	if _, granted := dev.Subsonic[accountID]; granted {
		return true
	}
	switch a.cfg.EffectiveDefault() {
	case settings.AccessRemote:
		return true
	case settings.AccessLAN:
		return route == auth.RouteHome
	}
	return false
}

// AccountOf names the account a bridge path belongs to: "d/<id>/..." for
// the UPnP device. Media paths ("m/...") carry their own token and return
// "", true. Anything else is not the bridge's.
func AccountOf(path string) (id string, media bool, ok bool) {
	path = strings.TrimPrefix(path, "/")
	switch {
	case strings.HasPrefix(path, "m/"):
		return "", true, true
	case strings.HasPrefix(path, "d/"):
		id, _, _ = strings.Cut(strings.TrimPrefix(path, "d/"), "/")
		return id, false, id != ""
	}
	return "", false, false
}

// ServeHTTP serves the bridge port.
func (b *Bridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !lan.IsLAN(ap.Addr()) {
		http.Error(w, "home network only", http.StatusForbidden)
		return
	}
	w.Header().Set("Server", "minstrel-launchpad UPnP/1.0 subsonic-bridge")
	path := strings.TrimPrefix(r.URL.Path, "/")
	switch {
	case strings.HasPrefix(path, "d/"):
		rest := strings.TrimPrefix(path, "d/")
		id, sub, _ := strings.Cut(rest, "/")
		a, ok := b.account(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		device, ok := b.gate(r, a)
		if !ok {
			http.NotFound(w, r)
			return
		}
		b.serveDevice(w, r, a, sub, device)
	case strings.HasPrefix(path, "m/"):
		b.serveMedia(w, r, strings.TrimPrefix(path, "m/"))
	default:
		http.NotFound(w, r)
	}
}

// gate lets a request reach an account's device: from the relay, which has
// already checked the paired device, or straight from the LAN when the
// owner announced the (read-only) account. It returns the device to sign
// media URLs for: the paired one, or "" for the announced case.
func (b *Bridge) gate(r *http.Request, a *account) (string, bool) {
	if got := r.Header.Get(HeaderSecret); got != "" {
		if subtle.ConstantTimeCompare([]byte(got), []byte(b.header)) == 1 {
			return r.Header.Get(HeaderDevice), true
		}
		return "", false
	}
	if a.cfg.Announce && a.cfg.ReadOnly {
		return "", true
	}
	return "", false
}

// token signs (account, device, expiry). It is path-safe.
func (b *Bridge) token(accountID, device string, exp time.Time) string {
	payload := accountID + "|" + device + "|" + strconv.FormatInt(exp.Unix(), 36)
	mac := hmac.New(sha256.New, b.secret)
	mac.Write([]byte(payload))
	sig := mac.Sum(nil)[:16]
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// check verifies a token and that what it grants still holds, returning the
// account.
func (b *Bridge) check(tok string) (*account, bool) {
	p64, s64, ok := strings.Cut(tok, ".")
	if !ok {
		return nil, false
	}
	payload, err1 := base64.RawURLEncoding.DecodeString(p64)
	sig, err2 := base64.RawURLEncoding.DecodeString(s64)
	if err1 != nil || err2 != nil {
		return nil, false
	}
	mac := hmac.New(sha256.New, b.secret)
	mac.Write(payload)
	if !hmac.Equal(mac.Sum(nil)[:16], sig) {
		return nil, false
	}
	parts := strings.Split(string(payload), "|")
	if len(parts) != 3 {
		return nil, false
	}
	exp, err := strconv.ParseInt(parts[2], 36, 64)
	if err != nil || time.Now().Unix() > exp {
		return nil, false
	}
	a, ok := b.account(parts[0])
	if !ok {
		return nil, false
	}
	if parts[1] == "" {
		// Signed for the announced account: valid while it stays announced.
		return a, a.cfg.Announce && a.cfg.ReadOnly
	}
	if b.Device == nil {
		return nil, false
	}
	dev, ok := b.Device(parts[1])
	if !ok {
		return nil, false
	}
	// A renderer fetching for the device doesn't say where the device is,
	// so any route the device may use the account from will do.
	for _, route := range []auth.Route{auth.RouteHome, auth.RouteDirect, auth.RouteSatellite} {
		if b.Allows(dev, route, a.id) {
			return a, true
		}
	}
	return nil, false
}

// account is one Subsonic login, served as one UPnP device.
type account struct {
	id     string
	server settings.SubsonicServer
	cfg    settings.SubsonicAccount
	client *subsonic.Client
	udn    string
	log    *slog.Logger
	cache  *cache
	health health

	entries *entryIDs  // playlist entry ids; see playlists.go
	writeMu sync.Mutex // one playlist change at a time
}

func newAccount(s settings.SubsonicServer, a settings.SubsonicAccount, hc *http.Client, log *slog.Logger) (*account, error) {
	c, err := subsonic.New(subsonic.Config{URL: s.URL, User: a.User, Password: a.Password, LegacyAuth: a.LegacyAuth}, hc)
	if err != nil {
		return nil, err
	}
	acc := &account{id: a.ID, server: s, cfg: a, client: c, udn: udnFor(s.URL, a.User), log: log, entries: newEntryIDs()}
	acc.cache = newCache(acc)
	return acc, nil
}

// name is what apps show: the account's own name, else "server (user)".
func (a *account) name() string {
	if a.cfg.Name != "" {
		return a.cfg.Name
	}
	server := a.server.Name
	if server == "" {
		server = "Subsonic"
	}
	return server + " (" + a.cfg.User + ")"
}

// udnFor derives a stable UPnP UDN from the server and user, so apps keep
// recognising the server across restarts and edits of its name.
func udnFor(serverURL, user string) string {
	sum := sha1.Sum([]byte("minstrel-launchpad subsonic\x00" + strings.TrimRight(serverURL, "/") + "\x00" + user))
	sum[6] = sum[6]&0x0f | 0x50 // version 5
	sum[8] = sum[8]&0x3f | 0x80 // RFC 4122 variant
	h := hex.EncodeToString(sum[:16])
	return fmt.Sprintf("uuid:%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// IDs lists the account ids in order; for tests and the console.
func (b *Bridge) IDs() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return slices.Clone(b.order)
}
