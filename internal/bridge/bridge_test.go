package bridge

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/imush/minstrel-launchpad/internal/auth"
	"github.com/imush/minstrel-launchpad/internal/settings"
)

const password = "s3cret-pass"

var audio = bytes.Repeat([]byte("0123456789"), 1000)

// fakeSubsonic answers the few calls the tests make.
func fakeSubsonic(t *testing.T) *httptest.Server {
	t.Helper()
	ok := func(w http.ResponseWriter, payload map[string]any) {
		r := map[string]any{"status": "ok", "version": "1.16.1", "type": "fake", "openSubsonic": true}
		for k, v := range payload {
			r[k] = v
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"subsonic-response": r})
	}
	song := func(id, title string, track int, composer string) map[string]any {
		return map[string]any{
			"id": id, "title": title, "album": "Concertos", "albumId": "al1", "artist": "Brendel",
			"track": track, "coverArt": "al1", "contentType": "audio/flac", "suffix": "flac",
			"size": len(audio), "duration": 125, "bitRate": 900, "samplingRate": 44100, "bitDepth": 16,
			"contributors": []map[string]any{{"role": "composer", "artist": map[string]string{"id": "c-" + composer, "name": composer}}},
		}
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("u") != "admin" || q.Get("t") == "" || q.Get("s") == "" {
			ok(w, map[string]any{"status": "failed", "error": map[string]any{"code": 40, "message": "Wrong username or password"}})
			return
		}
		switch strings.TrimPrefix(r.URL.Path, "/rest/") {
		case "ping":
			ok(w, nil)
		case "getAlbum":
			if q.Get("id") != "al1" {
				ok(w, map[string]any{"status": "failed", "error": map[string]any{"code": 70, "message": "not found"}})
				return
			}
			ok(w, map[string]any{"album": map[string]any{
				"id": "al1", "name": "Concertos", "artist": "Brendel", "songCount": 2,
				// Out of order on purpose.
				"song": []any{song("s2", "Haydn: Concerto", 2, "Joseph Haydn"), song("s1", "Mozart: Concerto", 1, "Wolfgang Amadeus Mozart")},
			}})
		case "search3":
			if q.Get("songOffset") != "0" {
				ok(w, map[string]any{"searchResult3": map[string]any{}})
				return
			}
			ok(w, map[string]any{"searchResult3": map[string]any{
				"song": []any{song("s1", "Mozart: Concerto", 1, "Wolfgang Amadeus Mozart"), song("s2", "Haydn: Concerto", 2, "Joseph Haydn")},
			}})
		case "stream":
			w.Header().Set("Content-Type", "audio/flac")
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(audio))
		case "getCoverArt":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("JPEG"))
		default:
			ok(w, map[string]any{"status": "failed", "error": map[string]any{"code": 0, "message": "unknown " + r.URL.Path}})
		}
	}))
}

type fixture struct {
	b       *Bridge
	devices map[string]auth.Device
	srv     *httptest.Server // the bridge itself
}

func newFixture(t *testing.T, accounts ...settings.SubsonicAccount) *fixture {
	t.Helper()
	sub := fakeSubsonic(t)
	t.Cleanup(sub.Close)
	return newFixtureOn(t, sub.URL, accounts...)
}

// newFixtureOn is newFixture with a Subsonic server of the test's own.
func newFixtureOn(t *testing.T, subURL string, accounts ...settings.SubsonicAccount) *fixture {
	t.Helper()
	f := &fixture{devices: map[string]auth.Device{}}
	f.b = New(slog.New(slog.NewTextHandler(io.Discard, nil)), func(id string) (auth.Device, bool) {
		d, ok := f.devices[id]
		return d, ok
	})
	for i := range accounts {
		accounts[i].User, accounts[i].Password = "admin", password
	}
	f.b.Set([]settings.SubsonicServer{{ID: "s1", Name: "Navi", URL: subURL, Accounts: accounts}})
	f.srv = httptest.NewServer(f.b)
	t.Cleanup(f.srv.Close)
	f.b.SetOrigin(strings.TrimPrefix(f.srv.URL, "http://"))
	return f
}

