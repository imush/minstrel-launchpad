package bridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/imush/minstrel-launchpad/internal/subsonic"
)

// Writable playlists and favorites.
//
// A device the owner gave the write tick for an account (which isn't
// read-only) may change that account's playlists with the standard
// ContentDirectory actions:
//
//	CreateObject     a playlistContainer in Playlists   createPlaylist
//	CreateReference  a track into a playlist            updatePlaylist songIdToAdd
//	                 a track into Favorites             star
//	DestroyObject    a playlist                         deletePlaylist
//	                 an entry of a playlist             updatePlaylist songIndexToRemove
//	                 an entry of Favorites              unstar
//	UpdateObject     a playlist's dc:title              updatePlaylist name
//
// Subsonic playlists have no entry ids, only positions, and a track can be
// in a playlist twice. Apps reorder by appending references and then
// removing the old ones, which needs ids that don't shift when an earlier
// entry goes, so the bridge hands out its own (see entryIDs).
//
// Favorites (Subsonic's starred songs) are shown as a playlist that can't
// be renamed, deleted or reordered: adding to it stars a track, removing
// unstars it.

// Object ids of the writable parts of the tree.
const (
	starredID   = "starred"   // the starred songs, as a playlist
	entryPrefix = "entry/"    // entry/<playlist id>/<entry id>
	starPrefix  = "starred/"  // starred/<song id>: an entry of Favorites
	favoritesID = "favorites" // the Favorites folder
	favAlbums   = "favorites/albums"
	favArtists  = "favorites/artists"
)

// CDS error codes for writes, beyond those in cds.go.
const (
	errBadTagValue        = 702 // UpdateObject's CurrentTagValue doesn't match
	errBadNewTagValue     = 703
	errRestrictedObject   = 711
	errRestrictedParent   = 713
	errNoSuchContainer    = 710
	errBadMetadata        = 712
	errNoSuchSourceObject = 714
)

// mayWrite reports whether a device may change an account's playlists:
// the owner ticked write for it on the console, and the account isn't
// read-only. Announced and default-access use never writes.
func (b *Bridge) mayWrite(a *account, device string) bool {
	if a.cfg.ReadOnly || device == "" || b.Device == nil {
		return false
	}
	dev, ok := b.Device(device)
	return ok && dev.Subsonic[a.id].Write
}

// ownPlaylist reports whether the account may change a playlist: its own,
// and not one the server keeps read-only (a smart playlist).
func (a *account) ownPlaylist(p subsonic.Playlist) bool {
	return !p.Readonly && (p.Owner == "" || p.Owner == a.cfg.User)
}

// entryIDs gives playlist entries ids that stay put while other entries
// come and go. It knows each playlist as the bridge last read or changed
// it, and lines a fresh read up against that: occurrences of the same song
// keep their ids in order, new ones get new ids. Ids carry a per-run
// prefix, so an id from before a restart is unknown rather than wrong.
type entryIDs struct {
	mu    sync.Mutex
	run   string
	next  int
	lists map[string]*entryList
}

type entryList struct {
	songs []string
	ids   []string
}

func newEntryIDs() *entryIDs {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return &entryIDs{run: hex.EncodeToString(b), lists: map[string]*entryList{}}
}

func (e *entryIDs) fresh() string {
	e.next++
	return e.run + "." + strconv.Itoa(e.next)
}

// sync lines up a playlist as just read and returns its entry ids.
func (e *entryIDs) sync(playlist string, songs []string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	old := e.lists[playlist]
	queue := map[string][]string{}
	if old != nil {
		for i, s := range old.songs {
			queue[s] = append(queue[s], old.ids[i])
		}
	}
	ids := make([]string, len(songs))
	for i, s := range songs {
		if q := queue[s]; len(q) > 0 {
			ids[i], queue[s] = q[0], q[1:]
		} else {
			ids[i] = e.fresh()
		}
	}
	e.lists[playlist] = &entryList{songs: slices.Clone(songs), ids: slices.Clone(ids)}
	return ids
}

// appended records songs the bridge added to the end, returning their ids.
func (e *entryIDs) appended(playlist string, songs ...string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	l := e.lists[playlist]
	if l == nil {
		l = &entryList{}
		e.lists[playlist] = l
	}
	var ids []string
	for _, s := range songs {
		id := e.fresh()
		l.songs, l.ids = append(l.songs, s), append(l.ids, id)
		ids = append(ids, id)
	}
	return ids
}

// removed records the entry the bridge removed.
func (e *entryIDs) removed(playlist string, index int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if l := e.lists[playlist]; l != nil && index >= 0 && index < len(l.ids) {
		l.songs = slices.Delete(l.songs, index, index+1)
		l.ids = slices.Delete(l.ids, index, index+1)
	}
}

func (e *entryIDs) forget(playlist string) {
	e.mu.Lock()
	delete(e.lists, playlist)
	e.mu.Unlock()
}

