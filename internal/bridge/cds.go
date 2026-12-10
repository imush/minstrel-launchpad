package bridge

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/imush/minstrel-launchpad/internal/subsonic"
)

// UPnP error codes the ContentDirectory returns.
const (
	errInvalidAction = 401
	errInvalidArgs   = 402
	errActionFailed  = 501
	errNoSuchObject  = 701
	errBadCriteria   = 708
	errCannotProcess = 720
)

type upnpError struct {
	code int
	msg  string
}

func (e *upnpError) Error() string { return e.msg }

func noSuchObject(id string) error {
	return &upnpError{errNoSuchObject, "no such object: " + id}
}

// page is the window of a list a Browse or Search asks for.
type page struct{ start, count int }

func (p page) window(total int) (int, int) {
	start := min(max(p.start, 0), total)
	end := total
	if p.count > 0 {
		end = min(start+p.count, total)
	}
	return start, end
}

// browseResult is what Browse and Search answer.
type browseResult struct {
	didl     *didl
	total    int
	returned int
}

func result(d *didl, total int) browseResult {
	return browseResult{didl: d, total: total, returned: d.n}
}

// The tree:
//
//	0
//	├── artists      → artist/<id> → album/<id> → track/<id>
//	├── albums       → albums/<kind> → album/<id>
//	├── composers    → composer/<name> → calbum/<name>/<album id> → that composer's tracks
//	├── genres       → genre/<name> → album/<id>
//	├── favorites    → starred (songs), favorites/albums, favorites/artists
//	└── playlists    → starred, playlist/<id> → entry/<playlist id>/<entry id>
//
// starred is Favorites as a playlist; its entries are starred/<song id>.
// See playlists.go for the ids of entries and what can be changed.
type topFolder struct{ id, title string }

var topFolders = []topFolder{
	{"artists", "Artists"},
	{"albums", "Albums"},
	{"composers", "Composers"},
	{"genres", "Genres"},
	{"favorites", "Favorites"},
	{"playlists", "Playlists"},
}

// topContainer is a top folder as listed; Playlists says whether new
// playlists can be made in it.
func topContainer(f topFolder, l links) container {
	c := container{id: f.id, parent: "0", title: f.title, class: classFolder, childCount: -1}
	if f.id == "playlists" && l.write {
		c.writable, c.createClass = true, classPlaylist
	}
	return c
}

// starredContainer is Favorites as a playlist, under parent.
func starredContainer(parent, title string, l links) container {
	return container{id: starredID, parent: parent, title: title, class: classPlaylist, childCount: -1, writable: l.write}
}

// playlistContainer lists a playlist; writable when the device may write
// and the playlist is the account's own.
func (a *account) playlistContainer(pl subsonic.Playlist, l links) container {
	return container{
		id: "playlist/" + pl.ID, parent: "playlists", title: pl.Name, class: classPlaylist,
		childCount: pl.SongCount, art: l.art(pl.CoverArt, defaultArtSize),
		writable: l.write && a.ownPlaylist(pl),
	}
}

type albumKind struct{ id, title, list string }

var albumKinds = []albumKind{
	{"name", "By title", subsonic.ListByName},
	{"artist", "By artist", subsonic.ListByArtist},
	{"newest", "Recently added", subsonic.ListNewest},
	{"recent", "Recently played", subsonic.ListRecent},
	{"frequent", "Most played", subsonic.ListFrequent},
	{"random", "Random", subsonic.ListRandom},
	{"starred", "Starred", subsonic.ListStarred},
}

// How many albums the open-ended lists (newest, random, ...) show.
const shortList = 200

