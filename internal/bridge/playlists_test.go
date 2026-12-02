package bridge

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/imush/minstrel-launchpad/internal/auth"
	"github.com/imush/minstrel-launchpad/internal/settings"
)

// playlistServer is a Subsonic server with playlists and stars that change.
type playlistServer struct {
	mu        sync.Mutex
	next      int
	playlists map[string]*fakePlaylist
	order     []string
	starred   []string
	calls     []string
}

type fakePlaylist struct {
	name, owner string
	readonly    bool
	songs       []string
}

func newPlaylistServer(t *testing.T) (*playlistServer, *httptest.Server) {
	t.Helper()
	ps := &playlistServer{playlists: map[string]*fakePlaylist{}}
	ps.add("Mine", "admin", false, "s1", "s2", "s1")
	ps.add("Theirs", "bob", false, "s2")
	ps.add("Smart", "admin", true, "s1")
	srv := httptest.NewServer(ps)
	t.Cleanup(srv.Close)
	return ps, srv
}

func (ps *playlistServer) add(name, owner string, readonly bool, songs ...string) string {
	ps.next++
	id := "p" + strconv.Itoa(ps.next)
	ps.playlists[id] = &fakePlaylist{name: name, owner: owner, readonly: readonly, songs: songs}
	ps.order = append(ps.order, id)
	return id
}

func fakeSong(id string) map[string]any {
	return map[string]any{"id": id, "title": "Song " + id, "albumId": "al1", "contentType": "audio/flac", "duration": 60}
}

func (ps *playlistServer) view(id string, entries bool) map[string]any {
	p := ps.playlists[id]
	v := map[string]any{"id": id, "name": p.name, "owner": p.owner, "songCount": len(p.songs), "readonly": p.readonly}
	if entries {
		var e []any
		for _, s := range p.songs {
			e = append(e, fakeSong(s))
		}
		v["entry"] = e
	}
	return v
}

func (ps *playlistServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	q := r.URL.Query()
	method := strings.TrimPrefix(r.URL.Path, "/rest/")
	ps.calls = append(ps.calls, method)
	reply := func(payload map[string]any) {
		resp := map[string]any{"status": "ok", "version": "1.16.1"}
		for k, v := range payload {
			resp[k] = v
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"subsonic-response": resp})
	}
	fail := func(code int, msg string) {
		reply(map[string]any{"status": "failed", "error": map[string]any{"code": code, "message": msg}})
	}
	switch method {
	case "getPlaylists":
		var list []any
		for _, id := range ps.order {
			list = append(list, ps.view(id, false))
		}
		reply(map[string]any{"playlists": map[string]any{"playlist": list}})
	case "getPlaylist", "updatePlaylist", "deletePlaylist":
		id := q.Get("id")
		if method == "updatePlaylist" {
			id = q.Get("playlistId")
		}
		p, ok := ps.playlists[id]
		if !ok {
			fail(70, "not found")
			return
		}
		switch method {
		case "getPlaylist":
			reply(map[string]any{"playlist": ps.view(id, true)})
			return
		case "deletePlaylist":
			delete(ps.playlists, id)
			ps.order = slices.DeleteFunc(ps.order, func(x string) bool { return x == id })
			reply(nil)
			return
		}
		if p.owner != "admin" || p.readonly {
			fail(50, "not allowed")
			return
		}
		if n := q.Get("name"); n != "" {
			p.name = n
		}
		var remove []int
		for _, s := range q["songIndexToRemove"] {
			i, _ := strconv.Atoi(s)
			remove = append(remove, i)
		}
		slices.Sort(remove)
		for _, i := range slices.Backward(remove) {
			p.songs = slices.Delete(p.songs, i, i+1)
		}
		p.songs = append(p.songs, q["songIdToAdd"]...)
		reply(nil)
	case "createPlaylist":
		id := ps.add(q.Get("name"), "admin", false)
		reply(map[string]any{"playlist": ps.view(id, true)})
	case "star":
		for _, s := range q["id"] {
			if !slices.Contains(ps.starred, s) {
				ps.starred = append(ps.starred, s)
			}
		}
		reply(nil)
	case "unstar":
		ps.starred = slices.DeleteFunc(ps.starred, func(x string) bool { return slices.Contains(q["id"], x) })
		reply(nil)
	case "getStarred2":
		var songs []any
		for _, s := range ps.starred {
			songs = append(songs, fakeSong(s))
		}
		reply(map[string]any{"starred2": map[string]any{"song": songs,
			"album": []any{map[string]any{"id": "al1", "name": "Concertos", "songCount": 2}}}})
	case "getSong":
		reply(map[string]any{"song": fakeSong(q.Get("id"))})
	default:
		fail(0, "unknown "+method)
	}
}

