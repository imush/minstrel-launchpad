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
	// name, names and disabled are the switch's settings; zero values
	// are the defaults below. Renames show after one more read.
	name     string
	names    [3]string
	disabled [3]bool
	restarts int
}

func (f *fake) switchName() string {
	if f.name == "" {
		return "Audioflow"
	}
	return f.name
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
		fmt.Fprintf(w, `{"name":%q,"model":"3S-3Z","serial":"000208310","version":"1.10.000039","wifi":"Home [6] (-50dBm)","exclusive":%v}`,
			f.switchName(), f.exclusive)
	case r.Method == http.MethodGet && r.URL.Path == "/zones":
		names := []string{"Living Room", "Family Room", "Basement"}
		var parts []string
		for i, n := range names {
			if f.names[i] != "" {
				n = f.names[i]
			}
			state := "off"
			if f.on[i] {
				state = "on"
			}
			enabled := 1
			if f.disabled[i] {
				enabled = 0
			}
			parts = append(parts, fmt.Sprintf(`{"id":%d,"name":%q,"enabled":%d,"state":"%s"}`, i, n, enabled, state))
		}
		fmt.Fprintf(w, `{"zones":[%s]}`, strings.Join(parts, ","))
	case r.Method == http.MethodPut && r.URL.Path == "/switch":
		body, _ := io.ReadAll(r.Body)
		f.puts = append(f.puts, "name="+string(body))
		f.name = string(body)
		fmt.Fprint(w, f.name)
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/zonename/"):
		n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/zonename/"))
		body, _ := io.ReadAll(r.Body)
		if err != nil || n < 1 || n > 3 || len(body) < 2 {
			http.NotFound(w, r)
			return
		}
		f.puts = append(f.puts, fmt.Sprintf("zonename%d=%s", n, body))
		f.disabled[n-1] = body[0] == '0'
		f.names[n-1] = string(body[1:])
	case r.Method == http.MethodGet && r.URL.Path == "/reboot_now":
		f.restarts++
		fmt.Fprint(w, "Rebooting now")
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

func TestParseZonesSeparatesDisabledAndTakesStringIDs(t *testing.T) {
	zones, disabled, err := parseZones([]byte(`{"zones":[
		{"id":"0","name":"Kitchen","enabled":1,"state":"on"},
		{"id":"1","name":"Lounge","enabled":0,"state":"off"},
		{"id":"3","name":"Pool","enabled":1,"state":"off"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(zones) != 2 || zones[0].N != 1 || !zones[0].On || zones[1].N != 4 || zones[1].Name != "Pool" {
		t.Fatalf("got %+v", zones)
	}
	if len(disabled) != 1 || disabled[0].N != 2 || disabled[0].Name != "Lounge" {
		t.Fatalf("disabled %+v", disabled)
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

func TestRename(t *testing.T) {
	settle = time.Millisecond
	f := &fake{}
	sw, err := NewClient().Rename(context.Background(), start(t, f), "  Downstairs ")
	if err != nil || sw.Name != "Downstairs" || f.name != "Downstairs" {
		t.Fatalf("err %v, switch %+v, fake %q", err, sw, f.name)
	}
	if sw.Wifi != "Home [6] (-50dBm)" {
		t.Fatalf("wifi %q", sw.Wifi)
	}
	for _, bad := range []string{"", "   ", "A name too long here", "Café"} {
		if _, err := NewClient().Rename(context.Background(), start(t, f), bad); !errors.Is(err, ErrBadName) {
			t.Fatalf("%q: err %v", bad, err)
		}
	}
}

func TestSetZoneRenamesAndEnables(t *testing.T) {
	settle = time.Millisecond
	f := &fake{on: [3]bool{true, false, false}, disabled: [3]bool{false, false, true}}
	c, addr := NewClient(), start(t, f)
	sw, err := c.SetZone(context.Background(), addr, 2, "Den", true)
	if err != nil || f.names[1] != "Den" || len(sw.Zones) != 2 || sw.Zones[1].Name != "Den" {
		t.Fatalf("err %v, switch %+v, puts %v", err, sw, f.puts)
	}
	sw, err = c.SetZone(context.Background(), addr, 3, "Patio", true)
	if err != nil || f.disabled[2] || len(sw.Zones) != 3 || len(sw.Disabled) != 0 {
		t.Fatalf("enable: err %v, switch %+v", err, sw)
	}
	if got := f.puts[len(f.puts)-1]; got != "zonename3=1Patio" {
		t.Fatalf("last put %q", got)
	}
}

func TestSetZoneDisables(t *testing.T) {
	settle = time.Millisecond
	f := &fake{on: [3]bool{true, true, false}}
	c, addr := NewClient(), start(t, f)
	// Playing, but not alone: switched off first.
	sw, err := c.SetZone(context.Background(), addr, 2, "Family Room", false)
	if err != nil || f.on[1] || !f.disabled[1] || len(sw.Disabled) != 1 {
		t.Fatalf("err %v, switch %+v, puts %v", err, sw, f.puts)
	}
	// The only room playing stays.
	if _, err := c.SetZone(context.Background(), addr, 1, "Living Room", false); !errors.Is(err, ErrSilent) || f.disabled[0] {
		t.Fatalf("only one playing: err %v", err)
	}
	f.on = [3]bool{false, false, true}
	if _, err := c.SetZone(context.Background(), addr, 1, "Living Room", false); err != nil {
		t.Fatal(err)
	}
	// The last enabled one stays.
	f.on = [3]bool{false, false, false}
	if _, err := c.SetZone(context.Background(), addr, 3, "Basement", false); !errors.Is(err, ErrLastRoom) || f.disabled[2] {
		t.Fatalf("last enabled: err %v", err)
	}
	if _, err := c.SetZone(context.Background(), addr, 4, "Nowhere", true); !errors.Is(err, ErrNoZone) {
		t.Fatalf("zone 4: err %v", err)
	}
}

func TestRestart(t *testing.T) {
	f := &fake{}
	if err := NewClient().Restart(context.Background(), start(t, f)); err != nil || f.restarts != 1 {
		t.Fatalf("err %v, restarts %d", err, f.restarts)
	}
}