func (a *account) browseChildren(ctx context.Context, id string, p page, l links) (browseResult, error) {
	d := newDIDL()
	kind, rest, _ := strings.Cut(id, "/")
	switch {
	case id == "0":
		start, end := p.window(len(topFolders))
		for _, f := range topFolders[start:end] {
			d.container(topContainer(f, l))
		}
		return result(d, len(topFolders)), nil

	case id == "artists":
		list, err := a.cache.artists.get(ctx)
		if err != nil {
			return browseResult{}, err
		}
		start, end := p.window(len(list))
		for _, ar := range list[start:end] {
			d.container(container{
				id: "artist/" + ar.ID, parent: id, title: ar.Name, class: classArtist,
				childCount: ar.AlbumCount, art: l.art(ar.CoverArt, defaultArtSize),
			})
		}
		return result(d, len(list)), nil

	case kind == "artist":
		ar, err := a.client.Artist(ctx, rest)
		if err != nil {
			return browseResult{}, notFoundAs(err, id)
		}
		if len(ar.Album) == 0 {
			// Found by search, but credited on no album of their own: a
			// composer, usually. Their albums are in the Composers view.
			if albums, ok := a.composerAlbums(ctx, ar.Name); ok {
				start, end := p.window(len(albums))
				for _, al := range albums[start:end] {
					d.container(container{
						id: "calbum/" + url.PathEscape(ar.Name) + "/" + al.ID, parent: id, title: al.Name,
						class: classAlbum, childCount: -1, artist: al.Artist, date: year(al.Year),
						art: l.art(al.CoverArt, defaultArtSize),
					})
				}
				return result(d, len(albums)), nil
			}
		}
		start, end := p.window(len(ar.Album))
		for _, al := range ar.Album[start:end] {
			d.album(al, id, l)
		}
		return result(d, len(ar.Album)), nil

	case kind == "album":
		al, err := a.client.Album(ctx, rest)
		if err != nil {
			return browseResult{}, notFoundAs(err, id)
		}
		songs := sortedTracks(al.Song)
		start, end := p.window(len(songs))
		for _, s := range songs[start:end] {
			d.track(s, id, l)
		}
		return result(d, len(songs)), nil

	case id == "albums":
		start, end := p.window(len(albumKinds))
		for _, k := range albumKinds[start:end] {
			d.container(container{id: "albums/" + k.id, parent: id, title: k.title, class: classFolder, childCount: -1})
		}
		return result(d, len(albumKinds)), nil

	case kind == "albums":
		i := slices.IndexFunc(albumKinds, func(k albumKind) bool { return k.id == rest })
		if i < 0 {
			return browseResult{}, noSuchObject(id)
		}
		var list []subsonic.Album
		var err error
		if albumKinds[i].list == subsonic.ListByName {
			list, err = a.cache.albums.get(ctx)
		} else {
			list, err = a.allAlbums(ctx, albumKinds[i].list)
		}
		if err != nil {
			return browseResult{}, err
		}
		start, end := p.window(len(list))
		for _, al := range list[start:end] {
			d.album(al, id, l)
		}
		return result(d, len(list)), nil

	case id == "composers":
		idx, err := a.cache.composers.get(ctx)
		if err != nil {
			return browseResult{}, err
		}
		start, end := p.window(len(idx.names))
		for _, name := range idx.names[start:end] {
			albums := idx.albums[name]
			art := ""
			if len(albums) > 0 {
				art = l.art(albums[0].CoverArt, defaultArtSize)
			}
			d.container(container{
				id: "composer/" + url.PathEscape(name), parent: id, title: name,
				class: classArtist, childCount: len(albums), art: art,
			})
		}
		return result(d, len(idx.names)), nil

	case kind == "composer":
		name, err := url.PathUnescape(rest)
		if err != nil {
			return browseResult{}, noSuchObject(id)
		}
		idx, err := a.cache.composers.get(ctx)
		if err != nil {
			return browseResult{}, err
		}
		albums, ok := idx.albums[name]
		if !ok {
			return browseResult{}, noSuchObject(id)
		}
		start, end := p.window(len(albums))
		for _, al := range albums[start:end] {
			d.container(container{
				id: "calbum/" + url.PathEscape(name) + "/" + al.ID, parent: id, title: al.Name,
				class: classAlbum, childCount: -1, artist: al.Artist, date: year(al.Year),
				art: l.art(al.CoverArt, defaultArtSize),
			})
		}
		return result(d, len(albums)), nil

	case kind == "calbum":
		esc, albumID, ok := strings.Cut(rest, "/")
		name, err := url.PathUnescape(esc)
		if !ok || err != nil {
			return browseResult{}, noSuchObject(id)
		}
		al, err := a.client.Album(ctx, albumID)
		if err != nil {
			return browseResult{}, notFoundAs(err, id)
		}
		var songs []subsonic.Song
		for _, s := range sortedTracks(al.Song) {
			if slices.Contains(s.Composers(), name) {
				songs = append(songs, s)
			}
		}
		start, end := p.window(len(songs))
		for _, s := range songs[start:end] {
			d.track(s, id, l)
		}
		return result(d, len(songs)), nil

	case id == "genres":
		list, err := a.cache.genres.get(ctx)
		if err != nil {
			return browseResult{}, err
		}
		start, end := p.window(len(list))
		for _, g := range list[start:end] {
			d.container(container{
				id: "genre/" + url.PathEscape(g.Value), parent: id, title: g.Value,
				class: classGenre, childCount: g.AlbumCount,
			})
		}
		return result(d, len(list)), nil

	case kind == "genre":
		name, err := url.PathUnescape(rest)
		if err != nil {
			return browseResult{}, noSuchObject(id)
		}
		var all []subsonic.Album
		for off := 0; ; off += pageSize {
			list, err := a.client.AlbumsByGenre(ctx, name, off, pageSize)
			if err != nil {
				return browseResult{}, err
			}
			all = append(all, list...)
			if len(list) < pageSize {
				break
			}
		}
		start, end := p.window(len(all))
		for _, al := range all[start:end] {
			d.album(al, id, l)
		}
		return result(d, len(all)), nil

	case id == "playlists":
		list, err := a.client.Playlists(ctx)
		if err != nil {
			return browseResult{}, err
		}
		all := []container{starredContainer(id, "Favorites", l)}
		for _, pl := range list {
			all = append(all, a.playlistContainer(pl, l))
		}
		start, end := p.window(len(all))
		for _, c := range all[start:end] {
			d.container(c)
		}
		return result(d, len(all)), nil

	case kind == "playlist":
		pl, ids, err := a.readPlaylist(ctx, rest)
		if err != nil {
			return browseResult{}, notFoundAs(err, id)
		}
		writable := l.write && a.ownPlaylist(pl)
		start, end := p.window(len(pl.Entry))
		for i := start; i < end; i++ {
			d.entry(entryObjectID(rest, ids[i]), pl.Entry[i], id, writable, l)
		}
		return result(d, len(pl.Entry)), nil

	case id == starredID:
		st, err := a.client.Starred(ctx)
		if err != nil {
			return browseResult{}, err
		}
		start, end := p.window(len(st.Song))
		for _, s := range st.Song[start:end] {
			d.entry(starPrefix+s.ID, s, id, l.write, l)
		}
		return result(d, len(st.Song)), nil

	case id == favoritesID:
		all := []container{
			starredContainer(id, "Songs", l),
			{id: favAlbums, parent: id, title: "Albums", class: classFolder, childCount: -1},
			{id: favArtists, parent: id, title: "Artists", class: classFolder, childCount: -1},
		}
		start, end := p.window(len(all))
		for _, c := range all[start:end] {
			d.container(c)
		}
		return result(d, len(all)), nil

	case id == favAlbums:
		st, err := a.client.Starred(ctx)
		if err != nil {
			return browseResult{}, err
		}
		start, end := p.window(len(st.Album))
		for _, al := range st.Album[start:end] {
			d.album(al, id, l)
		}
		return result(d, len(st.Album)), nil

	case id == favArtists:
		st, err := a.client.Starred(ctx)
		if err != nil {
			return browseResult{}, err
		}
		start, end := p.window(len(st.Artist))
		for _, ar := range st.Artist[start:end] {
			d.container(container{
				id: "artist/" + ar.ID, parent: id, title: ar.Name, class: classArtist,
				childCount: ar.AlbumCount, art: l.art(ar.CoverArt, defaultArtSize),
			})
		}
		return result(d, len(st.Artist)), nil

	case kind == "track":
		return result(d, 0), nil
	}
	return browseResult{}, noSuchObject(id)
}

