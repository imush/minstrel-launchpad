package bridge

import (
	"encoding/xml"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/imush/minstrel-launchpad/internal/subsonic"
)

// UPnP classes the bridge uses.
const (
	classTrack     = "object.item.audioItem.musicTrack"
	classFolder    = "object.container.storageFolder"
	classAlbum     = "object.container.album.musicAlbum"
	classArtist    = "object.container.person.musicArtist"
	classGenre     = "object.container.genre.musicGenre"
	classPlaylist  = "object.container.playlistContainer"
	didlHeader     = `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/">`
	didlFooter     = `</DIDL-Lite>`
	defaultArtSize = 0 // the server's original
)

// didl builds a DIDL-Lite document.
type didl struct {
	b strings.Builder
	n int
}

func newDIDL() *didl {
	d := &didl{}
	d.b.WriteString(didlHeader)
	return d
}

func (d *didl) String() string { return d.b.String() + didlFooter }

func esc(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (d *didl) el(name, value string) {
	if value == "" {
		return
	}
	fmt.Fprintf(&d.b, "<%s>%s</%s>", name, esc(value), name)
}

// container is the common shape of every container the bridge lists.
type container struct {
	id, parent, title, class string
	childCount               int // -1 when not known
	artist, genre, date, art string
	writable                 bool   // restricted="0": the device may change it
	createClass              string // what can be made in it, when writable
}

func (d *didl) container(c container) {
	d.n++
	fmt.Fprintf(&d.b, `<container id="%s" parentID="%s" restricted="%s" searchable="0"`, esc(c.id), esc(c.parent), restricted(c.writable))
	if c.childCount >= 0 {
		fmt.Fprintf(&d.b, ` childCount="%d"`, c.childCount)
	}
	d.b.WriteString(">")
	d.el("dc:title", c.title)
	d.el("upnp:class", c.class)
	if c.artist != "" {
		d.el("upnp:artist", c.artist)
		d.el("dc:creator", c.artist)
	}
	d.el("upnp:genre", c.genre)
	d.el("dc:date", c.date)
	d.el("upnp:albumArtURI", c.art)
	if c.writable && c.createClass != "" {
		fmt.Fprintf(&d.b, `<upnp:createClass includeDerived="0">%s</upnp:createClass>`, esc(c.createClass))
	}
	d.b.WriteString("</container>")
}

func restricted(writable bool) string {
	if writable {
		return "0"
	}
	return "1"
}

// links makes the URLs that go into DIDL: streams and art on the bridge,
// signed for the device that is browsing. It also says whether that device
// may change playlists, which DIDL shows as restricted="0".
type links struct {
	base  string // http://host:port of the bridge
	token string
	write bool
}

func (l links) art(id string, size int) string {
	if id == "" {
		return ""
	}
	u := l.base + "/m/" + l.token + "/a/" + url.PathEscape(id)
	if size > 0 {
		u += "?size=" + strconv.Itoa(size)
	}
	return u
}

func (l links) stream(id string) string {
	return l.base + "/m/" + l.token + "/s/" + url.PathEscape(id)
}

func year(y int) string {
	if y <= 0 {
		return ""
	}
	return fmt.Sprintf("%04d-01-01", y)
}

// duration formats seconds the way UPnP res@duration wants: H:MM:SS.
func duration(sec int) string {
	return fmt.Sprintf("%d:%02d:%02d.000", sec/3600, sec/60%60, sec%60)
}

func (d *didl) album(a subsonic.Album, parent string, l links) {
	d.container(container{
		id: "album/" + a.ID, parent: parent, title: a.Name, class: classAlbum,
		childCount: a.SongCount, artist: a.Artist, genre: a.Genre, date: year(a.Year),
		art: l.art(a.CoverArt, defaultArtSize),
	})
}

func (d *didl) track(s subsonic.Song, parent string, l links) {
	d.trackAs("track/"+s.ID, "", false, s, parent, l)
}

// entry lists a song as an entry of a playlist (or Favorites): its own id,
// referring to the track, and removable when the playlist is writable.
func (d *didl) entry(id string, s subsonic.Song, parent string, writable bool, l links) {
	d.trackAs(id, "track/"+s.ID, writable, s, parent, l)
}

func (d *didl) trackAs(id, ref string, writable bool, s subsonic.Song, parent string, l links) {
	d.n++
	fmt.Fprintf(&d.b, `<item id="%s" parentID="%s" restricted="%s"`, esc(id), esc(parent), restricted(writable))
	if ref != "" {
		fmt.Fprintf(&d.b, ` refID="%s"`, esc(ref))
	}
	d.b.WriteString(">")
	d.el("dc:title", s.Title)
	d.el("upnp:class", classTrack)
	if s.Artist != "" {
		d.el("dc:creator", s.Artist)
	}
	if len(s.Artists) > 0 {
		for _, a := range s.Artists {
			d.el("upnp:artist", a.Name)
		}
	} else {
		d.el("upnp:artist", s.Artist)
	}
	for _, c := range s.Composers() {
		fmt.Fprintf(&d.b, `<upnp:artist role="Composer">%s</upnp:artist>`, esc(c))
	}
	for _, c := range s.Contributors {
		if c.Role == "conductor" && c.Artist.Name != "" {
			fmt.Fprintf(&d.b, `<upnp:artist role="Conductor">%s</upnp:artist>`, esc(c.Artist.Name))
		}
	}
	if aa := albumArtist(s); aa != "" {
		fmt.Fprintf(&d.b, `<upnp:artist role="AlbumArtist">%s</upnp:artist>`, esc(aa))
	}
	d.el("upnp:album", s.Album)
	d.el("upnp:genre", s.Genre)
	if s.Track > 0 {
		d.el("upnp:originalTrackNumber", strconv.Itoa(s.Track))
	}
	if s.DiscNumber > 0 {
		d.el("upnp:originalDiscNumber", strconv.Itoa(s.DiscNumber))
	}
	d.el("dc:date", year(s.Year))
	d.el("upnp:albumArtURI", l.art(s.CoverArt, defaultArtSize))

	ct := s.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	fmt.Fprintf(&d.b, `<res protocolInfo="http-get:*:%s:*"`, esc(ct))
	if s.Duration > 0 {
		fmt.Fprintf(&d.b, ` duration="%s"`, duration(s.Duration))
	}
	if s.Size > 0 {
		fmt.Fprintf(&d.b, ` size="%d"`, s.Size)
	}
	if s.BitRate > 0 {
		// res@bitrate is in bytes per second; Subsonic gives kbit/s.
		fmt.Fprintf(&d.b, ` bitrate="%d"`, s.BitRate*1000/8)
	}
	if s.SamplingRate > 0 {
		fmt.Fprintf(&d.b, ` sampleFrequency="%d"`, s.SamplingRate)
	}
	if s.BitDepth > 0 {
		fmt.Fprintf(&d.b, ` bitsPerSample="%d"`, s.BitDepth)
	}
	if s.ChannelCount > 0 {
		fmt.Fprintf(&d.b, ` nrAudioChannels="%d"`, s.ChannelCount)
	}
	fmt.Fprintf(&d.b, `>%s</res>`, esc(l.stream(s.ID)))
	d.b.WriteString("</item>")
}
