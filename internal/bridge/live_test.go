package bridge

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/imush/minstrel-launchpad/internal/auth"
	"github.com/imush/minstrel-launchpad/internal/settings"
)

// TestLive runs the playlist and favorites writes against a real server
// named by BRIDGE_LIVE_SETTINGS (a launchpad settings file); it uses the
// first account.
func TestLive(t *testing.T) {
	path := os.Getenv("BRIDGE_LIVE_SETTINGS")
	if path == "" {
		t.Skip("BRIDGE_LIVE_SETTINGS not set")
	}
	var set struct{ Subsonic []settings.SubsonicServer }
	raw, _ := os.ReadFile(path)
	if err := json.Unmarshal(raw, &set); err != nil {
		t.Fatal(err)
	}
	srv := set.Subsonic[0]
	acc := srv.Accounts[0]
	acc.ReadOnly = false
	srv.Accounts = []settings.SubsonicAccount{acc}
	f := newFixtureOn(t, srv.URL)
	f.b.Set([]settings.SubsonicServer{srv})
	f.devices["w"] = auth.Device{ID: "w", Subsonic: map[string]auth.SubsonicGrant{acc.ID: {Write: true}}}
	a := acc.ID
	logf := func(what, out string) {
		if strings.Contains(out, "errorCode") {
			t.Fatalf("%s: %s", what, out)
		}
		t.Logf("%s ok", what)
	}
	// Two tracks from the first album.
	albums := f.browse(t, a, "albums/name", "BrowseDirectChildren", "w")
	al := regexp.MustCompile(`container id=&#34;(album/[^&]+)&#34;`).FindStringSubmatch(albums)
	tracks := regexp.MustCompile(`item id=&#34;(track/[^&]+)&#34;`).FindAllStringSubmatch(f.browse(t, a, al[1], "BrowseDirectChildren", "w"), -1)
	if len(tracks) < 2 {
		t.Fatal("need two tracks")
	}
	t1, t2 := tracks[0][1], tracks[1][1]
	el := `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/"><container id="" parentID="playlists" restricted="0"><dc:title>bridge live test</dc:title><upnp:class>object.container.playlistContainer</upnp:class></container></DIDL-Lite>`
	out := f.soap(t, a, "w", "CreateObject", [2]string{"ContainerID", "playlists"}, [2]string{"Elements", el})
	logf("create", out)
	pl := regexp.MustCompile(`<ObjectID>([^<]+)</ObjectID>`).FindStringSubmatch(out)[1]
	defer func() { logf("delete", f.soap(t, a, "w", "DestroyObject", [2]string{"ObjectID", pl})) }()
	for _, tr := range []string{t1, t2, t1} {
		logf("add "+tr, f.soap(t, a, "w", "CreateReference", [2]string{"ContainerID", pl}, [2]string{"ObjectID", tr}))
	}
	ids := entryIDsIn(f.browse(t, a, pl, "BrowseDirectChildren", "w"))
	if len(ids) != 3 {
		t.Fatalf("entries %v", ids)
	}
	logf("remove first", f.soap(t, a, "w", "DestroyObject", [2]string{"ObjectID", ids[0]}))
	got := f.browse(t, a, pl, "BrowseDirectChildren", "w")
	if left := entryIDsIn(got); len(left) != 2 || left[0] != ids[1] || left[1] != ids[2] || !strings.Contains(got, "refID=&#34;"+t2) {
		t.Fatalf("after removal %v: %s", left, got)
	}
	logf("rename", f.soap(t, a, "w", "UpdateObject", [2]string{"ObjectID", pl},
		[2]string{"CurrentTagValue", "<dc:title>bridge live test</dc:title>"}, [2]string{"NewTagValue", "<dc:title>bridge live test 2</dc:title>"}))
	if meta := f.browse(t, a, pl, "BrowseMetadata", "w"); !strings.Contains(meta, "bridge live test 2") || !strings.Contains(meta, "restricted=&#34;0&#34;") {
		t.Fatalf("metadata: %s", meta)
	}
	// Favorites: star and unstar t2 (left as it was if it was starred).
	before := f.browse(t, a, "starred", "BrowseDirectChildren", "w")
	was := strings.Contains(before, "starred/"+strings.TrimPrefix(t2, "track/"))
	logf("star", f.soap(t, a, "w", "CreateReference", [2]string{"ContainerID", "starred"}, [2]string{"ObjectID", t2}))
	if s := f.browse(t, a, "starred", "BrowseDirectChildren", "w"); !strings.Contains(s, "starred/"+strings.TrimPrefix(t2, "track/")) {
		t.Fatalf("not starred: %s", s)
	}
	if !was {
		logf("unstar", f.soap(t, a, "w", "DestroyObject", [2]string{"ObjectID", "starred/" + strings.TrimPrefix(t2, "track/")}))
	}
	t.Logf("playlists: %s", regexp.MustCompile(`&lt;dc:title&gt;[^&]*`).FindAllString(f.browse(t, a, "playlists", "BrowseDirectChildren", "w"), -1))
}