func (ps *playlistServer) songs(id string) []string {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if p := ps.playlists[id]; p != nil {
		return slices.Clone(p.songs)
	}
	return nil
}

// soap sends one ContentDirectory action as a relayed device.
func (f *fixture) soap(t *testing.T, account, dev, action string, args ...[2]string) string {
	t.Helper()
	var b strings.Builder
	for _, a := range args {
		fmt.Fprintf(&b, "<%s>%s</%s>", a[0], esc(a[1]), a[0])
	}
	body := `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>` +
		`<u:` + action + ` xmlns:u="` + cdsType + `">` + b.String() + `</u:` + action + `></s:Body></s:Envelope>`
	req, _ := http.NewRequest("POST", f.srv.URL+"/d/"+account+"/ctl/cds", strings.NewReader(body))
	req.Header.Set("SOAPACTION", `"`+cdsType+`#`+action+`"`)
	for k, v := range f.relayed(dev) {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return string(out)
}

var (
	reEntryID = regexp.MustCompile(`item id=&#34;(entry/[^&]+)&#34;`)
	reNewID   = regexp.MustCompile(`<NewID>([^<]+)</NewID>`)
)

func entryIDsIn(out string) []string {
	var ids []string
	for _, m := range reEntryID.FindAllStringSubmatch(out, -1) {
		ids = append(ids, m[1])
	}
	return ids
}

func playlistFixture(t *testing.T) (*fixture, *playlistServer) {
	ps, srv := newPlaylistServer(t)
	f := newFixtureOn(t, srv.URL, settings.SubsonicAccount{ID: "a1"}, settings.SubsonicAccount{ID: "ro", ReadOnly: true})
	f.devices["writer"] = auth.Device{ID: "writer", Subsonic: map[string]auth.SubsonicGrant{"a1": {Write: true}, "ro": {Write: true}}}
	f.devices["reader"] = auth.Device{ID: "reader", Subsonic: map[string]auth.SubsonicGrant{"a1": {}}}
	return f, ps
}

func TestWriteNeedsGrant(t *testing.T) {
	f, ps := playlistFixture(t)
	scpd := func(account, dev string) string {
		resp := f.get(t, "/d/"+account+"/cds.xml", f.relayed(dev))
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if !strings.Contains(scpd("a1", "writer"), "<name>CreateReference</name>") {
		t.Error("writer is not offered CreateReference")
	}
	if strings.Contains(scpd("a1", "reader"), "CreateReference") || strings.Contains(scpd("ro", "writer"), "CreateReference") {
		t.Error("write actions offered without the grant, or on a read-only account")
	}
	top := f.browse(t, "a1", "0", "BrowseDirectChildren", "reader")
	if strings.Contains(top, "restricted=&#34;0&#34;") || strings.Contains(top, "createClass") {
		t.Errorf("reader sees writable folders: %s", top)
	}
	for _, dev := range []string{"reader", "nobody"} {
		out := f.soap(t, "a1", dev, "CreateReference", [2]string{"ContainerID", "playlist/p1"}, [2]string{"ObjectID", "track/s9"})
		if !strings.Contains(out, "<errorCode>401</errorCode>") {
			t.Errorf("%s: write not refused: %s", dev, out)
		}
	}
	out := f.soap(t, "ro", "writer", "DestroyObject", [2]string{"ObjectID", "playlist/p1"})
	if !strings.Contains(out, "<errorCode>401</errorCode>") {
		t.Errorf("read-only account: write not refused: %s", out)
	}
	if got := ps.songs("p1"); !slices.Equal(got, []string{"s1", "s2", "s1"}) {
		t.Errorf("playlist changed: %v", got)
	}
}

func TestPlaylistWrites(t *testing.T) {
	f, ps := playlistFixture(t)

	top := f.browse(t, "a1", "0", "BrowseDirectChildren", "writer")
	if !strings.Contains(top, `id=&#34;playlists&#34; parentID=&#34;0&#34; restricted=&#34;0&#34;`) ||
		!strings.Contains(top, "createClass") {
		t.Errorf("Playlists not writable for the writer: %s", top)
	}
	lists := f.browse(t, "a1", "playlists", "BrowseDirectChildren", "writer")
	for id, want := range map[string]string{"starred": "0", "playlist/p1": "0", "playlist/p2": "1", "playlist/p3": "1"} {
		if !strings.Contains(lists, `id=&#34;`+id+`&#34; parentID=&#34;playlists&#34; restricted=&#34;`+want+`&#34;`) {
			t.Errorf("%s should be restricted=%s: %s", id, want, lists)
		}
	}

	// Entries have their own ids, distinct for a song listed twice, and refer to the track.
	out := f.browse(t, "a1", "playlist/p1", "BrowseDirectChildren", "writer")
	ids := entryIDsIn(out)
	if len(ids) != 3 || ids[0] == ids[2] || !strings.Contains(out, `refID=&#34;track/s1&#34;`) {
		t.Fatalf("entries: %v in %s", ids, out)
	}

	// Reorder the way apps do it: append, then remove the originals.
	// s1 s2 s1 -> s2 s1 s1
	add := func(track string) string {
		out := f.soap(t, "a1", "writer", "CreateReference", [2]string{"ContainerID", "playlist/p1"}, [2]string{"ObjectID", track})
		m := reNewID.FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("CreateReference: %s", out)
		}
		return m[1]
	}
	n1 := add(ids[0]) // by entry id
	n2 := add("track/s1")
	if slices.Contains(ids, n1) || n1 == n2 {
		t.Fatalf("new ids not new: %v %s %s", ids, n1, n2)
	}
	for _, id := range []string{ids[2], ids[0]} {
		meta := f.browse(t, "a1", id, "BrowseMetadata", "writer")
		if !strings.Contains(meta, `refID=&#34;track/s1&#34;`) {
			t.Fatalf("metadata of %s before removal: %s", id, meta)
		}
		if out := f.soap(t, "a1", "writer", "DestroyObject", [2]string{"ObjectID", id}); strings.Contains(out, "errorCode") {
			t.Fatalf("DestroyObject %s: %s", id, out)
		}
	}
	if got := ps.songs("p1"); !slices.Equal(got, []string{"s2", "s1", "s1"}) {
		t.Errorf("after reorder: %v", got)
	}
	if got := entryIDsIn(f.browse(t, "a1", "playlist/p1", "BrowseDirectChildren", "writer")); !slices.Equal(got, []string{ids[1], n1, n2}) {
		t.Errorf("ids after reorder: %v, want %v", got, []string{ids[1], n1, n2})
	}

	// Someone else changes the playlist: the ids that are left stay.
	ps.mu.Lock()
	ps.playlists["p1"].songs = []string{"s3", "s2", "s1", "s1"}
	ps.mu.Unlock()
	got := entryIDsIn(f.browse(t, "a1", "playlist/p1", "BrowseDirectChildren", "writer"))
	if len(got) != 4 || !slices.Equal(got[1:], []string{ids[1], n1, n2}) {
		t.Errorf("ids after an outside change: %v", got)
	}

	// Others' and smart playlists can't be changed.
	for _, c := range [][2]string{{"CreateReference", "playlist/p2"}, {"CreateReference", "playlist/p3"}} {
		out := f.soap(t, "a1", "writer", c[0], [2]string{"ContainerID", c[1]}, [2]string{"ObjectID", "track/s1"})
		if !strings.Contains(out, "<errorCode>713</errorCode>") {
			t.Errorf("%s into %s: %s", c[0], c[1], out)
		}
	}

	// Create, rename, delete.
	elements := `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/">` +
		`<container id="" parentID="playlists" restricted="0"><dc:title>Road &amp; trip</dc:title><upnp:class>object.container.playlistContainer</upnp:class></container></DIDL-Lite>`
	out = f.soap(t, "a1", "writer", "CreateObject", [2]string{"ContainerID", "playlists"}, [2]string{"Elements", elements})
	m := regexp.MustCompile(`<ObjectID>playlist/(p\d+)</ObjectID>`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("CreateObject: %s", out)
	}
	id := m[1]
	if ps.playlists[id].name != "Road & trip" {
		t.Errorf("created as %q", ps.playlists[id].name)
	}
	out = f.soap(t, "a1", "writer", "UpdateObject", [2]string{"ObjectID", "playlist/" + id},
		[2]string{"CurrentTagValue", "<dc:title>Wrong</dc:title>"}, [2]string{"NewTagValue", "<dc:title>New</dc:title>"})
	if !strings.Contains(out, "<errorCode>702</errorCode>") {
		t.Errorf("rename from a stale name: %s", out)
	}
	out = f.soap(t, "a1", "writer", "UpdateObject", [2]string{"ObjectID", "playlist/" + id},
		[2]string{"CurrentTagValue", "<dc:title>Road &amp; trip</dc:title>"}, [2]string{"NewTagValue", `<dc:title>Trip\, long</dc:title>`})
	if strings.Contains(out, "errorCode") || ps.playlists[id].name != "Trip, long" {
		t.Errorf("rename: %s, name %q", out, ps.playlists[id].name)
	}
	if out := f.soap(t, "a1", "writer", "DestroyObject", [2]string{"ObjectID", "playlist/" + id}); strings.Contains(out, "errorCode") {
		t.Errorf("delete: %s", out)
	}
	if _, ok := ps.playlists[id]; ok {
		t.Error("playlist not deleted")
	}
	if out := f.soap(t, "a1", "writer", "DestroyObject", [2]string{"ObjectID", "playlist/p2"}); !strings.Contains(out, "<errorCode>711</errorCode>") {
		t.Errorf("deleting someone else's: %s", out)
	}
}

func TestFavorites(t *testing.T) {
	f, ps := playlistFixture(t)
	out := f.soap(t, "a1", "writer", "CreateReference", [2]string{"ContainerID", "starred"}, [2]string{"ObjectID", "track/s2"})
	if !strings.Contains(out, "<NewID>starred/s2</NewID>") || !slices.Equal(ps.starred, []string{"s2"}) {
		t.Fatalf("star: %s %v", out, ps.starred)
	}
	songs := f.browse(t, "a1", "starred", "BrowseDirectChildren", "writer")
	if !strings.Contains(songs, `item id=&#34;starred/s2&#34; parentID=&#34;starred&#34; restricted=&#34;0&#34; refID=&#34;track/s2&#34;`) {
		t.Errorf("favorites: %s", songs)
	}
	if fav := f.browse(t, "a1", "favorites/albums", "BrowseDirectChildren", "reader"); !strings.Contains(fav, "Concertos") {
		t.Errorf("favorite albums: %s", fav)
	}
	if out := f.soap(t, "a1", "writer", "DestroyObject", [2]string{"ObjectID", "starred/s2"}); strings.Contains(out, "errorCode") || len(ps.starred) != 0 {
		t.Errorf("unstar: %s %v", out, ps.starred)
	}
}

func TestTitleTag(t *testing.T) {
	cases := map[string]string{
		"<dc:title>A</dc:title>":          "A",
		`<dc:title>A\, B \\ C</dc:title>`: `A, B \ C`,
		"<dc:title>&lt;x&gt;</dc:title>":  "<x>",
	}
	for in, want := range cases {
		if got, err := titleTag(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, bad := range []string{"<dc:title>A</dc:title>,<upnp:genre>x</upnp:genre>", "<upnp:genre>x</upnp:genre>", "plain"} {
		if _, err := titleTag(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
