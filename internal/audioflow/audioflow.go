// Package audioflow finds Audioflow speaker switches on the home network and
// switches their rooms (zones), so the app can choose which speakers a
// player behind the switch plays through.
//
// The protocol is Efficient Technology's "Audioflow Network API v2-0": a
// UDP broadcast of "afping" on port 10499 to find switches, then plain HTTP
// on port 80 without authentication.
//
//	GET /switch      name, model, serial, firmware, exclusive mode
//	GET /zones       every zone's name, enabled flag and on/off state
//	PUT /zones/N     "1" on, "0" off (N counts from 1)
//	PUT /exclusive   "enable" or "disable": one zone at a time, or several
package audioflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/imush/minstrel-launchpad/internal/lan"
)

// Port is where switches listen for "afping" and answer from.
const Port = 10499

const (
	scanInterval = time.Minute
	// A switch that stops answering is dropped after this long.
	lifetime = 5 * time.Minute
)

// Zone is one room's pair of speakers.
type Zone struct {
	// N is the zone number in the API, from 1 (zone A).
	N    int    `json:"n"`
	Name string `json:"name"`
	On   bool   `json:"on"`
}

// Switch is a speaker switch and the state of its zones. Zones disabled in
// the Audioflow app are left out: nothing is wired to them.
type Switch struct {
	Serial   string `json:"serial"`
	Model    string `json:"model"`
	Name     string `json:"name"`
	Firmware string `json:"firmware,omitempty"`
	Addr     string `json:"addr"`
	// Exclusive: one zone at a time; turning one on turns the others off.
	Exclusive bool   `json:"exclusive"`
	Zones     []Zone `json:"zones"`
}

// Client talks HTTP to switches.
type Client struct {
	HTTP *http.Client
}

// NewClient returns a client for the home network only: no proxies.
func NewClient() *Client {
	return &Client{HTTP: &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil, DisableCompression: true},
	}}
}

func (c *Client) do(ctx context.Context, method, url, body string) ([]byte, error) {
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, r)
	if err != nil {
		return nil, err
	}
	if body != "" {
		req.Header.Set("Content-Type", "text/plain")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("audioflow %s %s: HTTP %d", method, url, resp.StatusCode)
	}
	return data, nil
}

// Get reads a switch and its zones.
func (c *Client) Get(ctx context.Context, addr string) (Switch, error) {
	base := "http://" + addr
	var sw struct {
		Name      string `json:"name"`
		Model     string `json:"model"`
		Serial    string `json:"serial"`
		Version   string `json:"version"`
		Exclusive bool   `json:"exclusive"`
	}
	data, err := c.do(ctx, http.MethodGet, base+"/switch", "")
	if err != nil {
		return Switch{}, err
	}
	if err := json.Unmarshal(data, &sw); err != nil {
		return Switch{}, fmt.Errorf("audioflow /switch: %w", err)
	}
	zones, err := c.zones(ctx, base)
	if err != nil {
		return Switch{}, err
	}
	return Switch{
		Serial: strings.TrimSpace(sw.Serial), Model: strings.TrimSpace(sw.Model),
		Name: strings.TrimSpace(sw.Name), Firmware: sw.Version, Addr: addr,
		Exclusive: sw.Exclusive, Zones: zones,
	}, nil
}

func (c *Client) zones(ctx context.Context, base string) ([]Zone, error) {
	data, err := c.do(ctx, http.MethodGet, base+"/zones", "")
	if err != nil {
		return nil, err
	}
	return parseZones(data)
}

func parseZones(data []byte) ([]Zone, error) {
	var resp struct {
		Zones []struct {
			// A number in some firmware, a string in the API document.
			ID      json.RawMessage `json:"id"`
			Name    string          `json:"name"`
			Enabled int             `json:"enabled"`
			State   string          `json:"state"`
		} `json:"zones"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("audioflow /zones: %w", err)
	}
	zones := []Zone{}
	for i, z := range resp.Zones {
		n := i + 1
		if id, err := strconv.Atoi(strings.Trim(string(z.ID), `" `)); err == nil {
			n = id + 1 // ids count from 0, zone numbers from 1
		}
		if z.Enabled == 0 {
			continue
		}
		zones = append(zones, Zone{N: n, Name: strings.TrimSpace(z.Name), On: strings.EqualFold(z.State, "on")})
	}
	return zones, nil
}

// ErrNoZone: a zone the switch doesn't have, or has disabled.
var ErrNoZone = errors.New("no such zone")

// ErrSilent: the change would leave no speakers playing.
var ErrSilent = errors.New("at least one zone must stay on")