// composerAlbums lists the albums someone composed for, from the composer
// index.
func (a *account) composerAlbums(ctx context.Context, name string) ([]subsonic.Album, bool) {
	idx, err := a.cache.composers.get(ctx)
	if err != nil {
		return nil, false
	}
	albums, ok := idx.albums[name]
	return albums, ok && len(albums) > 0
}

// allAlbums reads one of the open-ended album lists, up to shortList.
func (a *account) allAlbums(ctx context.Context, kind string) ([]subsonic.Album, error) {
	return a.client.AlbumList(ctx, kind, 0, shortList, "")
}

// browseMetadata describes one object.
func (a *account) browseMetadata(ctx context.Context, id string, l links) (browseResult, error) {
	d := newDIDL()
	kind, rest, _ := strings.Cut(id, "/")
	folder := func(parent, title string) {
		d.container(container{id: id, parent: parent, title: title, class: classFolder, childCount: -1})
	}
	switch {
	case id == "0":
		d.container(container{id: "0", parent: "-1", title: a.name(), class: classFolder, childCount: len(topFolders)})
	case slices.ContainsFunc(topFolders, func(f topFolder) bool { return f.id == id }):
		i := slices.IndexFunc(topFolders, func(f topFolder) bool { return f.id == id })
		d.container(topContainer(topFolders[i], l))
	case id == favAlbums:
		folder(favoritesID, "Albums")
	case id == favArtists:
		folder(favoritesID, "Artists")
	case id == starredID:
		d.container(starredContainer("playlists", "Favorites", l))
	case strings.HasPrefix(id, starPrefix):
		s, err := a.client.Song(ctx, strings.TrimPrefix(id, starPrefix))
		if err != nil {
			return browseResult{}, notFoundAs(err, id)
		}
		d.entry(id, s, starredID, l.write, l)
	case kind == "entry":
		playlist, entry, ok := parseEntry(id)
		if !ok {
			return browseResult{}, noSuchObject(id)
		}
		pl, i, err := a.findEntry(ctx, playlist, entry)
		if err != nil {
			return browseResult{}, err
		}
		d.entry(id, pl.Entry[i], "playlist/"+playlist, l.write && a.ownPlaylist(pl), l)
	case kind == "albums":
		i := slices.IndexFunc(albumKinds, func(k albumKind) bool { return k.id == rest })
		if i < 0 {
			return browseResult{}, noSuchObject(id)
		}
		folder("albums", albumKinds[i].title)
	case kind == "artist":
		ar, err := a.client.Artist(ctx, rest)
		if err != nil {
			return browseResult{}, notFoundAs(err, id)
		}
		d.container(container{id: id, parent: "artists", title: ar.Name, class: classArtist,
			childCount: len(ar.Album), art: l.art(ar.CoverArt, defaultArtSize)})
	case kind == "album":
		al, err := a.client.Album(ctx, rest)
		if err != nil {
			return browseResult{}, notFoundAs(err, id)
		}
		parent := "albums/name"
		if al.ArtistID != "" {
			parent = "artist/" + al.ArtistID
		}
		d.album(al, parent, l)
	case kind == "composer":
		name, err := url.PathUnescape(rest)
		if err != nil {
			return browseResult{}, noSuchObject(id)
		}
		d.container(container{id: id, parent: "composers", title: name, class: classArtist, childCount: -1})
	case kind == "calbum":
		esc, albumID, ok := strings.Cut(rest, "/")
		if !ok {
			return browseResult{}, noSuchObject(id)
		}
		al, err := a.client.Album(ctx, albumID)
		if err != nil {
			return browseResult{}, notFoundAs(err, id)
		}
		d.container(container{id: id, parent: "composer/" + esc, title: al.Name, class: classAlbum,
			childCount: -1, artist: al.Artist, date: year(al.Year), art: l.art(al.CoverArt, defaultArtSize)})
	case kind == "genre":
		name, err := url.PathUnescape(rest)
		if err != nil {
			return browseResult{}, noSuchObject(id)
		}
		d.container(container{id: id, parent: "genres", title: name, class: classGenre, childCount: -1})
	case kind == "playlist":
		pl, err := a.client.Playlist(ctx, rest)
		if err != nil {
			return browseResult{}, notFoundAs(err, id)
		}
		d.container(a.playlistContainer(pl, l))
	case kind == "track":
		s, err := a.client.Song(ctx, rest)
		if err != nil {
			return browseResult{}, notFoundAs(err, id)
		}
		parent := "0"
		if s.AlbumID != "" {
			parent = "album/" + s.AlbumID
		}
		d.track(s, parent, l)
	default:
		return browseResult{}, noSuchObject(id)
	}
	return result(d, 1), nil
}