func songIDs(entries []subsonic.Song) []string {
	out := make([]string, len(entries))
	for i, s := range entries {
		out[i] = s.ID
	}
	return out
}

func entryObjectID(playlist, entry string) string {
	return entryPrefix + playlist + "/" + entry
}

// parseEntry splits entry/<playlist>/<entry>.
func parseEntry(id string) (playlist, entry string, ok bool) {
	rest, ok := strings.CutPrefix(id, entryPrefix)
	if !ok {
		return "", "", false
	}
	playlist, entry, ok = strings.Cut(rest, "/")
	return playlist, entry, ok && playlist != "" && entry != ""
}

// readPlaylist reads a playlist with its entry ids.
func (a *account) readPlaylist(ctx context.Context, id string) (subsonic.Playlist, []string, error) {
	pl, err := a.client.Playlist(ctx, id)
	if err != nil {
		return pl, nil, err
	}
	return pl, a.entries.sync(id, songIDs(pl.Entry)), nil
}

// findEntry reads a playlist and finds an entry in it.
func (a *account) findEntry(ctx context.Context, playlist, entry string) (subsonic.Playlist, int, error) {
	pl, ids, err := a.readPlaylist(ctx, playlist)
	if err != nil {
		return pl, -1, notFoundAs(err, entryObjectID(playlist, entry))
	}
	i := slices.Index(ids, entry)
	if i < 0 {
		return pl, -1, noSuchObject(entryObjectID(playlist, entry))
	}
	return pl, i, nil
}

// songOf names the song an object id stands for: a track, a playlist entry
// or a favorite.
func (a *account) songOf(ctx context.Context, id string) (string, error) {
	switch {
	case strings.HasPrefix(id, "track/"):
		return strings.TrimPrefix(id, "track/"), nil
	case strings.HasPrefix(id, starPrefix):
		return strings.TrimPrefix(id, starPrefix), nil
	}
	if playlist, entry, ok := parseEntry(id); ok {
		pl, i, err := a.findEntry(ctx, playlist, entry)
		if err != nil {
			return "", &upnpError{errNoSuchSourceObject, "no such object: " + id}
		}
		return pl.Entry[i].ID, nil
	}
	return "", &upnpError{errNoSuchSourceObject, "not a track: " + id}
}

// write runs one of the write actions. The caller checked mayWrite.
func (a *account) write(ctx context.Context, c soapCall, l links) ([][2]string, error) {
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	switch c.action {
	case "CreateObject":
		return a.createObject(ctx, c.args["ContainerID"], c.args["Elements"], l)
	case "CreateReference":
		return a.createReference(ctx, c.args["ContainerID"], c.args["ObjectID"])
	case "DestroyObject":
		return nil, a.destroyObject(ctx, c.args["ObjectID"])
	case "UpdateObject":
		return nil, a.updateObject(ctx, c.args["ObjectID"], c.args["CurrentTagValue"], c.args["NewTagValue"])
	}
	return nil, errNoAction
}

// isWrite reports whether an action changes anything.
func isWrite(action string) bool {
	switch action {
	case "CreateObject", "CreateReference", "DestroyObject", "UpdateObject":
		return true
	}
	return false
}

func (a *account) createObject(ctx context.Context, containerID, elements string, l links) ([][2]string, error) {
	if containerID != "playlists" {
		return nil, &upnpError{errRestrictedParent, "playlists can only be made in Playlists"}
	}
	title, class, err := parseNewObject(elements)
	if err != nil {
		return nil, &upnpError{errBadMetadata, err.Error()}
	}
	if !strings.HasPrefix(class, classPlaylist) {
		return nil, &upnpError{errBadMetadata, "only playlists can be made here"}
	}
	if strings.TrimSpace(title) == "" {
		return nil, &upnpError{errBadMetadata, "a playlist needs a title"}
	}
	pl, err := a.client.CreatePlaylist(ctx, title)
	if err != nil {
		return nil, err
	}
	a.entries.sync(pl.ID, nil)
	d := newDIDL()
	d.container(container{id: "playlist/" + pl.ID, parent: "playlists", title: pl.Name,
		class: classPlaylist, childCount: 0, writable: true})
	return [][2]string{{"ObjectID", "playlist/" + pl.ID}, {"Result", d.String()}}, nil
}

func (a *account) createReference(ctx context.Context, containerID, objectID string) ([][2]string, error) {
	song, err := a.songOf(ctx, objectID)
	if err != nil {
		return nil, err
	}
	if containerID == starredID {
		if err := a.client.Star(ctx, []string{song}, nil, nil); err != nil {
			return nil, notFoundAs(err, objectID)
		}
		return [][2]string{{"NewID", starPrefix + song}}, nil
	}
	playlist, ok := strings.CutPrefix(containerID, "playlist/")
	if !ok || playlist == "" {
		return nil, &upnpError{errRestrictedParent, "only playlists take references"}
	}
	pl, _, err := a.readPlaylist(ctx, playlist)
	if err != nil {
		if subsonic.NotFound(err) {
			return nil, &upnpError{errNoSuchContainer, "no such playlist: " + containerID}
		}
		return nil, err
	}
	if !a.ownPlaylist(pl) {
		return nil, &upnpError{errRestrictedParent, "this playlist can't be changed"}
	}
	if err := a.client.UpdatePlaylist(ctx, playlist, subsonic.PlaylistChange{Add: []string{song}}); err != nil {
		return nil, a.writeError(err, errRestrictedParent)
	}
	id := a.entries.appended(playlist, song)[0]
	return [][2]string{{"NewID", entryObjectID(playlist, id)}}, nil
}