// Set turns the zones in on on and every other enabled zone off. In
// exclusive mode only one may be given. Zones are turned off before others
// are turned on, so the amplifier never drives more speakers than asked.
func (c *Client) Set(ctx context.Context, addr string, on []int) (Switch, error) {
	sw, err := c.Get(ctx, addr)
	if err != nil {
		return Switch{}, err
	}
	if len(on) == 0 {
		return sw, ErrSilent
	}
	if sw.Exclusive && len(on) > 1 {
		return sw, fmt.Errorf("the switch plays one zone at a time: %w", ErrNoZone)
	}
	for _, n := range on {
		if !slices.ContainsFunc(sw.Zones, func(z Zone) bool { return z.N == n }) {
			return sw, fmt.Errorf("zone %d: %w", n, ErrNoZone)
		}
	}
	base := "http://" + addr
	put := func(n int, v string) error {
		_, err := c.do(ctx, http.MethodPut, base+"/zones/"+strconv.Itoa(n), v)
		return err
	}
	// In exclusive mode the switch turns the others off itself.
	if !sw.Exclusive {
		for _, z := range sw.Zones {
			if z.On && !slices.Contains(on, z.N) {
				if err := put(z.N, "0"); err != nil {
					return sw, err
				}
			}
		}
	}
	for _, z := range sw.Zones {
		if !z.On && slices.Contains(on, z.N) {
			if err := put(z.N, "1"); err != nil {
				return sw, err
			}
		}
	}
	after, err := c.settled(ctx, addr, on)
	if err != nil || !sw.Exclusive {
		return after, err
	}
	// The API document doesn't promise that exclusive mode switches the
	// others off over the network as it does from the buttons.
	changed := false
	for _, z := range after.Zones {
		if z.On && !slices.Contains(on, z.N) {
			if err := put(z.N, "0"); err != nil {
				return after, err
			}
			changed = true
		}
	}
	if !changed {
		return after, nil
	}
	return c.settled(ctx, addr, on)
}

// settled reads the switch until exactly the zones in on are on, for a few
// seconds: like its mode, its zones show a change only a moment later. It
// returns the last reading either way.
func (c *Client) settled(ctx context.Context, addr string, on []int) (Switch, error) {
	var sw Switch
	var err error
	for range 10 {
		if sw, err = c.Get(ctx, addr); err != nil {
			return sw, err
		}
		if !slices.ContainsFunc(sw.Zones, func(z Zone) bool { return z.On != slices.Contains(on, z.N) }) {
			return sw, nil
		}
		select {
		case <-ctx.Done():
			return sw, nil
		case <-time.After(settle):
		}
	}
	return sw, nil
}

// SetExclusive turns one-zone-at-a-time mode on or off, and returns the
// switch as it is afterwards. Zones already on stay as they are.
func (c *Client) SetExclusive(ctx context.Context, addr string, exclusive bool) (Switch, error) {
	v := "disable"
	if exclusive {
		v = "enable"
	}
	if _, err := c.do(ctx, http.MethodPut, "http://"+addr+"/exclusive", v); err != nil {
		return Switch{}, err
	}
	// The switch takes a moment: read straight back, it still reports the
	// old mode. Give it a few seconds.
	var sw Switch
	var err error
	for range 10 {
		if sw, err = c.Get(ctx, addr); err == nil && sw.Exclusive == exclusive {
			return sw, nil
		}
		select {
		case <-ctx.Done():
			return sw, ctx.Err()
		case <-time.After(settle):
		}
	}
	if err == nil {
		err = fmt.Errorf("the switch still reports the old mode (firmware %s)", sw.Firmware)
	}
	return sw, err
}

// settle is how long to wait between checks for a change to show.
var settle = 500 * time.Millisecond

// Pong is a switch's answer to "afping".
type Pong struct {
	Addr   netip.Addr
	Model  string
	Serial string
}

var (
	ping  = []byte("afping")
	magic = []byte("afpong")
)

// ParsePong reads an answer: "afpong", an 8-byte model and a 16-byte
// serial number, both NUL-padded.
func ParsePong(b []byte, from netip.Addr) (Pong, bool) {
	if len(b) < len(magic)+8 || !bytes.HasPrefix(b, magic) {
		return Pong{}, false
	}
	field := func(b []byte) string {
		if i := bytes.IndexByte(b, 0); i >= 0 {
			b = b[:i]
		}
		return strings.TrimSpace(string(b))
	}
	rest := b[len(magic):]
	p := Pong{Addr: from, Model: field(rest[:8])}
	if len(rest) > 8 {
		p.Serial = field(rest[8:min(len(rest), 24)])
	}
	return p, p.Serial != ""
}

