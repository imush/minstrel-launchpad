package audioflow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fake is a switch with three zones, as on a 3S-3Z.
type fake struct {
	mu        sync.Mutex
	exclusive bool
	// autoOff: in exclusive mode, turning one on turns the others off.
	autoOff bool
	on      [3]bool
	puts    []string
	// pending is a mode change that shows after lag more reads.
	pending bool
	lag     int
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/switch":
		if f.lag > 0 {
			if f.lag--; f.lag == 0 {
				f.exclusive = f.pending
			}
		}
		fmt.Fprintf(w, `{"name":"Audioflow","model":"3S-3Z","serial":"000208310","version":"1.10.000039","exclusive":%v}`, f.exclusive)
	case r.Method == http.MethodGet && r.URL.Path == "/zones":
		names := []string{"Living Room", "Family Room", "Basement"}
		var parts []string
		for i, n := range names {
			state := "off"
			if f.on[i] {
				state = "on"
			}
			parts = append(parts, fmt.Sprintf(`{"id":%d,"name":"%s","enabled":1,"state":"%s"}`, i, n, state))
		}
		fmt.Fprintf(w, `{"zones":[%s]}`, strings.Join(parts, ","))
	case r.Method == http.MethodPut && r.URL.Path == "/exclusive":
		body, _ := io.ReadAll(r.Body)
		f.puts = append(f.puts, "exclusive="+string(body))
		// Like the real switch, the new mode shows only a little later.
		f.pending, f.lag = string(body) == "enable", 2
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/zones/"):
		n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/zones/"))
		if err != nil || n < 1 || n > 3 {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		v := string(body)
		f.puts = append(f.puts, fmt.Sprintf("%d=%s", n, v))
		f.on[n-1] = v == "1"
		if v == "1" && f.exclusive && f.autoOff {
			for i := range f.on {
				f.on[i] = i == n-1
			}
		}
		w.WriteHeader(http.StatusOK)
	default:
		http.NotFound(w, r)
	}
}

func start(t *testing.T, f *fake) string {
	s := httptest.NewServer(f)
	t.Cleanup(s.Close)
	return strings.TrimPrefix(s.URL, "http://")
}

func TestGet(t *testing.T) {
	f := &fake{exclusive: true, on: [3]bool{false, true, false}}
	sw, err := NewClient().Get(context.Background(), start(t, f))
	if err != nil {
		t.Fatal(err)
	}
	if sw.Serial != "000208310" || sw.Model != "3S-3Z" || !sw.Exclusive || len(sw.Zones) != 3 {
		t.Fatalf("got %+v", sw)
	}
	if z := sw.Zones[1]; z.N != 2 || z.Name != "Family Room" || !z.On {
		t.Fatalf("zone 2: %+v", z)
	}
}

func TestParseZonesSkipsDisabledAndTakesStringIDs(t *testing.T) {
	zones, err := parseZones([]byte(`{"zones":[
		{"id":"0","name":"Kitchen","enabled":1,"state":"on"},
		{"id":"1","name":"Lounge","enabled":0,"state":"off"},
		{"id":"3","name":"Pool","enabled":1,"state":"off"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(zones) != 2 || zones[0].N != 1 || !zones[0].On || zones[1].N != 4 || zones[1].Name != "Pool" {
		t.Fatalf("got %+v", zones)
	}
}

func TestSetExclusive(t *testing.T) {
	settle = time.Millisecond
	for _, auto := range []bool{true, false} {
		f := &fake{exclusive: true, autoOff: auto, on: [3]bool{false, true, false}}
		sw, err := NewClient().Set(context.Background(), start(t, f), []int{3})
		if err != nil {
			t.Fatal(err)
		}
		if f.on != [3]bool{false, false, true} || !sw.Zones[2].On || sw.Zones[1].On {
			t.Fatalf("autoOff=%v: switch %v, puts %v", auto, f.on, f.puts)
		}
	}
}

func TestSetExclusiveRefusesTwo(t *testing.T) {
	f := &fake{exclusive: true, on: [3]bool{true, false, false}}
	_, err := NewClient().Set(context.Background(), start(t, f), []int{1, 2})
	if !errors.Is(err, ErrNoZone) || len(f.puts) != 0 {
		t.Fatalf("err %v, puts %v", err, f.puts)
	}
}

func TestSetSeveralTurnsOffFirst(t *testing.T) {
	f := &fake{on: [3]bool{true, false, false}}
	_, err := NewClient().Set(context.Background(), start(t, f), []int{2, 3})
	if err != nil {
		t.Fatal(err)
	}
	if f.on != [3]bool{false, true, true} {
		t.Fatalf("switch %v", f.on)
	}
	if want := []string{"1=0", "2=1", "3=1"}; fmt.Sprint(f.puts) != fmt.Sprint(want) {
		t.Fatalf("puts %v, want %v", f.puts, want)
	}
}

func TestSetRefusesSilenceAndUnknownZones(t *testing.T) {
	f := &fake{on: [3]bool{true, false, false}}
	addr := start(t, f)
	if _, err := NewClient().Set(context.Background(), addr, nil); !errors.Is(err, ErrSilent) {
		t.Fatalf("empty: %v", err)
	}
	if _, err := NewClient().Set(context.Background(), addr, []int{4}); !errors.Is(err, ErrNoZone) {
		t.Fatalf("zone 4: %v", err)
	}
	if len(f.puts) != 0 {
		t.Fatalf("puts %v", f.puts)
	}
}

func TestParsePong(t *testing.T) {
	from := netip.MustParseAddr("192.168.1.142")
	b := append([]byte("afpong"), []byte("3S-3Z\x00\x00\x00000208310\x00\x00\x00\x00\x00\x00\x00")...)
	p, ok := ParsePong(b, from)
	if !ok || p.Model != "3S-3Z" || p.Serial != "000208310" || p.Addr != from {
		t.Fatalf("got %+v %v", p, ok)
	}
	if _, ok := ParsePong([]byte("afping"), from); ok {
		t.Fatal("took a ping for an answer")
	}
}

func TestSetExclusiveMode(t *testing.T) {
	settle = time.Millisecond
	f := &fake{exclusive: true, on: [3]bool{false, true, false}}
	addr := start(t, f)
	sw, err := NewClient().SetExclusive(context.Background(), addr, false)
	if err != nil || sw.Exclusive || f.exclusive {
		t.Fatalf("off: %v %+v", err, sw)
	}
	sw, err = NewClient().SetExclusive(context.Background(), addr, true)
	if err != nil || !sw.Exclusive || fmt.Sprint(f.puts) != "[exclusive=disable exclusive=enable]" {
		t.Fatalf("on: %v %+v %v", err, sw, f.puts)
	}
	if f.on != [3]bool{false, true, false} {
		t.Fatalf("zones changed: %v", f.on)
	}
}
