// Package subsonic is a small client for the Subsonic API and its
// OpenSubsonic extensions, as served by Navidrome, Gonic, Airsonic and
// others: just the calls the bridge needs to present a library as a UPnP
// media server.
//
// Credentials stay inside the client. Every URL it builds carries them, so
// none of those URLs may ever be handed to an app or a renderer; the bridge
// proxies streams and art instead.
package subsonic

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// APIVersion is the protocol version the client claims. 1.16.1 is the last
// Subsonic release; OpenSubsonic servers accept it.
const APIVersion = "1.16.1"

// ClientName identifies the launchpad to the server, in its logs and
// "now playing" lists.
const ClientName = "minstrel-launchpad"

// Config says where a server is and who to log in as.
type Config struct {
	// URL is the server's base, e.g. http://127.0.0.1:4533 or
	// https://music.example.com/navidrome. The API lives under URL/rest/.
	URL      string
	User     string
	Password string
	// LegacyAuth sends the password itself (hex-encoded) instead of a salted
	// token, for servers that store passwords hashed and so can't check
	// tokens (some LDAP-backed setups).
	LegacyAuth bool
}

// Client talks to one account on one server.
type Client struct {
	cfg  Config
	base *url.URL
	http *http.Client

	mu   sync.Mutex
	exts map[string][]int // OpenSubsonic extensions, once asked
}

// New makes a client. It does not contact the server.
func New(cfg Config, hc *http.Client) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(cfg.URL), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("server address must be an http:// or https:// URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("server address must not carry a user, query or fragment")
	}
	if cfg.User == "" {
		return nil, errors.New("no user name")
	}
	if hc == nil {
		hc = DefaultHTTPClient()
	}
	return &Client{cfg: cfg, base: u, http: hc}, nil
}

// DefaultHTTPClient is used when none is given. Streams can run for an
// hour, so there is no overall timeout; API calls set their own deadline.
func DefaultHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			MaxIdleConnsPerHost:   8,
			IdleConnTimeout:       90 * time.Second,
		},
		// The server may redirect a stream (to a CDN, say); keep the
		// credentials off any other host.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Host != via[0].URL.Host {
				q := req.URL.Query()
				for _, k := range []string{"u", "p", "t", "s", "apiKey"} {
					q.Del(k)
				}
				req.URL.RawQuery = q.Encode()
			}
			return nil
		},
	}
}

// Error is a failure the server reported.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return fmt.Sprintf("subsonic error %d: %s", e.Code, e.Message) }

// BadCredentials reports whether err is the server refusing the login.
func BadCredentials(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Code == 40 || e.Code == 41 || e.Code == 44)
}

// NotAllowed reports whether err is the server refusing the user an action,
// such as changing someone else's playlist.
func NotAllowed(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == 50
}

// NotFound reports whether err is the server saying the object is gone.
func NotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == 70
}

// Endpoint builds the URL of an API method, credentials included. Never
// hand it out.
func (c *Client) Endpoint(method string, params url.Values) string {
	q := url.Values{}
	for k, v := range params {
		q[k] = v
	}
	q.Set("u", c.cfg.User)
	q.Set("v", APIVersion)
	q.Set("c", ClientName)
	if c.cfg.LegacyAuth {
		q.Set("p", "enc:"+hex.EncodeToString([]byte(c.cfg.Password)))
	} else {
		salt := salt()
		sum := md5.Sum([]byte(c.cfg.Password + salt))
		q.Set("t", hex.EncodeToString(sum[:]))
		q.Set("s", salt)
	}
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/rest/" + method
	u.RawPath = ""
	u.RawQuery = q.Encode()
	return u.String()
}