func notFoundAs(err error, id string) error {
	if subsonic.NotFound(err) {
		return noSuchObject(id)
	}
	return err
}

// sortedTracks orders an album's songs by disc and track, as Subsonic
// servers usually but not always do.
func sortedTracks(songs []subsonic.Song) []subsonic.Song {
	out := slices.Clone(songs)
	slices.SortStableFunc(out, func(x, y subsonic.Song) int {
		if x.DiscNumber != y.DiscNumber {
			return x.DiscNumber - y.DiscNumber
		}
		return x.Track - y.Track
	})
	return out
}

// Search criteria the app sends look like
//
//	upnp:class derivedfrom "object.item.audioItem" and (dc:title contains "x" or upnp:artist contains "x")
//
// Subsonic search3 matches a query against names everywhere, so the bridge
// takes the class and the first word asked for, runs search3 for that kind,
// and leaves finer matching to the app (which does it anyway). A composer
// asked for by role is checked against the songs' credits.
var (
	reClass    = regexp.MustCompile(`upnp:class\s+(?:derivedfrom|=)\s+"((?:[^"\\]|\\.)*)"`)
	reContains = regexp.MustCompile(`([A-Za-z:]+(?:\[@role="(?:[^"\\]|\\.)*"\])?)\s+(?:contains|=)\s+"((?:[^"\\]|\\.)*)"`)
)

