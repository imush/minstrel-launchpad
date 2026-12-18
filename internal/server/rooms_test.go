package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/imush/minstrel-launchpad/internal/audioflow"
)

// fakeSwitch is a two-zone switch that isn't exclusive.
type fakeSwitch struct {
	mu sync.Mutex
	on [2]bool
}

func (f *fakeSwitch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == "GET" && r.URL.Path == "/switch":
		fmt.Fprint(w, `{"name":"Audioflow","model":"3S-2Z","serial":"42","exclusive":false}`)
	case r.Method == "GET" && r.URL.Path == "/zones":
		state := func(b bool) string {
			if b {
				return "on"
			}
			return "off"
		}
		fmt.Fprintf(w, `{"zones":[{"id":0,"name":"Kitchen","enabled":1,"state":"%s"},{"id":1,"name":"Study","enabled":1,"state":"%s"}]}`,
			state(f.on[0]), state(f.on[1]))
	case r.Method == "PUT" && (r.URL.Path == "/zones/1" || r.URL.Path == "/zones/2"):
		b, _ := io.ReadAll(r.Body)
		f.on[r.URL.Path[len(r.URL.Path)-1]-'1'] = string(b) == "1"
	default:
		http.NotFound(w, r)
	}
}

func TestRooms(t *testing.T) {
	h, _, _, token := setup(t)
	if rec := do(h, "GET", "/api/rooms", token, "", nil); rec.Code != 404 {
		t.Fatalf("without switches: %d", rec.Code)
	}

	sw := &fakeSwitch{on: [2]bool{true, false}}
	srv := httptest.NewServer(sw)
	t.Cleanup(srv.Close)
	finder := audioflow.NewFinder(slog.New(slog.DiscardHandler))
	finder.Remember("42", "3S-2Z", strings.TrimPrefix(srv.URL, "http://"))
	finder.Remember("99", "3S-2Z", "127.0.0.1:1") // linked to nothing
	h.Rooms = &audioflow.Service{
		Finder: finder, Client: audioflow.NewClient(),
		Links: func() []audioflow.Link { return []audioflow.Link{{Serial: "42", Player: "uuid:cxn"}} },
	}

	if rec := do(h, "GET", "/api/rooms", "", "", nil); rec.Code != 404 {
		t.Fatalf("without a token: %d", rec.Code)
	}
	if rec := do(h, "PUT", "/api/rooms/42", token, `{"on":[2]}`, nil); rec.Code != 403 || sw.on != [2]bool{true, false} {
		t.Fatalf("not allowed rooms: %d %v", rec.Code, sw.on)
	}
	if ok, err := h.Store.SetRooms(h.Store.Devices()[0].ID, true); !ok || err != nil {
		t.Fatal(ok, err)
	}
	rec := do(h, "GET", "/api/rooms", token, "", nil)
	var list struct{ Switches []audioflow.Rooms }
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Switches) != 1 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	if got := list.Switches[0]; got.Player != "uuid:cxn" || len(got.Zones) != 2 || !got.Zones[0].On {
		t.Fatalf("got %+v", got)
	}

	rec = do(h, "PUT", "/api/rooms/42", token, `{"on":[1,2]}`, nil)
	if rec.Code != 200 || sw.on != [2]bool{true, true} {
		t.Fatalf("both: %d %s %v", rec.Code, rec.Body, sw.on)
	}
	if rec := do(h, "PUT", "/api/rooms/42", token, `{"on":[]}`, nil); rec.Code != 400 || sw.on != [2]bool{true, true} {
		t.Fatalf("none: %d %v", rec.Code, sw.on)
	}
	if rec := do(h, "PUT", "/api/rooms/99", token, `{"on":[1]}`, nil); rec.Code != 404 {
		t.Fatalf("unlinked: %d", rec.Code)
	}
}