func (a *account) destroyObject(ctx context.Context, id string) error {
	if song, ok := strings.CutPrefix(id, starPrefix); ok && song != "" {
		return a.client.Unstar(ctx, []string{song}, nil, nil)
	}
	if playlist, entry, ok := parseEntry(id); ok {
		pl, i, err := a.findEntry(ctx, playlist, entry)
		if err != nil {
			return err
		}
		if !a.ownPlaylist(pl) {
			return &upnpError{errRestrictedObject, "this playlist can't be changed"}
		}
		if err := a.client.UpdatePlaylist(ctx, playlist, subsonic.PlaylistChange{Remove: []int{i}}); err != nil {
			return a.writeError(err, errRestrictedObject)
		}
		a.entries.removed(playlist, i)
		return nil
	}
	if playlist, ok := strings.CutPrefix(id, "playlist/"); ok && playlist != "" {
		pl, err := a.client.Playlist(ctx, playlist)
		if err != nil {
			return notFoundAs(err, id)
		}
		if !a.ownPlaylist(pl) {
			return &upnpError{errRestrictedObject, "this playlist can't be deleted"}
		}
		if err := a.client.DeletePlaylist(ctx, playlist); err != nil {
			return a.writeError(err, errRestrictedObject)
		}
		a.entries.forget(playlist)
		return nil
	}
	return &upnpError{errRestrictedObject, "only playlists and their entries can be removed"}
}

func (a *account) updateObject(ctx context.Context, id, current, next string) error {
	playlist, ok := strings.CutPrefix(id, "playlist/")
	if !ok || playlist == "" {
		return &upnpError{errRestrictedObject, "only playlists can be renamed"}
	}
	cur, err := titleTag(current)
	if err != nil {
		return &upnpError{errBadTagValue, err.Error()}
	}
	name, err := titleTag(next)
	if err != nil || strings.TrimSpace(name) == "" {
		return &upnpError{errBadNewTagValue, "only a new, non-empty dc:title can be set"}
	}
	pl, err := a.client.Playlist(ctx, playlist)
	if err != nil {
		return notFoundAs(err, id)
	}
	if !a.ownPlaylist(pl) {
		return &upnpError{errRestrictedObject, "this playlist can't be renamed"}
	}
	if pl.Name != cur {
		return &upnpError{errBadTagValue, "the playlist's name has changed"}
	}
	if err := a.client.UpdatePlaylist(ctx, playlist, subsonic.PlaylistChange{Name: name}); err != nil {
		return a.writeError(err, errRestrictedObject)
	}
	return nil
}

// writeError turns the server refusing a write into a UPnP refusal.
func (a *account) writeError(err error, code int) error {
	if subsonic.NotAllowed(err) {
		return &upnpError{code, "the Subsonic server refused the change"}
	}
	return err
}

// parseNewObject reads the title and class of the one object in a
// CreateObject's DIDL-Lite Elements.
func parseNewObject(elements string) (title, class string, err error) {
	dec := xml.NewDecoder(strings.NewReader(elements))
	var in string
	objects := 0
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", "", errors.New("Elements is not DIDL-Lite")
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "container", "item":
				objects++
			case "title", "class":
				in = t.Name.Local
			}
		case xml.CharData:
			switch in {
			case "title":
				title += string(t)
			case "class":
				class += string(t)
			}
		case xml.EndElement:
			in = ""
		}
	}
	if objects != 1 {
		return "", "", errors.New("Elements must hold one object")
	}
	return title, strings.TrimSpace(class), nil
}

// titleTag reads a CDS TagValueList that holds just a dc:title: one
// comma-separated element, with "\," and "\\" escaping the separator.
func titleTag(list string) (string, error) {
	var parts []string
	var cur strings.Builder
	for i := 0; i < len(list); i++ {
		switch c := list[i]; {
		case c == '\\' && i+1 < len(list):
			i++
			cur.WriteByte(list[i])
		case c == ',':
			parts = append(parts, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	parts = append(parts, cur.String())
	if len(parts) != 1 {
		return "", errors.New("only dc:title can be changed")
	}
	var v struct {
		XMLName xml.Name
		Text    string `xml:",chardata"`
	}
	if err := xml.Unmarshal([]byte(strings.TrimSpace(parts[0])), &v); err != nil || v.XMLName.Local != "title" {
		return "", errors.New("only dc:title can be changed")
	}
	return v.Text, nil
}