func salt() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// call runs a JSON API method and decodes the response's payload into out,
// which is a struct whose fields name the payload keys.
func (c *Client) call(ctx context.Context, method string, params url.Values, out any) error {
	if params == nil {
		params = url.Values{}
	}
	params.Set("f", "json")
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Endpoint(method, params), nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return redact(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %s", method, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return redact(err)
	}
	var env struct {
		R json.RawMessage `json:"subsonic-response"`
	}
	if err := json.Unmarshal(body, &env); err != nil || env.R == nil {
		return fmt.Errorf("%s: not a Subsonic server (no subsonic-response)", method)
	}
	var head struct {
		Status string `json:"status"`
		Error  *Error `json:"error"`
	}
	if err := json.Unmarshal(env.R, &head); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	if head.Status != "ok" {
		if head.Error != nil {
			return head.Error
		}
		return fmt.Errorf("%s: status %q", method, head.Status)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(env.R, out); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	return nil
}

// redact strips the query (and so the credentials) from URL errors.
func redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		if u, perr := url.Parse(ue.URL); perr == nil {
			u.RawQuery = ""
			return &url.Error{Op: ue.Op, URL: u.String(), Err: ue.Err}
		}
		return &url.Error{Op: ue.Op, URL: "(redacted)", Err: ue.Err}
	}
	return err
}

// ServerInfo is what ping tells about the server.
type ServerInfo struct {
	Type          string `json:"type"`
	ServerVersion string `json:"serverVersion"`
	OpenSubsonic  bool   `json:"openSubsonic"`
	Version       string `json:"version"`
}

// Ping checks the address and the login.
func (c *Client) Ping(ctx context.Context) (ServerInfo, error) {
	var info ServerInfo
	err := c.call(ctx, "ping", nil, &info)
	return info, err
}

// Extensions lists the OpenSubsonic extensions the server supports, by
// name with their versions. A plain Subsonic server has none.
func (c *Client) Extensions(ctx context.Context) (map[string][]int, error) {
	c.mu.Lock()
	if c.exts != nil {
		defer c.mu.Unlock()
		return c.exts, nil
	}
	c.mu.Unlock()
	var out struct {
		Exts []struct {
			Name     string `json:"name"`
			Versions []int  `json:"versions"`
		} `json:"openSubsonicExtensions"`
	}
	exts := map[string][]int{}
	if err := c.call(ctx, "getOpenSubsonicExtensions", nil, &out); err != nil {
		var e *Error
		if !errors.As(err, &e) {
			return nil, err
		}
		// Not an OpenSubsonic server: no extensions.
	}
	for _, e := range out.Exts {
		exts[e.Name] = e.Versions
	}
	c.mu.Lock()
	c.exts = exts
	c.mu.Unlock()
	return exts, nil
}

// Has reports whether the server supports an OpenSubsonic extension.
func (c *Client) Has(ctx context.Context, ext string) bool {
	exts, err := c.Extensions(ctx)
	if err != nil {
		return false
	}
	_, ok := exts[ext]
	return ok
}

// Artist is an ArtistID3.
type Artist struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	CoverArt   string   `json:"coverArt,omitempty"`
	AlbumCount int      `json:"albumCount,omitempty"`
	Roles      []string `json:"roles,omitempty"` // OpenSubsonic
	SortName   string   `json:"sortName,omitempty"`
	Album      []Album  `json:"album,omitempty"` // getArtist
}

// Album is an AlbumID3, with its songs when from getAlbum.
type Album struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Artist    string  `json:"artist,omitempty"`
	ArtistID  string  `json:"artistId,omitempty"`
	CoverArt  string  `json:"coverArt,omitempty"`
	SongCount int     `json:"songCount"`
	Duration  int     `json:"duration,omitempty"`
	Year      int     `json:"year,omitempty"`
	Genre     string  `json:"genre,omitempty"`
	Created   string  `json:"created,omitempty"`
	Song      []Song  `json:"song,omitempty"`
	Artists   []IDRef `json:"artists,omitempty"` // OpenSubsonic
}