func (f *fixture) get(t *testing.T, path string, hdr map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("GET", f.srv.URL+path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (f *fixture) relayed(dev string) map[string]string {
	return map[string]string{HeaderSecret: f.b.Secret(), HeaderDevice: dev}
}

func (f *fixture) browse(t *testing.T, account, id, flag, dev string) string {
	t.Helper()
	body := `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>` +
		`<u:Browse xmlns:u="urn:schemas-upnp-org:service:ContentDirectory:1"><ObjectID>` + id + `</ObjectID>` +
		`<BrowseFlag>` + flag + `</BrowseFlag><Filter>*</Filter><StartingIndex>0</StartingIndex>` +
		`<RequestedCount>0</RequestedCount><SortCriteria></SortCriteria></u:Browse></s:Body></s:Envelope>`
	req, _ := http.NewRequest("POST", f.srv.URL+"/d/"+account+"/ctl/cds", strings.NewReader(body))
	req.Header.Set("SOAPACTION", `"urn:schemas-upnp-org:service:ContentDirectory:1#Browse"`)
	for k, v := range f.relayed(dev) {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestGate(t *testing.T) {
	f := newFixture(t,
		settings.SubsonicAccount{ID: "a1"},
		settings.SubsonicAccount{ID: "pub", ReadOnly: true, Announce: true},
		settings.SubsonicAccount{ID: "rw", Announce: true}, // announce ignored: not read-only
	)
	cases := []struct {
		path string
		hdr  map[string]string
		want int
	}{
		{"/d/a1/description.xml", nil, 404},
		{"/d/a1/description.xml", map[string]string{HeaderSecret: "wrong"}, 404},
		{"/d/a1/description.xml", f.relayed("dev"), 200},
		{"/d/pub/description.xml", nil, 200},
		{"/d/rw/description.xml", nil, 404},
		{"/d/nope/description.xml", f.relayed("dev"), 404},
		{"/elsewhere", f.relayed("dev"), 404},
	}
	for _, c := range cases {
		if got := f.get(t, c.path, c.hdr).StatusCode; got != c.want {
			t.Errorf("%s %v: got %d, want %d", c.path, c.hdr, got, c.want)
		}
	}
	// Only the home network may talk to the bridge at all.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/d/pub/description.xml", nil)
	req.RemoteAddr = "8.8.8.8:4000"
	f.b.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Errorf("from the internet: got %d, want 403", rec.Code)
	}
}

func TestAllows(t *testing.T) {
	f := newFixture(t,
		settings.SubsonicAccount{ID: "none"},
		settings.SubsonicAccount{ID: "lan", Default: settings.AccessLAN},
		settings.SubsonicAccount{ID: "remote", Default: settings.AccessRemote},
		settings.SubsonicAccount{ID: "announced", ReadOnly: true, Announce: true},
	)
	plain := auth.Device{ID: "d1"}
	granted := auth.Device{ID: "d2", Subsonic: map[string]auth.SubsonicGrant{"none": {}}}
	cases := []struct {
		dev     auth.Device
		route   auth.Route
		account string
		want    bool
	}{
		{plain, auth.RouteHome, "none", false},
		{granted, auth.RouteSatellite, "none", true},
		{plain, auth.RouteHome, "lan", true},
		{plain, auth.RouteDirect, "lan", false},
		{plain, auth.RouteSatellite, "remote", true},
		{plain, auth.RouteHome, "announced", true}, // raised to LAN
		{plain, auth.RouteDirect, "announced", false},
		{granted, auth.RouteHome, "gone", false},
	}
	for _, c := range cases {
		if got := f.b.Allows(c.dev, c.route, c.account); got != c.want {
			t.Errorf("%s via %d to %s: got %v, want %v", c.dev.ID, c.route, c.account, got, c.want)
		}
	}
}

var resURL = regexp.MustCompile(`&gt;(http://[^&]+/s/[^&]+)&lt;/res&gt;`)

func TestBrowseAndStream(t *testing.T) {
	f := newFixture(t, settings.SubsonicAccount{ID: "a1"})
	f.devices["d1"] = auth.Device{ID: "d1", Subsonic: map[string]auth.SubsonicGrant{"a1": {}}}

	out := f.browse(t, "a1", "album/al1", "BrowseDirectChildren", "d1")
	if strings.Contains(out, password) || strings.Contains(out, "t=") || strings.Contains(out, "u=admin") {
		t.Fatalf("credentials leaked into DIDL: %s", out)
	}
	if i, j := strings.Index(out, "Mozart: Concerto"), strings.Index(out, "Haydn: Concerto"); i < 0 || j < 0 || i > j {
		t.Errorf("tracks missing or not in track order: %s", out)
	}
	if !strings.Contains(out, `role=&#34;Composer&#34;&gt;Wolfgang Amadeus Mozart`) {
		t.Errorf("composer role missing: %s", out)
	}
	if !strings.Contains(out, "<TotalMatches>2</TotalMatches>") {
		t.Errorf("wrong total: %s", out)
	}

	// Only Mozart's track in his view of the album.
	comp := f.browse(t, "a1", "calbum/"+url.PathEscape("Wolfgang Amadeus Mozart")+"/al1", "BrowseDirectChildren", "d1")
	if !strings.Contains(comp, "Mozart: Concerto") || strings.Contains(comp, "Haydn: Concerto") {
		t.Errorf("composer filter: %s", comp)
	}

	if out := f.browse(t, "a1", "album/missing", "BrowseDirectChildren", "d1"); !strings.Contains(out, "<errorCode>701</errorCode>") {
		t.Errorf("missing album should be 701: %s", out)
	}

	m := resURL.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no res URL in %s", out)
	}
	stream := strings.TrimPrefix(m[1], f.srv.URL)
	resp := f.get(t, stream, map[string]string{"Range": "bytes=10-19"})
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 206 || string(body) != string(audio[10:20]) {
		t.Errorf("range: %d %q", resp.StatusCode, body)
	}

	// Tampered with: refused.
	tampered := strings.Replace(stream, "/s/", "x/s/", 1)
	if got := f.get(t, tampered, nil).StatusCode; got != 403 {
		t.Errorf("tampered token: %d", got)
	}
	// The device loses the account: its links stop working.
	f.devices["d1"] = auth.Device{ID: "d1"}
	if got := f.get(t, stream, nil).StatusCode; got != 403 {
		t.Errorf("after losing the account: %d", got)
	}
	// Unpaired: the same.
	delete(f.devices, "d1")
	if got := f.get(t, stream, nil).StatusCode; got != 403 {
		t.Errorf("after unpairing: %d", got)
	}
}

func TestExpiredToken(t *testing.T) {
	f := newFixture(t, settings.SubsonicAccount{ID: "a1", Default: settings.AccessRemote})
	f.devices["d1"] = auth.Device{ID: "d1"}
	if _, ok := f.b.check(f.b.token("a1", "d1", time.Now().Add(time.Hour))); !ok {
		t.Error("fresh token refused")
	}
	if _, ok := f.b.check(f.b.token("a1", "d1", time.Now().Add(-time.Second))); ok {
		t.Error("expired token accepted")
	}
	other := New(f.b.Log, f.b.Device)
	other.Set(nil)
	if _, ok := f.b.check(other.token("a1", "d1", time.Now().Add(time.Hour))); ok {
		t.Error("token from another key accepted")
	}
}

func TestComposerSearch(t *testing.T) {
	f := newFixture(t, settings.SubsonicAccount{ID: "a1"})
	body := `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>` +
		`<u:Search xmlns:u="urn:schemas-upnp-org:service:ContentDirectory:1"><ContainerID>0</ContainerID>` +
		`<SearchCriteria>upnp:class derivedfrom "object.item.audioItem" and (upnp:artist[@role="Composer"] contains "mozart")</SearchCriteria>` +
		`<Filter>*</Filter><StartingIndex>0</StartingIndex><RequestedCount>50</RequestedCount><SortCriteria></SortCriteria></u:Search></s:Body></s:Envelope>`
	req, _ := http.NewRequest("POST", f.srv.URL+"/d/a1/ctl/cds", strings.NewReader(body))
	req.Header.Set("SOAPACTION", `"urn:schemas-upnp-org:service:ContentDirectory:1#Search"`)
	for k, v := range f.relayed("d1") {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(out), "Mozart: Concerto") || strings.Contains(string(out), "Haydn: Concerto") {
		t.Errorf("composer search: %s", out)
	}
}

func TestComposerIndex(t *testing.T) {
	f := newFixture(t, settings.SubsonicAccount{ID: "a1"})
	out := f.browse(t, "a1", "composers", "BrowseDirectChildren", "d1")
	// Haydn before Mozart: sorted by surname.
	if i, j := strings.Index(out, "Joseph Haydn"), strings.Index(out, "Wolfgang Amadeus Mozart"); i < 0 || j < 0 || i > j {
		t.Errorf("composers: %s", out)
	}
}

func TestComposerSortKey(t *testing.T) {
	for in, want := range map[string]string{
		"Wolfgang Amadeus Mozart":         "Mozart, Wolfgang Amadeus",
		"Francesco Geminiani (1687-1762)": "Geminiani, Francesco (1687-1762)",
		"Bach, Johann Sebastian":          "Bach, Johann Sebastian",
		"Anonymous":                       "Anonymous",
	} {
		if got := composerSortKey(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestAccountOf(t *testing.T) {
	for path, want := range map[string]struct {
		id        string
		media, ok bool
	}{
		"d/a1/ctl/cds":  {"a1", false, true},
		"/d/a1":         {"a1", false, true},
		"m/tok/s/123":   {"", true, true},
		"d/":            {"", false, false},
		"other/a1/desc": {"", false, false},
	} {
		id, media, ok := AccountOf(path)
		if id != want.id || media != want.media || ok != want.ok {
			t.Errorf("%q: got %q %v %v", path, id, media, ok)
		}
	}
}

func TestUDNStable(t *testing.T) {
	a, b := udnFor("http://x:4533/", "u"), udnFor("http://x:4533", "u")
	if a != b || !regexp.MustCompile(`^uuid:[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(a) {
		t.Errorf("udn %q vs %q", a, b)
	}
	if udnFor("http://x:4533", "other") == a {
		t.Error("different users share a UDN")
	}
}

func TestAnnouncedAndOwns(t *testing.T) {
	f := newFixture(t,
		settings.SubsonicAccount{ID: "pub", ReadOnly: true, Announce: true},
		settings.SubsonicAccount{ID: "rw", Announce: true},
		settings.SubsonicAccount{ID: "quiet", ReadOnly: true},
	)
	got := f.b.announcedNow()
	if len(got) != 1 || got[0].path != "/d/pub/description.xml" {
		t.Fatalf("announced: %+v", got)
	}
	for _, s := range f.b.Servers() {
		if !f.b.Owns(s.UDN) {
			t.Errorf("doesn't own %s", s.UDN)
		}
	}
	if f.b.Owns("uuid:someone-else") {
		t.Error("owns a stranger")
	}
	gone, added := diff(got, nil)
	if len(gone) != 1 || len(added) != 0 {
		t.Errorf("diff: %v %v", gone, added)
	}
	// Five notification types for a MediaServer with its two services.
	if n := len(got[0].types()); n != 5 {
		t.Errorf("types: %d", n)
	}
}

func TestListenerMoves(t *testing.T) {
	b := New(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	l := NewListener(b)
	if err := l.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	first := l.Port()
	if !strings.HasSuffix(b.Origin(), ":"+strconv.Itoa(first)) {
		t.Errorf("origin %s, port %d", b.Origin(), first)
	}
	// A taken port: refused, and the old one keeps working.
	taken, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	tp := taken.Addr().(*net.TCPAddr).Port
	if err := l.SetPort(tp); err == nil {
		t.Error("moved onto a taken port")
	}
	if l.Port() != first {
		t.Errorf("port changed to %d after a failed move", l.Port())
	}
	if _, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(first)); err != nil {
		t.Errorf("old port stopped working: %v", err)
	}
	// A free one: moved, and the old one closed.
	free, _ := net.Listen("tcp", ":0")
	fp := free.Addr().(*net.TCPAddr).Port
	free.Close()
	if err := l.SetPort(fp); err != nil {
		t.Fatal(err)
	}
	if l.Port() != fp || !strings.HasSuffix(b.Origin(), ":"+strconv.Itoa(fp)) {
		t.Errorf("after move: port %d, origin %s", l.Port(), b.Origin())
	}
	time.Sleep(50 * time.Millisecond)
	if c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(first)); err == nil {
		c.Close()
		t.Error("old port still open")
	}
}