func unquote(s string) string {
	return strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(s)
}

func (a *account) search(ctx context.Context, containerID, criteria string, p page, l links) (browseResult, error) {
	if containerID != "0" {
		// Only the whole library is searchable.
		return browseResult{}, &upnpError{errCannotProcess, "search only from the root"}
	}
	class := ""
	if m := reClass.FindStringSubmatch(criteria); m != nil {
		class = unquote(m[1])
	}
	var query string
	composerOnly := false
	for _, m := range reContains.FindAllStringSubmatch(criteria, -1) {
		if m[1] == "upnp:class" {
			continue
		}
		if query == "" {
			query = unquote(m[2])
			composerOnly = strings.Contains(m[1], `role="Composer"`)
		} else if !strings.Contains(m[1], `role="Composer"`) {
			composerOnly = false // matched in other fields too
		}
	}
	if criteria == "*" {
		query = ""
	} else if query == "" {
		return browseResult{}, &upnpError{errBadCriteria, "nothing to search for"}
	}
	start, count := max(p.start, 0), p.count
	if count <= 0 || count > 500 {
		count = 500
	}
	d := newDIDL()
	s := subsonic.Search{Query: query}
	switch {
	case strings.HasPrefix(class, "object.container.person"):
		s.ArtistCount, s.ArtistOffset = count, start
		res, err := a.client.Search(ctx, s)
		if err != nil {
			return browseResult{}, err
		}
		for _, ar := range res.Artist {
			n := ar.AlbumCount
			if n == 0 {
				n = -1 // a composer, say: not empty, just not counted here
			}
			d.container(container{id: "artist/" + ar.ID, parent: "artists", title: ar.Name,
				class: classArtist, childCount: n, art: l.art(ar.CoverArt, defaultArtSize)})
		}
	case strings.HasPrefix(class, "object.container.album"):
		s.AlbumCount, s.AlbumOffset = count, start
		res, err := a.client.Search(ctx, s)
		if err != nil {
			return browseResult{}, err
		}
		for _, al := range res.Album {
			d.album(al, "albums/name", l)
		}
	case class == "" || strings.HasPrefix(class, "object.item"):
		var songs []subsonic.Song
		exact, matched := false, 0
		if composerOnly {
			// search3 can't be limited to composers, so its pages don't line
			// up with the matches; read on from the start, filtering, until
			// the window asked for is full.
			var err error
			songs, exact, err = a.composerSongs(ctx, query, start+count)
			if err != nil {
				return browseResult{}, err
			}
			matched = len(songs)
			songs = songs[min(start, len(songs)):min(start+count, len(songs))]
		} else {
			s.SongCount, s.SongOffset = count, start
			res, err := a.client.Search(ctx, s)
			if err != nil {
				return browseResult{}, err
			}
			songs = res.Song
		}
		for _, song := range songs {
			parent := "0"
			if song.AlbumID != "" {
				parent = "album/" + song.AlbumID
			}
			d.track(song, parent, l)
		}
		if composerOnly {
			total := 0
			if exact {
				total = matched
			}
			return result(d, total), nil
		}
	default:
		return result(d, 0), nil
	}
	// search3 doesn't count; UPnP lets 0 mean "not known".
	total := 0
	if d.n < count {
		total = start + d.n
	}
	return result(d, total), nil
}