// IDRef is an id and a name, as OpenSubsonic lists artists.
type IDRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Contributor is someone credited on a song, with their role (OpenSubsonic).
type Contributor struct {
	Role    string `json:"role"`
	SubRole string `json:"subRole,omitempty"`
	Artist  IDRef  `json:"artist"`
}

// Song is a Child of type music.
type Song struct {
	ID              string        `json:"id"`
	Parent          string        `json:"parent,omitempty"`
	Title           string        `json:"title"`
	Album           string        `json:"album,omitempty"`
	AlbumID         string        `json:"albumId,omitempty"`
	Artist          string        `json:"artist,omitempty"`
	ArtistID        string        `json:"artistId,omitempty"`
	Track           int           `json:"track,omitempty"`
	DiscNumber      int           `json:"discNumber,omitempty"`
	Year            int           `json:"year,omitempty"`
	Genre           string        `json:"genre,omitempty"`
	CoverArt        string        `json:"coverArt,omitempty"`
	Size            int64         `json:"size,omitempty"`
	ContentType     string        `json:"contentType,omitempty"`
	Suffix          string        `json:"suffix,omitempty"`
	Duration        int           `json:"duration,omitempty"`
	BitRate         int           `json:"bitRate,omitempty"`
	SamplingRate    int           `json:"samplingRate,omitempty"` // OpenSubsonic
	BitDepth        int           `json:"bitDepth,omitempty"`     // OpenSubsonic
	ChannelCount    int           `json:"channelCount,omitempty"` // OpenSubsonic
	IsVideo         bool          `json:"isVideo,omitempty"`
	Type            string        `json:"type,omitempty"`
	DisplayComposer string        `json:"displayComposer,omitempty"` // OpenSubsonic
	Contributors    []Contributor `json:"contributors,omitempty"`    // OpenSubsonic
	Artists         []IDRef       `json:"artists,omitempty"`         // OpenSubsonic
	AlbumArtists    []IDRef       `json:"albumArtists,omitempty"`    // OpenSubsonic
}

// Composers lists who composed the song: OpenSubsonic contributors when
// the server gives them, else its display string.
func (s Song) Composers() []string {
	var out []string
	for _, c := range s.Contributors {
		if c.Role == "composer" && c.Artist.Name != "" {
			out = append(out, c.Artist.Name)
		}
	}
	if len(out) == 0 && s.DisplayComposer != "" {
		out = append(out, s.DisplayComposer)
	}
	return out
}

// Playlist is a playlist, with its entries when from getPlaylist.
type Playlist struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Comment   string `json:"comment,omitempty"`
	Owner     string `json:"owner,omitempty"`
	Public    bool   `json:"public,omitempty"`
	SongCount int    `json:"songCount"`
	Duration  int    `json:"duration,omitempty"`
	CoverArt  string `json:"coverArt,omitempty"`
	Changed   string `json:"changed,omitempty"`
	Readonly  bool   `json:"readonly,omitempty"` // OpenSubsonic: a smart playlist, say
	Entry     []Song `json:"entry,omitempty"`
}

// Genre is a genre with its counts.
type Genre struct {
	Value      string `json:"value"`
	SongCount  int    `json:"songCount"`
	AlbumCount int    `json:"albumCount"`
}

// MusicFolder is a top-level library folder.
type MusicFolder struct {
	ID   json.Number `json:"id"`
	Name string      `json:"name"`
}

// MusicFolders lists the library's top folders.
func (c *Client) MusicFolders(ctx context.Context) ([]MusicFolder, error) {
	var out struct {
		F struct {
			F []MusicFolder `json:"musicFolder"`
		} `json:"musicFolders"`
	}
	err := c.call(ctx, "getMusicFolders", nil, &out)
	return out.F.F, err
}

