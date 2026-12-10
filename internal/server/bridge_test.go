package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/imush/minstrel-launchpad/internal/auth"
	"github.com/imush/minstrel-launchpad/internal/bridge"
	"github.com/imush/minstrel-launchpad/internal/settings"
)

// The relay vouches for devices to the bridge with a secret header; a
// client must never be able to send it itself, to the bridge or anywhere.
func TestRelayBridgeAccess(t *testing.T) {
	h, _, origin, token := setup(t)
	auths := http.Header{"Authorization": {"Bearer " + token}}

	// A stand-in for the bridge's port that records what reaches it.
	var seen []http.Header
	stand := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Clone())
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("ok"))
	}))
	t.Cleanup(stand.Close)
	br := bridge.New(h.Log, h.Store.Device)
	br.Set([]settings.SubsonicServer{{ID: "s", Name: "Navi", URL: "http://192.168.1.5:4533", Accounts: []settings.SubsonicAccount{
		{ID: "open", User: "u", Password: "p", Default: settings.AccessRemote},
		{ID: "closed", User: "u2", Password: "p"},
	}}})
	bo := strings.TrimPrefix(stand.URL, "http://")
	br.SetOrigin(bo)
	h.Bridge = br

	forged := http.Header{"Authorization": {"Bearer " + token}, bridge.HeaderSecret: {br.Secret()}, bridge.HeaderDevice: {"someone"}}

	// A closed account: refused before the bridge, forged header or not.
	if rec := do(h, "GET", "/u/"+bo+"/d/closed/description.xml", "", "", forged); rec.Code != 404 {
		t.Errorf("forged header opened a closed account: %d", rec.Code)
	}
	if len(seen) != 0 {
		t.Fatalf("request reached the bridge: %v", seen)
	}

	// An open account: forwarded with the launchpad's own secret and the real device.
	if rec := do(h, "GET", "/u/"+bo+"/d/open/description.xml", "", "", forged); rec.Code != 200 {
		t.Fatalf("open account: %d %s", rec.Code, rec.Body)
	}
	got := seen[len(seen)-1]
	dev := h.Store.Devices()[0]
	if got.Get(bridge.HeaderSecret) != br.Secret() || got.Get(bridge.HeaderDevice) != dev.ID {
		t.Errorf("bridge saw %q / %q", got.Get(bridge.HeaderSecret), got.Get(bridge.HeaderDevice))
	}

	// Media paths carry their own token: forwarded, but without the secret.
	if rec := do(h, "GET", "/u/"+bo+"/m/tok/s/1", "", "", forged); rec.Code != 200 {
		t.Fatalf("media: %d", rec.Code)
	}
	if got := seen[len(seen)-1]; got.Get(bridge.HeaderSecret) != "" || got.Get(bridge.HeaderDevice) != "" {
		t.Errorf("media request carried %q / %q", got.Get(bridge.HeaderSecret), got.Get(bridge.HeaderDevice))
	}

	// Anything else on the bridge port: refused.
	if rec := do(h, "GET", "/u/"+bo+"/elsewhere", "", "", auths); rec.Code != 404 {
		t.Errorf("other path: %d", rec.Code)
	}

	// The server list shows the open account only, until the device is given the other.
	names := func() []string {
		rec := do(h, "GET", "/api/info", "", "", auths)
		var info struct{ Servers []struct{ Name string } }
		json.Unmarshal(rec.Body.Bytes(), &info)
		var out []string
		for _, s := range info.Servers {
			out = append(out, s.Name)
		}
		return out
	}
	if got := strings.Join(names(), ","); got != "Music,Navi (u)" {
		t.Errorf("servers: %s", got)
	}
	if _, err := h.Store.SetSubsonic(dev.ID, map[string]auth.SubsonicGrant{"closed": {}}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names(), ","); got != "Music,Navi (u),Navi (u2)" {
		t.Errorf("servers after grant: %s", got)
	}
	if rec := do(h, "GET", "/u/"+bo+"/d/closed/description.xml", "", "", auths); rec.Code != 200 {
		t.Errorf("granted account: %d", rec.Code)
	}

	// Ordinary servers never see the header, even when a client sends it.
	be, beSeen := backend(t)
	other := strings.TrimPrefix(be.URL, "http://")
	h.Registry = &fakeRegistry{origin: other}
	if rec := do(h, "GET", "/u/"+other+"/desc.xml", "", "", forged); rec.Code != 200 {
		t.Fatalf("ordinary server: %d", rec.Code)
	}
	if got := (*beSeen)[len(*beSeen)-1]; got.Get(bridge.HeaderSecret) != "" || got.Get(bridge.HeaderDevice) != "" {
		t.Errorf("ordinary server saw %q / %q", got.Get(bridge.HeaderSecret), got.Get(bridge.HeaderDevice))
	}
	_ = origin
}