// composerSongs finds up to want songs composed by someone matching query,
// reading search3 in pages. exact is true when it read every result, so
// the count is the whole count. It stops after maxComposerScan songs.
func (a *account) composerSongs(ctx context.Context, query string, want int) ([]subsonic.Song, bool, error) {
	var out []subsonic.Song
	for off := 0; off < maxComposerScan; off += pageSize {
		res, err := a.client.Search(ctx, subsonic.Search{Query: query, SongCount: pageSize, SongOffset: off})
		if err != nil {
			return nil, false, err
		}
		for _, s := range res.Song {
			if composedBy(s, query) {
				out = append(out, s)
			}
		}
		if len(res.Song) < pageSize {
			return out, true, nil
		}
		if len(out) >= want {
			return out, false, nil
		}
	}
	return out, false, nil
}

// maxComposerScan bounds one composer search: a query matching a whole
// library would otherwise read all of it.
const maxComposerScan = 5000

func composedBy(s subsonic.Song, query string) bool {
	q := strings.ToLower(query)
	for _, c := range s.Composers() {
		if strings.Contains(strings.ToLower(c), q) {
			return true
		}
	}
	return false
}

// soapTimeout bounds one action, including the Subsonic calls behind it.
const soapTimeout = 60 * time.Second

var errNoAction = errors.New("unknown action")

// atoi parses a SOAP integer argument; empty is 0.
func atoi(s string) (int, error) {
	if strings.TrimSpace(s) == "" {
		return 0, nil
	}
	return strconv.Atoi(strings.TrimSpace(s))
}