// Artists lists every artist, flattened out of the alphabetical index.
func (c *Client) Artists(ctx context.Context, folder string) ([]Artist, error) {
	p := url.Values{}
	if folder != "" {
		p.Set("musicFolderId", folder)
	}
	var out struct {
		A struct {
			Index []struct {
				Name   string   `json:"name"`
				Artist []Artist `json:"artist"`
			} `json:"index"`
		} `json:"artists"`
	}
	if err := c.call(ctx, "getArtists", p, &out); err != nil {
		return nil, err
	}
	var list []Artist
	for _, ix := range out.A.Index {
		list = append(list, ix.Artist...)
	}
	return list, nil
}

// Artist returns an artist with their albums.
func (c *Client) Artist(ctx context.Context, id string) (Artist, error) {
	var out struct {
		A Artist `json:"artist"`
	}
	err := c.call(ctx, "getArtist", url.Values{"id": {id}}, &out)
	return out.A, err
}

// Album returns an album with its songs.
func (c *Client) Album(ctx context.Context, id string) (Album, error) {
	var out struct {
		A Album `json:"album"`
	}
	err := c.call(ctx, "getAlbum", url.Values{"id": {id}}, &out)
	return out.A, err
}

// Song returns one song.
func (c *Client) Song(ctx context.Context, id string) (Song, error) {
	var out struct {
		S Song `json:"song"`
	}
	err := c.call(ctx, "getSong", url.Values{"id": {id}}, &out)
	return out.S, err
}

// AlbumList kinds for getAlbumList2.
const (
	ListNewest   = "newest"
	ListRecent   = "recent"
	ListFrequent = "frequent"
	ListRandom   = "random"
	ListByName   = "alphabeticalByName"
	ListByArtist = "alphabeticalByArtist"
	ListStarred  = "starred"
)

// AlbumList returns a page of albums of a kind (see the List constants).
func (c *Client) AlbumList(ctx context.Context, kind string, offset, size int, folder string) ([]Album, error) {
	p := url.Values{"type": {kind}, "offset": {strconv.Itoa(offset)}, "size": {strconv.Itoa(size)}}
	if folder != "" {
		p.Set("musicFolderId", folder)
	}
	var out struct {
		L struct {
			Album []Album `json:"album"`
		} `json:"albumList2"`
	}
	err := c.call(ctx, "getAlbumList2", p, &out)
	return out.L.Album, err
}

// Playlists lists the playlists the account can see.
func (c *Client) Playlists(ctx context.Context) ([]Playlist, error) {
	var out struct {
		P struct {
			P []Playlist `json:"playlist"`
		} `json:"playlists"`
	}
	err := c.call(ctx, "getPlaylists", nil, &out)
	return out.P.P, err
}

// Playlist returns a playlist with its entries.
func (c *Client) Playlist(ctx context.Context, id string) (Playlist, error) {
	var out struct {
		P Playlist `json:"playlist"`
	}
	err := c.call(ctx, "getPlaylist", url.Values{"id": {id}}, &out)
	return out.P, err
}

// CreatePlaylist makes an empty playlist. Servers before API 1.14 answer
// without the playlist; then it is found by name among the user's own.
func (c *Client) CreatePlaylist(ctx context.Context, name string) (Playlist, error) {
	var out struct {
		P *Playlist `json:"playlist"`
	}
	if err := c.call(ctx, "createPlaylist", url.Values{"name": {name}}, &out); err != nil {
		return Playlist{}, err
	}
	if out.P != nil && out.P.ID != "" {
		return *out.P, nil
	}
	list, err := c.Playlists(ctx)
	if err != nil {
		return Playlist{}, err
	}
	var found *Playlist
	for i := range list {
		p := &list[i]
		if p.Name == name && p.SongCount == 0 && (p.Owner == "" || p.Owner == c.cfg.User) {
			if found == nil || p.Changed > found.Changed {
				found = p
			}
		}
	}
	if found == nil {
		return Playlist{}, errors.New("createPlaylist: the new playlist is not listed")
	}
	return *found, nil
}

