package discovery

import (
	"context"
	"encoding/xml"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/imush/minstrel-launchpad/internal/lan"
)

const playerTarget = "urn:schemas-upnp-org:device:MediaRenderer:1"

// Player is a network player (a UPnP media renderer) at home. The launchpad
// doesn't play to it; the console only names it, to say which player is
// wired to a speaker switch.
type Player struct {
	UDN          string `json:"udn"`
	Name         string `json:"name"`
	Manufacturer string `json:"manufacturer,omitempty"`
	Model        string `json:"model,omitempty"`
	// Addr is where it answers, host:port.
	Addr string `json:"addr,omitempty"`
}

// Players searches the home network for players once, and is cached for a
// minute so the console can ask each time it draws.
type Players struct {
	log    *slog.Logger
	client *http.Client

	mu      sync.Mutex
	list    []Player
	scanned time.Time
	running chan struct{}
}

func NewPlayers(log *slog.Logger) *Players {
	return &Players{log: log, client: &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil, DisableCompression: true},
	}}
}

// List returns the players found by the last search, searching first if
// that was over a minute ago. Concurrent callers share one search.
func (p *Players) List(ctx context.Context) []Player {
	p.mu.Lock()
	if time.Since(p.scanned) < time.Minute {
		defer p.mu.Unlock()
		return slices.Clone(p.list)
	}
	running := p.running
	if running == nil {
		running = make(chan struct{})
		p.running = running
		go p.scan(running)
	}
	p.mu.Unlock()
	select {
	case <-running:
	case <-ctx.Done():
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.list)
}

func (p *Players) scan(done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	found := map[string]bool{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, ifc := range lan.IPv4() {
		wg.Go(func() {
			for loc := range search(ifc, playerTarget, p.log) {
				mu.Lock()
				found[loc] = true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	byUDN := map[string]Player{}
	for loc := range found {
		wg.Go(func() {
			pl, err := p.describe(ctx, loc)
			if err != nil {
				p.log.Debug("not a usable player", "location", loc, "err", err)
				return
			}
			mu.Lock()
			byUDN[pl.UDN] = pl
			mu.Unlock()
		})
	}
	wg.Wait()
	list := make([]Player, 0, len(byUDN))
	for _, pl := range byUDN {
		list = append(list, pl)
	}
	slices.SortFunc(list, func(a, b Player) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	p.mu.Lock()
	p.list, p.scanned, p.running = list, time.Now(), nil
	p.mu.Unlock()
	close(done)
}

func (d *descDevice) mediaRenderer() *descDevice {
	if strings.Contains(d.DeviceType, ":device:MediaRenderer:") {
		return d
	}
	for i := range d.Devices {
		if s := d.Devices[i].mediaRenderer(); s != nil {
			return s
		}
	}
	return nil
}

func (p *Players) describe(ctx context.Context, loc string) (Player, error) {
	u, err := url.Parse(loc)
	if err != nil {
		return Player{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
	if err != nil {
		return Player{}, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return Player{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Player{}, err
	}
	var root descRoot
	if err := xml.Unmarshal(body, &root); err != nil {
		return Player{}, err
	}
	dev := root.Device.mediaRenderer()
	if dev == nil || strings.TrimSpace(dev.UDN) == "" {
		return Player{}, io.ErrUnexpectedEOF
	}
	pl := Player{
		UDN:          strings.TrimSpace(dev.UDN),
		Name:         strings.TrimSpace(dev.FriendlyName),
		Manufacturer: strings.TrimSpace(dev.Manufacturer),
		Model:        strings.TrimSpace(dev.ModelName),
		Addr:         u.Host,
	}
	// upmpdcli, the UPnP front end of many players, reports its own
	// author rather than the hardware's maker.
	if strings.EqualFold(pl.Model, "UpMPD") {
		pl.Manufacturer, pl.Model = "", "upmpdcli"
		// Its plain UPnP twin of an OpenHome player carries this suffix.
		pl.Name = strings.TrimSpace(strings.TrimSuffix(pl.Name, "-UPnP/AV"))
	}
	if pl.Name == "" {
		pl.Name = u.Host
	}
	return pl, nil
}