// Discover broadcasts "afping" on every home-network interface and
// collects the answers that arrive within wait.
func Discover(ctx context.Context, wait time.Duration, log *slog.Logger) []Pong {
	c, err := net.ListenPacket("udp4", ":"+strconv.Itoa(Port))
	if err != nil {
		// Taken, perhaps by another copy; answers come back to the
		// sender's port as well, so any port will do.
		c, err = net.ListenPacket("udp4", ":0")
	}
	if err != nil {
		log.Debug("audioflow: can't open socket", "err", err)
		return nil
	}
	defer c.Close()
	targets := map[netip.Addr]bool{netip.AddrFrom4([4]byte{255, 255, 255, 255}): true}
	for _, ifc := range lan.IPv4() {
		if b, ok := directedBroadcast(ifc); ok {
			targets[b] = true
		}
	}
	for range 2 { // UDP may drop one
		for t := range targets {
			dst := &net.UDPAddr{IP: t.AsSlice(), Port: Port}
			if _, err := c.WriteTo(ping, dst); err != nil {
				log.Debug("audioflow: broadcast failed", "to", t, "err", err)
			}
		}
	}
	deadline := time.Now().Add(wait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = c.SetReadDeadline(deadline)
	found := map[string]Pong{}
	buf := make([]byte, 512)
	for {
		n, from, err := c.ReadFrom(buf)
		if err != nil {
			break
		}
		ua, ok := from.(*net.UDPAddr)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(ua.IP)
		if !ok || !lan.IsLAN(ip.Unmap()) {
			continue
		}
		if p, ok := ParsePong(buf[:n], ip.Unmap()); ok {
			found[p.Serial] = p
		}
	}
	out := make([]Pong, 0, len(found))
	for _, p := range found {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Pong) int { return strings.Compare(a.Serial, b.Serial) })
	return out
}

func directedBroadcast(ifc lan.Interface) (netip.Addr, bool) {
	addrs, err := ifc.Addrs()
	if err != nil {
		return netip.Addr{}, false
	}
	for _, a := range addrs {
		p, err := netip.ParsePrefix(a.String())
		if err != nil || p.Addr() != ifc.Addr || !p.Addr().Is4() {
			continue
		}
		ip := p.Addr().As4()
		bits := p.Bits()
		for i := range 4 {
			for b := range 8 {
				if i*8+b >= bits {
					ip[i] |= 0x80 >> b
				}
			}
		}
		return netip.AddrFrom4(ip), true
	}
	return netip.Addr{}, false
}

// Finder keeps the switches on the network up to date.
type Finder struct {
	log     *slog.Logger
	refresh chan struct{}

	mu   sync.Mutex
	seen map[string]seen // by serial
}

type seen struct {
	Pong
	// addr is host or host:port; port 80 when there is none.
	addr string
	at   time.Time
	// manual: given by hand, kept until forgotten.
	manual bool
}

func NewFinder(log *slog.Logger) *Finder {
	return &Finder{log: log, refresh: make(chan struct{}, 1), seen: map[string]seen{}}
}

// Run looks for switches every minute, and whenever Refresh is called.
func (f *Finder) Run(ctx context.Context) {
	t := time.NewTicker(scanInterval)
	defer t.Stop()
	for {
		now := time.Now()
		for _, p := range Discover(ctx, 2*time.Second, f.log) {
			f.mu.Lock()
			if old, ok := f.seen[p.Serial]; !ok || old.Addr != p.Addr {
				f.log.Info("speaker switch found", "model", p.Model, "serial", p.Serial, "addr", p.Addr)
			}
			f.seen[p.Serial] = seen{Pong: p, addr: p.Addr.String(), at: now}
			f.mu.Unlock()
		}
		f.mu.Lock()
		for s, p := range f.seen {
			if !p.manual && now.Sub(p.at) > lifetime {
				f.log.Info("speaker switch gone", "serial", s)
				delete(f.seen, s)
			}
		}
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-f.refresh:
		}
	}
}

// Refresh asks for a search now.
func (f *Finder) Refresh() {
	select {
	case f.refresh <- struct{}{}:
	default:
	}
}

// Found lists the switches that answered recently, by serial number.
func (f *Finder) Found() []Pong {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Pong, 0, len(f.seen))
	for _, p := range f.seen {
		out = append(out, p.Pong)
	}
	slices.SortFunc(out, func(a, b Pong) int { return strings.Compare(a.Serial, b.Serial) })
	return out
}

// Addr is where the switch with this serial number was last seen.
func (f *Finder) Addr(serial string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.seen[serial]
	if !ok {
		return "", false
	}
	return p.addr, true
}

// Remember adds a switch by address, for networks that drop broadcasts.
func (f *Finder) Remember(serial, model, addr string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen[serial] = seen{Pong: Pong{Model: model, Serial: serial}, addr: addr, at: time.Now(), manual: true}
}
