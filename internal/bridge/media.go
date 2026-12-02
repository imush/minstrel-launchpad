package bridge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/imush/minstrel-launchpad/internal/subsonic"
)

// Response headers passed on from the Subsonic server to whoever fetches.
var mediaHeaders = []string{
	"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges",
	"Last-Modified", "Etag", "Cache-Control", "Expires",
}

// serveMedia proxies a stream ("<token>/s/<song id>") or cover art
// ("<token>/a/<cover id>?size=N").
func (b *Bridge) serveMedia(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	parts := strings.SplitN(path, "/", 3)
	if len(parts) != 3 {
		http.NotFound(w, r)
		return
	}
	a, ok := b.check(parts[0])
	if !ok {
		// Expired, tampered with, or the device lost the account.
		http.Error(w, "this link has expired; browse again", http.StatusForbidden)
		return
	}
	id, err := url.PathUnescape(parts[2])
	if err != nil || id == "" {
		http.NotFound(w, r)
		return
	}
	// The server keeps streaming for HEAD unless told not to; fetching
	// headers only is still a GET upstream, cut short.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var resp *http.Response
	switch parts[1] {
	case "s":
		resp, err = a.client.Stream(ctx, id, subsonic.StreamOptions{Format: "raw"}, r.Header)
	case "a":
		size, _ := strconv.Atoi(r.URL.Query().Get("size"))
		resp, err = a.client.CoverArt(ctx, id, min(max(size, 0), 2000), r.Header)
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		switch {
		case subsonic.NotFound(err):
			http.NotFound(w, r)
		case errors.Is(err, context.Canceled):
		default:
			a.health.failed(err)
			b.Log.Info("subsonic media failed", "account", a.id, "kind", parts[1], "err", err)
			http.Error(w, "the Subsonic server did not answer", http.StatusBadGateway)
		}
		return
	}
	defer resp.Body.Close()
	for _, k := range mediaHeaders {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	if parts[1] == "s" && w.Header().Get("Accept-Ranges") == "" && resp.StatusCode == http.StatusOK &&
		resp.Header.Get("Content-Length") != "" {
		// Navidrome serves ranges of originals without saying so.
		w.Header().Set("Accept-Ranges", "bytes")
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}
	buf := make([]byte, 64<<10)
	rc := http.NewResponseController(w)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			_ = rc.Flush()
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			panic(http.ErrAbortHandler) // a short file must look like an error
		}
	}
}