// PlaylistChange is what updatePlaylist changes; zero values change nothing.
type PlaylistChange struct {
	Name   string   // new name
	Add    []string // song ids to append
	Remove []int    // indexes to remove, as they are before the change
}

// UpdatePlaylist renames a playlist, appends to it or removes entries.
func (c *Client) UpdatePlaylist(ctx context.Context, id string, ch PlaylistChange) error {
	p := url.Values{"playlistId": {id}}
	if ch.Name != "" {
		p.Set("name", ch.Name)
	}
	for _, s := range ch.Add {
		p.Add("songIdToAdd", s)
	}
	for _, i := range ch.Remove {
		p.Add("songIndexToRemove", strconv.Itoa(i))
	}
	return c.call(ctx, "updatePlaylist", p, nil)
}

// DeletePlaylist deletes a playlist.
func (c *Client) DeletePlaylist(ctx context.Context, id string) error {
	return c.call(ctx, "deletePlaylist", url.Values{"id": {id}}, nil)
}

// Star marks songs, albums or artists as favourites; Unstar unmarks them.
// The ids are of songs (id), albums (albumId) or artists (artistId), as
// the ID3 calls name them.
func (c *Client) Star(ctx context.Context, songs, albums, artists []string) error {
	return c.call(ctx, "star", starParams(songs, albums, artists), nil)
}

// Unstar is the reverse of Star.
func (c *Client) Unstar(ctx context.Context, songs, albums, artists []string) error {
	return c.call(ctx, "unstar", starParams(songs, albums, artists), nil)
}

func starParams(songs, albums, artists []string) url.Values {
	return url.Values{"id": songs, "albumId": albums, "artistId": artists}
}

// Starred is what the user marked as favourite.
type Starred struct {
	Artist []Artist `json:"artist,omitempty"`
	Album  []Album  `json:"album,omitempty"`
	Song   []Song   `json:"song,omitempty"`
}

// Starred lists the user's favourites (getStarred2, by ID3 tags).
func (c *Client) Starred(ctx context.Context) (Starred, error) {
	var out struct {
		S Starred `json:"starred2"`
	}
	err := c.call(ctx, "getStarred2", nil, &out)
	return out.S, err
}

// Genres lists the genres.
func (c *Client) Genres(ctx context.Context) ([]Genre, error) {
	var out struct {
		G struct {
			G []Genre `json:"genre"`
		} `json:"genres"`
	}
	err := c.call(ctx, "getGenres", nil, &out)
	return out.G.G, err
}

// SongsByGenre returns a page of a genre's songs.
func (c *Client) SongsByGenre(ctx context.Context, genre string, offset, count int, folder string) ([]Song, error) {
	p := url.Values{"genre": {genre}, "offset": {strconv.Itoa(offset)}, "count": {strconv.Itoa(count)}}
	if folder != "" {
		p.Set("musicFolderId", folder)
	}
	var out struct {
		S struct {
			S []Song `json:"song"`
		} `json:"songsByGenre"`
	}
	err := c.call(ctx, "getSongsByGenre", p, &out)
	return out.S.S, err
}

// SearchResult is what search3 finds.
type SearchResult struct {
	Artist []Artist `json:"artist"`
	Album  []Album  `json:"album"`
	Song   []Song   `json:"song"`
}

// Search pages through search3. A zero count leaves that kind out.
type Search struct {
	Query                                 string
	ArtistCount, AlbumCount, SongCount    int
	ArtistOffset, AlbumOffset, SongOffset int
	Folder                                string
}

