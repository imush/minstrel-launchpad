package console

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/imush/minstrel-launchpad/internal/bridge"
	"github.com/imush/minstrel-launchpad/internal/lan"
	"github.com/imush/minstrel-launchpad/internal/settings"
	"github.com/imush/minstrel-launchpad/internal/subsonic"
)

// subsonicView is a server as the page sees it: passwords never leave the
// launchpad, the page only learns whether one is set.
type subsonicView struct {
	ID       string        `json:"id"`
	Name     string        `json:"name"`
	URL      string        `json:"url"`
	Accounts []accountView `json:"accounts"`
	// Warning is shown next to the address, e.g. plain HTTP to the internet.
	Warning string `json:"warning,omitempty"`
}

type accountView struct {
	ID          string          `json:"id"`
	Name        string          `json:"name,omitempty"`
	User        string          `json:"user"`
	HasPassword bool            `json:"hasPassword"`
	LegacyAuth  bool            `json:"legacyAuth,omitempty"`
	Default     settings.Access `json:"default"`
	ReadOnly    bool            `json:"readOnly"`
	Announce    bool            `json:"announce"`
	// Shown is the name apps see.
	Shown string `json:"shown"`
	// Status is how the server answered last; nil when the bridge is off.
	Status *bridge.Status `json:"status,omitempty"`
}

// subsonicState is the servers for the page, with each account's status
// from the bridge when it runs.
func (c *Console) subsonicState(servers []settings.SubsonicServer) []subsonicView {
	views := subsonicViews(servers)
	if c.Bridge == nil {
		return views
	}
	st := c.Bridge.Statuses()
	for i := range views {
		for j := range views[i].Accounts {
			if s, ok := st[views[i].Accounts[j].ID]; ok {
				views[i].Accounts[j].Status = &s
			}
		}
	}
	return views
}

func subsonicViews(servers []settings.SubsonicServer) []subsonicView {
	out := []subsonicView{}
	for _, s := range servers {
		v := subsonicView{ID: s.ID, Name: s.Name, URL: s.URL, Accounts: []accountView{}, Warning: urlWarning(s.URL)}
		for _, a := range s.Accounts {
			shown := a.Name
			if shown == "" {
				shown = s.Name + " (" + a.User + ")"
			}
			v.Accounts = append(v.Accounts, accountView{
				ID: a.ID, Name: a.Name, User: a.User, HasPassword: a.Password != "",
				LegacyAuth: a.LegacyAuth, Default: a.Default, ReadOnly: a.ReadOnly,
				Announce: a.Announce && a.ReadOnly, Shown: shown,
			})
		}
		out = append(out, v)
	}
	return out
}

// urlWarning flags plain HTTP to a server outside the home: the login
// token in every request could be read and replayed on the way.
func urlWarning(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return ""
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && lan.IsLAN(ip) {
		return ""
	}
	if h := u.Hostname(); h == "localhost" || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".lan") ||
		strings.HasSuffix(h, ".home.arpa") || !strings.Contains(h, ".") {
		return ""
	}
	return "Plain HTTP to a server outside your home: the login can be read on the way. Use https:// if the server offers it."
}

