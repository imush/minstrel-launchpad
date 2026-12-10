package bridge

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"github.com/imush/minstrel-launchpad/internal/subsonic"
)

// How long lists are trusted before asking the server again. Libraries
// change when someone adds music, rarely while browsing; a stale list is
// refreshed in the background, so nobody waits for it.
const (
	listTTL     = 10 * time.Minute
	composerTTL = 30 * time.Minute
	pageSize    = 500
)

// cache keeps the lists that UPnP browsing needs whole (to count and page
// them) but the Subsonic API only gives piecemeal.
type cache struct {
	acc *account

	artists   cached[[]subsonic.Artist]
	albums    cached[[]subsonic.Album]
	genres    cached[[]subsonic.Genre]
	composers cached[*composerIndex]
}

func newCache(a *account) *cache {
	c := &cache{acc: a}
	c.artists.ttl, c.artists.load = listTTL, c.loadArtists
	c.albums.ttl, c.albums.load = listTTL, c.loadAlbums
	c.genres.ttl, c.genres.load = listTTL, c.loadGenres
	c.composers.ttl, c.composers.load = composerTTL, c.loadComposers
	return c
}

// cached is a value loaded on first use and refreshed in the background
// once older than ttl. A failed refresh keeps the old value.
type cached[T any] struct {
	ttl  time.Duration
	load func(context.Context) (T, error)

	mu      sync.Mutex
	val     T
	have    bool
	at      time.Time
	loading chan struct{}
	err     error
}

func (c *cached[T]) get(ctx context.Context) (T, error) {
	c.mu.Lock()
	if c.have {
		if time.Since(c.at) > c.ttl && c.loading == nil {
			c.start()
		}
		v := c.val
		c.mu.Unlock()
		return v, nil
	}
	if c.loading == nil {
		c.start()
	}
	wait := c.loading
	c.mu.Unlock()
	select {
	case <-wait:
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.have {
		return c.val, nil
	}
	return c.val, c.err
}

// start loads in the background; c.mu is held.
func (c *cached[T]) start() {
	done := make(chan struct{})
	c.loading = done
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		v, err := c.load(ctx)
		c.mu.Lock()
		if err == nil {
			c.val, c.have, c.at = v, true, time.Now()
		}
		c.err = err
		c.loading = nil
		c.mu.Unlock()
		close(done)
	}()
}

func (c *cache) loadArtists(ctx context.Context) ([]subsonic.Artist, error) {
	list, err := c.acc.client.Artists(ctx, "")
	if err != nil {
		return nil, err
	}
	sortBy(list, func(a subsonic.Artist) string {
		if a.SortName != "" {
			return a.SortName
		}
		return a.Name
	})
	return list, nil
}

func (c *cache) loadAlbums(ctx context.Context) ([]subsonic.Album, error) {
	var all []subsonic.Album
	for off := 0; ; off += pageSize {
		page, err := c.acc.client.AlbumList(ctx, subsonic.ListByName, off, pageSize, "")
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < pageSize {
			return all, nil
		}
	}
}

func (c *cache) loadGenres(ctx context.Context) ([]subsonic.Genre, error) {
	list, err := c.acc.client.Genres(ctx)
	if err != nil {
		return nil, err
	}
	sortBy(list, func(g subsonic.Genre) string { return g.Value })
	return list, nil
}

// composerIndex lists composers and the albums they appear on. Subsonic
// has no call for it (getArtists lists album artists, and a composer is
// rarely one), so it is built by reading every song's credits.
type composerIndex struct {
	names  []string                    // sorted
	albums map[string][]subsonic.Album // by composer, sorted by name
}

func (c *cache) loadComposers(ctx context.Context) (*composerIndex, error) {
	type albumSet map[string]subsonic.Album
	by := map[string]albumSet{}
	for off := 0; ; off += pageSize {
		// An empty query lists everything, in pages: the way Subsonic
		// clients sync a library.
		res, err := c.acc.client.Search(ctx, subsonic.Search{Query: "", SongCount: pageSize, SongOffset: off})
		if err != nil {
			return nil, err
		}
		for _, s := range res.Song {
			for _, name := range s.Composers() {
				set := by[name]
				if set == nil {
					set = albumSet{}
					by[name] = set
				}
				if _, ok := set[s.AlbumID]; !ok && s.AlbumID != "" {
					set[s.AlbumID] = subsonic.Album{
						ID: s.AlbumID, Name: s.Album, CoverArt: s.CoverArt, Year: s.Year,
						Artist: firstNonEmpty(albumArtist(s), s.Artist),
					}
				}
			}
		}
		if len(res.Song) < pageSize {
			break
		}
	}
	idx := &composerIndex{albums: map[string][]subsonic.Album{}}
	for name, set := range by {
		idx.names = append(idx.names, name)
		list := make([]subsonic.Album, 0, len(set))
		for _, a := range set {
			list = append(list, a)
		}
		sortBy(list, func(a subsonic.Album) string { return a.Name })
		idx.albums[name] = list
	}
	sortBy(idx.names, func(s string) string { return composerSortKey(s) })
	return idx, nil
}

func albumArtist(s subsonic.Song) string {
	if len(s.AlbumArtists) > 0 {
		return s.AlbumArtists[0].Name
	}
	return ""
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// composerSortKey sorts "Wolfgang Amadeus Mozart" under M, as people look
// for composers by surname. Names already written "Mozart, Wolfgang
// Amadeus" sort as they are.
func composerSortKey(name string) string {
	if strings.Contains(name, ",") {
		return name
	}
	// Life dates go last: "Francesco Geminiani (1687-1762)" is a G.
	bare := name
	if i := strings.LastIndex(bare, " ("); i > 0 && strings.HasSuffix(bare, ")") {
		bare = bare[:i]
	}
	f := strings.Fields(bare)
	if len(f) < 2 {
		return name
	}
	return f[len(f)-1] + ", " + strings.Join(f[:len(f)-1], " ") + name[len(bare):]
}

var collator = collate.New(language.Und, collate.IgnoreCase, collate.Loose)

var collMu sync.Mutex

// sortBy sorts a list by a string key the way people expect: ignoring case
// and accents, Dvořák next to Dvorak.
func sortBy[T any](list []T, key func(T) string) {
	keys := make([][]byte, len(list))
	collMu.Lock() // a Collator is not safe for concurrent use
	var buf collate.Buffer
	for i, v := range list {
		keys[i] = append([]byte(nil), collator.KeyFromString(&buf, key(v))...)
		buf.Reset()
	}
	collMu.Unlock()
	idx := make([]int, len(list))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(i, j int) bool { return string(keys[idx[i]]) < string(keys[idx[j]]) })
	out := make([]T, len(list))
	for i, k := range idx {
		out[i] = list[k]
	}
	copy(list, out)
}