// Search runs search3.
func (c *Client) Search(ctx context.Context, s Search) (SearchResult, error) {
	p := url.Values{
		"query":        {s.Query},
		"artistCount":  {strconv.Itoa(s.ArtistCount)},
		"albumCount":   {strconv.Itoa(s.AlbumCount)},
		"songCount":    {strconv.Itoa(s.SongCount)},
		"artistOffset": {strconv.Itoa(s.ArtistOffset)},
		"albumOffset":  {strconv.Itoa(s.AlbumOffset)},
		"songOffset":   {strconv.Itoa(s.SongOffset)},
	}
	if s.Folder != "" {
		p.Set("musicFolderId", s.Folder)
	}
	var out struct {
		R SearchResult `json:"searchResult3"`
	}
	err := c.call(ctx, "search3", p, &out)
	return out.R, err
}

// StreamOptions ask the server to transcode. The zero value is the original.
type StreamOptions struct {
	Format     string // e.g. "aac", "mp3", "opus"; "raw" or "" for the original
	MaxBitRate int    // kbit/s; 0 for the server's choice
	TimeOffset int    // seconds to start from, for transcoded streams
	// EstimateLength asks for a Content-Length on transcoded streams.
	EstimateLength bool
}

// Stream opens a song's audio, passing on the request headers that matter
// for seeking (Range, If-Range). The caller closes the body.
func (c *Client) Stream(ctx context.Context, id string, opt StreamOptions, in http.Header) (*http.Response, error) {
	p := url.Values{"id": {id}}
	if opt.Format != "" {
		p.Set("format", opt.Format)
	}
	if opt.MaxBitRate > 0 {
		p.Set("maxBitRate", strconv.Itoa(opt.MaxBitRate))
	}
	if opt.TimeOffset > 0 {
		p.Set("timeOffset", strconv.Itoa(opt.TimeOffset))
	}
	if opt.EstimateLength {
		p.Set("estimateContentLength", "true")
	}
	return c.raw(ctx, "stream", p, in)
}

// CoverArt opens a cover image, scaled by the server to size pixels if
// size > 0. The caller closes the body.
func (c *Client) CoverArt(ctx context.Context, id string, size int, in http.Header) (*http.Response, error) {
	p := url.Values{"id": {id}}
	if size > 0 {
		p.Set("size", strconv.Itoa(size))
	}
	return c.raw(ctx, "getCoverArt", p, in)
}

// raw opens a binary method. A JSON or XML body in place of the media is
// the server reporting an error, which is decoded and returned.
func (c *Client) raw(ctx context.Context, method string, p url.Values, in http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Endpoint(method, p), nil)
	if err != nil {
		return nil, err
	}
	for _, k := range []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since"} {
		if v := in.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, redact(err)
	}
	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "json") || strings.Contains(ct, "xml") {
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var env struct {
			R struct {
				Error *Error `json:"error"`
			} `json:"subsonic-response"`
		}
		if json.Unmarshal(body, &env) == nil && env.R.Error != nil {
			return nil, env.R.Error
		}
		return nil, fmt.Errorf("%s: unexpected %s answer", method, ct)
	}
	return resp, nil
}

// AlbumsByGenre returns a page of a genre's albums.
func (c *Client) AlbumsByGenre(ctx context.Context, genre string, offset, size int) ([]Album, error) {
	p := url.Values{"type": {"byGenre"}, "genre": {genre}, "offset": {strconv.Itoa(offset)}, "size": {strconv.Itoa(size)}}
	var out struct {
		L struct {
			Album []Album `json:"album"`
		} `json:"albumList2"`
	}
	err := c.call(ctx, "getAlbumList2", p, &out)
	return out.L.Album, err
}

// ScanStatus is the server's library scan state. Navidrome reports the
// whole library's song count; other servers may report only the files of
// the scan under way, or nothing.
type ScanStatus struct {
	Scanning bool `json:"scanning"`
	Count    int  `json:"count"`
}

// ScanStatus asks whether the library is being scanned, and how big it is.
func (c *Client) ScanStatus(ctx context.Context) (ScanStatus, error) {
	var out struct {
		S ScanStatus `json:"scanStatus"`
	}
	err := c.call(ctx, "getScanStatus", nil, &out)
	return out.S, err
}