func newID(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// saveSubsonic replaces the Subsonic servers and accounts. The page sends
// the whole list; an account sent without a password keeps the one stored.
func (c *Console) saveSubsonic(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Servers []struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			URL      string `json:"url"`
			Accounts []struct {
				ID         string          `json:"id"`
				Name       string          `json:"name"`
				User       string          `json:"user"`
				Password   string          `json:"password"`
				LegacyAuth bool            `json:"legacyAuth"`
				Default    settings.Access `json:"default"`
				ReadOnly   bool            `json:"readOnly"`
				Announce   bool            `json:"announce"`
			} `json:"accounts"`
		} `json:"servers"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	set, err := c.Settings.Load()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	stored := map[string]settings.SubsonicAccount{}
	for _, s := range set.Subsonic {
		for _, a := range s.Accounts {
			stored[a.ID] = a
		}
	}
	var next []settings.SubsonicServer
	seen := map[string]bool{}
	for _, rs := range req.Servers {
		name := strings.TrimSpace(rs.Name)
		raw := strings.TrimRight(strings.TrimSpace(rs.URL), "/")
		if raw != "" && !strings.Contains(raw, "://") {
			raw = "http://" + raw
		}
		if _, err := subsonic.New(subsonic.Config{URL: raw, User: "x"}, nil); err != nil {
			http.Error(w, "Subsonic server "+quoteName(name)+": "+err.Error(), http.StatusBadRequest)
			return
		}
		if name == "" {
			u, _ := url.Parse(raw)
			name = u.Hostname()
		}
		s := settings.SubsonicServer{ID: rs.ID, Name: name, URL: raw}
		if s.ID == "" || seen[s.ID] {
			s.ID = newID("s")
		}
		seen[s.ID] = true
		for _, ra := range rs.Accounts {
			user := strings.TrimSpace(ra.User)
			if user == "" {
				http.Error(w, "an account on "+quoteName(name)+" has no user name", http.StatusBadRequest)
				return
			}
			if !ra.Default.Valid() {
				http.Error(w, "unknown access setting", http.StatusBadRequest)
				return
			}
			a := settings.SubsonicAccount{
				ID: ra.ID, Name: strings.TrimSpace(ra.Name), User: user, Password: ra.Password,
				LegacyAuth: ra.LegacyAuth, Default: ra.Default, ReadOnly: ra.ReadOnly,
				// Announcing opens the account to the whole home network,
				// so only an account that can't change anything may be.
				Announce: ra.Announce && ra.ReadOnly,
			}
			if old, ok := stored[a.ID]; ok && !seen[a.ID] {
				if a.Password == "" {
					a.Password = old.Password
				}
			} else {
				a.ID = newID("a")
			}
			seen[a.ID] = true
			if a.Password == "" {
				http.Error(w, user+" on "+quoteName(name)+" has no password", http.StatusBadRequest)
				return
			}
			s.Accounts = append(s.Accounts, a)
		}
		next = append(next, s)
	}
	set.Subsonic = next
	if err := c.Settings.Save(set); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if c.Bridge != nil {
		c.Bridge.Set(set.Subsonic)
	}
	n := 0
	for _, s := range next {
		n += len(s.Accounts)
	}
	c.Log.Info("subsonic servers changed on the console", "servers", len(next), "accounts", n)
	c.state(w, r)
}

func quoteName(s string) string {
	if s == "" {
		return "(unnamed)"
	}
	return "“" + s + "”"
}

// testSubsonic tries an address and login: ping, then the extensions. The
// password may be left out for a stored account, which is then used.
func (c *Console) testSubsonic(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL, User, Password, Account string
		LegacyAuth                   bool
	}
	if !readJSON(w, r, &req) {
		return
	}
	raw := strings.TrimRight(strings.TrimSpace(req.URL), "/")
	if raw != "" && !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	if req.Password == "" && req.Account != "" {
		if set, err := c.Settings.Load(); err == nil {
			for _, s := range set.Subsonic {
				if i := slices.IndexFunc(s.Accounts, func(a settings.SubsonicAccount) bool { return a.ID == req.Account }); i >= 0 {
					req.Password = s.Accounts[i].Password
				}
			}
		}
	}
	out := map[string]any{"ok": false}
	cl, err := subsonic.New(subsonic.Config{URL: raw, User: strings.TrimSpace(req.User), Password: req.Password, LegacyAuth: req.LegacyAuth}, nil)
	if err != nil {
		out["error"] = err.Error()
		writeJSON(w, out)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	info, err := cl.Ping(ctx)
	if err != nil {
		switch {
		case subsonic.BadCredentials(err):
			out["error"] = "The server refused the user name or password."
		case errors.Is(err, context.DeadlineExceeded):
			out["error"] = "No answer from the server within 20 seconds."
		default:
			out["error"] = err.Error()
		}
		writeJSON(w, out)
		return
	}
	exts, _ := cl.Extensions(ctx)
	names := []string{}
	for n := range exts {
		names = append(names, n)
	}
	slices.Sort(names)
	out["ok"] = true
	out["type"] = info.Type
	out["serverVersion"] = info.ServerVersion
	out["openSubsonic"] = info.OpenSubsonic
	out["extensions"] = names
	writeJSON(w, out)
}

func (c *Console) bridgePort() int {
	if c.BridgePort == nil {
		return 0
	}
	return c.BridgePort.Port()
}

// saveBridgePort moves the bridge to another port, at once. The new port
// is opened before the old one closes, so a port that's taken leaves
// everything as it was.
func (c *Console) saveBridgePort(w http.ResponseWriter, r *http.Request) {
	var req struct{ Port int }
	if !readJSON(w, r, &req) {
		return
	}
	if c.BridgePort == nil {
		http.Error(w, "the Subsonic bridge is turned off", http.StatusConflict)
		return
	}
	if c.BridgeLocked {
		http.Error(w, "the bridge port is set by -bridge / LAUNCHPAD_BRIDGE", http.StatusConflict)
		return
	}
	if p := strconv.Itoa(req.Port); p == c.Pairing.Port || p == c.consolePort(r) {
		http.Error(w, "port "+p+" is already the launchpad's own", http.StatusBadRequest)
		return
	}
	if err := c.BridgePort.SetPort(req.Port); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	set, err := c.Settings.Load()
	if err == nil {
		set.BridgePort = req.Port
		err = c.Settings.Save(set)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	c.state(w, r)
}

// consolePort is the port this request reached the console on.
func (c *Console) consolePort(r *http.Request) string {
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		if _, p, err := net.SplitHostPort(a.String()); err == nil {
			return p
		}
	}
	return ""
}
